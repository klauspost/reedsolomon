// Golden-vector generator for the cheetah codec tests (cheetah_test.go).
//
// Encodes deterministic data with catid/cheetah's explicit CHEETAH_ENGINE_TOWER_LCH engine
// and prints an FNV-1a-64 digest of the parity shards for every case. Every ISA backend the
// build supports must produce the same digest.
//
// Build against cheetah e70bb5d5b989eddc2833a723b8f2aa3ac6fef21c, e.g. the scalar-only build
// (CHEETAH_BASELINE_SOURCES in CMakeLists.txt):
//
//	g++ -std=c++20 -O2 -march=x86-64 -I$CHEETAH/include -I$CHEETAH/src/internal testdata/cheetah_vectors.cpp \
//	    $CHEETAH/src/cheetah_cpu.cpp $CHEETAH/src/cheetah.cpp $CHEETAH/src/internal/core/topology.cpp \
//	    $CHEETAH/src/internal/regime2b/regime2b_tower_lch32.cpp \
//	    $CHEETAH/src/internal/portable/portable_codecs.cpp $CHEETAH/src/internal/portable/kernels_scalar.cpp \
//	    $CHEETAH/src/internal/shard_ec/shard_ec.cpp $CHEETAH/src/internal/shard_ec/parity_update.cpp \
//	    $CHEETAH/src/internal/shard_ec/parity_update_cantor_gf16.cpp
//
// -march=x86-64 matters with compilers that enable SSE3 by default: cheetah_cpu.cpp refuses
// to build above the baseline.
//
// Commits up to and including v2.1.0 (99383d013ca974aad82ab524697254e96ca796ac) use GF(2^8)
// 0x11B and give different digests; fc74131c00a6c90eabdd348fbe42d65f97b39aab switched to 0x11D.
//
// Add -DCHEETAH_HAS_X86_SIMD=1 -DCHEETAH_HAS_AVX512_GFNI=1 and the x86 sources from
// CMakeLists.txt (with their per-file flags) to also cross-check the SIMD engines.

#include <cstdint>
#include <cstdio>
#include <cstdlib>
#include <cstring>
#include <vector>

#include "cheetah.h"

namespace {

struct Case {
    uint32_t k, r;
    size_t s;
};

// Must match the cases in cheetah_test.go.
const Case kCases[] = {
    {1, 1, 64},          {2, 1, 128},        {2, 2, 64},         {1, 5, 64},
    {8, 2, 256},         {10, 4, 4096},      {12, 3, 4160},      {4, 10, 1024},
    {16, 16, 128},       {200, 56, 640},     {255, 1, 64},       {256, 64, 1024},
    {300, 212, 256},     {64, 256, 512},     {50, 300, 4160},    {1000, 300, 192},
    {100, 1000, 128},    {500, 300, 8192},   {1024, 1024, 256},  {2945, 129, 4096},
    {3072, 1024, 64},    {1, 65535, 64},     {65535, 1, 64},     {32768, 32768, 64},
    {40000, 25536, 64},  {20000, 45536, 64}, {32769, 32767, 64}, {20000, 40000, 64},
    {40000, 20000, 128}, {61441, 4090, 64},  {4090, 61442, 64},  {4090, 61446, 64},
    {65030, 500, 64},    {65200, 300, 128},  {300, 65200, 64},
};

// xorshift64, seeded from the case. cheetah_test.go reimplements it.
uint64_t seed_for(const Case& c) {
    return 0x9E3779B97F4A7C15ull ^ (uint64_t(c.k) << 32) ^ (uint64_t(c.r) << 16) ^ uint64_t(c.s);
}

uint64_t next(uint64_t& x) {
    x ^= x << 13;
    x ^= x >> 7;
    x ^= x << 17;
    return x;
}

uint64_t fnv1a(uint64_t h, const uint8_t* p, size_t n) {
    for (size_t i = 0; i < n; i++) {
        h ^= p[i];
        h *= 0x100000001B3ull;
    }
    return h;
}

// Returns false if the ISA is unavailable in this build or on this CPU.
bool digest(const Case& c, CheetahCpuIsa isa, uint64_t& out) {
    CheetahOptions opts = cheetah_options_default();
    opts.engine = CHEETAH_ENGINE_TOWER_LCH;
    opts.num_threads = 1;
    opts.cpu_isa = isa;
    CheetahPlan* plan = nullptr;
    if (cheetah_plan_create(c.k, c.r, c.s, &opts, &plan) != CHEETAH_SUCCESS) {
        return false;
    }
    uint8_t* data = static_cast<uint8_t*>(cheetah_alloc_aligned(size_t(c.k) * c.s));
    uint8_t* par = static_cast<uint8_t*>(cheetah_alloc_aligned(size_t(c.r) * c.s));
    const size_t wsb = cheetah_plan_workspace_bytes(plan, c.s);
    void* ws = wsb ? cheetah_alloc_aligned(wsb) : nullptr;
    uint64_t x = seed_for(c);
    for (size_t i = 0; i < size_t(c.k) * c.s; i += 8) {
        const uint64_t v = next(x);
        std::memcpy(data + i, &v, 8);  // little-endian hosts only
    }
    std::vector<const void*> in(c.k);
    std::vector<void*> outp(c.r);
    for (uint32_t i = 0; i < c.k; i++) in[i] = data + size_t(i) * c.s;
    for (uint32_t i = 0; i < c.r; i++) outp[i] = par + size_t(i) * c.s;
    const CheetahResult res = cheetah_plan_encode(plan, c.s, in.data(), outp.data(), ws, wsb);
    if (res != CHEETAH_SUCCESS) {
        std::fprintf(stderr, "encode %u+%u/%zu failed: %s\n", c.k, c.r, c.s, cheetah_result_string(res));
        std::exit(1);
    }
    out = fnv1a(0xCBF29CE484222325ull, par, size_t(c.r) * c.s);
    cheetah_free_aligned(ws);
    cheetah_free_aligned(par);
    cheetah_free_aligned(data);
    cheetah_plan_destroy(plan);
    return true;
}

}  // namespace

int main() {
    if (cheetah_init() != CHEETAH_SUCCESS) {
        std::fprintf(stderr, "cheetah_init failed\n");
        return 1;
    }
    const CheetahCpuIsa isas[] = {CHEETAH_ISA_SSSE3, CHEETAH_ISA_AVX2, CHEETAH_ISA_AVX2_GFNI, CHEETAH_ISA_AVX512_GFNI,
                                  CHEETAH_ISA_AVX512, CHEETAH_ISA_NEON};
    for (const Case& c : kCases) {
        uint64_t ref = 0;
        if (!digest(c, CHEETAH_ISA_SCALAR, ref)) {
            std::fprintf(stderr, "scalar plan %u+%u failed\n", c.k, c.r);
            return 1;
        }
        int checked = 1;
        for (CheetahCpuIsa isa : isas) {
            uint64_t h = 0;
            if (!digest(c, isa, h)) continue;
            checked++;
            if (h != ref) {
                std::fprintf(stderr, "%u+%u/%zu: %s digest %016llx != scalar %016llx\n", c.k, c.r, c.s,
                             cheetah_isa_name(isa), (unsigned long long)h, (unsigned long long)ref);
                return 1;
            }
        }
        std::printf("\t{%u, %u, %zu, 0x%016llx}, // %d ISA(s)\n", c.k, c.r, c.s, (unsigned long long)ref, checked);
    }
    return 0;
}
