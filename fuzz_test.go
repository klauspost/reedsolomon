package reedsolomon

import (
	"bytes"
	"errors"
	"math/rand/v2"
	"slices"
	"testing"
)

// FuzzEncoding runs one configuration with every instruction set level the CPU
// supports, plus a fuzzed set of disabled instruction sets, since the cumulative
// levels skip real combinations such as AVX2+GFNI without AVX-512. The first level
// is pure Go: every run must reproduce its parity and restore lost shards.
func FuzzEncoding(f *testing.F) {
	// PAR1 is left out: its matrix can be singular, so reconstruction may fail legitimately.
	codecs := [][]Option{
		nil,
		{WithCauchyMatrix()},
		{WithJerasureMatrix()},
		{WithFastOneParityMatrix()},
		{WithLeopardGF(true)},
		{WithLeopardGF16(true)},
		{WithCheetah(CheetahTowerLCH)},
	}
	ladder := isaLadder()

	const maxBytes, guard = 1 << 20, 64
	// Shard contents are slices of one random pool, and the buffers are reused: generating
	// and allocating them per input cost more than encoding small inputs. Every byte that
	// gets compared is rewritten first, so an earlier input cannot leak into a result.
	pool := make([]byte, 3*maxBytes)
	fillRandom(pool, 1)
	buf := make([]byte, maxBytes+65536*guard)
	parityBuf := make([]byte, 3*maxBytes)
	guardBytes := bytes.Repeat([]byte{0xa5}, guard)

	// data, parity, size, codec, isaMask, goroutines, minSplit, lost, seed
	f.Add(uint16(10), uint16(3), uint32(1000), uint8(0), uint8(0), uint8(0), uint16(0), uint16(3), int64(1))
	f.Add(uint16(4), uint16(1), uint32(63), uint8(3), uint8(0), uint8(0), uint16(0), uint16(1), int64(2))
	f.Add(uint16(17), uint16(3), uint32(129), uint8(1), uint8(0x08), uint8(4), uint16(64), uint16(2), int64(3))
	f.Add(uint16(8), uint16(4), uint32(20001), uint8(2), uint8(0x10), uint8(8), uint16(1024), uint16(4), int64(4))
	f.Add(uint16(40), uint16(20), uint32(500), uint8(0), uint8(0x20), uint8(1), uint16(0), uint16(20), int64(5))
	f.Add(uint16(100), uint16(28), uint32(192), uint8(4), uint8(0), uint8(0), uint16(0), uint16(28), int64(6))
	f.Add(uint16(300), uint16(50), uint32(64), uint8(5), uint8(0x08), uint8(0), uint16(0), uint16(40), int64(7))
	f.Add(uint16(50), uint16(20), uint32(320), uint8(6), uint8(0), uint8(16), uint16(64), uint16(20), int64(8))
	f.Add(uint16(1000), uint16(200), uint32(64), uint8(6), uint8(0x04), uint8(0), uint16(0), uint16(150), int64(9))
	f.Add(uint16(5), uint16(0), uint32(100), uint8(0), uint8(0), uint8(0), uint16(0), uint16(1), int64(10))
	f.Add(uint16(3), uint16(2), uint32(50), uint8(1), uint8(0), uint8(0), uint16(0), uint16(3), int64(11))

	f.Fuzz(func(t *testing.T, data, parity uint16, size uint32, codec, isaMask, goroutines uint8, minSplit, lost uint16, seed int64) {
		d, p := int(data), int(parity)
		total := d + p
		if size == 0 || uint64(size)*uint64(total) > maxBytes {
			return
		}

		var mixed []Option
		for i, o := range isaSets {
			if isaMask>>i&1 != 0 {
				mixed = append(mixed, o)
			}
		}
		type run struct {
			enc  Encoder
			name string
		}
		var runs []run
		for _, isa := range append(slices.Clone(ladder), mixed) {
			opts := slices.Concat(codecs[int(codec)%len(codecs)],
				[]Option{WithMaxGoroutines(int(goroutines)), WithMinSplitSize(int(minSplit))},
				isa, isaOptions())
			o := defaultOptions
			for _, fn := range opts {
				fn(&o)
			}
			name := o.cpuOptions()
			// SSE2 alone only moves XOR to SSE2, which the SSSE3 level does as well, and
			// multiplies in Go: as slow as the pure Go run, and it covers nothing new.
			if name == "SSE2" && defaultOptions.useSSSE3 && !*noSSSE3 ||
				slices.ContainsFunc(runs, func(r run) bool { return r.name == name }) {
				continue
			}
			// New spends O(d³) building the classic matrix in Go, regardless of the CPU options,
			// and reads the matrix options nowhere else: later runs take the first run's matrix.
			if len(runs) > 0 {
				if rs, ok := runs[0].enc.(*reedSolomon); ok && p > 0 {
					opts = append(opts, WithCustomMatrix(rs.m[d:]))
				}
			}
			enc, err := New(d, p, opts...)
			if err != nil {
				if len(runs) == 0 {
					return
				}
				t.Fatalf("%s: New failed only with SIMD: %v", name, err)
			}
			runs = append(runs, run{enc, name})
		}

		mult := runs[0].enc.(Extensions).ShardSizeMultiple()
		sz := (int(size) + mult - 1) / mult * mult
		if total*sz > maxBytes {
			return
		}
		rng := rand.New(rand.NewPCG(uint64(seed), 0))
		// The data shards, followed by their replacements for Update.
		src := pool[rng.IntN(maxBytes):]
		want := make([][]byte, total)
		for i := range want {
			if i < d {
				want[i] = src[i*sz:][:sz:sz]
			} else {
				want[i] = parityBuf[(i-d)*sz:][:sz:sz]
			}
		}
		erase := rng.Perm(total)[:min(int(lost)%(p+2), total)]
		flipShard, flipPos := rng.IntN(total), rng.IntN(sz)
		// Update rejects a call where every new data shard is missing.
		changed := rng.IntN(d)
		newData := make([][]byte, d)
		for i := range newData {
			if i == changed || rng.IntN(2) == 0 {
				newData[i] = src[(d+i)*sz:][:sz:sz]
			}
		}
		// reference returns the pure Go encoding of data, with parity in region of parityBuf.
		reference := func(region int, data [][]byte) [][]byte {
			for i := range p {
				data = append(data, parityBuf[region*maxBytes+i*sz:][:sz:sz])
			}
			if err := runs[0].enc.Encode(data); err != nil {
				t.Fatal(err)
			}
			return data
		}
		var wantIdx, wantUpd [][]byte

		shards := make([][]byte, total)
		for r, run := range runs {
			for i := range shards {
				off := i * (sz + guard)
				shards[i] = buf[off : off+sz : off+sz]
				copy(buf[off+sz:], guardBytes)
				if i < d {
					copy(shards[i], want[i])
				} else {
					clear(shards[i])
				}
			}
			same := func(op string, got, exp [][]byte) {
				t.Helper()
				for i := range exp {
					if !bytes.Equal(got[i], exp[i]) {
						t.Fatalf("%s: %s: shard %d differs from pure Go", run.name, op, i)
					}
				}
			}

			if err := run.enc.Encode(shards); err != nil {
				t.Fatalf("%s: Encode: %v", run.name, err)
			}
			if r == 0 {
				for i := d; i < total; i++ {
					copy(want[i], shards[i])
				}
			}
			same("Encode", shards, want)

			if ok, err := run.enc.Verify(shards); !ok || err != nil {
				t.Fatalf("%s: Verify: %v, %v", run.name, ok, err)
			}
			if p > 0 {
				shards[flipShard][flipPos] ^= 1
				if ok, err := run.enc.Verify(shards); ok || err != nil {
					t.Fatalf("%s: Verify of a corrupted shard: %v, %v", run.name, ok, err)
				}
				shards[flipShard][flipPos] ^= 1
			}

			for _, i := range erase {
				shards[i] = shards[i][:0]
			}
			switch err := run.enc.ReconstructData(shards); {
			case len(erase) == total:
				if !errors.Is(err, ErrTooFewShards) && !errors.Is(err, ErrShardNoData) {
					t.Fatalf("%s: ReconstructData with every shard lost: %v", run.name, err)
				}
			case len(erase) > p:
				if !errors.Is(err, ErrTooFewShards) {
					t.Fatalf("%s: ReconstructData with %d lost and %d parity: %v", run.name, len(erase), p, err)
				}
			case err != nil:
				t.Fatalf("%s: ReconstructData: %v", run.name, err)
			default:
				same("ReconstructData", shards[:d], want[:d])
				if err := run.enc.Reconstruct(shards); err != nil {
					t.Fatalf("%s: Reconstruct: %v", run.name, err)
				}
				same("Reconstruct", shards, want)
			}
			for _, i := range erase {
				shards[i] = append(shards[i][:0], want[i]...)
			}

			// EncodeIdx adds one data shard's share to the parity. The code is linear, so adding it
			// to complete parity cancels it, leaving the parity of the data with that shard zeroed.
			// One call instead of d also keeps the slow runs and Cheetah's O(d·p) EncodeIdx cheap.
			switch err := run.enc.EncodeIdx(shards[changed], changed, shards[d:]); {
			case errors.Is(err, ErrNotSupported):
			case err != nil:
				t.Fatalf("%s: EncodeIdx: %v", run.name, err)
			default:
				if wantIdx == nil {
					data := slices.Clone(want[:d])
					data[changed] = make([]byte, sz)
					wantIdx = reference(1, data)
				}
				same("EncodeIdx", shards[d:], wantIdx[d:])
				for i := d; i < total; i++ {
					copy(shards[i], want[i])
				}
			}

			// Last: the classic codec overwrites the old data shards with old^new.
			switch err := run.enc.Update(shards, newData); {
			case errors.Is(err, ErrNotSupported):
			case err != nil:
				t.Fatalf("%s: Update: %v", run.name, err)
			default:
				if wantUpd == nil {
					data := slices.Clone(want[:d])
					for i, nd := range newData {
						if nd != nil {
							data[i] = nd
						}
					}
					wantUpd = reference(2, data)
				}
				same("Update", shards[d:], wantUpd[d:])
			}

			for i := range total {
				if !bytes.Equal(buf[i*(sz+guard)+sz:][:guard], guardBytes) {
					t.Fatalf("%s: wrote past the end of shard %d", run.name, i)
				}
			}
		}
	})
}
