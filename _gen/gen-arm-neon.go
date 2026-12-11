//go:build armgen

// Copyright 2024, Klaus Post/Minio Inc. See LICENSE for details.

package main

import (
	"bytes"
	"fmt"
	"log"
	"math/bits"
	"os"
	"strings"
)

// neonShapes holds, per shape, the vectors coded per loop iteration (1, 2 or 4) and whether the
// tables are held in registers (h) or loaded in the loop (l). The row is inputs-1, the column
// outputs-1. This is the per-shape tuning of github.com/HJLebbink/reed-solomon-mlir on
// Cortex-X925 and Cortex-A725, where it was the same with and without EOR3.
var neonShapes = [10]string{
	"2h 2l 2l 2h 2h 2h 2h 4h 2h 2l",
	"2l 2l 1h 2l 2l 2h 2l 1l 2l 2l",
	"2l 2l 1h 2l 2l 2l 1h 1l 1l 1l",
	"2l 2h 2h 2h 1h 1h 1l 1l 1l 1l",
	"2h 2h 2h 1h 1h 1h 1l 1l 1l 1l",
	"2h 2h 1h 1h 1h 1l 1l 1l 1l 1l",
	"2h 2h 1h 1h 1l 1l 1l 1l 1l 1l",
	"1h 1h 1h 1h 1l 1l 1l 1l 1l 1l",
	"2h 2h 1h 1l 1l 1l 1l 1l 1l 1l",
	"2h 2h 1h 1l 1l 1l 1l 1l 1l 1l",
}

const (
	neonMaxInputs  = 10
	neonMaxOutputs = 10
	// neonBlock is the multiple of bytes the dispatch functions pass to the kernels:
	// a multiple of the bytes of every kernel's loop iteration.
	neonBlock = 64
)

// R18 is the platform register, R26-R30 are reserved by Go.
var (
	neonInRegs  = [neonMaxInputs]string{"R4", "R5", "R6", "R7", "R8", "R9", "R10", "R11", "R12", "R13"}
	neonOutRegs = [neonMaxOutputs]string{"R14", "R15", "R16", "R17", "R19", "R20", "R21", "R22", "R23", "R24"}
)

type neonKernel struct {
	inputs, outputs int
	unroll          int // 16-byte vectors per loop iteration
	hold            bool
	eor3, xor       bool
}

func (k neonKernel) name() string {
	s := "mulNeon"
	if k.eor3 {
		s += "3"
	}
	s += fmt.Sprintf("_%dx%d", k.inputs, k.outputs)
	if k.xor {
		s += "Xor"
	}
	return s
}

func vlist(first, n int) string {
	regs := make([]string, n)
	for i := range regs {
		regs[i] = fmt.Sprintf("V%d.B16", first+i)
	}
	return strings.Join(regs, ", ")
}

