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
