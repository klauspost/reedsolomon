//go:build !noasm && !appengine && !gccgo && !nopshufb

// Copyright 2015, Klaus Post, see LICENSE for details.
// Copyright 2017, Minio, Inc.

package reedsolomon

const pshufb = true

//go:noescape
func galMulNEON(low, high, in, out []byte)

//go:noescape
func galMulXorNEON(low, high, in, out []byte)

//go:noescape
func ifftDIT2NEON(x, y []byte, table *[128]uint8)

//go:noescape
func fftDIT2NEON(x, y []byte, table *[128]uint8)

//go:noescape
func mulgf16NEON(x, y []byte, table *[128]uint8)

//go:noescape
func mulgf16XorNEON(x, y []byte, table *[128]uint8)

//go:noescape
func ifftDIT2NEON3(x, y []byte, table *[128]uint8)

//go:noescape
func fftDIT2NEON3(x, y []byte, table *[128]uint8)

//go:noescape
func mulgf16XorNEON3(x, y []byte, table *[128]uint8)

//go:noescape
func mulgf16NEON3(x, y []byte, table *[128]uint8)

// leopardNEON reports whether the GF(2^16) NEON kernels can be used. They
// consume whole 64-byte blocks; shards, chunks and LowLevel inputs are
// multiples of 64 bytes.
func leopardNEON(o *options) bool {
	return o.useNEON && multiply256LUT != nil
}

func getVectorLength() (vl, pl uint64)

func init() {
	if defaultOptions.useSVE {
		if vl, _ := getVectorLength(); vl <= 256 {
			// set vector length in bytes
			sveVectorLength = int(vl) >> 3
			if vl <= 128 {
				// NEON is faster than SVE with 128-bit vectors. WithSVE(true) still selects SVE.
				defaultOptions.useSVE = false
			} else {
				defaultOptions.vectorLength = sveVectorLength
			}
		} else {
			// disable SVE for hardware implementatons over 256 bits (only know to be Fujitsu A64FX atm)
			defaultOptions.useSVE = false
		}
	}
}

func galMulSlice(c byte, in, out []byte, o *options) {
	// The kernels below write len(in) bytes to out without consulting its
	// length. Fail here rather than past the end of out.
	out = out[:len(in)]
	if c == 1 {
		copy(out, in)
		return
	}
	var done int
	done = (len(in) >> 5) << 5
	if raceEnabled {
		raceReadSlice(in[:done])
		raceWriteSlice(out[:done])
	}
	galMulNEON(mulTableLow[c][:], mulTableHigh[c][:], in, out)

	remain := len(in) - done
	if remain > 0 {
		mt := mulTable[c][:256]
		for i := done; i < len(in); i++ {
			out[i] = mt[in[i]]
		}
	}
}

func galMulSliceXor(c byte, in, out []byte, o *options) {
	out = out[:len(in)]
	if c == 1 {
		sliceXor(in, out, o)
		return
	}
	done := (len(in) >> 5) << 5
	if raceEnabled {
		raceReadSlice(in[:done])
		raceWriteSlice(out[:done])
	}
	galMulXorNEON(mulTableLow[c][:], mulTableHigh[c][:], in, out)

	remain := len(in) - done
	if remain > 0 {
		mt := mulTable[c][:256]
		for i := done; i < len(in); i++ {
			out[i] ^= mt[in[i]]
		}
	}
}

// 4-way butterfly
func ifftDIT4(work [][]byte, dist int, log_m01, log_m23, log_m02 ffe, o *options) {
	ifftDIT4Ref(work, dist, log_m01, log_m23, log_m02, o)
}

// 4-way butterfly
func ifftDIT48(work [][]byte, dist int, log_m01, log_m23, log_m02 ffe8, o *options) {
	ifftDIT4Ref8(work, dist, log_m01, log_m23, log_m02, o)
}

