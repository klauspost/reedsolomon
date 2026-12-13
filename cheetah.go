// Copyright 2026+, Klaus Post. See LICENSE for details.

package reedsolomon

import (
	"bytes"
	"errors"
	"io"
	"math"
	"math/bits"
	"runtime"
	"slices"
	"sync"

	"github.com/klauspost/cpuid/v2"
)

// cheetahTower implements the Tower-LCH engine of Cheetah-RS (https://github.com/catid/cheetah),
// bit-compatible with its explicit CHEETAH_ENGINE_TOWER_LCH engine.
//
// The code is a Reed-Solomon code over the GF(2^16) tower (see chTowerMul), evaluated at
// the points ω_i of a Cantor basis. (K, R) is embedded in a power-of-two parent code of at
// most 65536 coordinates in one of two layouts:
//   - HighRate (R <= K): parity at coordinates [0, R), data at [T, T+K), T = nextpow2(R).
//   - LowRate (R > K):   data at [0, K), parity at [P, P+R), P = nextpow2(K).
//
// Unused data-side coordinates are fixed at zero, unused parity-side coordinates are unused.
// Data (HighRate) or parity (LowRate) shards beyond coordinate 65535 spill over into block 0,
// after the parity or data shards. The code then is the polynomials of degree < 65536-R with
// the rest of block 0 fixed at zero (HighRate), or of degree < K (LowRate).
type cheetahTower struct {
	dataShards, parityShards, totalShards int

	profile  chProfile
	block    int // T (HighRate) or P (LowRate).
	blockDim int
	nPar     int // Size of the parent code, a power of two.
	nDim     int
	bulk     int // Data (HighRate) or parity (LowRate) shards after block 0.
	spill    int // The others of them, which spill over into block 0.

	// blockInvLog[b] = log(1/s_blockDim(ω_{b·block})), for the HighRate and LowRate decoders.
	blockInvLog []uint16
	// With spillover, block 0 is interpolated (see fillBlock0) with Λ the product of (x - ω_c)
	// over its unknown coordinates c: spillTw holds Λ(ω_c) at the known c, 1/Λ'(ω_c) at the others.
	spillTw []chTwiddle
	// Or directly, if cheaper: spillC[u·known+c] is the Lagrange weight of known coordinate c
	// at unknown coordinate u, both counted in order.
	spillC []chTwiddle

	baryOnce sync.Once
	bary     []uint16 // Barycentric weight logs for EncodeIdx/Update.

	fu *chFusedTable // Fused kernels, nil if the instruction set has none.

	o options
}

type chProfile uint8

const (
	chHighRate chProfile = iota
	chLowRate
)

var _ = Extensions(&cheetahTower{})

func chPow2(x int) int {
	return 1 << bits.Len(uint(x-1))
}

func newCheetah(dataShards, parityShards int, opt options) (*cheetahTower, error) {
	if opt.cheetahEngine != CheetahTowerLCH {
		return nil, ErrNotSupported
	}
	if dataShards <= 0 || parityShards <= 0 {
		return nil, ErrInvShardNum
	}
	if dataShards+parityShards > 65536 {
		return nil, ErrMaxShardNum
	}
	// WithFastOneParityMatrix is fine: a single Cheetah parity shard is the XOR of the data.
	if opt.customMatrix != nil || opt.useCauchy || opt.useJerasureMatrix || opt.usePAR1Matrix {
		return nil, errors.Join(ErrInvalidInput, errors.New("cheetah cannot be combined with matrix options"))
	}
	chInit()
	r := &cheetahTower{
		dataShards:   dataShards,
		parityShards: parityShards,
		totalShards:  dataShards + parityShards,
		o:            opt,
		fu:           chFusedFor(&opt),
	}
	k, p := dataShards, parityShards
	main := k // The shards that go after block 0.
	r.profile, r.block = chHighRate, chPow2(p)
	if p > k {
		main = p
		r.profile, r.block = chLowRate, chPow2(k)
	}
	r.nPar = min(65536, chPow2(r.block+main))
	r.bulk = min(main, r.nPar-r.block)
	r.spill = main - r.bulk
	r.nDim = bits.TrailingZeros(uint(r.nPar))
	r.blockDim = bits.TrailingZeros(uint(r.block))

	r.blockInvLog = make([]uint16, r.nPar/r.block)
	for b := 1; b < len(r.blockInvLog); b++ {
		s := chSubspace(r.blockDim, chPoint[b*r.block])
		r.blockInvLog[b] = chModulus - chLog[s]
	}
	if r.spill > 0 {
		r.initSpill()
	}
	return r, nil
}

// initSpill sets up fillBlock0.
func (r *cheetahTower) initSpill() {
	t := r.block
	lo, hi := r.known0()
	nk := hi - lo
	known := make([]bool, t)
	for c := lo; c < hi; c++ {
		known[c] = true
	}
	logs := make([]uint16, t)
	// Direct interpolation measured faster up to about block·blockDim multiply-adds; half that
	// keeps the table within 1 MiB.
	if nk*(t-nk) <= t*r.blockDim/2 {
		// Q is the product of (x - ω_c) over the known c: L_c(ω_u) = Q(ω_u)/((ω_u-ω_c)·Q'(ω_c)).
		chLocatorLogs(known, r.blockDim, logs)
		for u := range t {
			if known[u] {
				continue
			}
			for c := lo; c < hi; c++ {
				l := uint32(logs[u]) + 2*chModulus - uint32(chPointLog[u^c]) - uint32(logs[c])
				r.spillC = append(r.spillC, chTw(chExp[l%chModulus]))
			}
		}
		return
	}
	for c := range known {
		known[c] = !known[c]
	}
	chLocatorLogs(known, r.blockDim, logs)
	r.spillTw = make([]chTwiddle, t)
	for c, l := range logs {
		if known[c] {
			l = chModulus - l
		}
		r.spillTw[c] = chTw(chExp[l])
	}
}

// known0 returns the coordinates [lo, hi) of block 0 that a spillover encode knows before
// fillBlock0: the spilled data and zeros after the parity (HighRate), or the data (LowRate).
func (r *cheetahTower) known0() (lo, hi int) {
	if r.profile == chHighRate {
		return r.parityShards, r.block
	}
	return 0, r.dataShards
}

// info returns the coordinates [lo, hi) whose values determine a codeword: data and zeros.
func (r *cheetahTower) info() (lo, hi int) {
	switch {
	case r.profile == chLowRate && r.spill > 0:
		return 0, r.dataShards
	case r.profile == chLowRate:
		return 0, r.block
	case r.spill > 0:
		return r.parityShards, r.nPar
	}
	return r.block, r.nPar
}

func (r *cheetahTower) ShardSizeMultiple() int {
	return 64
}

func (r *cheetahTower) DataShards() int {
	return r.dataShards
}

func (r *cheetahTower) ParityShards() int {
	return r.parityShards
}

func (r *cheetahTower) TotalShards() int {
	return r.totalShards
}

func (r *cheetahTower) AllocAligned(each int) [][]byte {
	return AllocAligned(r.totalShards, each)
}

func (r *cheetahTower) DecodeIdx(dst [][]byte, expectInput []bool, input [][]byte) error {
	return ErrNotSupported
}

func (r *cheetahTower) Split(data []byte) ([][]byte, error) {
	if !chSplitFits(len(data), r.dataShards, r.totalShards) {
		return nil, errors.Join(ErrInvalidInput, errors.New("shards for this data size exceed the int range"))
	}
	return splitShards64(data, r.dataShards, r.totalShards)
}

// chSplitFits reports whether splitShards64 can split n bytes without overflowing an int,
// which 32-bit builds can with many shards: in its rounding of n to shards, or in the
// padded total with AllocAligned's slack.
func chSplitFits(n, dataShards, totalShards int) bool {
	sum := uint64(n) + uint64(dataShards) - 1
	per := (sum/uint64(dataShards) + 63) &^ 63
	return sum <= math.MaxInt && per <= uint64(math.MaxInt-63)/uint64(totalShards)
}

func (r *cheetahTower) Join(dst io.Writer, shards [][]byte, outSize int) error {
	return joinDataShards(dst, shards, outSize, r.dataShards)
}

func (r *cheetahTower) Encode(shards [][]byte) error {
	if len(shards) != r.totalShards {
		return ErrTooFewShards
	}
	if err := checkShards(shards, false); err != nil {
		return err
	}
	size := len(shards[0])
	if size%64 != 0 {
		return ErrInvalidShardSize
	}
	return r.encode(size, shards[:r.dataShards], shards[r.dataShards:], nil, false)
}

