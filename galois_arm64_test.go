//go:build !noasm && !appengine && !gccgo && !nopshufb && !nogen

// Copyright 2015, Klaus Post, see LICENSE for details.
// Copyright 2024, Minio, Inc.

package reedsolomon

import (
	"bytes"
	"fmt"
	"math/rand"
	"testing"

	"github.com/klauspost/cpuid/v2"
)

func init() {
	applyArchFlags = func() {
		if *noSHA3 {
			neonEOR3 = false
		}
	}
}

func TestGenGalois(t *testing.T) {
	if sveVectorLength > 0 {
		testGenGalois10xN(t, galMulSlicesSve, galMulSlicesSveXor, sveVectorLength)
	}
	if defaultOptions.useNEON {
		block := func(int) int { return neonBlock }
		testGenGaloisUpto10x10Block(t, galMulSlicesNeon, galMulSlicesNeonXor, 32, block)
		if cpuid.CPU.Supports(cpuid.ASIMD, cpuid.SHA3) {
			testGenGaloisUpto10x10Block(t, galMulSlicesNeon3, galMulSlicesNeon3Xor, 32, block)
		}
	}
}

// TestLeopardNEONEncodeMatchesReference encodes and reconstructs with the
// NEON path and with NEON disabled (pure-Go reference) and requires
// byte-identical shards. Shapes include a large 4096+12288.
func TestLeopardNEONEncodeMatchesReference(t *testing.T) {
	if !defaultOptions.useNEON {
		t.Skip("NEON not available")
	}
	shapes := []struct{ data, parity, size int }{
		{4, 12, 64},
		{64, 192, 1024},
		{300, 700, 320},
		{4096, 12288, 256},
		{4096, 12288, 25664},
	}
	for _, sh := range shapes {
		if testing.Short() && (sh.data+sh.parity)*sh.size > 16<<20 {
			// 16384 shards of 25664 bytes through the reference code take minutes
			// with the race detector.
			continue
		}
		neon, err := New(sh.data, sh.parity, WithLeopardGF16(true))
		if err != nil {
			t.Fatal(err)
		}
		ref, err := New(sh.data, sh.parity, WithLeopardGF16(true), WithNEON(false))
		if err != nil {
			t.Fatal(err)
		}
		rng := rand.New(rand.NewSource(int64(sh.data)))
		a := make([][]byte, sh.data+sh.parity)
		b := make([][]byte, sh.data+sh.parity)
		for i := range a {
			a[i] = make([]byte, sh.size)
			if i < sh.data {
				rng.Read(a[i])
			}
			b[i] = bytes.Clone(a[i])
		}
		if err := neon.Encode(a); err != nil {
			t.Fatal(err)
		}
		if err := ref.Encode(b); err != nil {
			t.Fatal(err)
		}
		for i := range a {
			if !bytes.Equal(a[i], b[i]) {
				t.Fatalf("shape %+v: shard %d differs between NEON and reference encode", sh, i)
			}
		}
		// Drop every other data shard and a slice of parity; reconstruct both ways.
		for i := 0; i < sh.data; i += 2 {
			a[i], b[i] = nil, nil
		}
		for i := sh.data; i < sh.data+sh.parity/3; i++ {
			a[i], b[i] = nil, nil
		}
		if err := neon.Reconstruct(a); err != nil {
			t.Fatal(err)
		}
		if err := ref.Reconstruct(b); err != nil {
			t.Fatal(err)
		}
		for i := range a {
			if !bytes.Equal(a[i], b[i]) {
				t.Fatalf("shape %+v: shard %d differs between NEON and reference reconstruct", sh, i)
			}
		}
	}
}

// BenchmarkLeopardGF16EncodeEOR3 compares the plain NEON kernels with the
// EOR3 ones on a CPU that has SHA3; it is skipped elsewhere.
func BenchmarkLeopardGF16EncodeEOR3(b *testing.B) {
	if !defaultOptions.useSHA3 {
		b.Skip("SHA3 not available")
	}
	for _, v := range []struct {
		name string
		sha3 bool
	}{
		{"neon", false},
		{"eor3", true},
	} {
		for _, size := range []int{1 << 10, 64 << 10, 1 << 20} {
			b.Run(fmt.Sprintf("%s/800x200/%d", v.name, size), func(b *testing.B) {
				benchmarkEncode(b, 800, 200, size, WithLeopardGF16(true), withSHA3(v.sha3))
			})
		}
	}
}

