//+build !noasm
//+build !appengine
//+build !gccgo
//+build !nopshufb

// Copyright 2015, Klaus Post, see LICENSE for details.
// Copyright 2017, Minio, Inc.

#include "textflag.h"

#define LOAD(LO1, LO2, HI1, HI2) \
	VLD1.P 32(R1), [LO1.B16, LO2.B16] \
	                                  \
	\ // Get low input and high input
	VUSHR  $4, LO1.B16, HI1.B16       \
	VUSHR  $4, LO2.B16, HI2.B16       \
	VAND   V8.B16, LO1.B16, LO1.B16   \
	VAND   V8.B16, LO2.B16, LO2.B16

#define GALOIS_MUL(MUL_LO, MUL_HI, OUT1, OUT2, TMP1, TMP2) \
	\ // Mul low part and mul high part
	VTBL V0.B16, [MUL_LO.B16], OUT1.B16  \
	VTBL V10.B16, [MUL_HI.B16], OUT2.B16 \
	VTBL V1.B16, [MUL_LO.B16], TMP1.B16  \
	VTBL V11.B16, [MUL_HI.B16], TMP2.B16 \
	                                     \
	\ // Combine results
	VEOR OUT2.B16, OUT1.B16, OUT1.B16    \
	VEOR TMP2.B16, TMP1.B16, OUT2.B16

// func galMulNEON(low, high, in, out []byte)
TEXT ·galMulNEON(SB), 7, $0
	MOVD in_base+48(FP), R1
	MOVD in_len+56(FP), R2   // length of message
	MOVD out_base+72(FP), R5
	SUBS $32, R2
	BMI  complete

	MOVD low+0(FP), R10   // R10: &low
	MOVD high+24(FP), R11 // R11: &high
	VLD1 (R10), [V6.B16]
	VLD1 (R11), [V7.B16]

	//
	// Use an extra instruction below since `VDUP R3, V8.B16` generates assembler error
	// WORD $0x4e010c68 // dup v8.16b, w3
	//
	MOVD $0x0f, R3
	VMOV R3, V8.B[0]
	VDUP V8.B[0], V8.B16

loop:
	// Main loop
	LOAD(V0, V1, V10, V11)
	GALOIS_MUL(V6, V7, V4, V5, V14, V15)

	// Store result
	VST1.P [V4.D2, V5.D2], 32(R5)

	SUBS $32, R2
	BPL  loop

complete:
	RET

// func galMulXorNEON(low, high, in, out []byte)
TEXT ·galMulXorNEON(SB), 7, $0
	MOVD in_base+48(FP), R1
	MOVD in_len+56(FP), R2   // length of message
	MOVD out_base+72(FP), R5
	SUBS $32, R2
	BMI  completeXor

	MOVD low+0(FP), R10   // R10: &low
	MOVD high+24(FP), R11 // R11: &high
	VLD1 (R10), [V6.B16]
	VLD1 (R11), [V7.B16]

	//
	// Use an extra instruction below since `VDUP R3, V8.B16` generates assembler error
	// WORD $0x4e010c68 // dup v8.16b, w3
	//
	MOVD $0x0f, R3
	VMOV R3, V8.B[0]
	VDUP V8.B[0], V8.B16

loopXor:
	// Main loop
	VLD1 (R5), [V20.B16, V21.B16]

	LOAD(V0, V1, V10, V11)
	GALOIS_MUL(V6, V7, V4, V5, V14, V15)

	VEOR V20.B16, V4.B16, V4.B16
	VEOR V21.B16, V5.B16, V5.B16

	// Store result
	VST1.P [V4.D2, V5.D2], 32(R5)

	SUBS $32, R2
	BPL  loopXor

completeXor:
	RET

TEXT ·getVectorLength(SB), NOSPLIT, $0
    WORD $0xd2800002 // mov   x2, #0
    WORD $0x04225022 // addvl x2, x2, #1
    WORD $0xd37df042 // lsl   x2, x2, #3
    WORD $0xd2800003 // mov   x3, #0
    WORD $0x04635023 // addpl x3, x3, #1
    WORD $0xd37df063 // lsl   x3, x3, #3
    MOVD R2, vl+0(FP)
    MOVD R3, pl+8(FP)
    RET

// NEON kernels for the Leopard GF(2^16) butterflies. Data layout per 64-byte
// block: bytes 0-31 are the low bytes of 32 symbols, bytes 32-63 the high
// bytes. table is the 8x16-byte multiply256LUT entry for log_m: the first
// four tables produce the low output byte from the lo-lo, lo-hi, hi-lo and
// hi-hi input nibbles, the last four the high output byte.

// V0-V3: low-output tables; V4-V7: high-output tables (per input nibble
// lo-lo, lo-hi, hi-lo, hi-hi).
#define LOAD_TABLES(R) \
	VLD1.P 64(R), [V0.B16, V1.B16, V2.B16, V3.B16] \
	VLD1   (R), [V4.B16, V5.B16, V6.B16, V7.B16]

#define LOAD_MASK \
	MOVD $0x0f, R3       \
	VMOV R3, V8.B[0]     \
	VDUP V8.B[0], V8.B16

