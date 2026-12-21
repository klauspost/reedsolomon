//go:build generate

// Copyright 2026+, Klaus Post. See LICENSE for details.

package main

import (
	"fmt"

	"github.com/honeycombio/avo/attr"
	. "github.com/honeycombio/avo/build"
	. "github.com/honeycombio/avo/operand"
	"github.com/honeycombio/avo/reg"
)

// Kernels for the Cheetah-RS Tower-LCH codec (cheetah.go).
//
// Data is GF(2^16) over GF(2^8)/0x11D, 32 symbols per 64 bytes: 32 low bytes, then 32 high bytes.
// A twiddle arrives packed as k0 | k1<<8 | k2<<16. A subfield ('s') twiddle multiplies both
// halves by k0; a general ('g') one gives lo = a0·k0 ^ a1·k1, hi = a0·k0 ^ (a0^a1)·k2, which
// is also correct for subfield and zero twiddles. A zero ('z') twiddle skips the multiply.
// With ZMM a whole block is one register, and the general product becomes
// x·[k0 | k2] ^ swap(x)·[k1 | k0^k2], where swap exchanges the 256-bit halves.
//
// A radix-2^s kernel runs s butterfly stages over 2^s regions. Region i is, by mode:
//   - in place: buf[i*dist:], results stored back,
//   - xor-acc: input buf[i*dist:], result XORed into acc[i*dist:],
//   - out of place: input buf[i*dist:], result stored to dst[i*dist:],
//   - ingress: input src[i], result stored to dst[i*n:],
//   - egress: input src[i*n:], result stored to dst[i].
//
// dist, n and len(src) must be non-zero multiples of 64.

type chFamily struct {
	suffix string
	gfni   bool
	zmm    bool
}

type chMode int

const (
	chInPlace chMode = iota
	chXorAcc
	chOutOfPlace
	chIngress
	chEgress
)

// chTwc holds the constants of one twiddle.
type chTwc struct {
	kind byte
	mem  []Mem            // YMM: per GF(2^8) constant, VPSHUFB tables [lo|hi] or a broadcast GFNI matrix.
	regs []reg.VecVirtual // ZMM: VPSHUFB s:[lo hi] g:[Alo Ahi Blo Bhi]; GFNI s:[k] g:[A B].
}

type chGen struct {
	f     chFamily
	tbl   reg.GPVirtual
	mask  reg.VecVirtual
	frame Mem
	slots int
}

// chVal is a part of one 64-byte block: [lo, hi] YMM registers, one plane in a YMM register,
// or the whole block in one ZMM register. Register i is at byte offset i*width.
type chVal []reg.VecVirtual

func genCheetah() {
	for _, f := range []chFamily{
		{suffix: "avx2"},
		{suffix: "gfni", gfni: true},
		{suffix: "avx512", zmm: true},
		{suffix: "gfni512", gfni: true, zmm: true},
	} {
		genChMul(f, 'g', "XorMul")
		for _, kind := range []string{"s", "g"} {
			genChMul(f, kind[0], "Mul")
			genChMul(f, kind[0], "MulAdd")
			genChRadix(f, 1, kind, false, chInPlace)
			genChRadix(f, 1, kind, true, chInPlace)
			genChRadix(f, 1, kind, true, chIngress)
			genChRadix(f, 1, kind, false, chEgress)
		}
		for _, kinds := range []string{"sss", "sgg", "ggg", "zzs"} {
			genChRadix(f, 2, kinds, false, chInPlace)
			genChRadix(f, 2, kinds, true, chInPlace)
		}
		for _, kinds := range []string{"sss", "ggg"} {
			genChRadix(f, 2, kinds, true, chXorAcc)
			genChRadix(f, 2, kinds, true, chIngress)
			genChRadix(f, 2, kinds, false, chEgress)
		}
		genChRadix(f, 3, "sssssss", false, chInPlace)
		genChRadix(f, 3, "sssssss", true, chInPlace)
		genChRadix(f, 3, "sssssss", true, chXorAcc)
		genChRadix(f, 3, "sssssss", false, chOutOfPlace)
		genChRadix(f, 3, "sssssss", true, chIngress)
		genChRadix(f, 3, "sssssss", false, chEgress)
	}
}