// 4-way butterfly
func fftDIT4(work [][]byte, dist int, log_m01, log_m23, log_m02 ffe, o *options) {
	fftDIT4Ref(work, dist, log_m01, log_m23, log_m02, o)
}

// 4-way butterfly
func fftDIT48(work [][]byte, dist int, log_m01, log_m23, log_m02 ffe8, o *options) {
	fftDIT4Ref8(work, dist, log_m01, log_m23, log_m02, o)
}

// 2-way butterfly forward
func fftDIT2(x, y []byte, log_m ffe, o *options) {
	if leopardNEON(o) {
		done := len(x) &^ 63
		if raceEnabled {
			raceWriteSlice(x[:done])
			raceWriteSlice(y[:done])
		}
		if o.useSHA3 {
			fftDIT2NEON3(x[:done], y[:done], &multiply256LUT[log_m])
		} else {
			fftDIT2NEON(x[:done], y[:done], &multiply256LUT[log_m])
		}
		return
	}
	// Reference version:
	refMulAdd(x, y, log_m)
	// 64 byte aligned, always full.
	xorSliceNEON(x, y)
}

// 2-way butterfly forward
func fftDIT28(x, y []byte, log_m ffe8, o *options) {
	// Reference version:
	mulAdd8(x, y, log_m, o)
	sliceXor(x, y, o)
}

// 2-way butterfly
func ifftDIT2(x, y []byte, log_m ffe, o *options) {
	if leopardNEON(o) {
		done := len(x) &^ 63
		if raceEnabled {
			raceWriteSlice(x[:done])
			raceWriteSlice(y[:done])
		}
		if o.useSHA3 {
			ifftDIT2NEON3(x[:done], y[:done], &multiply256LUT[log_m])
		} else {
			ifftDIT2NEON(x[:done], y[:done], &multiply256LUT[log_m])
		}
		return
	}
	// 64 byte aligned, always full.
	xorSliceNEON(x, y)
	// Reference version:
	refMulAdd(x, y, log_m)
}

// 2-way butterfly inverse
func ifftDIT28(x, y []byte, log_m ffe8, o *options) {
	// Reference version:
	sliceXor(x, y, o)
	mulAdd8(x, y, log_m, o)
}

func mulgf16(x, y []byte, log_m ffe, o *options) {
	if leopardNEON(o) {
		done := len(x) &^ 63
		if raceEnabled {
			raceReadSlice(y[:done])
			raceWriteSlice(x[:done])
		}
		if o.useSHA3 {
			mulgf16NEON3(x[:done], y[:done], &multiply256LUT[log_m])
		} else {
			mulgf16NEON(x[:done], y[:done], &multiply256LUT[log_m])
		}
		return
	}
	refMul(x, y, log_m)
}

func mulgf16Xor8(scalars *[8]uint16, in []byte, outs *[8][]byte, o *options) {
	if !leopardNEON(o) {
		refMulAdd8x(scalars, in, outs)
		return
	}
	// The scalars are applied one block of in at a time, from a copy, so an
	// output aliasing in can't change the input of later scalars, and the
	// block stays in L1 across the 8 scalars.
	var buf [1024]byte
	for off := 0; off < len(in); off += len(buf) {
		blk := buf[:copy(buf[:], in[off:])]
		for k, c := range scalars {
			if c != 0 {
				mulgf16Xor(outs[k][off:off+len(blk)], blk, logLUT[ffe(c)], o)
			}
		}
	}
}

func mulgf16Xor(x, y []byte, log_m ffe, o *options) {
	if leopardNEON(o) {
		done := len(x) &^ 63
		if raceEnabled {
			raceReadSlice(y[:done])
			raceWriteSlice(x[:done])
		}
		if o.useSHA3 {
			mulgf16XorNEON3(x[:done], y[:done], &multiply256LUT[log_m])
		} else {
			mulgf16XorNEON(x[:done], y[:done], &multiply256LUT[log_m])
		}
		return
	}
	refMulAdd(x, y, log_m)
}