func (k neonKernel) gen(w *bytes.Buffer) {
	p := func(format string, a ...any) { fmt.Fprintf(w, "\t"+format+"\n", a...) }
	u := k.unroll
	name := k.name()
	// The loop count is n>>log2(16*u), exact only if 16*u is a power of two dividing neonBlock.
	if u < 1 || u&(u-1) != 0 || neonBlock%(16*u) != 0 {
		log.Fatalf("%s: unsupported unroll %d", name, u)
	}
	coeffs := k.inputs * k.outputs

	// V31 holds the nibble mask. V0 up holds the accumulators, the low and high nibbles of one
	// input, two products, the two tables loaded in the loop and the tables held in registers.
	// With one input, each output is stored as soon as it is coded, so only one output needs
	// accumulators and the other registers can hold tables.
	const mask = 31
	storeEach := k.inputs == 1
	if k.outputs*u+2*u+4 > mask && !storeEach {
		log.Fatalf("%s: accumulators do not fit", name)
	}
	acc := 0
	nAcc := k.outputs * u
	if storeEach {
		nAcc = u
	}
	lo := acc + nAcc
	hi := lo + u
	t0, t1 := hi+u, hi+u+1
	tl, th := t1+1, t1+2
	heldReg, held := t1+1, 0
	if k.hold && heldReg+2*coeffs <= mask {
		held = coeffs
	} else {
		heldReg = th + 1
		if k.hold {
			held = (mask - heldReg) / 2
		}
	}
	accReg := func(j, x int) int {
		if storeEach {
			return acc + x
		}
		return acc + j*u + x
	}
	offset := func(c int) int { return c * 2 * 32 }

	fmt.Fprintf(w, "// func %s(matrix []byte, in [][]byte, out [][]byte, start int, n int)\n", name)
	if k.eor3 {
		fmt.Fprintf(w, "// Requires: NEON, SHA3\n")
	} else {
		fmt.Fprintf(w, "// Requires: NEON\n")
	}
	fmt.Fprintf(w, "TEXT ·%s(SB), NOSPLIT, $0-88\n", name)
	p("MOVD n+80(FP), R1")
	p("LSR  $%d, R1", 4+bits.TrailingZeros(uint(u)))
	p("CBZ  R1, %s_end", name)
	p("MOVD matrix_base+0(FP), R0")
	p("MOVD start+72(FP), R3")
	p("MOVD in_base+24(FP), R2")
	for i := range k.inputs {
		p("MOVD %d(R2), %s", 24*i, neonInRegs[i])
		p("ADD  R3, %s", neonInRegs[i])
	}
	p("MOVD out_base+48(FP), R2")
	for j := range k.outputs {
		p("MOVD %d(R2), %s", 24*j, neonOutRegs[j])
		p("ADD  R3, %s", neonOutRegs[j])
	}
	p("VMOVI $15, V%d.B16", mask)
	for c := range held {
		p("FMOVQ %d(R0), F%d", offset(c), heldReg+2*c)
		p("FMOVQ %d(R0), F%d", offset(c)+32, heldReg+2*c+1)
	}

	loadInput := func(i int) {
		p("VLD1.P %d(%s), [%s]", 16*u, neonInRegs[i], vlist(lo, u))
		for x := range u {
			p("VUSHR $4, V%d.B16, V%d.B16", lo+x, hi+x)
		}
		for x := range u {
			p("VAND V%d.B16, V%d.B16, V%d.B16", mask, lo+x, lo+x)
		}
	}
	mulAdd := func(i, j int, first bool) {
		c := i*k.outputs + j
		tlo, thi := heldReg+2*c, heldReg+2*c+1
		if c >= held {
			tlo, thi = tl, th
			p("FMOVQ %d(R0), F%d", offset(c), tlo)
			p("FMOVQ %d(R0), F%d", offset(c)+32, thi)
		}
		for x := range u {
			a := accReg(j, x)
			p("VTBL V%d.B16, [V%d.B16], V%d.B16", lo+x, tlo, t0)
			p("VTBL V%d.B16, [V%d.B16], V%d.B16", hi+x, thi, t1)
			switch {
			case first:
				p("VEOR V%d.B16, V%d.B16, V%d.B16", t0, t1, a)
			case k.eor3:
				p("VEOR3 V%d.B16, V%d.B16, V%d.B16, V%d.B16", t0, t1, a, a)
			default:
				p("VEOR V%d.B16, V%d.B16, V%d.B16", t0, t1, t0)
				p("VEOR V%d.B16, V%d.B16, V%d.B16", t0, a, a)
			}
		}
	}
	loadOutput := func(j int) {
		p("VLD1 (%s), [%s]", neonOutRegs[j], vlist(accReg(j, 0), u))
	}
	storeOutput := func(j int) {
		p("VST1.P [%s], %d(%s)", vlist(accReg(j, 0), u), 16*u, neonOutRegs[j])
	}

	fmt.Fprintf(w, "\n%s_loop:\n", name)
	if storeEach {
		loadInput(0)
		for j := range k.outputs {
			if k.xor {
				loadOutput(j)
			}
			mulAdd(0, j, !k.xor)
			storeOutput(j)
		}
	} else {
		if k.xor {
			for j := range k.outputs {
				loadOutput(j)
			}
		}
		for i := range k.inputs {
			loadInput(i)
			for j := range k.outputs {
				mulAdd(i, j, i == 0 && !k.xor)
			}
		}
		for j := range k.outputs {
			storeOutput(j)
		}
	}
	p("SUBS $1, R1")
	p("BNE  %s_loop", name)
	fmt.Fprintf(w, "\n%s_end:\n", name)
	p("RET")
	fmt.Fprintln(w)
}

