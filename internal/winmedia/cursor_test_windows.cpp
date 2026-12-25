//go:build windows && cgo && landremote_mediatest

#ifdef LANDREMOTE_OWN_WINDOW_TEST
#include "viewer_cursor.hpp"
#include "wgc_abi.hpp"
struct FakeSessionOptions {
    HRESULT put, get;
    unsigned char value;
    HRESULT put_IsCursorCaptureEnabled(unsigned char enabled) { return enabled ? E_INVALIDARG : put; }
    HRESULT get_IsCursorCaptureEnabled(unsigned char *enabled) {
        *enabled = value;
        return get;
    }
};
static int cursorResourceCycle(){
    {
        CursorCache cache;
        std::array<uint8_t, 24> p{};
        p[3] = 255;
        p[0] = 255;
        if (cache.get(nullptr, 24, 3, 2, 2, 1, nullptr) || cache.get(p.data(), 23, 3, 2, 2, 1, nullptr) ||
            cache.get(p.data(), 24, 3, 2, 3, 1, nullptr))
            return 3;
        auto get = [&](HCURSOR protect) { return cache.get(p.data(), p.size(), 3, 2, 2, 1, protect); };
        auto first = get(nullptr);
        if (!first || get(first) != first)
            return 4;
        ICONINFO i{};
        if (!GetIconInfo(first, &i))
            return 5;
        CursorBitmap a{i.hbmMask}, b{i.hbmColor};
        if (i.fIcon || i.xHotspot != 2 || i.yHotspot != 1)
            return 6;
        uint8_t rgba[128 * 128 * 4]{};
        int w, h, x, y;
        if (!lr_cursor_pixels(reinterpret_cast<uintptr_t>(first), rgba, sizeof rgba, &w, &h, &x, &y) ||
            w != 3 || h != 2 || x != 2 || y != 1 || rgba[0] != 255 || rgba[3] != 255 || rgba[7])
            return 7;
        for (int j = 1; j <= 48; j++) {
            p[0] = j;
            if (!get(first))
                return 8;
        }
        size_t live = 0;
        for (auto &e : cache.entries)
            if (e.handle)
                ++live;
        if (!cache.owns(first) || live != 16)
            return 9;
        // 256x2 monochrome cursor: transparent AND plane, one invert column.
        std::array<BYTE, 32 * 4> mask{};
        std::fill_n(mask.data(), 64, 255);
        mask[64 + 16] = mask[96 + 16] = 0xff;
        CursorBitmap mono{CreateBitmap(256, 4, 1, 1, mask.data())};
        ICONINFO mi{FALSE, 128, 1, mono.value, nullptr};
        auto c = CreateIconIndirect(&mi);
        if (!c)
            return 10;
        bool ok = lr_cursor_pixels(reinterpret_cast<uintptr_t>(c), rgba, sizeof rgba, &w, &h, &x, &y);
        DestroyIcon(c);
        if (!ok || w != 128 || h != 1 || x != 64 || rgba[3] != 0 || rgba[4 * 65 + 3] != 255 ||
            rgba[4 * 65] != 255)
            return 11;
    }
    GdiFlush();return 0;
}
// No HWND, SetCursor, GetCursorInfo, global hook, or input injection.
extern "C" int lr_test_cursor() {
    using wgc::CursorProbe;
    if (wgc::excludeCursor<FakeSessionOptions>(nullptr) != CursorProbe::InVideo)
        return 13;
    for (FakeSessionOptions o :
         {FakeSessionOptions{S_OK, S_OK, 0}, {S_OK, S_OK, 1}, {E_FAIL, S_OK, 0}, {S_OK, E_FAIL, 0}}) {
        auto want = SUCCEEDED(o.put) && SUCCEEDED(o.get) && !o.value ? CursorProbe::Separate
                                                                     : CursorProbe::FreshSession;
        if (wgc::excludeCursor(&o) != want)
            return 14;
    }
    using R = CursorRoute;
    auto route = [](int owner = 2, int kind = 1, int hit = HTCLIENT, bool inside = true, bool focus = true,
                    bool visible = true, bool minimized = false, bool own = true, bool control = true) {
        return routeCursor(control, hit, visible, minimized, focus, inside, own, owner, kind);
    };
    if (route() != R::System || route(2, 2) != R::Custom || route(2, 0) != R::Hide || route(1) != R::Hide)
        return 1;
    for (auto r : {route(0), route(2, 1, HTCAPTION), route(2, 1, HTRIGHT), route(2, 1, HTCLIENT, false),
                   route(2, 1, HTCLIENT, true, false), route(2, 1, HTCLIENT, true, true, false),
                   route(2, 1, HTCLIENT, true, true, true, true),
                   route(2, 1, HTCLIENT, true, true, true, false, false),
                   route(2, 1, HTCLIENT, true, true, true, false, true, false)})
        if (r != R::PassThrough)
            return 2;
    // The first DIB/DC on a fresh thread initializes process-owned GDI stock
    // objects. Measure repeated full create/evict/destroy cycles after this
    // warm-up, not the first-ever use of user32/gdi32 in the test process.
    if (int stage = cursorResourceCycle()) return stage;
    auto process = GetCurrentProcess();
    auto gdi = GetGuiResources(process, GR_GDIOBJECTS), user = GetGuiResources(process, GR_USEROBJECTS);
    for (int i=0;i<4;++i) if (int stage = cursorResourceCycle()) return stage;
    return GetGuiResources(process, GR_GDIOBJECTS)>gdi || GetGuiResources(process, GR_USEROBJECTS)>user ? 12:0;
}
#endif
