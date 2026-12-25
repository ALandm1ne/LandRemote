#pragma once
#define WIN32_LEAN_AND_MEAN
#define NOMINMAX
#include <windows.h>
#include <d3d11.h>
#include <stdint.h>
#include <new>
#include <initializer_list>
#include <limits>
#include "media.h"
constexpr unsigned W = LR_FRAME_WIDTH, H = LR_FRAME_HEIGHT, RAW = LR_FRAME_BYTES;
static_assert(W % 2 == 0 && H % 2 == 0, "NV12 requires even dimensions");
// COM out parameters must be empty; replacement releases the previous ref.
template <class T> struct Ptr {
    T *p = nullptr;
    Ptr() = default;
    Ptr(const Ptr &) = delete;
    Ptr &operator=(const Ptr &) = delete;
    ~Ptr() { reset(); }
    void reset() {
        if (p) {
            p->Release();
            p = nullptr;
        }
    }
    T **put() {
        reset();
        return &p;
    }
    T *operator->() const { return p; }
    void **out() { return reinterpret_cast<void **>(put()); }
};
#define CHECK(op)                                                                                       \
    do {                                                                                                \
        HRESULT hr_ = (op);                                                                             \
        if (FAILED(hr_))                                                                                \
            return hr_;                                                                                 \
    } while (0)
inline unsigned char clip(int n) { return static_cast<unsigned char>(n < 0 ? 0 : n > 255 ? 255 : n); }
inline size_t frameBytes(int w, int h) {
    if (w < 2 || h < 2 || w % 2 || h % 2) return 0;
    const auto y = uint64_t(w) * h;
    const auto n = y + y / 2;
    return n <= std::numeric_limits<size_t>::max() ? size_t(n) : 0;
}
HWND lr_hwnd(LRWindow *);

int lr_check_mark(LRWindow *, const uint8_t *, RECT, int, int, int, int);