// genNeonDispatch writes a function that runs the kernel of the shape len(in) by len(out).
func genNeonDispatch(w *bytes.Buffer, fn string, eor3, xor bool) {
	fmt.Fprintf(w, `
func %s(matrix []byte, in, out [][]byte, start, stop int) int {
	n := (stop - start) & (maxInt - (neonBlock - 1))
	if n == 0 {
		return 0
	}
	if raceEnabled {
		raceReadSlices(in, start, n)
		raceWriteSlices(out, start, n)
	}
	switch len(in) {
`, fn)
	for i := 1; i <= neonMaxInputs; i++ {
		fmt.Fprintf(w, "\tcase %d:\n\t\tswitch len(out) {\n", i)
		for j := 1; j <= neonMaxOutputs; j++ {
			k := neonKernel{inputs: i, outputs: j, eor3: eor3, xor: xor}
			fmt.Fprintf(w, "\t\tcase %d:\n\t\t\t%s(matrix, in, out, start, n)\n\t\t\treturn n\n", j, k.name())
		}
		fmt.Fprintf(w, "\t\t}\n")
	}
	fmt.Fprintf(w, "\t}\n\tpanic(fmt.Sprintf(\"ARM NEON: unhandled size: %%dx%%d\", len(in), len(out)))\n}\n")
}

// genArmNeon appends the NEON kernels to the SVE code in galois_gen_arm64.s, and their
// declarations and dispatch functions to galois_gen_arm64.go.
func genArmNeon() {
	const asmFile, goFile = "../galois_gen_arm64.s", "../galois_gen_arm64.go"
	asmSve, err := os.ReadFile(asmFile)
	if err != nil {
		log.Fatal(err)
	}
	goSve, err := os.ReadFile(goFile)
	if err != nil {
		log.Fatal(err)
	}
	asmOut := bytes.NewBuffer(asmSve)
	goOut := &bytes.Buffer{}
	goOut.WriteString(strings.Replace(string(goSve), "package reedsolomon\n", "package reedsolomon\n\nimport \"fmt\"\n", 1))

	for _, eor3 := range []bool{false, true} {
		for i := 1; i <= neonMaxInputs; i++ {
			shapes := strings.Fields(neonShapes[i-1])
			for j := 1; j <= neonMaxOutputs; j++ {
				shape := shapes[j-1]
				for _, xor := range []bool{false, true} {
					k := neonKernel{
						inputs:  i,
						outputs: j,
						unroll:  int(shape[0] - '0'),
						hold:    shape[1] == 'h',
						eor3:    eor3,
						xor:     xor,
					}
					k.gen(asmOut)
					fmt.Fprintf(goOut, "//go:noescape\nfunc %s(matrix []byte, in [][]byte, out [][]byte, start int, n int)\n\n", k.name())
				}
			}
		}
	}

	fmt.Fprintf(goOut, "// neonBlock is the multiple of bytes the NEON kernels code.\nconst neonBlock = %d\n", neonBlock)
	genNeonDispatch(goOut, "galMulSlicesNeon", false, false)
	genNeonDispatch(goOut, "galMulSlicesNeonXor", false, true)
	genNeonDispatch(goOut, "galMulSlicesNeon3", true, false)
	genNeonDispatch(goOut, "galMulSlicesNeon3Xor", true, true)

	if err := os.WriteFile(asmFile, asmOut.Bytes(), 0644); err != nil {
		log.Fatal(err)
	}
	if err := os.WriteFile(goFile, goOut.Bytes(), 0644); err != nil {
		log.Fatal(err)
	}
}
