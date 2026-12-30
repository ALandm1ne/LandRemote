#include "ayuv_avx2.h"

#if defined(_M_IX86) || defined(_M_X64) || defined(__i386__) || defined(__x86_64__)
#include <immintrin.h>

namespace landremote::decoder {
void convertAyuvAvx2(const AyuvReadView &view, uint8_t *rgba, const AyuvCoefficients &k)
{
    const auto bytes = _mm256_set1_epi32(255);
    const auto center = _mm256_set1_epi32(128);
    const auto asByte = [=](__m256i c) {
        c = _mm256_srai_epi32(c, 16);
        return _mm256_min_epi32(bytes, _mm256_max_epi32(_mm256_setzero_si256(), c));
    };
    for (uint32_t row = 0; row < view.height; ++row) {
        const auto *src = view.scan0 + std::ptrdiff_t(view.top + row) * view.pitch + 4 * view.left;
        auto *dst = rgba + row * view.width * 4;
        uint32_t x = 0;
        for (; x + 8 <= view.width; x += 8) {
            const auto p = _mm256_loadu_si256(reinterpret_cast<const __m256i *>(src + x * 4));
            const auto v = _mm256_sub_epi32(_mm256_and_si256(p, bytes), center);
            const auto u = _mm256_sub_epi32(_mm256_and_si256(_mm256_srli_epi32(p, 8), bytes), center);
            const auto y = _mm256_and_si256(_mm256_srli_epi32(p, 16), bytes);
            const auto l = _mm256_add_epi32(_mm256_mullo_epi32(y, _mm256_set1_epi32(k.ky)),
                                            _mm256_set1_epi32(k.bias));
            const auto r = asByte(_mm256_add_epi32(l, _mm256_mullo_epi32(v, _mm256_set1_epi32(k.krv))));
            const auto g = asByte(_mm256_sub_epi32(l, _mm256_add_epi32(
                _mm256_mullo_epi32(u, _mm256_set1_epi32(k.kgu)),
                _mm256_mullo_epi32(v, _mm256_set1_epi32(k.kgv)))));
            const auto b = asByte(_mm256_add_epi32(l, _mm256_mullo_epi32(u, _mm256_set1_epi32(k.kbu))));
            // Each lane holds one little-endian RGBA pixel throughout.
            const auto rg = _mm256_or_si256(r, _mm256_slli_epi32(g, 8));
            const auto ba = _mm256_or_si256(_mm256_slli_epi32(b, 16), _mm256_set1_epi32(-16777216));
            _mm256_storeu_si256(reinterpret_cast<__m256i *>(dst + x * 4), _mm256_or_si256(rg, ba));
        }
        if (x < view.width) convertAyuvRow(src + 4 * x, dst + 4 * x, view.width - x, k);
    }
}
} // namespace landremote::decoder
#endif