func (r *cheetahTower) Verify(shards [][]byte) (bool, error) {
	if len(shards) != r.totalShards {
		return false, ErrTooFewShards
	}
	if err := checkShards(shards, false); err != nil {
		return false, err
	}
	size := len(shards[0])
	if size%64 != 0 {
		return false, ErrInvalidShardSize
	}
	tmp := AllocAligned(r.parityShards, size)
	if err := r.encode(size, shards[:r.dataShards], tmp, nil, false); err != nil {
		return false, err
	}
	for i, p := range tmp {
		if !bytes.Equal(p, shards[r.dataShards+i]) {
			return false, nil
		}
	}
	return true, nil
}

func (r *cheetahTower) EncodeIdx(dataShard []byte, idx int, parity [][]byte) error {
	if len(parity) != r.parityShards {
		return ErrTooFewShards
	}
	if idx < 0 || idx >= r.dataShards {
		return ErrInvShardNum
	}
	if err := checkShards(parity, false); err != nil {
		return err
	}
	size := len(parity[0])
	if len(dataShard) != size {
		return ErrShardSize
	}
	if size%64 != 0 {
		return ErrInvalidShardSize
	}
	col := r.column(idx)
	return r.parallel(size, 0, func(_ *chSlab, off, n int) {
		in := dataShard[off : off+n]
		for i, p := range parity {
			chMulAddSlice(p[off:off+n], in, &col[i], &r.o)
		}
	})
}

func (r *cheetahTower) Update(shards [][]byte, newDatashards [][]byte) error {
	if len(shards) != r.totalShards || len(newDatashards) != r.dataShards {
		return ErrTooFewShards
	}
	if err := checkShards(shards, true); err != nil {
		return err
	}
	if err := checkShards(newDatashards, true); err != nil {
		return err
	}
	size := shardSize(shards)
	var changed []int
	for i, ns := range newDatashards {
		if len(ns) == 0 {
			continue
		}
		if len(ns) != size {
			return ErrShardSize
		}
		if len(shards[i]) != size {
			return ErrInvalidInput
		}
		changed = append(changed, i)
	}
	parity := shards[r.dataShards:]
	for _, p := range parity {
		if len(p) != size {
			return ErrInvalidInput
		}
	}
	if size%64 != 0 {
		return ErrInvalidShardSize
	}
	if len(changed) == 0 {
		return nil
	}
	// The delta buffers must fit in an int (32-bit builds); otherwise multiply-add.
	if r.updateByEncode(changed) && len(changed) <= (math.MaxInt-63)/size {
		// The code is linear: encoding old^new (zero for unchanged shards) gives the parity delta.
		delta := make([][]byte, r.dataShards)
		bufs := AllocAligned(len(changed), size)
		for k, i := range changed {
			delta[i] = bufs[k]
			copy(delta[i], shards[i])
			sliceXor(newDatashards[i], delta[i], &r.o)
		}
		return r.encode(size, delta, parity, nil, true)
	}
	cols := make([][]chTwiddle, len(changed))
	for k, i := range changed {
		cols[k] = r.column(i)
	}
	return r.parallel(size, 1, func(s *chSlab, off, n int) {
		delta := s.row(0)
		for k, i := range changed {
			copy(delta, shards[i][off:])
			sliceXor(newDatashards[i][off:off+n], delta, &r.o)
			for j, p := range parity {
				chMulAddSlice(p[off:off+n], delta, &cols[k][j], &r.o)
			}
		}
	})
}

// updateByEncode reports whether re-encoding the delta is cheaper than one
// multiply-add per (changed shard, parity shard) pair.
func (r *cheetahTower) updateByEncode(changed []int) bool {
	pairs := len(changed) * r.parityShards
	stages := max(r.blockDim, 1)
	extra := 0 // Transforms of fillBlock0.
	if r.spill > 0 {
		extra = 2
	}
	if r.profile == chHighRate {
		blocks, last := 0, -1
		for _, i := range changed {
			if b := i / r.block; b != last {
				blocks, last = blocks+1, b
			}
		}
		return pairs > (blocks+1+extra)*r.block*stages
	}
	return pairs > (1+(r.bulk+r.block-1)/r.block+extra)*r.block*stages
}

func (r *cheetahTower) dataCoord(i int) int {
	switch {
	case r.profile == chLowRate:
		return i
	case i < r.bulk:
		return r.block + i
	}
	return r.parityShards + i - r.bulk
}

func (r *cheetahTower) parityCoord(i int) int {
	switch {
	case r.profile == chHighRate:
		return i
	case i < r.bulk:
		return r.block + i
	}
	return r.dataShards + i - r.bulk
}

// coord returns the coordinate of shard i.
func (r *cheetahTower) coord(i int) int {
	if i < r.dataShards {
		return r.dataCoord(i)
	}
	return r.parityCoord(i - r.dataShards)
}

// column returns the generator matrix column of data shard idx: parity[i] = Σ col[i]·data.
// With W(x) = Π(x - ω_c) over the data and zero-padded coordinates c, the Lagrange weight is
// W(ω_p) / ((ω_p - ω_c)·W'(ω_c)).
func (r *cheetahTower) column(idx int) []chTwiddle {
	bary := r.baryLogs()
	c := r.dataCoord(idx)
	col := make([]chTwiddle, r.parityShards)
	for i := range col {
		pc := r.parityCoord(i)
		l := uint32(bary[pc]) + 2*chModulus - uint32(chPointLog[pc^c]) - uint32(bary[c])
		col[i] = chTw(chExp[l%chModulus])
	}
	return col
}

// baryLogs returns log W'(ω_c) for the coordinates c of W and log W(ω_c) for the others.
func (r *cheetahTower) baryLogs() []uint16 {
	r.baryOnce.Do(func() {
		known := make([]bool, r.nPar)
		lo, hi := r.info()
		for i := lo; i < hi; i++ {
			known[i] = true
		}
		r.bary = make([]uint16, r.nPar)
		chLocatorLogs(known, r.nDim, r.bary)
	})
	return r.bary
}

func (r *cheetahTower) ReconstructSome(shards [][]byte, required []bool) error {
	if len(required) != r.dataShards && len(required) != r.totalShards {
		return ErrInvalidInput
	}
	return r.reconstruct(shards, required, false)
}

func (r *cheetahTower) Reconstruct(shards [][]byte) error {
	return r.reconstruct(shards, nil, true)
}

func (r *cheetahTower) ReconstructData(shards [][]byte) error {
	return r.reconstruct(shards, nil, false)
}

// reconstruct recovers all missing shards with recoverAll, the missing shards marked in
// required (len DataShards or TotalShards) if given, otherwise the missing data shards.
// A required missing parity shard recovers all missing shards.
func (r *cheetahTower) reconstruct(shards [][]byte, required []bool, recoverAll bool) error {
	if len(shards) != r.totalShards {
		return ErrTooFewShards
	}
	if err := checkShards(shards, true); err != nil {
		return err
	}
	k := r.dataShards
	erased := make([]bool, r.totalShards)
	present := 0
	for i, s := range shards {
		erased[i] = len(s) == 0
		if !erased[i] {
			present++
		}
	}
	want := make([]bool, r.totalShards)
	needed, parity := false, false
	for i, e := range erased {
		want[i] = e && (recoverAll || (required == nil && i < k) || (i < len(required) && required[i]))
		needed = needed || want[i]
		parity = parity || (want[i] && i >= k)
	}
	if !needed {
		return nil
	}
	if parity {
		for i, e := range erased {
			want[i] = e
		}
	}
	if present < k {
		return ErrTooFewShards
	}
	size := shardSize(shards)
	if size%64 != 0 {
		return ErrInvalidShardSize
	}
	// Outputs go to a copy of the slice headers that is only published on success, so a
	// failed call leaves the missing shards marked missing.
	out := slices.Clone(shards)
	dataErased := false
	for i, w := range want {
		if !w {
			continue
		}
		if cap(out[i]) >= size {
			out[i] = out[i][:size]
		} else {
			out[i] = make([]byte, size)
		}
		dataErased = dataErased || i < k
	}
	if err := r.repair(out, erased, want, size, dataErased, parity); err != nil {
		return err
	}
	copy(shards, out)
	return nil
}

// repair computes the wanted shards, allocated in shards: data first if any is wanted,
// then parity if any is wanted.
func (r *cheetahTower) repair(shards [][]byte, erased, want []bool, size int, data, parity bool) error {
	k := r.dataShards
	if data {
		lost := 0
		for _, e := range erased[:k] {
			if e {
				lost++
			}
		}
		blk := r.singleBlock(erased)
		var err error
		switch {
		case r.profile == chHighRate && r.parityShards == 1:
			err = r.decodeXor(shards, erased, size)
		case lost <= chBaryMax:
			err = r.decodeBary(shards, erased, want, size)
		case blk > 0:
			err = r.decodeBlock(shards, blk, want, size)
		case r.spill > 0:
			// Recovers wanted parity in the same pass.
			return r.decodeFull(shards, erased, want, size)
		case r.profile == chHighRate:
			err = r.decodeHigh(shards, erased, want, size)
		default:
			err = r.decodeLow(shards, erased, want, size)
		}
		if err != nil || !parity {
			return err
		}
	}
	return r.encode(size, shards[:k], shards[k:], want[k:], false)
}