func mulAdd8(out, in []byte, log_m ffe8, o *options) {
	t := &multiply256LUT8[log_m]
	galMulXorNEON(t[:16], t[16:32], in, out)
	done := (len(in) >> 5) << 5
	in = in[done:]
	if len(in) > 0 {
		out = out[done:]
		refMulAdd8(out, in, log_m)
	}
}

func mulgf8(out, in []byte, log_m ffe8, o *options) {
	var done int
	t := &multiply256LUT8[log_m]
	galMulNEON(t[:16], t[16:32], in, out)
	done = (len(in) >> 5) << 5

	remain := len(in) - done
	if remain > 0 {
		mt := mul8LUTs[log_m].Value[:]
		for i := done; i < len(in); i++ {
			out[i] = byte(mt[in[i]])
		}
	}
}

// 4-way butterfly with separate destination
func ifftDIT4Dst(dst, work [][]byte, dist int, log_m01, log_m23, log_m02 ffe, o *options) {
	ifftDIT4DstRef(dst, work, dist, log_m01, log_m23, log_m02, o)
}

// 4-way butterfly with separate destination
func ifftDIT48Dst(dst, work [][]byte, dist int, log_m01, log_m23, log_m02 ffe8, o *options) {
	// Fall back. Should not be called.
	ifftDIT4DstRef8(dst, work, dist, log_m01, log_m23, log_m02, o)
}

//go:noescape
func chMul_neon_s(dst, src []byte, t uint32, tbl *[256][32]uint8)

//go:noescape
func chMul_neon_g(dst, src []byte, t uint32, tbl *[256][32]uint8)

//go:noescape
func chMulAdd_neon_s(dst, src []byte, t uint32, tbl *[256][32]uint8)

//go:noescape
func chMulAdd_neon_g(dst, src []byte, t uint32, tbl *[256][32]uint8)

//go:noescape
func chFFT2_neon_s(buf []byte, dist int, t uint32, tbl *[256][32]uint8)

//go:noescape
func chFFT2_neon_g(buf []byte, dist int, t uint32, tbl *[256][32]uint8)

//go:noescape
func chIFFT2_neon_s(buf []byte, dist int, t uint32, tbl *[256][32]uint8)

//go:noescape
func chIFFT2_neon_g(buf []byte, dist int, t uint32, tbl *[256][32]uint8)

//go:noescape
func chFFT4_neon_sss(buf []byte, dist int, a, b, c uint32, tbl *[256][32]uint8)

//go:noescape
func chFFT4_neon_sgg(buf []byte, dist int, a, b, c uint32, tbl *[256][32]uint8)

//go:noescape
func chFFT4_neon_ggg(buf []byte, dist int, a, b, c uint32, tbl *[256][32]uint8)

//go:noescape
func chFFT4_neon_zzs(buf []byte, dist int, a, b, c uint32, tbl *[256][32]uint8)

//go:noescape
func chIFFT4_neon_sss(buf []byte, dist int, a, b, c uint32, tbl *[256][32]uint8)

//go:noescape
func chIFFT4_neon_sgg(buf []byte, dist int, a, b, c uint32, tbl *[256][32]uint8)

//go:noescape
func chIFFT4_neon_ggg(buf []byte, dist int, a, b, c uint32, tbl *[256][32]uint8)

//go:noescape
func chIFFT4_neon_zzs(buf []byte, dist int, a, b, c uint32, tbl *[256][32]uint8)

func chMulSlice(dst, src []byte, t *chTwiddle, o *options) {
	if !o.useNEON {
		chMulRef(dst, src, t)
		return
	}
	chCheckLen(len(src))
	dst = dst[:len(src)]
	if raceEnabled {
		raceReadSlice(src)
		raceWriteSlice(dst)
	}
	if t.sub {
		chMul_neon_s(dst, src, t.packed(), chNibble)
	} else {
		chMul_neon_g(dst, src, t.packed(), chNibble)
	}
}

