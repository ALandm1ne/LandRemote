//go:build windows && cgo

#include "../../damage.hpp"
#include <climits>

// No desktop, output or D3D device is opened. Record the storage actually
// passed to both APIs so the reuse check spans consecutive reads.
struct DamageOutput final : IDXGIOutputDuplication {
    HRESULT moveStatus = S_OK, dirtyStatus = S_OK;
    UINT moveBytes = sizeof(DXGI_OUTDUPL_MOVE_RECT), dirtyBytes = sizeof(RECT);
    DXGI_OUTDUPL_MOVE_RECT *moves = nullptr;
    RECT *dirty = nullptr;
    HRESULT STDMETHODCALLTYPE GetFrameMoveRects(UINT n, DXGI_OUTDUPL_MOVE_RECT *p, UINT *used) override {
        moves = p;
        *used = moveBytes;
        if (n >= sizeof(*p)) *p = {{9, 9}, {2, 2, 5, 5}};
        return moveStatus;
    }
    HRESULT STDMETHODCALLTYPE GetFrameDirtyRects(UINT n, RECT *p, UINT *used) override {
        dirty = p;
        *used = dirtyBytes;
        if (n >= sizeof(*p)) *p = {1, 1, 4, 4};
        return dirtyStatus;
    }
    HRESULT STDMETHODCALLTYPE QueryInterface(REFIID, void **) override { return E_NOINTERFACE; }
    ULONG STDMETHODCALLTYPE AddRef() override { return 1; }
    ULONG STDMETHODCALLTYPE Release() override { return 1; }
    HRESULT STDMETHODCALLTYPE SetPrivateData(REFGUID, UINT, const void *) override { return E_NOTIMPL; }
    HRESULT STDMETHODCALLTYPE SetPrivateDataInterface(REFGUID, const IUnknown *) override { return E_NOTIMPL; }
    HRESULT STDMETHODCALLTYPE GetPrivateData(REFGUID, UINT *, void *) override { return E_NOTIMPL; }
    HRESULT STDMETHODCALLTYPE GetParent(REFIID, void **) override { return E_NOTIMPL; }
    void STDMETHODCALLTYPE GetDesc(DXGI_OUTDUPL_DESC *) override {}
    HRESULT STDMETHODCALLTYPE AcquireNextFrame(UINT, DXGI_OUTDUPL_FRAME_INFO *, IDXGIResource **) override {
        return E_NOTIMPL;
    }
    HRESULT STDMETHODCALLTYPE GetFramePointerShape(UINT, void *, UINT *, DXGI_OUTDUPL_POINTER_SHAPE_INFO *) override {
        return E_NOTIMPL;
    }
    HRESULT STDMETHODCALLTYPE MapDesktopSurface(DXGI_MAPPED_RECT *) override { return E_NOTIMPL; }
    HRESULT STDMETHODCALLTYPE UnMapDesktopSurface() override { return E_NOTIMPL; }
    HRESULT STDMETHODCALLTYPE ReleaseFrame() override { return E_NOTIMPL; }
};

static bool fullFallback(const LRFrameDamage &d, bool overflow) {
    return !d.hasMetadata && d.metadataOverflowFallback == overflow && !d.dirtyRectCount && !d.moveRectCount &&
           d.width == 10 && d.height == 10 && !d.left && !d.top && d.right == 10 && d.bottom == 10 &&
           d.frameAreaPixels == 100 && d.dirtyAreaPixels == 100 && d.dirtyCoverageMilli == 1000;
}