// decodeXor recovers the single missing shard of an R=1 code, which is the XOR of all others.
func (r *cheetahTower) decodeXor(shards [][]byte, erased []bool, size int) error {
	e := 0
	for !erased[e] {
		e++
	}
	return r.parallel(size, 0, func(_ *chSlab, off, n int) {
		dst := shards[e][off : off+n]
		first := true
		for i, s := range shards {
			if i == e || len(s) == 0 {
				continue
			}
			if first {
				copy(dst, s[off:off+n])
				first = false
			} else {
				sliceXor(s[off:off+n], dst, &r.o)
			}
		}
	})
}

// chBaryMax is the most erased data shards decodeBary handles; above it, the transform
// decoders do less work.
const chBaryMax = 4

// decodeBary recovers the wanted data shards by Lagrange interpolation over the surviving
// data and as many surviving parity shards as there are erased data shards: one pass over
// K shards, without locator or transforms (cheetah's direct barycentric repair).
// The node polynomial of that set is P(x) = W(x)·Π(x-u)/Π(x-e), u the parity used, e erased.
func (r *cheetahTower) decodeBary(shards [][]byte, erased, want []bool, size int) error {
	k := r.dataShards
	var src, dst [][]byte
	var sc, dc, uc, ec []int // Coordinates of src, dst, the parity used and the erased data.
	for j := range k {
		c := r.dataCoord(j)
		if !erased[j] {
			src, sc = append(src, shards[j]), append(sc, c)
			continue
		}
		ec = append(ec, c)
		if want[j] {
			dst, dc = append(dst, shards[j]), append(dc, c)
		}
	}
	for i := 0; len(uc) < len(ec); i++ {
		if !erased[k+i] {
			c := r.parityCoord(i)
			src, sc, uc = append(src, shards[k+i]), append(sc, c), append(uc, c)
		}
	}
	// logNode returns log P'(ω_c) for the coordinates c of P, log P(ω_c) for erased c.
	bary := r.baryLogs()
	logNode := func(c int) int {
		l := int(bary[c])
		for _, u := range uc {
			if u != c {
				l += int(chPointLog[c^u])
			}
		}
		for _, e := range ec {
			if e != c {
				l -= int(chPointLog[c^e])
			}
		}
		return l
	}
	// dst[i] = Σ coef[i][j]·src[j], coef[i][j] = P(ω_dc[i]) / ((ω_dc[i] - ω_sc[j])·P'(ω_sc[j])).
	coef := make([]chTwiddle, len(dst)*len(src))
	num := make([]int, len(dst))
	for i, c := range dc {
		num[i] = logNode(c)
	}
	for j, c := range sc {
		den := logNode(c)
		for i, d := range dc {
			l := (num[i] - den - int(chPointLog[c^d])) % chModulus
			if l < 0 {
				l += chModulus
			}
			coef[i*len(src)+j] = chTw(chExp[l])
		}
	}
	// Strips keep the outputs and one input within half of L1D.
	g, _ := r.chSplit(size, 0)
	l1, _, _ := chCaches(g)
	strip := max(64, l1/2/(len(dst)+1)&^63)
	return r.parallel(size, 0, func(_ *chSlab, off, n int) {
		for o := off; o < off+n; o += strip {
			w := min(strip, off+n-o)
			for j, s := range src {
				for i, d := range dst {
					if j == 0 {
						chMulSlice(d[o:o+w], s[o:o+w], &coef[i*len(src)], &r.o)
					} else {
						chMulAddSlice(d[o:o+w], s[o:o+w], &coef[i*len(src)+j], &r.o)
					}
				}
			}
		}
	})
}

// singleBlock returns the data block holding every erased shard when R = T and no parity is
// erased, otherwise 0.
func (r *cheetahTower) singleBlock(erased []bool) int {
	k, t := r.dataShards, r.block
	if r.profile != chHighRate || r.parityShards != t || t < 2 {
		return 0
	}
	b := 0
	for i, e := range erased {
		switch {
		case !e:
		case i >= k, b != 0 && b != i/t+1:
			return 0
		default:
			b = i/t + 1
		}
	}
	return b
}

// decodeBlock recovers the wanted data shards of block b when all other blocks, parity
// included, are intact. The IFFTs of all blocks of a codeword sum to zero, so block b is the
// FFT of the sum of the others (cheetah's single-block coset repair).
func (r *cheetahTower) decodeBlock(shards [][]byte, b int, want []bool, size int) error {
	k, t, q := r.dataShards, r.block, r.blockDim
	pos := (b - 1) * t
	out := make([][]byte, min(t, k-pos))
	for i := range out {
		if want[pos+i] {
			out[i] = shards[pos+i]
		}
	}
	lim := chLimit(want[pos:], len(out))
	return r.parallel(size, 2*t, func(s *chSlab, off, n int) {
		r.ifft(s, 0, q, 0, t, chIO{rows: shards[k:], off: off}, -1)
		for p := 0; p < k; p += t {
			if p != pos {
				r.ifft(s, t, q, t+p, min(t, k-p), chIO{rows: shards, base: p, off: off}, 0)
			}
		}
		r.fft(s, 0, q, b*t, lim, chIO{rows: out, off: off})
	})
}

// decodeHigh recovers the wanted data shards of a HighRate code (Chen et al. 2026, Alg. 5).
func (r *cheetahTower) decodeHigh(shards [][]byte, erased, want []bool, size int) error {
	k, p, t, n := r.dataShards, r.parityShards, r.block, r.nPar
	// Erase unused parity slots, then pad the erasures to exactly t with surviving parity and
	// trailing data so the locator has degree t.
	virt := make([]bool, n)
	cnt := 0
	for i := range t {
		virt[i] = i >= p || erased[k+i]
	}
	for j := range k {
		virt[t+j] = erased[j]
	}
	for _, v := range virt {
		if v {
			cnt++
		}
	}
	if cnt > t {
		return ErrTooFewShards
	}
	for i := 0; i < p && cnt < t; i++ {
		if !virt[i] {
			virt[i] = true
			cnt++
		}
	}
	for j := k; j > 0 && cnt < t; j-- {
		if !virt[t+j-1] {
			virt[t+j-1] = true
			cnt++
		}
	}
	logs := make([]uint16, n)
	chLocatorLogs(virt, r.nDim, logs)

	lam := make([]chTwiddle, t)
	lim0 := 0
	for i := range t {
		if !virt[i] {
			lam[i] = chTw(chExp[logs[i]])
			lim0 = i + 1
		}
	}
	type block struct{ off, inLim, outLim int }
	var blocks []block
	lastOut := -1
	rev := make([]chTwiddle, k)
	for b := 1; b*t < t+k; b++ {
		bl := block{off: b * t}
		for i := range min(t, t+k-bl.off) {
			c := bl.off + i
			if !virt[c] {
				bl.inLim = i + 1
			}
			if want[c-t] {
				bl.outLim = i + 1
				l := uint32(r.blockInvLog[b]) + chModulus - uint32(logs[c])
				rev[c-t] = chTw(chExp[l%chModulus])
			}
		}
		if bl.outLim > 0 {
			lastOut = len(blocks)
		}
		blocks = append(blocks, bl)
	}
	// Survivors in data order; virtually erased rows read as zero.
	src := make([][]byte, k)
	for j := range src {
		if !virt[t+j] {
			src[j] = shards[j]
		}
	}
	q := r.blockDim
	return r.parallel(size, 2*t, func(s *chSlab, off, sz int) {
		acc := false
		for _, bl := range blocks {
			if bl.inLim == 0 {
				continue
			}
			in := chIO{rows: src, base: bl.off - t, off: off}
			if acc {
				r.ifft(s, t, q, bl.off, bl.inLim, in, 0)
			} else {
				r.ifft(s, 0, q, bl.off, bl.inLim, in, -1)
				acc = true
			}
		}
		if !acc {
			clear(s.rows(0, t))
		}
		r.fft(s, 0, q, 0, lim0, chIO{})
		for i := range lim0 {
			if row := s.row(i); virt[i] {
				clear(row)
			} else {
				r.xorMul(row, shards[k+i][off:off+sz], &lam[i])
			}
		}
		r.ifft(s, 0, q, 0, lim0, chIO{}, -1)
		// The last block transforms the coefficients in place, the others out of place.
		for j, bl := range blocks {
			if bl.outLim == 0 {
				continue
			}
			row := t
			if j == lastOut {
				row = 0
				r.fft(s, 0, q, bl.off, bl.outLim, chIO{})
			} else {
				r.fftFrom(s, 0, t, q, bl.off, bl.outLim, chIO{})
			}
			for i := range bl.outLim {
				if c := bl.off + i - t; want[c] {
					chMulSlice(shards[c][off:off+sz], s.row(row+i), &rev[c], &r.o)
				}
			}
		}
	})
}