func newChGen(f chFamily) *chGen {
	g := &chGen{f: f}
	if !f.zmm {
		g.frame = AllocLocal(9 * 32)
	}
	g.tbl = GP64()
	Load(Param("tbl"), g.tbl)
	if !f.gfni {
		if f.zmm {
			g.mask = ZMM()
		} else {
			g.mask = YMM()
		}
		tmp := GP64()
		MOVQ(U32(15), tmp)
		MOVQ(tmp, g.mask.AsX())
		VPBROADCASTB(g.mask.AsX(), g.mask)
	}
	return g
}

// constant builds the constants for GF(2^8) values held in GP registers, as one twiddle.
func (g *chGen) constant(kind byte, ks []reg.GPVirtual) chTwc {
	tw := chTwc{kind: kind}
	if !g.f.gfni {
		for _, k := range ks {
			SHLQ(U8(5), k)
		}
	}
	switch {
	case !g.f.zmm:
		for _, k := range ks {
			y := YMM()
			if g.f.gfni {
				VPBROADCASTQ(chMatrix(g.tbl, k), y)
			} else {
				VMOVDQU(Mem{Base: g.tbl, Index: k, Scale: 1}, y)
			}
			slot := g.frame.Offset(32 * g.slots)
			g.slots++
			VMOVDQU(y, slot)
			tw.mem = append(tw.mem, slot)
		}
	case g.f.gfni:
		bcast := func(k reg.GPVirtual) reg.VecVirtual {
			z := ZMM()
			VPBROADCASTQ(chMatrix(g.tbl, k), z)
			return z
		}
		if kind == 's' {
			tw.regs = []reg.VecVirtual{bcast(ks[0])}
			break
		}
		k0, k1, k2 := bcast(ks[0]), bcast(ks[1]), bcast(ks[2])
		w1 := ZMM()
		VPXORQ(k0, k2, w1)
		a, b := ZMM(), ZMM()
		VINSERTI64X4(U8(1), k2.AsY(), k0, a)
		VINSERTI64X4(U8(1), w1.AsY(), k1, b)
		tw.regs = []reg.VecVirtual{a, b}
	default:
		row := func(k reg.GPVirtual, off int) reg.VecVirtual {
			z := ZMM()
			VBROADCASTI32X4(Mem{Base: g.tbl, Index: k, Scale: 1, Disp: off}, z)
			return z
		}
		if kind == 's' {
			tw.regs = []reg.VecVirtual{row(ks[0], 0), row(ks[0], 16)}
			break
		}
		var ka, kb [2]reg.VecVirtual
		for i, off := range []int{0, 16} {
			a, b, c := row(ks[0], off), row(ks[2], off), row(ks[1], off)
			// Tables are linear in the constant: T(k0^k2) = T(k0)^T(k2) = T(w1).
			d := ZMM()
			VPXORQ(a, b, d)
			ka[i], kb[i] = ZMM(), ZMM()
			VSHUFI64X2(U8(0), b, a, ka[i])
			VSHUFI64X2(U8(0), d, c, kb[i])
		}
		tw.regs = []reg.VecVirtual{ka[0], ka[1], kb[0], kb[1]}
	}
	return tw
}

// chBytes loads the low n bytes of a packed parameter into separate GP registers.
// Parameters with more than 4 bytes are uint64, the others uint32.
func chBytes(param string, n int) []reg.GPVirtual {
	var packed reg.GPVirtual
	if n > 4 {
		packed = GP64()
	} else {
		packed = GP32()
	}
	Load(Param(param), packed)
	ks := make([]reg.GPVirtual, n)
	for j := range ks {
		ks[j] = GP64()
		MOVBQZX(packed.As8(), ks[j])
		if j == n-1 {
			break
		}
		if n > 4 {
			SHRQ(U8(8), packed)
		} else {
			SHRL(U8(8), packed)
		}
	}
	return ks
}

