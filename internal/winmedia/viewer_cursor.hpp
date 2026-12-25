#pragma once
#include "common.hpp"
#include <algorithm>
#include <array>
#include <vector>

// Wire ordinals, in internal/input order. LoadCursor returns borrowed handles.
inline HCURSOR systemCursor(unsigned id) {
    static constexpr WORD resources[] = {0,     32512, 32513, 32514, 32515, 32516, 32642, 32643, 32644,
                                         32645, 32646, 32648, 32649, 32650, 32651, 32671, 32672};
    return id && id < std::size(resources) ? LoadCursorW(nullptr, MAKEINTRESOURCEW(resources[id])) : nullptr;
}
struct CursorBitmap {
    HBITMAP value = nullptr;
    ~CursorBitmap() {
        if (value)
            DeleteObject(value);
    }
};
inline HBITMAP cursorDIB(int w, int h, void **bits) {
    BITMAPINFO info{};
    auto &b = info.bmiHeader;
    b.biSize = sizeof b;
    b.biWidth = w;
    b.biHeight = -h;
    b.biPlanes = 1;
    b.biBitCount = 32;
    b.biCompression = BI_RGB;
    return CreateDIBSection(nullptr, &info, DIB_RGB_COLORS, bits, nullptr, 0);
}
inline bool validPixels(int w, int h, int x, int y, size_t n) {
    return w >= 1 && w <= 128 && h >= 1 && h <= 128 && x >= 0 && x < w && y >= 0 && y < h &&
           n == size_t(w * h * 4);
}
inline HCURSOR makeCursor(const uint8_t *rgba, size_t n, int w, int h, int x, int y) {
    if (!rgba || !validPixels(w, h, x, y, n))
        return nullptr;
    void *bits = nullptr;
    CursorBitmap color{cursorDIB(w, h, &bits)};
    if (!color.value)
        return nullptr;
    auto dst = static_cast<uint8_t *>(bits);
    for (size_t i = 0; i < n; i += 4) {
        unsigned a = rgba[i + 3];
        for (int j = 0; j < 3; j++)
            dst[i + j] = (rgba[i + 2 - j] * a + 127) / 255;
        dst[i + 3] = a;
    }
    std::array<BYTE, 128 * 16> zeros{};
    CursorBitmap mask{CreateBitmap(w, h, 1, 1, zeros.data())};
    if (!mask.value)
        return nullptr;
    ICONINFO info{FALSE, DWORD(x), DWORD(y), mask.value, color.value};
    return CreateIconIndirect(&info);
}
enum class CursorRoute { PassThrough, Hide, System, Custom };
inline CursorRoute routeCursor(bool control, int hit, bool visible, bool minimized, bool focus, bool inVideo,
                               bool ownWindow, int owner, int kind) {
    if (!control || hit != HTCLIENT || !visible || minimized || !focus || !inVideo || !ownWindow || !owner)
        return CursorRoute::PassThrough;
    if (owner == LR_CURSOR_IN_VIDEO || kind == LR_CURSOR_HIDDEN)
        return CursorRoute::Hide;
    return kind == LR_CURSOR_RGBA ? CursorRoute::Custom : CursorRoute::System;
}
// Window-thread-only LRU. Exact shape keys avoid both hash collisions and churn
// on epoch snapshots; never evict a handle while selected in the input queue.
struct CursorCache {
    struct Entry {
        HCURSOR handle{};
        int w{}, h{}, x{}, y{};
        std::vector<uint8_t> rgba;
        uint64_t used{};
    };
    std::array<Entry, 16> entries{};
    uint64_t clock = 0;
    HCURSOR get(const uint8_t *p, size_t n, int w, int h, int x, int y, HCURSOR current) {
        if (!p || !validPixels(w, h, x, y, n))
            return nullptr;
        Entry *victim = nullptr;
        for (auto &e : entries) {
            if (e.handle && w == e.w && h == e.h && x == e.x && y == e.y &&
                std::equal(e.rgba.begin(), e.rgba.end(), p)) {
                e.used = ++clock;
                return e.handle;
            }
            if ((!e.handle || e.handle != current) && (!victim || e.used < victim->used))
                victim = &e;
        }
        if (!victim)
            return nullptr;
        auto fresh = makeCursor(p, n, w, h, x, y);
        if (!fresh)
            return nullptr;
        if (victim->handle)
            DestroyIcon(victim->handle);
        *victim = {fresh, w, h, x, y, {p, p + n}, ++clock};
        return fresh;
    }
    bool owns(HCURSOR h) const {
        if (h)
            for (const auto &e : entries)
                if (e.handle == h)
                    return true;
        return false;
    }
    ~CursorCache() {
        for (auto &e : entries)
            if (e.handle)
                DestroyIcon(e.handle);
    }
};