// decodeLow recovers the wanted data shards of a LowRate code (Chen et al. 2026, Alg. 4).
func (r *cheetahTower) decodeLow(shards [][]byte, erased, want []bool, size int) error {
	k, p, pb, n := r.dataShards, r.parityShards, r.block, r.nPar
	ep := make([]bool, n)
	copy(ep, erased[:k])
	copy(ep[pb:], erased[k:])
	for i := pb + p; i < n; i++ {
		ep[i] = true
	}
	logs := make([]uint16, n)
	chLocatorLogs(ep, r.nDim, logs)

	tw := make([]chTwiddle, n)
	in0, out0 := 0, 0
	for i, e := range ep[:pb+p] {
		switch {
		case !e:
			tw[i] = chTw(chExp[logs[i]])
			if i < k {
				in0 = i + 1
			}
		case i < k && want[i]:
			tw[i] = chTw(chExp[chModulus-logs[i]])
			out0 = i + 1
		}
	}
	type block struct {
		off, inLim int
		scale      chTwiddle
	}
	var blocks []block
	for b := 1; b*pb < pb+p; b++ {
		bl := block{off: b * pb, scale: chTw(chExp[r.blockInvLog[b]])}
		for i := range min(pb, pb+p-bl.off) {
			if !ep[bl.off+i] {
				bl.inLim = i + 1
			}
		}
		if bl.inLim > 0 {
			blocks = append(blocks, bl)
		}
	}
	q := r.blockDim
	return r.parallel(size, 2*pb, func(s *chSlab, off, sz int) {
		if in0 > 0 {
			for i := range in0 {
				if row := s.row(i); !ep[i] {
					chMulSlice(row, shards[i][off:off+sz], &tw[i], &r.o)
				} else {
					clear(row)
				}
			}
			r.ifft(s, 0, q, 0, in0, chIO{}, -1)
			r.deriv(s, 0, pb)
		} else {
			clear(s.rows(0, pb))
		}
		for _, bl := range blocks {
			for i := range bl.inLim {
				if row, c := s.row(pb+i), bl.off+i; !ep[c] {
					chMulSlice(row, shards[k+c-pb][off:off+sz], &tw[c], &r.o)
				} else {
					clear(row)
				}
			}
			r.ifft(s, pb, q, bl.off, bl.inLim, chIO{}, -1)
			chMulAddSlice(s.rows(0, pb), s.rows(pb, pb), &bl.scale, &r.o)
		}
		r.fft(s, 0, q, 0, out0, chIO{})
		for j := range out0 {
			if want[j] {
				chMulSlice(shards[j][off:off+sz], s.row(j), &tw[j], &r.o)
			}
		}
	})
}

// decodeFull recovers all wanted shards with a transform over the whole parent code. It works
// for every layout; repair uses it for spillover codes.
func (r *cheetahTower) decodeFull(shards [][]byte, erased, want []bool, size int) error {
	n := r.nPar
	idx := make([]int, n) // The shard at each coordinate, or -1.
	for c := range idx {
		idx[c] = -1
	}
	for i := range r.totalShards {
		idx[r.coord(i)] = i
	}
	// Coordinates without a shard are zero inside the info range, otherwise unused.
	lo, hi := r.info()
	ep := make([]bool, n)
	for c, i := range idx {
		ep[c] = i >= 0 && erased[i] || i < 0 && (c < lo || c >= hi)
	}
	logs := make([]uint16, n)
	chLocatorLogs(ep, r.nDim, logs)
	tw := make([]chTwiddle, n)
	inLim, outLim := 0, 0
	for c, i := range idx {
		switch {
		case i < 0:
		case !erased[i]:
			tw[c] = chTw(chExp[logs[c]])
			inLim = c + 1
		case want[i]:
			tw[c] = chTw(chExp[chModulus-logs[c]])
			outLim = c + 1
		}
	}
	return r.parallel(size, n, func(s *chSlab, off, sz int) {
		for c := range inLim {
			if i := idx[c]; i >= 0 && !erased[i] {
				chMulSlice(s.row(c), shards[i][off:off+sz], &tw[c], &r.o)
			} else {
				clear(s.row(c))
			}
		}
		r.ifft(s, 0, r.nDim, 0, inLim, chIO{}, -1)
		r.deriv(s, 0, n)
		r.fft(s, 0, r.nDim, 0, outLim, chIO{})
		for c := range outLim {
			if i := idx[c]; i >= 0 && want[i] {
				chMulSlice(shards[i][off:off+sz], s.row(c), &tw[c], &r.o)
			}
		}
	})
}

// chIO maps the rows of a transform to external rows: row i is rows[base+i][off:off+n].
// Missing (nil or out of range) rows are zero inputs, or outputs that stay in the slab.
type chIO struct {
	rows      [][]byte
	base, off int
}

func (io chIO) at(d int) chIO {
	io.base += d
	return io
}

func (io chIO) row(i, n int) []byte {
	i += io.base
	if i >= len(io.rows) || io.rows[i] == nil {
		return nil
	}
	return io.rows[i][io.off : io.off+n]
}

// limit hides the rows from n on.
func (io chIO) limit(n int) chIO {
	if io.base+n < len(io.rows) {
		io.rows = io.rows[:io.base+n]
	}
	return io
}

// chZeroRow stands in for missing input rows of the fused kernels. Tiles are at most 16 KiB.
var chZeroRow [16 << 10]byte

// chFusedTable holds kernels that combine a butterfly group with loading, storing or
// accumulating rows. See _gen/cheetah.go. Index 0 is the subfield variant, 1 the general one.
type chFusedTable struct {
	fft8, ifft8 func(buf []byte, dist int, tw uint64, tbl *[256][32]uint8)
	ifft8Acc    func(buf, acc []byte, dist int, tw uint64, tbl *[256][32]uint8)
	fft8Oop     func(buf, dst []byte, dist int, tw uint64, tbl *[256][32]uint8)
	ifft8In     func(dst []byte, src [][]byte, n int, tw uint64, tbl *[256][32]uint8)
	fft8Out     func(src []byte, dst [][]byte, n int, tw uint64, tbl *[256][32]uint8)
	xorMul      func(dst, src []byte, t uint32, tbl *[256][32]uint8)
	ifft4Acc    [2]func(buf, acc []byte, dist int, a, b, c uint32, tbl *[256][32]uint8)
	ifft4In     [2]func(dst []byte, src [][]byte, n int, a, b, c uint32, tbl *[256][32]uint8)
	fft4Out     [2]func(src []byte, dst [][]byte, n int, a, b, c uint32, tbl *[256][32]uint8)
	ifft2In     [2]func(dst []byte, src [][]byte, n int, t uint32, tbl *[256][32]uint8)
	fft2Out     [2]func(src []byte, dst [][]byte, n int, t uint32, tbl *[256][32]uint8)
}

// chLimit returns one past the last set entry of mask[:n], or n if mask is nil.
func chLimit(mask []bool, n int) int {
	if mask == nil {
		return n
	}
	for i := n - 1; i >= 0; i-- {
		if mask[i] {
			return i + 1
		}
	}
	return 0
}