// prepare loads the twiddle packed in a uint32 parameter.
func (g *chGen) prepare(param string, kind byte) chTwc {
	switch kind {
	case 'z':
		return chTwc{kind: kind}
	case 's':
		return g.constant(kind, chBytes(param, 1))
	}
	return g.constant(kind, chBytes(param, 3))
}

// prepare7 loads seven subfield twiddles packed one byte each in a uint64 parameter.
func (g *chGen) prepare7(param string) []chTwc {
	ks := chBytes(param, 7)
	tws := make([]chTwc, 7)
	for i, k := range ks {
		tws[i] = g.constant('s', []reg.GPVirtual{k})
	}
	return tws
}

func (g *chGen) width() int {
	if g.f.zmm {
		return 64
	}
	return 32
}

func (g *chGen) newVal(regs int) chVal {
	v := make(chVal, regs)
	for i := range v {
		if g.f.zmm {
			v[i] = ZMM()
		} else {
			v[i] = YMM()
		}
	}
	return v
}

func (g *chGen) load(v chVal, m Mem) {
	for i, r := range v {
		if g.f.zmm {
			VMOVDQU64(m.Offset(i*64), r)
		} else {
			VMOVDQU(m.Offset(i*32), r)
		}
	}
}

func (g *chGen) store(v chVal, m Mem) {
	for i, r := range v {
		if g.f.zmm {
			VMOVDQU64(r, m.Offset(i*64))
		} else {
			VMOVDQU(r, m.Offset(i*32))
		}
	}
}

// xorMem sets v ^= memory.
func (g *chGen) xorMem(v chVal, m Mem) {
	for i, r := range v {
		if g.f.zmm {
			VPXORQ(m.Offset(i*64), r, r)
		} else {
			VPXOR(m.Offset(i*32), r, r)
		}
	}
}

// xor sets dst ^= src.
func (g *chGen) xor(dst, src chVal) {
	for i := range dst {
		if g.f.zmm {
			VPXORQ(src[i], dst[i], dst[i])
		} else {
			VPXOR(src[i], dst[i], dst[i])
		}
	}
}

// mul8 sets out[i] = v[i]·k for YMM registers and a GF(2^8) constant slot.
func (g *chGen) mul8(k Mem, v, out []reg.VecVirtual) {
	if g.f.gfni {
		for i := range v {
			VGF2P8AFFINEQB(U8(0), k, v[i], out[i])
		}
		return
	}
	tl, th := YMM(), YMM()
	VBROADCASTI128(k, tl)
	VBROADCASTI128(k.Offset(16), th)
	for i := range v {
		hi := YMM()
		VPSRLQ(U8(4), v[i], hi)
		VPAND(g.mask, v[i], out[i])
		VPAND(g.mask, hi, hi)
		VPSHUFB(out[i], tl, out[i])
		VPSHUFB(hi, th, hi)
		VPXOR(hi, out[i], out[i])
	}
}

// nibbles splits a ZMM register into low and high nibbles.
func (g *chGen) nibbles(v reg.VecVirtual) (lo, hi reg.VecVirtual) {
	lo, hi = ZMM(), ZMM()
	VPSRLQ(U8(4), v, hi)
	VPANDQ(g.mask, v, lo)
	VPANDQ(g.mask, hi, hi)
	return lo, hi
}

func chSwap(v reg.VecVirtual) reg.VecVirtual {
	s := ZMM()
	VSHUFI64X2(U8(0x4E), v, v, s)
	return s
}