// withSHA3 toggles the EOR3 kernels; test-only.
func withSHA3(enabled bool) Option {
	return func(o *options) {
		o.useSHA3 = enabled && defaultOptions.useSHA3
	}
}

func init() {
	goldenArchVariants = append(goldenArchVariants,
		goldenVariant{"noNEON", []Option{WithNEON(false)}},
		goldenVariant{"noSHA3", []Option{withSHA3(false)}},
	)
}

type gf16Kernel struct {
	name string
	fn   func(x, y []byte, table *[128]uint8)
	ref  func(x, y []byte, logM ffe)
}

// gf16Kernels lists every NEON GF16 kernel with its reference; the EOR3
// variants are included only when the CPU supports SHA3.
func gf16Kernels() []gf16Kernel {
	refMulXor := func(x, y []byte, logM ffe) { refMulAdd(x, y, logM) }
	refFFT := func(x, y []byte, logM ffe) { refMulAdd(x, y, logM); sliceXorGo(x, y, nil) }
	refIFFT := func(x, y []byte, logM ffe) { sliceXorGo(x, y, nil); refMulAdd(x, y, logM) }
	ks := []gf16Kernel{
		{"mulgf16NEON", mulgf16NEON, func(x, y []byte, logM ffe) { refMul(x, y, logM) }},
		{"mulgf16XorNEON", mulgf16XorNEON, refMulXor},
		{"fftDIT2NEON", fftDIT2NEON, refFFT},
		{"ifftDIT2NEON", ifftDIT2NEON, refIFFT},
	}
	if defaultOptions.useSHA3 {
		ks = append(ks,
			gf16Kernel{"mulgf16NEON3", mulgf16NEON3, func(x, y []byte, logM ffe) { refMul(x, y, logM) }},
			gf16Kernel{"mulgf16XorNEON3", mulgf16XorNEON3, refMulXor},
			gf16Kernel{"fftDIT2NEON3", fftDIT2NEON3, refFFT},
			gf16Kernel{"ifftDIT2NEON3", ifftDIT2NEON3, refIFFT},
		)
	}
	return ks
}

// TestLeopardGF16KernelsVsReference checks every kernel against its
// reference for random log_m, sizes and unaligned offsets, and that bytes
// outside the given slices are untouched.
func TestLeopardGF16KernelsVsReference(t *testing.T) {
	initConstants()
	if !defaultOptions.useNEON {
		t.Skip("NEON not available")
	}
	rng := rand.New(rand.NewSource(11))
	for _, k := range gf16Kernels() {
		t.Run(k.name, func(t *testing.T) {
			for iter := range 400 {
				logM := ffe(rng.Intn(modulus))
				switch iter {
				case 0, 1, 2:
					logM = ffe(iter)
				case 3:
					logM = modulus - 1
				}
				n := 64 * rng.Intn(48)
				offset := []int{0, 1, 15, 31, 63}[rng.Intn(5)]
				xbuf, ybuf := make([]byte, n+128), make([]byte, n+128)
				rng.Read(xbuf)
				rng.Read(ybuf)
				xbefore, ybefore := bytes.Clone(xbuf), bytes.Clone(ybuf)
				x, y := xbuf[offset:offset+n], ybuf[offset:offset+n]
				wx, wy := bytes.Clone(x), bytes.Clone(y)
				k.fn(x, y, &multiply256LUT[logM])
				k.ref(wx, wy, logM)
				if !bytes.Equal(x, wx) || !bytes.Equal(y, wy) {
					t.Fatalf("mismatch log_m=%d n=%d offset=%d", logM, n, offset)
				}
				if !bytes.Equal(xbuf[:offset], xbefore[:offset]) || !bytes.Equal(xbuf[offset+n:], xbefore[offset+n:]) ||
					!bytes.Equal(ybuf[:offset], ybefore[:offset]) || !bytes.Equal(ybuf[offset+n:], ybefore[offset+n:]) {
					t.Fatalf("wrote outside slice: log_m=%d n=%d offset=%d", logM, n, offset)
				}
			}
		})
	}
}