// encode computes the parity of data (nil rows are zero) into parity.
// With mask, only parity shards i with mask[i] set are produced. With xorOut the parity is
// XORed into the parity shards instead of stored.
func (r *cheetahTower) encode(size int, data, parity [][]byte, mask []bool, xorOut bool) error {
	k, p := r.dataShards, r.parityShards
	outLim := chLimit(mask, p)
	if outLim == 0 {
		return nil
	}
	// Outputs: masked-out shards stay in the slab.
	out := parity
	if mask != nil || xorOut {
		out = make([][]byte, p)
		for i := range out {
			if !xorOut && mask[i] {
				out[i] = parity[i]
			}
		}
	}
	// emit hands rows of the slab to the parity shards that are not written by the transform.
	emit := func(s *chSlab, row, first, cnt, off int) {
		if !xorOut {
			return
		}
		for i := range cnt {
			if mask == nil || mask[first+i] {
				sliceXor(s.row(row+i), parity[first+i][off:off+s.n], &r.o)
			}
		}
	}
	switch r.profile {
	case chHighRate:
		t, q := r.block, r.blockDim
		if t == 1 {
			return r.encodeXor(size, data, parity[0], xorOut)
		}
		bulk := r.bulk
		used := make([]bool, (bulk+t-1)/t)
		for i, d := range data[:bulk] {
			used[i/t] = used[i/t] || d != nil
		}
		return r.parallel(size, 2*t, func(s *chSlab, off, n int) {
			acc := false
			for b, pos := 0, 0; pos < bulk; b, pos = b+1, pos+t {
				if !used[b] {
					continue
				}
				in := chIO{rows: data, base: pos, off: off}
				if acc {
					r.ifft(s, t, q, t+pos, min(t, bulk-pos), in, 0)
				} else {
					r.ifft(s, 0, q, t+pos, min(t, bulk-pos), in, -1)
					acc = true
				}
			}
			if !acc {
				clear(s.rows(0, t))
			}
			if r.spill == 0 {
				r.fft(s, 0, q, 0, outLim, chIO{rows: out, off: off})
				emit(s, 0, 0, outLim, off)
				return
			}
			// Block 0 of the bulk codeword, minus the spilled data and zeros after the parity,
			// is a correction that fillBlock0 interpolates onto the parity.
			r.fft(s, 0, q, 0, t, chIO{})
			for j, d := range data[bulk:] {
				if d != nil {
					sliceXor(d[off:off+n], s.row(p+j), &r.o)
				}
			}
			r.fillBlock0(s, outLim)
			r.storeRows(s, 0, outLim, chIO{rows: out, off: off})
			emit(s, 0, 0, outLim, off)
		})
	default:
		pb, q, bulk := r.block, r.blockDim, r.bulk
		last := 0
		for done := 0; done < bulk; done += pb {
			if mask == nil || chLimit(mask[done:], min(pb, bulk-done)) > 0 {
				last = done
			}
		}
		return r.parallel(size, 2*pb, func(s *chSlab, off, n int) {
			in := chIO{rows: data, off: off}
			if r.spill == 0 {
				r.ifft(s, 0, q, 0, k, in, -1)
			} else {
				// The parity spilled into block 0 is the interpolant of the data there.
				r.loadRows(s, 0, k, in)
				clear(s.rows(k, pb-k))
				r.fillBlock0(s, pb)
				r.storeRows(s, k, r.spill, chIO{rows: out, base: bulk, off: off})
				emit(s, k, bulk, r.spill, off)
				r.ifft(s, 0, q, 0, pb, chIO{}, -1)
			}
			for done := 0; done < bulk; done += pb {
				var m []bool
				if mask != nil {
					m = mask[done:]
				}
				lim := chLimit(m, min(pb, bulk-done))
				if lim == 0 {
					continue
				}
				dst := chIO{rows: out, base: done, off: off}
				row := 0
				if done != last {
					row = pb
					r.fftFrom(s, 0, pb, q, pb+done, lim, dst)
				} else {
					r.fft(s, 0, q, pb+done, lim, dst)
				}
				emit(s, row, done, lim, off)
			}
		})
	}
}

// fillBlock0 adds to the unknown coordinates below lim of block 0 (slab rows [0, block)) the
// interpolant of the values at its known coordinates (see known0). This is erasure decoding
// within block 0, the unknown coordinates erased. Rows [block, 2·block) are scratch.
func (r *cheetahTower) fillBlock0(s *chSlab, lim int) {
	t, q := r.block, r.blockDim
	lo, hi := r.known0()
	if r.spillC != nil {
		nk := hi - lo
		for u := range lim {
			j := u
			switch {
			case u >= hi:
				j -= nk
			case u >= lo:
				continue
			}
			for c := lo; c < hi; c++ {
				chMulAddSlice(s.row(u), s.row(c), &r.spillC[j*nk+c-lo], &r.o)
			}
		}
		return
	}
	clear(s.rows(t, lo))
	for c := lo; c < hi; c++ {
		chMulSlice(s.row(t+c), s.row(c), &r.spillTw[c], &r.o)
	}
	r.ifft(s, t, q, 0, hi, chIO{}, -1)
	r.deriv(s, t, t)
	r.fft(s, t, q, 0, lim, chIO{})
	for c := range lim {
		if c < lo || c >= hi {
			chMulAddSlice(s.row(c), s.row(t+c), &r.spillTw[c], &r.o)
		}
	}
}

// encodeXor computes the single parity shard of an R=1 code, the XOR of all data shards.
func (r *cheetahTower) encodeXor(size int, data [][]byte, parity []byte, xorOut bool) error {
	return r.parallel(size, 0, func(_ *chSlab, off, n int) {
		dst := parity[off : off+n]
		first := !xorOut
		for _, d := range data {
			if d == nil {
				continue
			}
			if first {
				copy(dst, d[off:off+n])
				first = false
			} else {
				sliceXor(d[off:off+n], dst, &r.o)
			}
		}
		if first {
			clear(dst)
		}
	})
}

// step returns how many stages the top butterfly group of a full 2^q block at shift covers.
func (r *cheetahTower) step(q, shift int) int {
	if q >= 3 && r.fu != nil {
		tw := r.tw7(q, shift)
		sub := true
		for i := range tw {
			sub = sub && tw[i].sub
		}
		if sub {
			return 3
		}
	}
	return min(q, 2)
}

// tw7 returns the twiddles of a radix-8 group, top stage first.
func (r *cheetahTower) tw7(q, shift int) [7]chTwiddle {
	e := 1 << (q - 3)
	hi, mid, lo := chStageTw[q-1], chStageTw[q-2], chStageTw[q-3]
	return [7]chTwiddle{
		hi[shift>>q],
		mid[shift>>(q-1)], mid[(shift+4*e)>>(q-1)],
		lo[shift>>(q-2)], lo[(shift+2*e)>>(q-2)], lo[(shift+4*e)>>(q-2)], lo[(shift+6*e)>>(q-2)],
	}
}

func chPack7(tw *[7]chTwiddle) uint64 {
	var v uint64
	for i := range tw {
		v |= uint64(tw[i].k0) << (8 * i)
	}
	return v
}

// loadRows copies rows [0, cnt) of in to the slab at row; missing rows become zero.
func (r *cheetahTower) loadRows(s *chSlab, row, cnt int, in chIO) {
	for i := range cnt {
		if src := in.row(i, s.n); src != nil {
			copy(s.row(row+i), src)
		} else {
			clear(s.row(row + i))
		}
	}
}

// storeRows copies slab rows [row, row+cnt) to the rows of out that exist.
func (r *cheetahTower) storeRows(s *chSlab, row, cnt int, out chIO) {
	if out.rows == nil {
		return
	}
	for i := range cnt {
		if dst := out.row(i, s.n); dst != nil {
			copy(dst, s.row(row+i))
		}
	}
}

// accRows XORs rows [row, row+cnt) into rows [acc, acc+cnt).
func (r *cheetahTower) accRows(s *chSlab, row, acc, cnt int) {
	sliceXor(s.rows(row, cnt), s.rows(acc, cnt), &r.o)
}

func chFusedKind(a, b, c *chTwiddle) int {
	if a.sub && b.sub && c.sub {
		return 0
	}
	return 1
}

// xorMul sets row = t·(row ^ src).
func (r *cheetahTower) xorMul(row, src []byte, t *chTwiddle) {
	if r.fu == nil {
		sliceXor(src, row, &r.o)
		chMulSlice(row, row, t, &r.o)
		return
	}
	chCheckLen(len(row))
	src = src[:len(row)]
	if raceEnabled {
		raceReadSlice(src)
		raceWriteSlice(row)
	}
	r.fu.xorMul(row, src, t.packed(), chNibble)
}

// region returns cnt rows from row and checks them for the fused kernels.
func (r *cheetahTower) region(s *chSlab, row, cnt int) []byte {
	chCheckLen(cnt * s.n)
	b := s.rows(row, cnt)
	if raceEnabled {
		raceWriteSlice(b)
	}
	return b
}

// ioRows fills s.io with the rows of in (or out), using the zero row or the slab for missing ones.
func (r *cheetahTower) ioRows(s *chSlab, row, cnt int, io chIO, input bool) [][]byte {
	for i := range cnt {
		x := io.row(i, s.n)
		switch {
		case x == nil && input:
			x = chZeroRow[:s.n]
		case x == nil:
			x = s.row(row + i)
		}
		if raceEnabled {
			if input {
				raceReadSlice(x)
			} else {
				raceWriteSlice(x)
			}
		}
		s.io[i] = x
	}
	return s.io[:cnt]
}

