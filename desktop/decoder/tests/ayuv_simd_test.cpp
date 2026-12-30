#include "ayuv_avx2.h"
#include <windows.h>
#include <algorithm>
#include <cstdio>
#include <random>
#include <vector>

using namespace landremote::decoder;

static bool check(const uint8_t *base, int pitch, uint32_t length, int width, int height, int left, int top)
{
    const int codedH = height + top;
    AyuvLayout layout{width + left, codedH, pitch, left, top, width, height,
                      LR_COLOR_MATRIX_UNKNOWN, LR_COLOR_RANGE_UNKNOWN};
    const auto *scan0 = pitch < 0 ? base - (codedH - 1) * pitch : base;
    const size_t bytes = size_t(width) * height * 4;
    std::vector<uint8_t> ref(bytes + 2, 0x5a), got(bytes + 2);
    for (auto matrix : {LR_COLOR_MATRIX_BT601, LR_COLOR_MATRIX_BT709, LR_COLOR_MATRIX_BT2020}) {
        for (auto range : {LR_COLOR_RANGE_LIMITED, LR_COLOR_RANGE_FULL}) {
            layout.matrix = matrix;
            layout.range = range;
            AyuvReadView view;
            if (!makeAyuvReadView(layout, scan0, pitch, base, length, view)) return false;
            convertAyuvScalar(view, ref.data() + 1);
            std::fill(got.begin(), got.end(), 0x5a);
            convertAyuvDispatched(view, got.data() + 1);
            if (got != ref || got.front() != 0x5a || got.back() != 0x5a) return false;
            for (size_t i = 4; i <= bytes; i += 4)
                if (got[i] != 255) return false;
        }
    }
    return true;
}

int main()
{
    std::printf("AYUV dispatch: %s\n", ayuvAvx2Available() ? "AVX2" : "scalar");
    // Sweep every 8-bit V/U/Y combination in six color spaces. Keep the
    // footprint small by checking one 256x256 chroma plane at a time.
    std::vector<uint8_t> plane(256 * 256 * 4);
    for (unsigned y = 0; y < 256; ++y) {
        for (unsigned i = 0; i < 65536; ++i) {
            plane[4 * i] = uint8_t(i);
            plane[4 * i + 1] = uint8_t(i >> 8);
            plane[4 * i + 2] = uint8_t(y);
        }
        if (!check(plane.data(), 1024, uint32_t(plane.size()), 256, 256, 0, 0)) {
            std::fprintf(stderr, "mismatch Y=%u\n", y);
            return 1;
        }
    }
    std::mt19937 rng(0x444);
    for (int w : {1, 2, 3, 7, 8, 9, 15, 16, 17, 31, 33, 127, 255, 1919, 2560, 3839}) {
        constexpr int h = 7, top = 1, left = 1;
        const int stride = 4 * (w + left) + 13;
        const uint32_t length = stride * (h + top) - 13;
        std::vector<uint8_t> pixels(length + 1);
        for (auto &v : pixels) v = uint8_t(rng());
        for (int pitch : {stride, -stride}) {
            if (!check(pixels.data() + 1, pitch, length, w, h, left, top)) {
                std::fprintf(stderr, "mismatch width=%d pitch=%d\n", w, pitch);
                return 1;
            }
        }
    }
    // RT-T23. Any speculative vector read past a tight tail hits PAGE_NOACCESS.
    SYSTEM_INFO sys{};
    GetSystemInfo(&sys);
    auto *page = static_cast<uint8_t *>(VirtualAlloc(nullptr, 2 * sys.dwPageSize, MEM_RESERVE, PAGE_NOACCESS));
    if (!page || !VirtualAlloc(page, sys.dwPageSize, MEM_COMMIT, PAGE_READWRITE)) return 1;
    for (int w = 1; w <= 32; ++w) {
        auto *src = page + sys.dwPageSize - 4 * w;
        for (int i = 0; i < 4 * w; ++i) src[i] = uint8_t(rng());
        if (!check(src, -w * 4, w * 4, w, 1, 0, 0)) return 1;
    }
    VirtualFree(page, 0, MEM_RELEASE);
    return 0;
}