// mul sets dst = tw·src, or dst ^= tw·src with add.
// A general twiddle needs whole blocks; a subfield one works on any part of a block.
func (g *chGen) mul(dst, src chVal, tw chTwc, add bool) {
	// combine sets d = a^b or d ^= a^b.
	combine := func(d, a, b reg.VecVirtual) {
		switch {
		case !add && g.f.zmm:
			VPXORQ(a, b, d)
		case !add:
			VPXOR(a, b, d)
		case g.f.zmm:
			VPTERNLOGD(U8(0x96), b, a, d)
		default:
			VPXOR(a, d, d)
			VPXOR(b, d, d)
		}
	}
	switch {
	case !g.f.zmm && tw.kind == 's':
		if !add {
			g.mul8(tw.mem[0], src, dst)
			break
		}
		t := g.newVal(len(src))
		g.mul8(tw.mem[0], src, t)
		g.xor(dst, t)
	case !g.f.zmm:
		s, p0, t := YMM(), YMM(), YMM()
		VPXOR(src[0], src[1], s)
		g.mul8(tw.mem[0], src[:1], []reg.VecVirtual{p0})
		g.mul8(tw.mem[1], src[1:], []reg.VecVirtual{t})
		combine(dst[0], p0, t)
		g.mul8(tw.mem[2], []reg.VecVirtual{s}, []reg.VecVirtual{t})
		combine(dst[1], p0, t)
	case g.f.gfni && tw.kind == 's':
		if add {
			t := ZMM()
			VGF2P8AFFINEQB(U8(0), tw.regs[0], src[0], t)
			VPXORQ(t, dst[0], dst[0])
		} else {
			VGF2P8AFFINEQB(U8(0), tw.regs[0], src[0], dst[0])
		}
	case g.f.gfni:
		t1, t2 := ZMM(), ZMM()
		VGF2P8AFFINEQB(U8(0), tw.regs[0], src[0], t1)
		VGF2P8AFFINEQB(U8(0), tw.regs[1], chSwap(src[0]), t2)
		combine(dst[0], t1, t2)
	case tw.kind == 's':
		lo, hi := g.nibbles(src[0])
		VPSHUFB(lo, tw.regs[0], lo)
		VPSHUFB(hi, tw.regs[1], hi)
		combine(dst[0], lo, hi)
	default:
		lo, hi := g.nibbles(src[0])
		los, his := chSwap(lo), chSwap(hi)
		VPSHUFB(lo, tw.regs[0], lo)
		VPSHUFB(hi, tw.regs[1], hi)
		VPSHUFB(los, tw.regs[2], los)
		VPSHUFB(his, tw.regs[3], his)
		combine(dst[0], lo, hi)
		VPTERNLOGD(U8(0x96), his, los, dst[0])
	}
}

func (g *chGen) fft2(x, y chVal, tw chTwc) {
	if tw.kind != 'z' {
		g.mul(x, y, tw, true)
	}
	g.xor(y, x)
}

func (g *chGen) ifft2(x, y chVal, tw chTwc) {
	g.xor(y, x)
	if tw.kind != 'z' {
		g.mul(x, y, tw, true)
	}
}

// network runs the butterflies of a radix-2^stages group on rows r.
// Twiddles: radix-2 [t]; radix-4 [a b c] (a joins (0,2),(1,3), b (0,1), c (2,3));
// radix-8 [t0..t6] in the order of cheetah's tw7 (t0 top stage, t1/t2 middle, t3..t6 bottom).
func (g *chGen) network(r []chVal, tw []chTwc, inverse bool) {
	type bf struct{ x, y, t int }
	var order []bf
	switch len(r) {
	case 2:
		order = []bf{{0, 1, 0}}
	case 4:
		order = []bf{{0, 2, 0}, {1, 3, 0}, {0, 1, 1}, {2, 3, 2}}
	case 8:
		order = []bf{
			{0, 4, 0}, {1, 5, 0}, {2, 6, 0}, {3, 7, 0},
			{0, 2, 1}, {1, 3, 1}, {4, 6, 2}, {5, 7, 2},
			{0, 1, 3}, {2, 3, 4}, {4, 5, 5}, {6, 7, 6},
		}
	}
	if !inverse {
		for _, b := range order {
			g.fft2(r[b.x], r[b.y], tw[b.t])
		}
		return
	}
	for i := len(order) - 1; i >= 0; i-- {
		b := order[i]
		g.ifft2(r[b.x], r[b.y], tw[b.t])
	}
}