// (OUTLO, OUTHI) = (LO, HI) * log_m for 16 symbols; T1-T3 are scratch.
#define MUL16(LO, HI, OUTLO, OUTHI, T1, T2, T3) \
	VAND  V8.B16, LO.B16, T1.B16       \
	VUSHR $4, LO.B16, T2.B16           \
	VTBL  T1.B16, [V0.B16], OUTLO.B16  \
	VTBL  T1.B16, [V4.B16], OUTHI.B16  \
	VTBL  T2.B16, [V1.B16], T3.B16     \
	VEOR  T3.B16, OUTLO.B16, OUTLO.B16 \
	VTBL  T2.B16, [V5.B16], T3.B16     \
	VEOR  T3.B16, OUTHI.B16, OUTHI.B16 \
	VAND  V8.B16, HI.B16, T1.B16       \
	VUSHR $4, HI.B16, T2.B16           \
	VTBL  T1.B16, [V2.B16], T3.B16     \
	VEOR  T3.B16, OUTLO.B16, OUTLO.B16 \
	VTBL  T1.B16, [V6.B16], T3.B16     \
	VEOR  T3.B16, OUTHI.B16, OUTHI.B16 \
	VTBL  T2.B16, [V3.B16], T3.B16     \
	VEOR  T3.B16, OUTLO.B16, OUTLO.B16 \
	VTBL  T2.B16, [V7.B16], T3.B16     \
	VEOR  T3.B16, OUTHI.B16, OUTHI.B16

// Multiply the 32 symbols in V16-V19 (lo0, lo1, hi0, hi1) into V24-V27
// with the same layout (prodlo0, prodlo1, prodhi0, prodhi1).
#define MUL64 \
	MUL16(V16, V18, V24, V26, V28, V29, V30) \
	MUL16(V17, V19, V25, V27, V28, V29, V30)

// x (V20-V23) ^= product (V24-V27).
#define XOR_PRODUCT_INTO_X \
	VEOR V24.B16, V20.B16, V20.B16 \
	VEOR V25.B16, V21.B16, V21.B16 \
	VEOR V26.B16, V22.B16, V22.B16 \
	VEOR V27.B16, V23.B16, V23.B16

// func ifftDIT2NEON(x, y []byte, table *[128]uint8)
// y ^= x; x ^= y * log_m
TEXT ·ifftDIT2NEON(SB), NOSPLIT, $0-56
	MOVD table+48(FP), R10
	LOAD_TABLES(R10)
	LOAD_MASK
	MOVD x_base+0(FP), R1
	MOVD x_len+8(FP), R2
	MOVD y_base+24(FP), R5
	CBZ  R2, ifft2done

ifft2loop:
	VLD1   (R1), [V20.B16, V21.B16, V22.B16, V23.B16]
	VLD1   (R5), [V16.B16, V17.B16, V18.B16, V19.B16]
	VEOR   V20.B16, V16.B16, V16.B16
	VEOR   V21.B16, V17.B16, V17.B16
	VEOR   V22.B16, V18.B16, V18.B16
	VEOR   V23.B16, V19.B16, V19.B16
	VST1.P [V16.B16, V17.B16, V18.B16, V19.B16], 64(R5)
	MUL64
	XOR_PRODUCT_INTO_X
	VST1.P [V20.B16, V21.B16, V22.B16, V23.B16], 64(R1)
	SUBS   $64, R2
	BGT    ifft2loop

ifft2done:
	RET

// func fftDIT2NEON(x, y []byte, table *[128]uint8)
// x ^= y * log_m; y ^= x
TEXT ·fftDIT2NEON(SB), NOSPLIT, $0-56
	MOVD table+48(FP), R10
	LOAD_TABLES(R10)
	LOAD_MASK
	MOVD x_base+0(FP), R1
	MOVD x_len+8(FP), R2
	MOVD y_base+24(FP), R5
	CBZ  R2, fft2done

fft2loop:
	VLD1   (R5), [V16.B16, V17.B16, V18.B16, V19.B16]
	VLD1   (R1), [V20.B16, V21.B16, V22.B16, V23.B16]
	MUL64
	XOR_PRODUCT_INTO_X
	VST1.P [V20.B16, V21.B16, V22.B16, V23.B16], 64(R1)
	VEOR   V20.B16, V16.B16, V16.B16
	VEOR   V21.B16, V17.B16, V17.B16
	VEOR   V22.B16, V18.B16, V18.B16
	VEOR   V23.B16, V19.B16, V19.B16
	VST1.P [V16.B16, V17.B16, V18.B16, V19.B16], 64(R5)
	SUBS   $64, R2
	BGT    fft2loop

fft2done:
	RET

// func mulgf16NEON(x, y []byte, table *[128]uint8)
// x = y * log_m
TEXT ·mulgf16NEON(SB), NOSPLIT, $0-56
	MOVD table+48(FP), R10
	LOAD_TABLES(R10)
	LOAD_MASK
	MOVD x_base+0(FP), R1
	MOVD x_len+8(FP), R2
	MOVD y_base+24(FP), R5
	CBZ  R2, muldone

mulloop:
	VLD1.P 64(R5), [V16.B16, V17.B16, V18.B16, V19.B16]
	MUL64
	VST1.P [V24.B16, V25.B16, V26.B16, V27.B16], 64(R1)
	SUBS   $64, R2
	BGT    mulloop

muldone:
	RET