// ifft converts 2^q evaluations at ω_{shift...} in rows [row, row+2^q) to coefficients.
// Only the first lim inputs are non-zero; rows at or beyond lim are not read.
// With in.rows set the inputs are read from in instead of the slab.
// With acc >= 0 the result is XORed into rows [acc, acc+2^q), and rows [row, row+2^q) are scratch.
func (r *cheetahTower) ifft(s *chSlab, row, q, shift, lim int, in chIO, acc int) {
	size := 1 << q
	if q == 0 {
		if in.rows != nil {
			r.loadRows(s, row, 1, in)
		}
		if acc >= 0 {
			r.accRows(s, row, acc, 1)
		}
		return
	}
	half := size >> 1
	a := &chStageTw[q-1][shift>>q]
	if lim <= half {
		r.ifft(s, row, q-1, shift, lim, in, -1)
		x, y := s.rows(row, half), s.rows(row+half, half)
		copy(y, x)
		if !a.zero() {
			chMulAddSlice(x, y, a, &r.o)
		}
		if acc >= 0 {
			r.accRows(s, row, acc, size)
		}
		return
	}
	// A group with more than half its inputs is cheaper whole, on zeros for the missing ones.
	st := r.step(q, shift)
	if lim < size {
		in = in.limit(lim)
		if st == q && in.rows == nil {
			clear(s.rows(row+lim, size-lim))
		}
	}
	if st < q {
		e := size >> st
		for i := range 1 << st {
			if i*e < lim {
				r.ifft(s, row+i*e, q-st, shift+i*e, min(e, lim-i*e), in.at(i*e), -1)
			} else {
				clear(s.rows(row+i*e, e))
			}
		}
		in = chIO{}
	}
	n := s.n
	switch st {
	case 3:
		tw := r.tw7(q, shift)
		switch {
		case in.rows != nil && acc < 0:
			r.fu.ifft8In(r.region(s, row, 8), r.ioRows(s, row, 8, in, true), n, chPack7(&tw), chNibble)
			return
		case in.rows != nil:
			r.loadRows(s, row, 8, in)
		}
		if acc >= 0 {
			r.fu.ifft8Acc(r.region(s, row, size), r.region(s, acc, size), size>>3*n, chPack7(&tw), chNibble)
		} else {
			r.fu.ifft8(r.region(s, row, size), size>>3*n, chPack7(&tw), chNibble)
		}
	case 2:
		qq := size >> 2
		b := &chStageTw[q-2][shift>>(q-1)]
		c := &chStageTw[q-2][shift>>(q-1)+1]
		switch {
		case in.rows != nil && r.fu != nil && acc < 0:
			r.fu.ifft4In[chFusedKind(a, b, c)](r.region(s, row, 4), r.ioRows(s, row, 4, in, true), n,
				a.packed(), b.packed(), c.packed(), chNibble)
			return
		case in.rows != nil:
			r.loadRows(s, row, 4, in)
		}
		switch {
		case acc < 0:
			chIFFT4(s, row, qq, a, b, c, &r.o)
		case r.fu != nil:
			r.fu.ifft4Acc[chFusedKind(a, b, c)](r.region(s, row, size), r.region(s, acc, size), qq*n,
				a.packed(), b.packed(), c.packed(), chNibble)
		default:
			chIFFT4(s, row, qq, a, b, c, &r.o)
			r.accRows(s, row, acc, size)
		}
	default:
		switch {
		case in.rows != nil && r.fu != nil && acc < 0:
			r.fu.ifft2In[chKind(a)](r.region(s, row, 2), r.ioRows(s, row, 2, in, true), n, a.packed(), chNibble)
			return
		case in.rows != nil:
			r.loadRows(s, row, 2, in)
		}
		chIFFT2(s, row, 1, a, &r.o)
		if acc >= 0 {
			r.accRows(s, row, acc, 2)
		}
	}
}

// fft evaluates the 2^q coefficients in rows [row, row+2^q) at ω_{shift...}, in place.
// Only the first lim outputs are needed. With out.rows set the outputs are written to out
// instead; outputs without a row in out stay in the slab.
func (r *cheetahTower) fft(s *chSlab, row, q, shift, lim int, out chIO) {
	size := 1 << q
	if q == 0 {
		r.storeRows(s, row, 1, out)
		return
	}
	half := size >> 1
	a := &chStageTw[q-1][shift>>q]
	if lim <= half {
		if !a.zero() {
			chMulAddSlice(s.rows(row, half), s.rows(row+half, half), a, &r.o)
		}
		r.fft(s, row, q-1, shift, lim, out)
		return
	}
	// A group with more than half its outputs needed is cheaper whole.
	out = out.limit(lim)
	n := s.n
	st := r.step(q, shift)
	switch st {
	case 3:
		tw := r.tw7(q, shift)
		if q == 3 && out.rows != nil {
			r.fu.fft8Out(r.region(s, row, 8), r.ioRows(s, row, 8, out, false), n, chPack7(&tw), chNibble)
			return
		}
		r.fu.fft8(r.region(s, row, size), size>>3*n, chPack7(&tw), chNibble)
	case 2:
		b := &chStageTw[q-2][shift>>(q-1)]
		c := &chStageTw[q-2][shift>>(q-1)+1]
		if q == 2 && out.rows != nil && r.fu != nil {
			r.fu.fft4Out[chFusedKind(a, b, c)](r.region(s, row, 4), r.ioRows(s, row, 4, out, false), n,
				a.packed(), b.packed(), c.packed(), chNibble)
			return
		}
		chFFT4(s, row, size>>2, a, b, c, &r.o)
	default:
		if out.rows != nil && r.fu != nil {
			r.fu.fft2Out[chKind(a)](r.region(s, row, 2), r.ioRows(s, row, 2, out, false), n, a.packed(), chNibble)
			return
		}
		chFFT2(s, row, 1, a, &r.o)
	}
	r.fftBelow(s, row, q, st, shift, lim, out)
}

// fftFrom is fft on rows [src, src+2^q) with the results at row, leaving the source intact.
func (r *cheetahTower) fftFrom(s *chSlab, src, row, q, shift, lim int, out chIO) {
	size := 1 << q
	if lim > size>>1 && r.step(q, shift) == 3 {
		tw := r.tw7(q, shift)
		r.fu.fft8Oop(r.region(s, src, size), r.region(s, row, size), size>>3*s.n, chPack7(&tw), chNibble)
		r.fftBelow(s, row, q, 3, shift, lim, out.limit(lim))
		return
	}
	copy(s.rows(row, size), s.rows(src, size))
	r.fft(s, row, q, shift, lim, out)
}

// fftBelow finishes fft below its top radix-2^st group.
func (r *cheetahTower) fftBelow(s *chSlab, row, q, st, shift, lim int, out chIO) {
	if st == q {
		r.storeRows(s, row, lim, out)
		return
	}
	e := 1 << (q - st)
	for i := 0; i*e < lim; i++ {
		r.fft(s, row+i*e, q-st, shift+i*e, min(e, lim-i*e), out.at(i*e))
	}
}

// deriv applies the formal derivative plus the identity to rows [row, row+n) (Leopard's loop).
// The identity term evaluates back to the transform input, which is zero at every erased or
// parity coordinate the callers read afterwards, so it is harmless and saves zeroing a copy.
func (r *cheetahTower) deriv(s *chSlab, row, n int) {
	for i := 1; i < n; i++ {
		w := i & -i
		sliceXor(s.rows(row+i, w), s.rows(row+i-w, w), &r.o)
	}
}

// chSplit returns the goroutine count and tile size for a shard size and slab height.
func (r *cheetahTower) chSplit(size, slabRows int) (g, tile int) {
	g = min(r.o.maxGoroutines, runtime.GOMAXPROCS(0))
	minRange := max(64, (256<<10)/r.totalShards)
	if slabRows == 0 {
		// Without a slab every range costs a kernel call per shard, and short ranges keep
		// the prefetchers from streaming: give each goroutine at least a tile's width.
		l1, _, _ := chCaches(1)
		minRange = max(minRange, l1/16)
	}
	if r.o.minSplitSize > 0 {
		minRange = max(minRange, r.o.minSplitSize)
	}
	minRange = (minRange + 63) &^ 63
	g = max(1, min(g, size/minRange))
	per := ((size+g-1)/g + 63) &^ 63
	tile = per
	if slabRows > 0 {
		l1, l2, l3 := chCaches(g)
		// The slab should fit in half of L2, so the inner transform passes run from there.
		// Tiles stay wide enough for a radix-8 group to fill half of L1D, though: narrower
		// ones add kernel calls without saving misses, since the depth-first transforms keep
		// their lower levels in cache anyway. Slabs never exceed half of L3.
		t := max(l2/2/slabRows, l1/16)
		t = min(t, l3/2/slabRows, len(chZeroRow))
		if slabRows*t > l3/g {
			// Slabs that do not fit in L3 together measured 2-3x slower with several
			// goroutines, so each slab stays in its goroutine's L2 share then. Wider tiles
			// than about L1D/96 measured no faster in that case.
			l1Core, _, _ := chCaches(1)
			t = min(l2/slabRows, l1Core/96)
		}
		tile = min(max(t&^63, 64), per)
	}
	return g, tile
}

// chCaches returns the L1D, L2 and L3 sizes available to each of g goroutines: what cpuid
// reports, or typical sizes where it reports nothing, shared by SMT siblings when g exceeds
// the physical cores.
func chCaches(g int) (l1, l2, l3 int) {
	c := cpuid.CPU.Cache
	l1, l2, l3 = c.L1D, c.L2, c.L3
	if l1 <= 0 {
		l1 = 32 << 10
	}
	if l2 <= 0 {
		l2 = 1 << 20
	}
	if l3 <= 0 {
		l3 = 32 << 20
	}
	if t := cpuid.CPU.ThreadsPerCore; t > 1 && g > cpuid.CPU.PhysicalCores {
		l1, l2 = l1/t, l2/t
	}
	return l1, l2, l3
}

