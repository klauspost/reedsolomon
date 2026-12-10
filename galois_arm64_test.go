//go:build !noasm && !appengine && !gccgo && !nopshufb

// Copyright 2015, Klaus Post, see LICENSE for details.
// Copyright 2024, Minio, Inc.

package reedsolomon

import (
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
	if defaultOptions.useSVE {
		testGenGalois10xN(t, galMulSlicesSve, galMulSlicesSveXor, defaultOptions.vectorLength)
	}
	if defaultOptions.useNEON {
		block := func(int) int { return neonBlock }
		testGenGaloisUpto10x10Block(t, galMulSlicesNeon, galMulSlicesNeonXor, 32, block)
		if cpuid.CPU.Supports(cpuid.ASIMD, cpuid.SHA3) {
			testGenGaloisUpto10x10Block(t, galMulSlicesNeon3, galMulSlicesNeon3Xor, 32, block)
		}
	}
}