// func mulgf16XorNEON(x, y []byte, table *[128]uint8)
// x ^= y * log_m
TEXT ·mulgf16XorNEON(SB), NOSPLIT, $0-56
	MOVD table+48(FP), R10
	LOAD_TABLES(R10)
	LOAD_MASK
	MOVD x_base+0(FP), R1
	MOVD x_len+8(FP), R2
	MOVD y_base+24(FP), R5
	CBZ  R2, mulxordone

mulxorloop:
	VLD1.P 64(R5), [V16.B16, V17.B16, V18.B16, V19.B16]
	VLD1   (R1), [V20.B16, V21.B16, V22.B16, V23.B16]
	MUL64
	XOR_PRODUCT_INTO_X
	VST1.P [V20.B16, V21.B16, V22.B16, V23.B16], 64(R1)
	SUBS   $64, R2
	BGT    mulxorloop

mulxordone:
	RET

// EOR3 (FEAT_SHA3) variants of the Leopard GF(2^16) NEON kernels. Same data
// and table layout as the NEON kernels above; the four nibble lookups per
// output byte are folded with two VEOR3 instead of four VEOR. Only called
// when options.useSHA3 is set.

// (XLO, XHI) ^= (LO, HI) * log_m for 16 symbols. Scratch V9-V15, V31.
#define MULXOR16(LO, HI, XLO, XHI) \
	VAND  V8.B16, LO.B16, V9.B16             \
	VUSHR $4, LO.B16, V10.B16                \
	VAND  V8.B16, HI.B16, V11.B16            \
	VUSHR $4, HI.B16, V12.B16                \
	VTBL  V9.B16, [V0.B16], V13.B16          \
	VTBL  V10.B16, [V1.B16], V14.B16         \
	VTBL  V11.B16, [V2.B16], V15.B16         \
	VTBL  V12.B16, [V3.B16], V31.B16         \
	VEOR3 V13.B16, V14.B16, XLO.B16, XLO.B16 \
	VEOR3 V15.B16, V31.B16, XLO.B16, XLO.B16 \
	VTBL  V9.B16, [V4.B16], V13.B16          \
	VTBL  V10.B16, [V5.B16], V14.B16         \
	VTBL  V11.B16, [V6.B16], V15.B16         \
	VTBL  V12.B16, [V7.B16], V31.B16         \
	VEOR3 V13.B16, V14.B16, XHI.B16, XHI.B16 \
	VEOR3 V15.B16, V31.B16, XHI.B16, XHI.B16

// x (V20-V23) ^= y (V16-V19) * log_m.
#define MULXOR64 \
	MULXOR16(V16, V18, V20, V22) \
	MULXOR16(V17, V19, V21, V23)

// func ifftDIT2NEON3(x, y []byte, table *[128]uint8)
// y ^= x; x ^= y * log_m
TEXT ·ifftDIT2NEON3(SB), NOSPLIT, $0-56
	MOVD table+48(FP), R10
	LOAD_TABLES(R10)
	LOAD_MASK
	MOVD x_base+0(FP), R1
	MOVD x_len+8(FP), R2
	MOVD y_base+24(FP), R5
	CBZ  R2, ifft2e3done

ifft2e3loop:
	VLD1   (R1), [V20.B16, V21.B16, V22.B16, V23.B16]
	VLD1   (R5), [V16.B16, V17.B16, V18.B16, V19.B16]
	VEOR   V20.B16, V16.B16, V16.B16
	VEOR   V21.B16, V17.B16, V17.B16
	VEOR   V22.B16, V18.B16, V18.B16
	VEOR   V23.B16, V19.B16, V19.B16
	VST1.P [V16.B16, V17.B16, V18.B16, V19.B16], 64(R5)
	MULXOR64
	VST1.P [V20.B16, V21.B16, V22.B16, V23.B16], 64(R1)
	SUBS   $64, R2
	BGT    ifft2e3loop

ifft2e3done:
	RET

// func fftDIT2NEON3(x, y []byte, table *[128]uint8)
// x ^= y * log_m; y ^= x
TEXT ·fftDIT2NEON3(SB), NOSPLIT, $0-56
	MOVD table+48(FP), R10
	LOAD_TABLES(R10)
	LOAD_MASK
	MOVD x_base+0(FP), R1
	MOVD x_len+8(FP), R2
	MOVD y_base+24(FP), R5
	CBZ  R2, fft2e3done

fft2e3loop:
	VLD1   (R5), [V16.B16, V17.B16, V18.B16, V19.B16]
	VLD1   (R1), [V20.B16, V21.B16, V22.B16, V23.B16]
	MULXOR64
	VST1.P [V20.B16, V21.B16, V22.B16, V23.B16], 64(R1)
	VEOR   V20.B16, V16.B16, V16.B16
	VEOR   V21.B16, V17.B16, V17.B16
	VEOR   V22.B16, V18.B16, V18.B16
	VEOR   V23.B16, V19.B16, V19.B16
	VST1.P [V16.B16, V17.B16, V18.B16, V19.B16], 64(R5)
	SUBS   $64, R2
	BGT    fft2e3loop

fft2e3done:
	RET

// func mulgf16XorNEON3(x, y []byte, table *[128]uint8)
// x ^= y * log_m
TEXT ·mulgf16XorNEON3(SB), NOSPLIT, $0-56
	MOVD table+48(FP), R10
	LOAD_TABLES(R10)
	LOAD_MASK
	MOVD x_base+0(FP), R1
	MOVD x_len+8(FP), R2
	MOVD y_base+24(FP), R5
	CBZ  R2, mulxore3done

