#pragma once
#include <stdint.h>

typedef enum LRColorMatrix {
    LR_COLOR_MATRIX_UNKNOWN = 0, LR_COLOR_MATRIX_BT709 = 1,
    LR_COLOR_MATRIX_BT601 = 2, LR_COLOR_MATRIX_BT2020 = 3, LR_COLOR_MATRIX_RGB = 4
} LRColorMatrix;
typedef enum LRColorRange {
    LR_COLOR_RANGE_UNKNOWN = 0, LR_COLOR_RANGE_LIMITED = 1, LR_COLOR_RANGE_FULL = 2
} LRColorRange;

#ifdef __cplusplus
#include <cstddef>

namespace landremote::decoder {
inline constexpr uint32_t kMaxAyuvBytes = 64u << 20;
inline constexpr uint32_t kMaxAyuvPitch = 65536;

struct AyuvLayout {
    int codedW, codedH, pitch, apX, apY, width, height;
    LRColorMatrix matrix;
    LRColorRange range;
};

// Borrowed for the duration of a synchronous read. scan0 is coded row zero,
// even with a negative pitch. The aperture is relative to that coded image.
struct AyuvReadView {
    const uint8_t *scan0 = nullptr;
    int32_t pitch = 0;
    uint32_t codedWidth = 0, codedHeight = 0;
    uint32_t left = 0, top = 0, width = 0, height = 0;
    LRColorMatrix matrix = LR_COLOR_MATRIX_UNKNOWN;
    LRColorRange range = LR_COLOR_RANGE_UNKNOWN;
};
using AyuvReadFn = int32_t (*)(void *, const AyuvReadView &);
using AyuvConvertFn = void (*)(const AyuvReadView &, uint8_t *rgba);

inline bool validAyuvLayout(const AyuvLayout &l, uint32_t maxWidth = 3840, uint32_t maxHeight = 2160)
{
    if (maxWidth > 3840) maxWidth = 3840;
    if (maxHeight > 2160) maxHeight = 2160;
    if (l.codedW <= 0 || l.codedH <= 0 || l.codedW > 4096 || l.codedH > 2304 ||
        uint32_t(l.codedW) > maxWidth + 256 || uint32_t(l.codedH) > maxHeight + 256 ||
        l.apX < 0 || l.apY < 0 || l.width <= 0 || l.height <= 0 ||
        l.width > l.codedW - l.apX || l.height > l.codedH - l.apY ||
        uint32_t(l.width) > maxWidth || uint32_t(l.height) > maxHeight ||
        l.matrix < LR_COLOR_MATRIX_UNKNOWN || l.matrix > LR_COLOR_MATRIX_BT2020 ||
        l.range < LR_COLOR_RANGE_UNKNOWN || l.range > LR_COLOR_RANGE_FULL)
        return false;
    const int64_t stride = l.pitch < 0 ? -int64_t(l.pitch) : l.pitch;
    return stride >= 4 * l.codedW && stride <= kMaxAyuvPitch &&
           stride * (l.codedH - 1) + 4 * l.codedW <= kMaxAyuvBytes;
}

// Only for views whose underlying storage has already been checked at lock.
inline bool validAyuvView(const AyuvReadView &v)
{
    return v.scan0 && v.codedWidth <= 4096 && v.codedHeight <= 2304 &&
           v.left < v.codedWidth && v.top < v.codedHeight &&
           v.width <= v.codedWidth && v.height <= v.codedHeight &&
           validAyuvLayout({int(v.codedWidth), int(v.codedHeight), v.pitch, int(v.left), int(v.top),
                            int(v.width), int(v.height), v.matrix, v.range});
}

inline bool makeAyuvReadView(const AyuvLayout &layout, const uint8_t *scan0, int32_t pitch,
                             const uint8_t *start, uint64_t length, AyuvReadView &out)
{
    out = {};
    auto actual = layout;
    actual.pitch = pitch;
    if (!validAyuvLayout(layout) || !validAyuvLayout(actual) ||
        !start || !scan0 || !length || length > kMaxAyuvBytes)
        return false;
    // Don't form pointers outside the allocation, even transiently. The
    // checked length bounds both the address delta and its signed conversion.
    const auto base = uintptr_t(start), first = uintptr_t(scan0);
    if (base > UINTPTR_MAX - (length - 1) || first < base || first - base >= length)
        return false;
    const int64_t offset = int64_t(first - base);
    const int64_t last = offset + int64_t(layout.codedH - 1) * pitch;
    const int64_t high = (pitch < 0 ? offset : last) + 4 * layout.codedW;
    if (last < 0 || high > int64_t(length)) return false;
    out = {scan0, pitch, uint32_t(layout.codedW), uint32_t(layout.codedH),
           uint32_t(layout.apX), uint32_t(layout.apY), uint32_t(layout.width), uint32_t(layout.height),
           layout.matrix, layout.range};
    return true;
}

struct AyuvCoefficients {
    int32_t ky, krv, kgu, kgv, kbu, bias;
};

// Q16 coefficients shared by the CPU implementations and shader constants.
// Unspecified metadata follows the existing BT.709 limited default.
inline constexpr AyuvCoefficients ayuvCoefficients(LRColorMatrix matrix, LRColorRange range)
{
    constexpr int32_t limited = 32768 - 16 * 76309;
    constexpr AyuvCoefficients table[2][3] = {
        {{76309, 117489, 13975, 34925, 138438, limited},
         {76309, 104597, 25675, 53279, 132201, limited},
         {76309, 110014, 12277, 42626, 140363, limited}},
        {{65536, 103206, 12276, 30679, 121609, 32768},
         {65536,  91881, 22553, 46802, 116130, 32768},
         {65536,  96639, 10784, 37444, 123299, 32768}}
    };
    const int index = matrix == LR_COLOR_MATRIX_BT601 ? 1 : matrix == LR_COLOR_MATRIX_BT2020 ? 2 : 0;
    return table[range == LR_COLOR_RANGE_FULL][index];
}

// TU-local so an out-of-line AVX2 tail can never replace baseline code at link time.
static inline void convertAyuvRow(const uint8_t *src, uint8_t *dst, uint32_t pixels, const AyuvCoefficients &k)
{
    const auto clip = [](int32_t value) { return uint8_t(value < 0 ? 0 : value > 255 ? 255 : value); };
    for (uint32_t i = 0; i < pixels * 4; i += 4) {
        // Little-endian MFVideoFormat_AYUV stores V, U, Y, A.
        const int32_t v = src[i] - 128, u = src[i + 1] - 128;
        const int32_t l = src[i + 2] * k.ky + k.bias;
        dst[i]     = clip((l + v * k.krv) >> 16);
        dst[i + 1] = clip((l - u * k.kgu - v * k.kgv) >> 16);
        dst[i + 2] = clip((l + u * k.kbu) >> 16);
        dst[i + 3] = 255;
    }
}

// All converters require a validated read view and width * height * 4 writable bytes.
inline void convertAyuvScalar(const AyuvReadView &v, uint8_t *rgba)
{
    const auto k = ayuvCoefficients(v.matrix, v.range);
    for (uint32_t y = 0; y < v.height; ++y) {
        const auto *src = v.scan0 + std::ptrdiff_t(v.top + y) * v.pitch + 4 * v.left;
        convertAyuvRow(src, rgba + y * v.width * 4, v.width, k);
    }
}
} // namespace landremote::decoder
#endif