// chSig appends the table parameter, cheetah.go's chTables.
func chSig(args string) string {
	return "func(" + args + ", tbl *[320][32]uint8)"
}

// chMatrix addresses the GF2P8AFFINEQB matrix of the constant in k.
func chMatrix(tbl, k reg.GPVirtual) Mem {
	return Mem{Base: tbl, Index: k, Scale: 8, Disp: 256 * 32}
}

// genChMul generates op: Mul (dst = t·src), MulAdd (dst ^= t·src) or XorMul (dst = t·(dst^src)).
func genChMul(f chFamily, kind byte, op string) {
	name := fmt.Sprintf("ch%s_%s_%c", op, f.suffix, kind)
	TEXT(name, attr.NOSPLIT, chSig("dst, src []byte, t uint32"))
	Pragma("noescape")
	Commentf("%s sets %s", name, map[string]string{
		"Mul":    "dst = t·src. dst and src may be the same.",
		"MulAdd": "dst ^= t·src",
		"XorMul": "dst = t·(dst ^ src)",
	}[op])
	add := op == "MulAdd"
	g := newChGen(f)
	tw := g.prepare("t", kind)
	n := Load(Param("src").Len(), GP64())
	src := Load(Param("src").Base(), GP64())
	dst := Load(Param("dst").Base(), GP64())
	Label(name + "_loop")
	regs := 2
	if f.zmm {
		regs = 1
	}
	a, d := g.newVal(regs), g.newVal(regs)
	g.load(a, Mem{Base: src})
	switch op {
	case "MulAdd":
		g.load(d, Mem{Base: dst})
	case "XorMul":
		g.xorMem(a, Mem{Base: dst})
	}
	g.mul(d, a, tw, add)
	g.store(d, Mem{Base: dst})
	ADDQ(U8(64), src)
	ADDQ(U8(64), dst)
	SUBQ(U8(64), n)
	JNZ(LabelRef(name + "_loop"))
	VZEROUPPER()
	RET()
}