mulxore3loop:
	VLD1.P 64(R5), [V16.B16, V17.B16, V18.B16, V19.B16]
	VLD1   (R1), [V20.B16, V21.B16, V22.B16, V23.B16]
	MULXOR64
	VST1.P [V20.B16, V21.B16, V22.B16, V23.B16], 64(R1)
	SUBS   $64, R2
	BGT    mulxore3loop

mulxore3done:
	RET

// (OUTLO, OUTHI) = (LO, HI) * log_m for 16 symbols. Scratch V9-V15.
#define MUL16_3(LO, HI, OUTLO, OUTHI) \
	VAND  V8.B16, LO.B16, V9.B16               \
	VUSHR $4, LO.B16, V10.B16                  \
	VAND  V8.B16, HI.B16, V11.B16              \
	VUSHR $4, HI.B16, V12.B16                  \
	VTBL  V9.B16, [V0.B16], V13.B16            \
	VTBL  V10.B16, [V1.B16], V14.B16           \
	VTBL  V11.B16, [V2.B16], V15.B16           \
	VEOR3 V13.B16, V14.B16, V15.B16, OUTLO.B16 \
	VTBL  V12.B16, [V3.B16], V13.B16           \
	VEOR  V13.B16, OUTLO.B16, OUTLO.B16        \
	VTBL  V9.B16, [V4.B16], V13.B16            \
	VTBL  V10.B16, [V5.B16], V14.B16           \
	VTBL  V11.B16, [V6.B16], V15.B16           \
	VEOR3 V13.B16, V14.B16, V15.B16, OUTHI.B16 \
	VTBL  V12.B16, [V7.B16], V13.B16           \
	VEOR  V13.B16, OUTHI.B16, OUTHI.B16

// func mulgf16NEON3(x, y []byte, table *[128]uint8)
// x = y * log_m
TEXT ·mulgf16NEON3(SB), NOSPLIT, $0-56
	MOVD table+48(FP), R10
	LOAD_TABLES(R10)
	LOAD_MASK
	MOVD x_base+0(FP), R1
	MOVD x_len+8(FP), R2
	MOVD y_base+24(FP), R5
	CBZ  R2, mul3done

mul3loop:
	VLD1.P 64(R5), [V16.B16, V17.B16, V18.B16, V19.B16]
	MUL16_3(V16, V18, V24, V26)
	MUL16_3(V17, V19, V25, V27)
	VST1.P [V24.B16, V25.B16, V26.B16, V27.B16], 64(R1)
	SUBS   $64, R2
	BGT    mul3loop

mul3done:
	RET

// NEON kernels for the Cheetah-RS Tower-LCH codec, see cheetah.go and _gen/cheetah.go.
// A 64-byte block is four vectors: the low byte plane in the first two, the high plane in the
// last two. Twiddles are packed as k0 | k1<<8 | k2<<16; each byte selects a 32-byte entry
// [low nibble products | high nibble products] in the table passed as tbl.
//
// V31 holds the 0x0f mask, V22/V23 the tables of the current constant, V16-V21 are scratch.
// Lengths are non-zero multiples of 64, checked by the callers.

#define SETMASK \
	MOVD $0x0f, R9         \
	VMOV R9, V31.B[0]      \
	VDUP V31.B[0], V31.B16

// TBLADDR sets rd to the table entry of the byte of w at bit offset lsb. R8 holds tbl.
#define TBLADDR(w, lsb, rd) \
	UBFX lsb, w, $8, rd \
	ADD  rd<<5, R8, rd

#define TABLES(r) \
	VLD1 (r), [V22.B16, V23.B16]

	// GFMUL2 sets (o0, o1) = (x0, x1) times the constant in V22/V23.
#define GFMUL2(x0, x1, o0, o1) \
	VUSHR $4, x0.B16, V20.B16         \
	VUSHR $4, x1.B16, V21.B16         \
	VAND  V31.B16, x0.B16, o0.B16     \
	VAND  V31.B16, x1.B16, o1.B16     \
	VTBL  o0.B16, [V22.B16], o0.B16   \
	VTBL  o1.B16, [V22.B16], o1.B16   \
	VTBL  V20.B16, [V23.B16], V20.B16 \
	VTBL  V21.B16, [V23.B16], V21.B16 \
	VEOR  V20.B16, o0.B16, o0.B16     \
	VEOR  V21.B16, o1.B16, o1.B16

// XOR4 sets d ^= a.
#define XOR4(a0, a1, a2, a3, d0, d1, d2, d3) \
	VEOR a0.B16, d0.B16, d0.B16 \
	VEOR a1.B16, d1.B16, d1.B16 \
	VEOR a2.B16, d2.B16, d2.B16 \
	VEOR a3.B16, d3.B16, d3.B16

// MULADDS sets x ^= k·y for a subfield twiddle with its table at r.
#define MULADDS(r, y0, y1, y2, y3, x0, x1, x2, x3) \
	TABLES(r)                    \
	GFMUL2(y0, y1, V18, V19)     \
	VEOR V18.B16, x0.B16, x0.B16 \
	VEOR V19.B16, x1.B16, x1.B16 \
	GFMUL2(y2, y3, V18, V19)     \
	VEOR V18.B16, x2.B16, x2.B16 \
	VEOR V19.B16, x3.B16, x3.B16