extern "C" int lr_test_damage(void) {
    DamageScratch scratch;
    DamageOutput output;
    auto read = [&] { return scratch.read(&output, sizeof(RECT) + sizeof(DXGI_OUTDUPL_MOVE_RECT), 10, 10); };
    if (!fullFallback(scratch.read(&output, 0, 10, 10), false) ||
        !fullFallback(scratch.read(&output, 40, 10, 10, true), false) ||
        !fullFallback(scratch.read(&output, LR_DAMAGE_MAX_BYTES + 1, 10, 10), true) ||
        output.dirty || output.moves) return __LINE__;
    auto d = read();
    if (!d.hasMetadata || d.metadataOverflowFallback || d.dirtyRectCount != 1 || d.moveRectCount != 1 ||
        d.dirtyAreaPixels != 14 || d.frameAreaPixels != 100 || d.dirtyCoverageMilli != 140 ||
        d.left != 1 || d.top != 1 || d.right != 5 || d.bottom != 5) return __LINE__;
    auto moves = output.moves;
    auto dirty = output.dirty;
    if (!fullFallback(scratch.read(&output, 1, 10, 10), false)) return __LINE__;
    output.dirtyBytes = 0;
    d = read();
    if (!d.hasMetadata || d.dirtyRectCount || d.moveRectCount != 1 || d.dirtyAreaPixels != 9 ||
        output.moves != moves || output.dirty != dirty) return __LINE__;
    output.moveBytes = 0;
    if (!fullFallback(read(), false)) return __LINE__;
    output.dirtyBytes = 1;
    if (!fullFallback(read(), false)) return __LINE__;
    output.dirtyBytes = sizeof(RECT);
    output.moveBytes = sizeof(DXGI_OUTDUPL_MOVE_RECT);
    output.moveStatus = DXGI_ERROR_ACCESS_LOST;
    if (!fullFallback(read(), false)) return __LINE__;
    output.moveStatus = S_OK;
    output.dirtyStatus = E_FAIL;
    if (!fullFallback(read(), false)) return __LINE__;
    output.dirtyStatus = DXGI_ERROR_MORE_DATA;
    if (!fullFallback(read(), true)) return __LINE__;
    output.dirtyStatus = S_OK;
    output.dirtyBytes = LR_DAMAGE_MAX_BYTES;
    if (!fullFallback(read(), true)) return __LINE__;
    output.moveBytes = UINT_MAX;
    if (!fullFallback(read(), true)) return __LINE__;
    if (!fullFallback(scratch.compute(10, 10, nullptr, UINT_MAX, nullptr, UINT_MAX), true)) return __LINE__;

    d = scratch.compute(0, 0, nullptr, 0, nullptr, 0);
    if (d.hasMetadata || d.dirtyCoverageMilli || d.dirtyAreaPixels || d.frameAreaPixels) return __LINE__;
    d = scratch.compute(3, 3, nullptr, 0, nullptr, 0);
    if (!d.hasMetadata || d.dirtyAreaPixels || d.frameAreaPixels != 9 || d.dirtyCoverageMilli) return __LINE__;
    RECT clipped[] = {{-1, -1, 1, 1}, {2, 2, LONG_MAX, LONG_MAX}, {2, 0, 1, 2}, {-5, 0, 0, 3}};
    DXGI_OUTDUPL_MOVE_RECT offscreen{{1, 1}, {3, 3, 4, 4}};
    d = scratch.compute(3, 3, clipped, 4, &offscreen, 1);
    if (!d.hasMetadata || d.dirtyRectCount != 2 || d.moveRectCount || d.dirtyAreaPixels != 2 ||
        d.dirtyCoverageMilli != 222 || d.left || d.top || d.right != 3 || d.bottom != 3) return __LINE__;
    d = scratch.compute(3, 3, clipped + 2, 2, &offscreen, 1);
    if (!d.hasMetadata || d.dirtyRectCount || d.moveRectCount || d.dirtyAreaPixels ||
        d.dirtyCoverageMilli || d.left || d.top || d.right || d.bottom) return __LINE__;
    RECT wide{0, 0, INT_MAX - 1, INT_MAX};
    d = scratch.compute(INT_MAX, INT_MAX, &wide, 1, nullptr, 0);
    if (d.dirtyAreaPixels != uint64_t(INT_MAX - 1) * INT_MAX || d.dirtyCoverageMilli != 999) return __LINE__;

    // Use every byte of the permitted budget and all possible y coordinates.
    constexpr int n = LR_DAMAGE_MAX_BYTES / sizeof(RECT);
    RECT stripes[n];
    for (int i = 0; i < n; ++i) stripes[i] = {0, 2 * i, 1, 2 * i + 1};
    d = scratch.compute(1, 2 * n, stripes, n, nullptr, 0);
    if (!d.hasMetadata || d.width != 1 || d.height != 2 * n || d.dirtyRectCount != n ||
        d.dirtyAreaPixels != n || d.dirtyCoverageMilli != 500)
        return __LINE__;
    for (int i = 0; i < n; ++i) stripes[i] = {0, 0, 1, 1};
    d = scratch.compute(1, 1, stripes, n, nullptr, 0);
    if (!d.hasMetadata || d.dirtyRectCount != n || d.dirtyAreaPixels != 1 || d.dirtyCoverageMilli != 1000)
        return __LINE__;

    // Compare the sweep against a small pixel mask across repeated scratch reuse.
    uint32_t seed = 123;
    auto coord = [&]() -> LONG {
        seed = 1664525 * seed + 1013904223;
        return LONG(seed >> 27) - 8;
    };
    for (int round = 0; round < 256; ++round) {
        bool mask[16][16]{};
        uint64_t area = 0;
        int count = 1 + round % 32;
        for (int i = 0; i < count; ++i) {
            RECT r{coord(), coord(), coord(), coord()};
            stripes[i] = r;
            for (int y = 0; y < 16; ++y)
                for (int x = 0; x < 16; ++x)
                    if (!mask[y][x] && x >= r.left && x < r.right && y >= r.top && y < r.bottom) {
                        mask[y][x] = true;
                        ++area;
                    }
        }
        d = scratch.compute(16, 16, stripes, count, nullptr, 0);
        if (!d.hasMetadata || d.dirtyAreaPixels != area || d.dirtyCoverageMilli != area * 1000 / 256)
            return __LINE__;
    }
    return 0;
}