// genChRadix generates a radix-2^stages butterfly kernel, see the file comment.
func genChRadix(f chFamily, stages int, kinds string, inverse bool, mode chMode) {
	radix := 1 << stages
	op := "FFT"
	if inverse {
		op = "IFFT"
	}
	suffix := [...]string{chInPlace: "", chXorAcc: "Acc", chOutOfPlace: "Oop", chIngress: "In", chEgress: "Out"}[mode]
	name := fmt.Sprintf("ch%s%d%s_%s", op, radix, suffix, f.suffix)
	if radix != 8 {
		name += "_" + kinds
	}
	twArgs := map[int]string{2: "t uint32", 4: "a, b, c uint32", 8: "tw uint64"}[radix]
	args := map[chMode]string{
		chInPlace:    "buf []byte, dist int, ",
		chXorAcc:     "buf []byte, acc []byte, dist int, ",
		chOutOfPlace: "buf []byte, dst []byte, dist int, ",
		chIngress:    "dst []byte, src [][]byte, n int, ",
		chEgress:     "src []byte, dst [][]byte, n int, ",
	}[mode] + twArgs
	TEXT(name, attr.NOSPLIT, chSig(args))
	Pragma("noescape")
	g := newChGen(f)
	var tws []chTwc
	switch radix {
	case 2:
		tws = []chTwc{g.prepare("t", kinds[0])}
	case 4:
		tws = []chTwc{g.prepare("a", kinds[0]), g.prepare("b", kinds[1]), g.prepare("c", kinds[2])}
	default:
		tws = g.prepare7("tw")
	}

	n := GP64()
	var ptrs []reg.Register // Advanced by 64 per iteration.
	// region addresses the rows of a region at base with stride n. A compact region uses
	// bases at rows 0, 3 and 6 with a copy of n as index, so radix-8 ingress and egress
	// kernels fit in the GP registers.
	region := func(base reg.Register, compact bool) func(i, disp int) Mem {
		if !compact {
			p := []reg.Register{base}
			for i := 1; i < radix; i++ {
				p = append(p, GP64())
				LEAQ(Mem{Base: p[i-1], Index: n, Scale: 1}, p[i])
			}
			ptrs = append(ptrs, p...)
			return func(i, disp int) Mem { return Mem{Base: p[i], Disp: disp} }
		}
		stride, b3, b6 := GP64(), GP64(), GP64()
		MOVQ(n, stride)
		LEAQ(Mem{Base: base, Index: stride, Scale: 2}, b3)
		ADDQ(stride, b3)
		LEAQ(Mem{Base: b3, Index: stride, Scale: 2}, b6)
		ADDQ(stride, b6)
		b := []reg.Register{base, b3, b6}
		ptrs = append(ptrs, b...)
		at := [8][2]int{{0, 0}, {0, 1}, {0, 2}, {1, 0}, {0, 4}, {1, 2}, {2, 0}, {2, 1}}
		return func(i, disp int) Mem {
			m := Mem{Base: b[at[i][0]], Disp: disp}
			if s := at[i][1]; s > 0 {
				m.Index, m.Scale = stride, uint8(s)
			}
			return m
		}
	}
	// external addresses the rows of a [][]byte parameter.
	external := func(param string) func(i, disp int) Mem {
		hdr := Load(Param(param).Base(), GP64())
		p := make([]reg.Register, radix)
		for i := range p {
			p[i] = GP64()
			MOVQ(Mem{Base: hdr, Disp: 24 * i}, p[i])
		}
		ptrs = append(ptrs, p...)
		return func(i, disp int) Mem { return Mem{Base: p[i], Disp: disp} }
	}
	var inMem, outMem func(i, disp int) Mem
	switch mode {
	case chInPlace:
		Load(Param("dist"), n)
		inMem = region(Load(Param("buf").Base(), GP64()), false)
		outMem = inMem
	case chXorAcc, chOutOfPlace:
		Load(Param("dist"), n)
		buf := Load(Param("buf").Base(), GP64())
		delta := Load(Param(map[chMode]string{chXorAcc: "acc", chOutOfPlace: "dst"}[mode]).Base(), GP64())
		SUBQ(buf, delta)
		inMem = region(buf, false)
		outMem = func(i, disp int) Mem {
			m := inMem(i, disp)
			m.Index, m.Scale = delta, 1
			return m
		}
	case chIngress:
		Load(Param("n"), n)
		inMem = external("src")
		outMem = region(Load(Param("dst").Base(), GP64()), radix == 8)
	case chEgress:
		Load(Param("n"), n)
		inMem = region(Load(Param("src").Base(), GP64()), radix == 8)
		outMem = external("dst")
	}

	Label(name + "_loop")
	// Radix-8 groups are subfield only, so YMM can do one byte plane at a time.
	parts, regs := 1, 2
	if f.zmm {
		regs = 1
	} else if radix == 8 {
		parts, regs = 2, 1
	}
	for part := 0; part < parts; part++ {
		disp := part * 32
		r := make([]chVal, radix)
		for i := range r {
			r[i] = g.newVal(regs)
			g.load(r[i], inMem(i, disp))
		}
		g.network(r, tws, inverse)
		for i := range r {
			if mode == chXorAcc {
				g.xorMem(r[i], outMem(i, disp))
			}
			g.store(r[i], outMem(i, disp))
		}
	}
	for _, p := range ptrs {
		ADDQ(U8(64), p)
	}
	SUBQ(U8(64), n)
	JNZ(LabelRef(name + "_loop"))
	VZEROUPPER()
	RET()
}