// MULADDG sets x ^= w·y for a general twiddle with the tables of k0, k1, k2 at r0, r1, r2:
// lo ^= y_lo·k0 ^ y_hi·k1, hi ^= y_lo·k0 ^ (y_lo^y_hi)·k2.
#define MULADDG(r0, r1, r2, y0, y1, y2, y3, x0, x1, x2, x3) \
	VEOR y2.B16, y0.B16, V16.B16             \
	VEOR y3.B16, y1.B16, V17.B16             \
	TABLES(r0)                               \
	GFMUL2(y0, y1, V18, V19)                 \
	XOR4(V18, V19, V18, V19, x0, x1, x2, x3) \
	TABLES(r1)                               \
	GFMUL2(y2, y3, V18, V19)                 \
	VEOR V18.B16, x0.B16, x0.B16             \
	VEOR V19.B16, x1.B16, x1.B16             \
	TABLES(r2)                               \
	GFMUL2(V16, V17, V18, V19)               \
	VEOR V18.B16, x2.B16, x2.B16             \
	VEOR V19.B16, x3.B16, x3.B16

// Butterflies: FFT2 x ^= w·y; y ^= x. IFFT2 y ^= x; x ^= w·y. Z is the zero twiddle.
#define FFT2S(r, x0, x1, x2, x3, y0, y1, y2, y3) \
	MULADDS(r, y0, y1, y2, y3, x0, x1, x2, x3) \
	XOR4(x0, x1, x2, x3, y0, y1, y2, y3)

#define FFT2G(r0, r1, r2, x0, x1, x2, x3, y0, y1, y2, y3) \
	MULADDG(r0, r1, r2, y0, y1, y2, y3, x0, x1, x2, x3) \
	XOR4(x0, x1, x2, x3, y0, y1, y2, y3)

#define FFT2Z(x0, x1, x2, x3, y0, y1, y2, y3) \
XOR4(x0, x1, x2, x3, y0, y1, y2, y3)

#define IFFT2S(r, x0, x1, x2, x3, y0, y1, y2, y3) \
	XOR4(x0, x1, x2, x3, y0, y1, y2, y3)       \
	MULADDS(r, y0, y1, y2, y3, x0, x1, x2, x3)

#define IFFT2G(r0, r1, r2, x0, x1, x2, x3, y0, y1, y2, y3) \
	XOR4(x0, x1, x2, x3, y0, y1, y2, y3)                \
	MULADDG(r0, r1, r2, y0, y1, y2, y3, x0, x1, x2, x3)

#define IFFT2Z(x0, x1, x2, x3, y0, y1, y2, y3) \
XOR4(x0, x1, x2, x3, y0, y1, y2, y3)

#define LOAD4(r, v0, v1, v2, v3) \
	VLD1 (r), [v0.B16, v1.B16, v2.B16, v3.B16]

#define STORE4P(r, v0, v1, v2, v3) \
	VST1.P [v0.B16, v1.B16, v2.B16, v3.B16], 64(r)

	// Twiddle setup: S uses one table address, G three.
#define SETUPS(w, r) \
TBLADDR(w, $0, r)

#define SETUPG(w, r0, r1, r2) \
	TBLADDR(w, $0, r0)  \
	TBLADDR(w, $8, r1)  \
	TBLADDR(w, $16, r2)

// func chMul_neon_s(dst []byte, src []byte, t uint32, tbl *[256][32]uint8)
TEXT ·chMul_neon_s(SB), NOSPLIT, $0-64
	MOVD  dst_base+0(FP), R0
	MOVD  src_base+24(FP), R1
	MOVD  src_len+32(FP), R2
	MOVWU t+48(FP), R3
	MOVD  tbl+56(FP), R8
	SETMASK
	SETUPS(R3, R4)
	TABLES(R4)

mul_s_loop:
	VLD1.P 64(R1), [V0.B16, V1.B16, V2.B16, V3.B16]
	GFMUL2(V0, V1, V4, V5)
	GFMUL2(V2, V3, V6, V7)
	STORE4P(R0, V4, V5, V6, V7)
	SUBS   $64, R2
	BNE    mul_s_loop
	RET

// func chMul_neon_g(dst []byte, src []byte, t uint32, tbl *[256][32]uint8)
TEXT ·chMul_neon_g(SB), NOSPLIT, $0-64
	MOVD  dst_base+0(FP), R0
	MOVD  src_base+24(FP), R1
	MOVD  src_len+32(FP), R2
	MOVWU t+48(FP), R3
	MOVD  tbl+56(FP), R8
	SETMASK
	SETUPG(R3, R4, R5, R6)

mul_g_loop:
	VLD1.P 64(R1), [V0.B16, V1.B16, V2.B16, V3.B16]
	VEOR   V2.B16, V0.B16, V16.B16
	VEOR   V3.B16, V1.B16, V17.B16
	TABLES(R4)
	GFMUL2(V0, V1, V4, V5)
	VORR   V4.B16, V4.B16, V6.B16
	VORR   V5.B16, V5.B16, V7.B16
	TABLES(R5)
	GFMUL2(V2, V3, V18, V19)
	VEOR   V18.B16, V4.B16, V4.B16
	VEOR   V19.B16, V5.B16, V5.B16
	TABLES(R6)
	GFMUL2(V16, V17, V18, V19)
	VEOR   V18.B16, V6.B16, V6.B16
	VEOR   V19.B16, V7.B16, V7.B16
	STORE4P(R0, V4, V5, V6, V7)
	SUBS   $64, R2
	BNE    mul_g_loop
	RET