func chMulAddSlice(dst, src []byte, t *chTwiddle, o *options) {
	if !o.useNEON {
		chMulAddRef(dst, src, t)
		return
	}
	chCheckLen(len(src))
	dst = dst[:len(src)]
	if raceEnabled {
		raceReadSlice(src)
		raceWriteSlice(dst)
	}
	if t.sub {
		chMulAdd_neon_s(dst, src, t.packed(), chNibble)
	} else {
		chMulAdd_neon_g(dst, src, t.packed(), chNibble)
	}
}

// chRegion returns the regions-region slice of s starting at row with dist bytes per region.
func chRegion(s *chSlab, row, rows, regions int) (buf []byte, dist int) {
	dist = rows * s.n
	chCheckLen(dist)
	buf = s.buf[row*s.n : row*s.n+regions*dist]
	if raceEnabled {
		raceWriteSlice(buf)
	}
	return buf, dist
}

func chFFT2(s *chSlab, row, half int, t *chTwiddle, o *options) {
	if !o.useNEON {
		chFFT2Ref(s, row, half, t)
		return
	}
	buf, dist := chRegion(s, row, half, 2)
	switch {
	case t.zero():
		sliceXor(buf[:dist], buf[dist:], o)
	case t.sub:
		chFFT2_neon_s(buf, dist, t.packed(), chNibble)
	default:
		chFFT2_neon_g(buf, dist, t.packed(), chNibble)
	}
}

func chIFFT2(s *chSlab, row, half int, t *chTwiddle, o *options) {
	if !o.useNEON {
		chIFFT2Ref(s, row, half, t)
		return
	}
	buf, dist := chRegion(s, row, half, 2)
	switch {
	case t.zero():
		sliceXor(buf[:dist], buf[dist:], o)
	case t.sub:
		chIFFT2_neon_s(buf, dist, t.packed(), chNibble)
	default:
		chIFFT2_neon_g(buf, dist, t.packed(), chNibble)
	}
}

func chFFT4(s *chSlab, row, q int, a, b, c *chTwiddle, o *options) {
	v := chKind4(a, b, c)
	if !o.useNEON || v < 0 {
		chFFT4Ref(s, row, q, a, b, c)
		return
	}
	buf, dist := chRegion(s, row, q, 4)
	pa, pb, pc := a.packed(), b.packed(), c.packed()
	switch v {
	case 0:
		chFFT4_neon_sss(buf, dist, pa, pb, pc, chNibble)
	case 1:
		chFFT4_neon_sgg(buf, dist, pa, pb, pc, chNibble)
	case 2:
		chFFT4_neon_ggg(buf, dist, pa, pb, pc, chNibble)
	default:
		chFFT4_neon_zzs(buf, dist, pa, pb, pc, chNibble)
	}
}

func chIFFT4(s *chSlab, row, q int, a, b, c *chTwiddle, o *options) {
	v := chKind4(a, b, c)
	if !o.useNEON || v < 0 {
		chIFFT4Ref(s, row, q, a, b, c)
		return
	}
	buf, dist := chRegion(s, row, q, 4)
	pa, pb, pc := a.packed(), b.packed(), c.packed()
	switch v {
	case 0:
		chIFFT4_neon_sss(buf, dist, pa, pb, pc, chNibble)
	case 1:
		chIFFT4_neon_sgg(buf, dist, pa, pb, pc, chNibble)
	case 2:
		chIFFT4_neon_ggg(buf, dist, pa, pb, pc, chNibble)
	default:
		chIFFT4_neon_zzs(buf, dist, pa, pb, pc, chNibble)
	}
}

// chFusedFor returns nil: there are no fused cheetah kernels for this build.
func chFusedFor(*options) *chFusedTable {
	return nil
}
