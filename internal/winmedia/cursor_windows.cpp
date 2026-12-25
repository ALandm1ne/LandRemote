//go:build windows && cgo

#include "viewer_cursor.hpp"

extern "C" int lr_cursor_info(uintptr_t *handle, int *visible) {
    CURSORINFO info{sizeof info};
    if (!GetCursorInfo(&info))
        return 0;
    *handle = reinterpret_cast<uintptr_t>(info.hCursor);
    *visible = info.hCursor && (info.flags & 3) == CURSOR_SHOWING;
    return 1;
}
extern "C" int lr_cursor_system(uintptr_t handle) {
    for (int i = 1; i <= 16; i++)
        if (reinterpret_cast<HCURSOR>(handle) == systemCursor(i))
            return i;
    return 0;
}
namespace {
struct CursorDC {
    HDC dc = CreateCompatibleDC(nullptr);
    ~CursorDC() {
        if (dc)
            DeleteDC(dc);
    }
};
// Render the AND/XOR or alpha icon over two known backgrounds. The difference
// is 255-alpha for ordinary source-over pixels and negative for XOR/invert.
bool drawOn(HCURSOR cursor, int w, int h, uint8_t bg, std::vector<uint8_t> &out) {
    CursorDC dc;
    if (!dc.dc)
        return false;
    void *bits = nullptr;
    CursorBitmap dib{cursorDIB(w, h, &bits)};
    if (!dib.value)
        return false;
    auto old = SelectObject(dc.dc, dib.value);
    if (!old || old == HGDI_ERROR)
        return false;
    size_t n = size_t(w * h * 4);
    memset(bits, bg, n);
    bool ok = DrawIconEx(dc.dc, 0, 0, cursor, w, h, 0, nullptr, DI_NORMAL);
    GdiFlush();
    if (ok)
        out.assign(static_cast<uint8_t *>(bits), static_cast<uint8_t *>(bits) + n);
    SelectObject(dc.dc, old);
    return ok;
}
} // namespace
extern "C" int lr_cursor_pixels(uintptr_t handle, uint8_t *rgba, size_t capacity, int *w, int *h, int *x,
                                int *y) {
    HCURSOR cur = reinterpret_cast<HCURSOR>(handle);
    ICONINFO icon{};
    if (!cur || !GetIconInfo(cur, &icon))
        return 0;
    CursorBitmap mask{icon.hbmMask}, color{icon.hbmColor};
    BITMAP bm{};
    if (!GetObjectW(color.value ? color.value : mask.value, sizeof bm, &bm))
        return 0;
    int width = bm.bmWidth, height = color.value ? bm.bmHeight : bm.bmHeight / 2;
    if (width < 1 || height < 1)
        return 0;
    int extent = std::max({128, width, height});
    *w = std::max(1, int(int64_t(width) * 128 / extent));
    *h = std::max(1, int(int64_t(height) * 128 / extent));
    *x = int(std::min<uint64_t>(*w - 1, uint64_t(icon.xHotspot) * (*w) / width));
    *y = int(std::min<uint64_t>(*h - 1, uint64_t(icon.yHotspot) * (*h) / height));
    int n = *w * *h;
    if (!rgba || capacity < size_t(n) * 4)
        return 0;
    std::vector<uint8_t> dark, light, invert(n);
    if (!drawOn(cur, *w, *h, 0, dark) || !drawOn(cur, *w, *h, 255, light))
        return 0;
    for (int i = 0; i < n; i++) {
        int j = 4 * i;
        int delta = int(light[j]) - dark[j];
        invert[i] = delta < 0;
        int a = 255 - std::clamp(delta, 0, 255);
        rgba[j + 3] = a;
        for (int c = 0; c < 3; c++)
            rgba[j + c] = invert[i] ? 255 : a ? std::min(255, (dark[j + 2 - c] * 255 + a / 2) / a) : 0;
    }
    // RGBA cannot invert the viewer's background. Outline the white invert
    // stroke in transparent neighbours only; do not alter real alpha art.
    for (int i = 0; i < n; i++)
        if (invert[i]) {
            int col = i % *w, row = i / *w;
            for (POINT d : {POINT{-1, 0}, {1, 0}, {0, -1}, {0, 1}}) {
                int cx = col + d.x, cy = row + d.y;
                if (cx >= 0 && cx < *w && cy >= 0 && cy < *h) {
                    auto p = rgba + 4 * (cy * *w + cx);
                    if (!p[3]) {
                        p[0] = p[1] = p[2] = 0;
                        p[3] = 255;
                    }
                }
            }
        }
    return 1;
}