// func chMulAdd_neon_s(dst []byte, src []byte, t uint32, tbl *[256][32]uint8)
TEXT ·chMulAdd_neon_s(SB), NOSPLIT, $0-64
	MOVD  dst_base+0(FP), R0
	MOVD  src_base+24(FP), R1
	MOVD  src_len+32(FP), R2
	MOVWU t+48(FP), R3
	MOVD  tbl+56(FP), R8
	SETMASK
	SETUPS(R3, R4)

muladd_s_loop:
	VLD1.P 64(R1), [V0.B16, V1.B16, V2.B16, V3.B16]
	LOAD4(R0, V4, V5, V6, V7)
	MULADDS(R4, V0, V1, V2, V3, V4, V5, V6, V7)
	STORE4P(R0, V4, V5, V6, V7)
	SUBS   $64, R2
	BNE    muladd_s_loop
	RET

// func chMulAdd_neon_g(dst []byte, src []byte, t uint32, tbl *[256][32]uint8)
TEXT ·chMulAdd_neon_g(SB), NOSPLIT, $0-64
	MOVD  dst_base+0(FP), R0
	MOVD  src_base+24(FP), R1
	MOVD  src_len+32(FP), R2
	MOVWU t+48(FP), R3
	MOVD  tbl+56(FP), R8
	SETMASK
	SETUPG(R3, R4, R5, R6)

muladd_g_loop:
	VLD1.P 64(R1), [V0.B16, V1.B16, V2.B16, V3.B16]
	LOAD4(R0, V4, V5, V6, V7)
	MULADDG(R4, R5, R6, V0, V1, V2, V3, V4, V5, V6, V7)
	STORE4P(R0, V4, V5, V6, V7)
	SUBS   $64, R2
	BNE    muladd_g_loop
	RET

// Radix-2 kernels: x = buf[:dist], y = buf[dist:2*dist].

// func chFFT2_neon_s(buf []byte, dist int, t uint32, tbl *[256][32]uint8)
TEXT ·chFFT2_neon_s(SB), NOSPLIT, $0-48
	MOVD  buf_base+0(FP), R0
	MOVD  dist+24(FP), R2
	ADD   R2, R0, R1
	MOVWU t+32(FP), R3
	MOVD  tbl+40(FP), R8
	SETMASK
	SETUPS(R3, R4)

fft2_s_loop:
	LOAD4(R0, V0, V1, V2, V3)
	LOAD4(R1, V4, V5, V6, V7)
	FFT2S(R4, V0, V1, V2, V3, V4, V5, V6, V7)
	STORE4P(R0, V0, V1, V2, V3)
	STORE4P(R1, V4, V5, V6, V7)
	SUBS $64, R2
	BNE  fft2_s_loop
	RET

// func chFFT2_neon_g(buf []byte, dist int, t uint32, tbl *[256][32]uint8)
TEXT ·chFFT2_neon_g(SB), NOSPLIT, $0-48
	MOVD  buf_base+0(FP), R0
	MOVD  dist+24(FP), R2
	ADD   R2, R0, R1
	MOVWU t+32(FP), R3
	MOVD  tbl+40(FP), R8
	SETMASK
	SETUPG(R3, R4, R5, R6)

fft2_g_loop:
	LOAD4(R0, V0, V1, V2, V3)
	LOAD4(R1, V4, V5, V6, V7)
	FFT2G(R4, R5, R6, V0, V1, V2, V3, V4, V5, V6, V7)
	STORE4P(R0, V0, V1, V2, V3)
	STORE4P(R1, V4, V5, V6, V7)
	SUBS $64, R2
	BNE  fft2_g_loop
	RET

// func chIFFT2_neon_s(buf []byte, dist int, t uint32, tbl *[256][32]uint8)
TEXT ·chIFFT2_neon_s(SB), NOSPLIT, $0-48
	MOVD  buf_base+0(FP), R0
	MOVD  dist+24(FP), R2
	ADD   R2, R0, R1
	MOVWU t+32(FP), R3
	MOVD  tbl+40(FP), R8
	SETMASK
	SETUPS(R3, R4)

ifft2_s_loop:
	LOAD4(R0, V0, V1, V2, V3)
	LOAD4(R1, V4, V5, V6, V7)
	IFFT2S(R4, V0, V1, V2, V3, V4, V5, V6, V7)
	STORE4P(R0, V0, V1, V2, V3)
	STORE4P(R1, V4, V5, V6, V7)
	SUBS $64, R2
	BNE  ifft2_s_loop
	RET

// func chIFFT2_neon_g(buf []byte, dist int, t uint32, tbl *[256][32]uint8)
TEXT ·chIFFT2_neon_g(SB), NOSPLIT, $0-48
	MOVD  buf_base+0(FP), R0
	MOVD  dist+24(FP), R2
	ADD   R2, R0, R1
	MOVWU t+32(FP), R3
	MOVD  tbl+40(FP), R8
	SETMASK
	SETUPG(R3, R4, R5, R6)

ifft2_g_loop:
	LOAD4(R0, V0, V1, V2, V3)
	LOAD4(R1, V4, V5, V6, V7)
	IFFT2G(R4, R5, R6, V0, V1, V2, V3, V4, V5, V6, V7)
	STORE4P(R0, V0, V1, V2, V3)
	STORE4P(R1, V4, V5, V6, V7)
	SUBS $64, R2
	BNE  ifft2_g_loop
	RET

