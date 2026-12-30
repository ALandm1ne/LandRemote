#include "ayuv_contract.h"
#include <cstdio>

using namespace landremote::decoder;

#define REQUIRE(condition) do { if (!(condition)) { \
    std::fprintf(stderr, "line %d: %s\n", __LINE__, #condition); return 1; \
} } while (false)

int main()
{
    constexpr AyuvLayout layout{5, 3, 24, 1, 1, 3, 2, LR_COLOR_MATRIX_BT709, LR_COLOR_RANGE_LIMITED};
    // The last row ends at the exact boundary, with no final padding.
    uint8_t pixels[68]{};
    AyuvReadView view;
    REQUIRE(validAyuvLayout(layout, 3, 2));
    REQUIRE(!validAyuvLayout(layout, 2, 2));
    REQUIRE(!validAyuvLayout(layout, 3, 1));
    REQUIRE(makeAyuvReadView(layout, pixels, 24, pixels, sizeof pixels, view));
    REQUIRE(view.scan0 == pixels && view.pitch == 24 && view.left == 1 && view.top == 1);
    REQUIRE(view.width == 3 && view.height == 2 && validAyuvView(view));
    REQUIRE(makeAyuvReadView(layout, pixels + 48, -24, pixels, sizeof pixels, view));
    REQUIRE(view.scan0 == pixels + 48 && view.pitch == -24 && validAyuvView(view));
    REQUIRE(!makeAyuvReadView(layout, pixels + 48, -24, pixels, 67, view));
    REQUIRE(!view.scan0);
    REQUIRE(!makeAyuvReadView(layout, pixels, 24, pixels, 67, view));
    REQUIRE(!makeAyuvReadView(layout, pixels + 47, -24, pixels, 68, view));
    REQUIRE(!makeAyuvReadView(layout, pixels, 20, pixels + 1, 67, view));
    REQUIRE(!makeAyuvReadView(layout, pixels, 20, pixels, kMaxAyuvBytes + 1, view));
    REQUIRE(!makeAyuvReadView(layout, nullptr, 24, pixels, 68, view));
    REQUIRE(!makeAyuvReadView(layout, pixels, 24, nullptr, 68, view));
    const auto *high = reinterpret_cast<const uint8_t *>(UINTPTR_MAX - 15);
    REQUIRE(!makeAyuvReadView(layout, high, 24, high, 68, view));
    REQUIRE(makeAyuvReadView(layout, pixels, 20, pixels, 60, view));
    REQUIRE(view.pitch == 20);
    constexpr int invalidPitches[] = {0, 19, -19, 65537, -65537, INT32_MIN, INT32_MAX};
    for (auto p : invalidPitches)
        REQUIRE(!makeAyuvReadView(layout, pixels, p, pixels, 68, view));
    auto single = layout;
    single.codedH = single.height = 1;
    single.apY = 0;
    REQUIRE(makeAyuvReadView(single, pixels, -65536, pixels, 20, view));
    REQUIRE(!makeAyuvReadView(single, pixels, -65536, pixels, 19, view));
    auto bad = layout;
    bad.apX = INT32_MAX;
    REQUIRE(!validAyuvLayout(bad));
    bad = layout;
    bad.apY = -1;
    REQUIRE(!validAyuvLayout(bad));
    bad = layout;
    bad.width = 5;
    REQUIRE(!validAyuvLayout(bad));
    bad = layout;
    bad.matrix = LR_COLOR_MATRIX_RGB;
    REQUIRE(!validAyuvLayout(bad));
    bad = layout;
    bad.codedW = 3840 + 1;
    bad.pitch = 65536;
    REQUIRE(!validAyuvLayout(bad, 1920, 1080));
    bad.codedW = 4096;
    bad.codedH = 1024;
    REQUIRE(validAyuvLayout(bad));
    ++bad.codedH;
    REQUIRE(!validAyuvLayout(bad));
    bad.pitch = 4096 * 4;
    bad.codedH = 2304;
    bad.width = 3840;
    bad.height = 2160;
    REQUIRE(validAyuvLayout(bad));
    ++bad.height;
    REQUIRE(!validAyuvLayout(bad, UINT32_MAX, UINT32_MAX));
    return 0;
}