// parallel runs fn over [0, size) in tiles, splitting the range over goroutines.
// With slabRows > 0 each goroutine gets a slab of slabRows rows of tile bytes; all slabs are
// obtained before anything runs, so an allocator error leaves the outputs untouched.
func (r *cheetahTower) parallel(size, slabRows int, fn func(s *chSlab, off, n int)) error {
	g, tile := r.chSplit(size, slabRows)
	var work [][]byte
	if slabRows > 0 {
		var err error
		if work, err = getWork(r.o.workAlloc, g, slabRows*tile); err != nil {
			return err
		}
		defer r.o.workAlloc.Put(work)
	}
	run := func(i, start, end int) {
		var s chSlab
		if work != nil {
			s.buf = work[i]
		}
		for off := start; off < end; off += tile {
			n := min(tile, end-off)
			s.n = n
			fn(&s, off, n)
		}
	}
	per := ((size+g-1)/g + 63) &^ 63
	var wg sync.WaitGroup
	for i := range g {
		start, end := i*per, min((i+1)*per, size)
		if end >= size {
			run(i, start, size)
			break
		}
		wg.Add(1)
		go func(i, start, end int) {
			defer wg.Done()
			run(i, start, end)
		}(i, start, end)
	}
	wg.Wait()
	return nil
}

// Field arithmetic for the Cheetah-RS Tower-LCH codec (https://github.com/catid/cheetah).
//
// GF(2^8) uses the AES polynomial 0x11B, which is the one GFNI implements, unlike the
// 0x11D tables used by the rest of this package. GF(2^16) is the quadratic tower
// GF(2^8)[u]/(u²+u+α), α = 0x20, with a0+a1·u stored as a0 | a1<<8.
// In shard memory 32 symbols form a 64-byte block: 32 low bytes, then 32 high bytes.

const (
	chAlpha     = 0x20
	chModulus   = 65535
	chGenerator = 0x108 // First primitive element >= 256, as cheetah picks it.
)

// Cantor basis of GF(2^8) under 0x11B. The GF(2^16) basis is chCantor8 followed by u·chCantor8.
var chCantor8 = [8]uint16{0x01, 0xBC, 0x5C, 0x0C, 0xAE, 0x5A, 0x0E, 0x84}

var (
	chOnce sync.Once
	// chMul8[a][b] = a·b in GF(2^8).
	chMul8 *[256][256]byte
	// chNibble[k] holds k·n for the low nibbles n (bytes 0-15) and k·(n<<4) (bytes 16-31).
	chNibble *[256][32]byte
	// chExp/chLog over generator chGenerator. chExp[65535] == 1, so chExp[65535-log]
	// is the inverse also for log == 0.
	chExp, chLog *[65536]uint16
	// chPoint[i] is ω_i, the XOR of the basis vectors selected by the bits of i.
	chPoint *[65536]uint16
	// chPointLog[i] = log(ω_i), chPointLog[0] = 0.
	chPointLog *[65536]uint16
	// chStageTw[st][c] is the stage st twiddle s̄_st(ω_{c<<(st+1)}) of the full 65536-point domain.
	// Smaller domains use a prefix of each stage.
	chStageTw [16][]chTwiddle
	// chWalsh[d] is the FWHT of chPointLog[:1<<d] scaled by 2^(16-d), built on demand.
	chWalsh [17]struct {
		once sync.Once
		k    []uint16
	}
)

// chTwiddle is a GF(2^16) constant w = w0 + w1·u pre-folded for the 3-multiply product
// c0 = a0·k0 ^ a1·k1, c1 = a0·k0 ^ (a0^a1)·k2 with k0 = w0, k1 = α·w1, k2 = w0^w1.
// When sub is set, w1 == 0 and both planes are just multiplied by k0.
type chTwiddle struct {
	k0, k1, k2 byte
	sub        bool
}

func chTw(w uint16) chTwiddle {
	w0, w1 := byte(w), byte(w>>8)
	return chTwiddle{k0: w0, k1: chMul8[chAlpha][w1], k2: w0 ^ w1, sub: w1 == 0}
}

func (t chTwiddle) zero() bool {
	return t.sub && t.k0 == 0
}

// packed returns k0 | k1<<8 | k2<<16 for the assembly kernels.
func (t chTwiddle) packed() uint32 {
	return uint32(t.k0) | uint32(t.k1)<<8 | uint32(t.k2)<<16
}

func chGF8MulSlow(a, b byte) byte {
	var r byte
	for b != 0 {
		if b&1 != 0 {
			r ^= a
		}
		hi := a & 0x80
		a <<= 1
		if hi != 0 {
			a ^= 0x1B
		}
		b >>= 1
	}
	return r
}

func chTowerMul(a, b uint16) uint16 {
	a0, a1, b0, b1 := byte(a), byte(a>>8), byte(b), byte(b>>8)
	p0 := chMul8[a0][b0]
	p1 := chMul8[chAlpha][chMul8[a1][b1]]
	p2 := chMul8[a0^a1][b0^b1]
	return uint16(p0^p1) | uint16(p0^p2)<<8
}

// chSubspace evaluates the subspace vanishing polynomial s_j at x.
// The basis is a Cantor basis (s_j(v_j) == 1 for all j), so s_{j+1}(x) = s_j(x)² + s_j(x).
func chSubspace(j int, x uint16) uint16 {
	for range j {
		x = chTowerMul(x, x) ^ x
	}
	return x
}

func chBasis(i int) uint16 {
	if i < 8 {
		return chCantor8[i]
	}
	return chCantor8[i-8] << 8
}

func chInit() {
	chOnce.Do(func() {
		mul := new([256][256]byte)
		for a := range 256 {
			for b := range 256 {
				mul[a][b] = chGF8MulSlow(byte(a), byte(b))
			}
		}
		chMul8 = mul

		nib := new([256][32]byte)
		for k := range 256 {
			for n := range 16 {
				nib[k][n] = mul[k][n]
				nib[k][16+n] = mul[k][n<<4]
			}
		}
		chNibble = nib

		exp, lg := new([65536]uint16), new([65536]uint16)
		cur := uint16(1)
		for i := range chModulus {
			exp[i] = cur
			lg[cur] = uint16(i)
			cur = chTowerMul(cur, chGenerator)
		}
		exp[chModulus] = 1
		chExp, chLog = exp, lg

		pt, ptLog := new([65536]uint16), new([65536]uint16)
		for bit := range 16 {
			w := 1 << bit
			v := chBasis(bit)
			for i := range w {
				pt[i+w] = pt[i] ^ v
			}
		}
		for i := 1; i < len(pt); i++ {
			ptLog[i] = lg[pt[i]]
		}
		chPoint, chPointLog = pt, ptLog

		// s̄_st is F2-linear, so the twiddles of stage st follow from its values on the basis.
		for st := range 16 {
			raw := make([]uint16, 65536>>(st+1))
			for b := 0; st+1+b < 16; b++ {
				w := 1 << b
				d := chSubspace(st, chBasis(st+1+b))
				for i := range w {
					raw[i+w] = raw[i] ^ d
				}
			}
			tw := make([]chTwiddle, len(raw))
			for i, v := range raw {
				tw[i] = chTw(v)
			}
			chStageTw[st] = tw
		}
	})
}

// chWalshKernel returns the FWHT of the point logs over a 2^d domain, pre-scaled by 1/2^d.
func chWalshKernel(d int) []uint16 {
	w := &chWalsh[d]
	w.once.Do(func() {
		t := make([]uint32, 1<<d)
		for i := range t {
			t[i] = uint32(chPointLog[i])
		}
		chFWHT(t)
		inv := uint32(65536>>d) % chModulus
		k := make([]uint16, len(t))
		for i, v := range t {
			k[i] = uint16(v * inv % chModulus)
		}
		w.k = k
	})
	return w.k
}