// Radix-4 kernels on four dist-byte regions: a joins (0,2) and (1,3), b joins (0,1), c joins (2,3).
// Rows are in V0-V3, V4-V7, V8-V11, V12-V15. Table addresses: a R10-R12, b R13-R15, c R16,R17,R19.

#define FFT4LOAD \
	LOAD4(R0, V0, V1, V2, V3)     \
	LOAD4(R1, V4, V5, V6, V7)     \
	LOAD4(R2, V8, V9, V10, V11)   \
	LOAD4(R3, V12, V13, V14, V15)

#define FFT4STORE \
	STORE4P(R0, V0, V1, V2, V3)     \
	STORE4P(R1, V4, V5, V6, V7)     \
	STORE4P(R2, V8, V9, V10, V11)   \
	STORE4P(R3, V12, V13, V14, V15) \
	SUBS $64, R5

// func chFFT4_neon_sss(buf []byte, dist int, a uint32, b uint32, c uint32, tbl *[256][32]uint8)
TEXT ·chFFT4_neon_sss(SB), NOSPLIT, $0-56
	MOVD  buf_base+0(FP), R0
	MOVD  dist+24(FP), R5
	ADD   R5, R0, R1
	ADD   R5, R1, R2
	ADD   R5, R2, R3
	MOVWU a+32(FP), R20
	MOVWU b+36(FP), R21
	MOVWU c+40(FP), R22
	MOVD  tbl+48(FP), R8
	SETMASK
	SETUPS(R20, R10)
	SETUPS(R21, R13)
	SETUPS(R22, R16)

fft4_sss_loop:
	FFT4LOAD
	FFT2S(R10, V0, V1, V2, V3, V8, V9, V10, V11)
	FFT2S(R10, V4, V5, V6, V7, V12, V13, V14, V15)
	FFT2S(R13, V0, V1, V2, V3, V4, V5, V6, V7)
	FFT2S(R16, V8, V9, V10, V11, V12, V13, V14, V15)
	FFT4STORE
	BNE fft4_sss_loop
	RET

// func chFFT4_neon_sgg(buf []byte, dist int, a uint32, b uint32, c uint32, tbl *[256][32]uint8)
TEXT ·chFFT4_neon_sgg(SB), NOSPLIT, $0-56
	MOVD  buf_base+0(FP), R0
	MOVD  dist+24(FP), R5
	ADD   R5, R0, R1
	ADD   R5, R1, R2
	ADD   R5, R2, R3
	MOVWU a+32(FP), R20
	MOVWU b+36(FP), R21
	MOVWU c+40(FP), R22
	MOVD  tbl+48(FP), R8
	SETMASK
	SETUPS(R20, R10)
	SETUPG(R21, R13, R14, R15)
	SETUPG(R22, R16, R17, R19)

fft4_sgg_loop:
	FFT4LOAD
	FFT2S(R10, V0, V1, V2, V3, V8, V9, V10, V11)
	FFT2S(R10, V4, V5, V6, V7, V12, V13, V14, V15)
	FFT2G(R13, R14, R15, V0, V1, V2, V3, V4, V5, V6, V7)
	FFT2G(R16, R17, R19, V8, V9, V10, V11, V12, V13, V14, V15)
	FFT4STORE
	BNE fft4_sgg_loop
	RET

// func chFFT4_neon_ggg(buf []byte, dist int, a uint32, b uint32, c uint32, tbl *[256][32]uint8)
TEXT ·chFFT4_neon_ggg(SB), NOSPLIT, $0-56
	MOVD  buf_base+0(FP), R0
	MOVD  dist+24(FP), R5
	ADD   R5, R0, R1
	ADD   R5, R1, R2
	ADD   R5, R2, R3
	MOVWU a+32(FP), R20
	MOVWU b+36(FP), R21
	MOVWU c+40(FP), R22
	MOVD  tbl+48(FP), R8
	SETMASK
	SETUPG(R20, R10, R11, R12)
	SETUPG(R21, R13, R14, R15)
	SETUPG(R22, R16, R17, R19)

fft4_ggg_loop:
	FFT4LOAD
	FFT2G(R10, R11, R12, V0, V1, V2, V3, V8, V9, V10, V11)
	FFT2G(R10, R11, R12, V4, V5, V6, V7, V12, V13, V14, V15)
	FFT2G(R13, R14, R15, V0, V1, V2, V3, V4, V5, V6, V7)
	FFT2G(R16, R17, R19, V8, V9, V10, V11, V12, V13, V14, V15)
	FFT4STORE
	BNE fft4_ggg_loop
	RET

// func chFFT4_neon_zzs(buf []byte, dist int, a uint32, b uint32, c uint32, tbl *[256][32]uint8)
TEXT ·chFFT4_neon_zzs(SB), NOSPLIT, $0-56
	MOVD  buf_base+0(FP), R0
	MOVD  dist+24(FP), R5
	ADD   R5, R0, R1
	ADD   R5, R1, R2
	ADD   R5, R2, R3
	MOVWU a+32(FP), R20
	MOVWU b+36(FP), R21
	MOVWU c+40(FP), R22
	MOVD  tbl+48(FP), R8
	SETMASK
	SETUPS(R22, R16)

