//go:build !noasm && !appengine && !gccgo && !nopshufb

// Copyright 2015, Klaus Post, see LICENSE for details.
// Copyright 2024, Minio, Inc.

package reedsolomon

import (
	"testing"

	"github.com/klauspost/cpuid/v2"
)

func TestGenGalois(t *testing.T) {
	if sveVectorLength > 0 {
		testGenGalois10xN(t, galMulSlicesSve, galMulSlicesSveXor, sveVectorLength)
	}
	if defaultOptions.useNEON {
		if cpuid.CPU.Supports(cpuid.SHA3) {
			testGenGaloisUpto10x10Block(t, galMulSlicesNeon, galMulSlicesNeonXor, 32, func(int) int { return galMulSlicesNeonBlock })
		}
		testGenGaloisUpto10x10Block(t, galMulSlicesNeonNoSHA3, galMulSlicesNeonNoSHA3Xor, 32, func(int) int { return galMulSlicesNeonNoSHA3Block })
	}
}