// chFWHT is an unnormalized Walsh-Hadamard transform over Z/65535 of up to 65536 values below
// 65536, reduced to [0, 65535) at the end only: a stage at most doubles the bound, which stays
// within a uint32. Stages run in pairs to halve the passes.
func chFWHT(d []uint32) {
	n := len(d)
	bound := uint32(chModulus)
	dist := 1
	if n >= 4 {
		b1, b2 := bound, 2*bound
		for i := 0; i+4 <= n; i += 4 {
			v := d[i : i+4 : i+4]
			s0, d0 := v[0]+v[1], v[0]-v[1]+b1
			s1, d1 := v[2]+v[3], v[2]-v[3]+b1
			v[0], v[1], v[2], v[3] = s0+s1, d0+d1, s0-s1+b2, d0-d1+b2
		}
		bound, dist = 4*bound, 4
	}
	for ; dist*4 <= n; dist <<= 2 {
		b1, b2 := bound, 2*bound
		for base := 0; base < n; base += dist << 2 {
			x0 := d[base : base+dist]
			x1 := d[base+dist : base+2*dist][:len(x0)]
			x2 := d[base+2*dist : base+3*dist][:len(x0)]
			x3 := d[base+3*dist : base+4*dist][:len(x0)]
			for j, a := range x0 {
				b, c, e := x1[j], x2[j], x3[j]
				s0, d0 := a+b, a-b+b1
				s1, d1 := c+e, c-e+b1
				x0[j], x1[j], x2[j], x3[j] = s0+s1, d0+d1, s0-s1+b2, d0-d1+b2
			}
		}
		bound <<= 2
	}
	if dist < n {
		x, y := d[:dist], d[dist:2*dist]
		for j, a := range x {
			b := y[j]
			x[j], y[j] = a+b, a-b+bound
		}
	}
	for i, v := range d {
		d[i] = v % chModulus
	}
}

// chLocatorLogs computes, over the 2^d domain, log Λ(ω_i) for non-erased i and log Λ'(ω_i)
// for erased i, where Λ is the product of (x - ω_e) over the erased e.
func chLocatorLogs(erased []bool, d int, out []uint16) {
	n := 1 << d
	cnt := 0
	for _, e := range erased[:n] {
		if e {
			cnt++
		}
	}
	if cnt <= 16 || n <= 16 {
		clear(out[:n])
		for e, er := range erased[:n] {
			if !er {
				continue
			}
			for i := range n {
				if i != e {
					s := uint32(out[i]) + uint32(chPointLog[i^e])
					if s >= chModulus {
						s -= chModulus
					}
					out[i] = uint16(s)
				}
			}
		}
		return
	}
	t := make([]uint32, n)
	for i, e := range erased[:n] {
		if e {
			t[i] = 1
		}
	}
	chFWHT(t)
	k := chWalshKernel(d)
	for i, v := range t {
		t[i] = v * uint32(k[i]) % chModulus
	}
	chFWHT(t)
	for i, v := range t {
		out[i] = uint16(v)
	}
}

// chSlab is a goroutine's scratch: contiguous rows of n bytes, n a multiple of 64.
type chSlab struct {
	buf []byte
	n   int
	io  [8][]byte // Row table for the fused kernels.
}

func (s *chSlab) row(i int) []byte {
	o := i * s.n
	return s.buf[o : o+s.n : o+s.n]
}

// rows returns rows [i, i+cnt) as one slice.
func (s *chSlab) rows(i, cnt int) []byte {
	return s.buf[i*s.n : (i+cnt)*s.n]
}

func chKind(t *chTwiddle) int {
	if t.sub {
		return 0
	}
	return 1
}

// chKind4 returns the fft4 kernel variant for the twiddles of a radix-4 group, or -1.
func chKind4(a, b, c *chTwiddle) int {
	switch {
	case a.sub && b.sub && c.sub:
		if a.zero() && b.zero() {
			return 3
		}
		return 0
	case a.sub && !b.sub && !c.sub:
		return 1
	case !a.sub && !b.sub && !c.sub:
		return 2
	}
	return -1
}

// The kernels loop until the length reaches zero and never check slice bounds.
func chCheckLen(n int) {
	if n <= 0 || n&63 != 0 {
		panic("reedsolomon: cheetah kernel length must be a positive multiple of 64")
	}
}

// Pure Go reference kernels. All lengths are multiples of 64.

// chMulAddRef sets dst ^= t·src.
func chMulAddRef(dst, src []byte, t *chTwiddle) {
	dst = dst[:len(src)]
	if t.sub {
		m := &chMul8[t.k0]
		for i, v := range src {
			dst[i] ^= m[v]
		}
		return
	}
	m0, m1, m2 := &chMul8[t.k0], &chMul8[t.k1], &chMul8[t.k2]
	for len(src) >= 64 {
		s, d := src[:64:64], dst[:64:64]
		for j := range 32 {
			a0, a1 := s[j], s[j+32]
			p0 := m0[a0]
			d[j] ^= p0 ^ m1[a1]
			d[j+32] ^= p0 ^ m2[a0^a1]
		}
		src, dst = src[64:], dst[64:]
	}
}

// chMulRef sets dst = t·src. dst and src may be the same slice.
func chMulRef(dst, src []byte, t *chTwiddle) {
	dst = dst[:len(src)]
	if t.sub {
		m := &chMul8[t.k0]
		for i, v := range src {
			dst[i] = m[v]
		}
		return
	}
	m0, m1, m2 := &chMul8[t.k0], &chMul8[t.k1], &chMul8[t.k2]
	for len(src) >= 64 {
		s, d := src[:64:64], dst[:64:64]
		for j := range 32 {
			a0, a1 := s[j], s[j+32]
			p0 := m0[a0]
			d[j] = p0 ^ m1[a1]
			d[j+32] = p0 ^ m2[a0^a1]
		}
		src, dst = src[64:], dst[64:]
	}
}

// chFFT2Ref applies x ^= t·y; y ^= x to rows (row+i, row+half+i), i < half.
func chFFT2Ref(s *chSlab, row, half int, t *chTwiddle) {
	for i := row; i < row+half; i++ {
		x, y := s.row(i), s.row(i+half)
		switch {
		case t.zero():
			sliceXorGo(x, y, nil)
		case t.sub:
			chButterflySub(x, y, &chMul8[t.k0], false)
		default:
			chMulAddRef(x, y, t)
			sliceXorGo(x, y, nil)
		}
	}
}

// chIFFT2Ref applies y ^= x; x ^= t·y to rows (row+i, row+half+i), i < half.
func chIFFT2Ref(s *chSlab, row, half int, t *chTwiddle) {
	for i := row; i < row+half; i++ {
		x, y := s.row(i), s.row(i+half)
		switch {
		case t.zero():
			sliceXorGo(x, y, nil)
		case t.sub:
			chButterflySub(x, y, &chMul8[t.k0], true)
		default:
			sliceXorGo(x, y, nil)
			chMulAddRef(x, y, t)
		}
	}
}

// chButterflySub is a radix-2 butterfly with the subfield twiddle table m, which most stages
// use, in one pass over eight bytes at a time.
func chButterflySub(x, y []byte, m *[256]byte, inverse bool) {
	for j := 0; j < len(x); j += 8 {
		xv, yv := load64(x, j), load64(y, j)
		if inverse {
			yv ^= xv
		}
		xv ^= uint64(m[byte(yv)]) | uint64(m[byte(yv>>8)])<<8 | uint64(m[byte(yv>>16)])<<16 |
			uint64(m[byte(yv>>24)])<<24 | uint64(m[byte(yv>>32)])<<32 | uint64(m[byte(yv>>40)])<<40 |
			uint64(m[byte(yv>>48)])<<48 | uint64(m[yv>>56])<<56
		if !inverse {
			yv ^= xv
		}
		store64(x, xv, j)
		store64(y, yv, j)
	}
}

// chFFT4Ref fuses two FFT stages over rows r, r+q, r+2q, r+3q for r in [row, row+q):
// a joins (r, r+2q) and (r+q, r+3q); then b joins (r, r+q) and c joins (r+2q, r+3q).
func chFFT4Ref(s *chSlab, row, q int, a, b, c *chTwiddle) {
	chFFT2Ref(s, row, 2*q, a)
	chFFT2Ref(s, row, q, b)
	chFFT2Ref(s, row+2*q, q, c)
}

// chFFT8Ref fuses three FFT stages over eight regions of e rows, twiddles as chTwiddle tw7.
func chFFT8Ref(s *chSlab, row, e int, tw *[7]chTwiddle) {
	chFFT2Ref(s, row, 4*e, &tw[0])
	chFFT2Ref(s, row, 2*e, &tw[1])
	chFFT2Ref(s, row+4*e, 2*e, &tw[2])
	for i := range 4 {
		chFFT2Ref(s, row+2*i*e, e, &tw[3+i])
	}
}

// chIFFT8Ref is the inverse of chFFT8Ref.
func chIFFT8Ref(s *chSlab, row, e int, tw *[7]chTwiddle) {
	for i := range 4 {
		chIFFT2Ref(s, row+2*i*e, e, &tw[3+i])
	}
	chIFFT2Ref(s, row, 2*e, &tw[1])
	chIFFT2Ref(s, row+4*e, 2*e, &tw[2])
	chIFFT2Ref(s, row, 4*e, &tw[0])
}

// chIFFT4Ref is the inverse of chFFT4Ref.
func chIFFT4Ref(s *chSlab, row, q int, a, b, c *chTwiddle) {
	chIFFT2Ref(s, row, q, b)
	chIFFT2Ref(s, row+2*q, q, c)
	chIFFT2Ref(s, row, 2*q, a)
}