fft4_zzs_loop:
	FFT4LOAD
	FFT2Z(V0, V1, V2, V3, V8, V9, V10, V11)
	FFT2Z(V4, V5, V6, V7, V12, V13, V14, V15)
	FFT2Z(V0, V1, V2, V3, V4, V5, V6, V7)
	FFT2S(R16, V8, V9, V10, V11, V12, V13, V14, V15)
	FFT4STORE
	BNE fft4_zzs_loop
	RET

// func chIFFT4_neon_sss(buf []byte, dist int, a uint32, b uint32, c uint32, tbl *[256][32]uint8)
TEXT ·chIFFT4_neon_sss(SB), NOSPLIT, $0-56
	MOVD  buf_base+0(FP), R0
	MOVD  dist+24(FP), R5
	ADD   R5, R0, R1
	ADD   R5, R1, R2
	ADD   R5, R2, R3
	MOVWU a+32(FP), R20
	MOVWU b+36(FP), R21
	MOVWU c+40(FP), R22
	MOVD  tbl+48(FP), R8
	SETMASK
	SETUPS(R20, R10)
	SETUPS(R21, R13)
	SETUPS(R22, R16)

ifft4_sss_loop:
	FFT4LOAD
	IFFT2S(R13, V0, V1, V2, V3, V4, V5, V6, V7)
	IFFT2S(R16, V8, V9, V10, V11, V12, V13, V14, V15)
	IFFT2S(R10, V0, V1, V2, V3, V8, V9, V10, V11)
	IFFT2S(R10, V4, V5, V6, V7, V12, V13, V14, V15)
	FFT4STORE
	BNE ifft4_sss_loop
	RET

// func chIFFT4_neon_sgg(buf []byte, dist int, a uint32, b uint32, c uint32, tbl *[256][32]uint8)
TEXT ·chIFFT4_neon_sgg(SB), NOSPLIT, $0-56
	MOVD  buf_base+0(FP), R0
	MOVD  dist+24(FP), R5
	ADD   R5, R0, R1
	ADD   R5, R1, R2
	ADD   R5, R2, R3
	MOVWU a+32(FP), R20
	MOVWU b+36(FP), R21
	MOVWU c+40(FP), R22
	MOVD  tbl+48(FP), R8
	SETMASK
	SETUPS(R20, R10)
	SETUPG(R21, R13, R14, R15)
	SETUPG(R22, R16, R17, R19)

ifft4_sgg_loop:
	FFT4LOAD
	IFFT2G(R13, R14, R15, V0, V1, V2, V3, V4, V5, V6, V7)
	IFFT2G(R16, R17, R19, V8, V9, V10, V11, V12, V13, V14, V15)
	IFFT2S(R10, V0, V1, V2, V3, V8, V9, V10, V11)
	IFFT2S(R10, V4, V5, V6, V7, V12, V13, V14, V15)
	FFT4STORE
	BNE ifft4_sgg_loop
	RET

// func chIFFT4_neon_ggg(buf []byte, dist int, a uint32, b uint32, c uint32, tbl *[256][32]uint8)
TEXT ·chIFFT4_neon_ggg(SB), NOSPLIT, $0-56
	MOVD  buf_base+0(FP), R0
	MOVD  dist+24(FP), R5
	ADD   R5, R0, R1
	ADD   R5, R1, R2
	ADD   R5, R2, R3
	MOVWU a+32(FP), R20
	MOVWU b+36(FP), R21
	MOVWU c+40(FP), R22
	MOVD  tbl+48(FP), R8
	SETMASK
	SETUPG(R20, R10, R11, R12)
	SETUPG(R21, R13, R14, R15)
	SETUPG(R22, R16, R17, R19)

ifft4_ggg_loop:
	FFT4LOAD
	IFFT2G(R13, R14, R15, V0, V1, V2, V3, V4, V5, V6, V7)
	IFFT2G(R16, R17, R19, V8, V9, V10, V11, V12, V13, V14, V15)
	IFFT2G(R10, R11, R12, V0, V1, V2, V3, V8, V9, V10, V11)
	IFFT2G(R10, R11, R12, V4, V5, V6, V7, V12, V13, V14, V15)
	FFT4STORE
	BNE ifft4_ggg_loop
	RET

// func chIFFT4_neon_zzs(buf []byte, dist int, a uint32, b uint32, c uint32, tbl *[256][32]uint8)
TEXT ·chIFFT4_neon_zzs(SB), NOSPLIT, $0-56
	MOVD  buf_base+0(FP), R0
	MOVD  dist+24(FP), R5
	ADD   R5, R0, R1
	ADD   R5, R1, R2
	ADD   R5, R2, R3
	MOVWU a+32(FP), R20
	MOVWU b+36(FP), R21
	MOVWU c+40(FP), R22
	MOVD  tbl+48(FP), R8
	SETMASK
	SETUPS(R22, R16)

ifft4_zzs_loop:
	FFT4LOAD
	IFFT2Z(V0, V1, V2, V3, V4, V5, V6, V7)
	IFFT2S(R16, V8, V9, V10, V11, V12, V13, V14, V15)
	IFFT2Z(V0, V1, V2, V3, V8, V9, V10, V11)
	IFFT2Z(V4, V5, V6, V7, V12, V13, V14, V15)
	FFT4STORE
	BNE ifft4_zzs_loop
	RET
