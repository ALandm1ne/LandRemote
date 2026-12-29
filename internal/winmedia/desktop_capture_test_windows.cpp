//go:build windows && cgo && landremote_mediatest

#include "desktop_capture.hpp"
#include "wgc_abi.hpp"

static BOOL WINAPI restoreBusy(HDESK) { return FALSE; }
static BOOL WINAPI restoreOK(HDESK) { return TRUE; }

struct ExitProbe {
    HANDLE ownedThreadHandle = nullptr;
    using Compare = BOOL (WINAPI *)(HANDLE, HANDLE);
    Compare sameObject = nullptr;
    static DWORD WINAPI run(void *data) {
        auto &probe = *static_cast<ExitProbe *>(data);
        auto assignment = new (std::nothrow) CaptureThreadDesktop::Assignment;
        if (!assignment) return 1;
        if (FAILED(assignment->watch())) { delete assignment; return 1; }
        probe.ownedThreadHandle = assignment->thread;
        CaptureThreadDesktop::pending = assignment;
        CaptureThreadDesktop::retry(restoreBusy);
        // Thread exit triggers the real cleanup without touching a desktop.
        return probe.sameObject(assignment->thread, GetCurrentThread()) ? 0 : 1;
    }
};
static bool testRestoreLifetime() {
    auto pending = new (std::nothrow) CaptureThreadDesktop::Assignment;
    if (!pending) return false;
    if (FAILED(pending->watch())) { delete pending; return false; }
    CaptureThreadDesktop::pending = pending;
    CaptureThreadDesktop::retry(restoreBusy);
    if (CaptureThreadDesktop::pending != pending) return false;
    CaptureThreadDesktop::retry(restoreOK);
    if (CaptureThreadDesktop::pending) return false;
    ExitProbe probe;
    probe.sameObject = reinterpret_cast<ExitProbe::Compare>(
        GetProcAddress(GetModuleHandleW(L"kernelbase.dll"), "CompareObjectHandles"));
    if (!probe.sameObject) return false;
    HANDLE worker = CreateThread(nullptr, 0, ExitProbe::run, &probe, 0, nullptr);
    if (!worker) return false;
    WaitForSingleObject(worker, INFINITE);
    DWORD result = 1;
    GetExitCodeThread(worker, &result);
    // A closed handle's numeric value may already have been reused by Go,
    // COM or the system thread pool. Check the underlying thread identity.
    auto deadline = GetTickCount64() + 3000;
    while (!result && probe.sameObject(probe.ownedThreadHandle, worker) && GetTickCount64() < deadline)
        Sleep(1);
    bool cleaned = !result && !probe.sameObject(probe.ownedThreadHandle, worker);
    CloseHandle(worker);
    return cleaned;
}

static bool testCursorOwnership() {
    DesktopDuplication dup;
    DesktopCursorObservation visible;
    visible.ok = true;
    visible.ci.flags = CURSOR_SHOWING;
    visible.ci.hCursor = LoadCursorW(nullptr, MAKEINTRESOURCEW(32512));
    if (visible.hidden()) return false;
    auto hidden = visible;
    hidden.ci.flags = 0;
    bool exclude = true;
    auto present = [&](const DesktopCursorObservation &cursor) {
        return dup.frameAction(true, exclude, cursor, true, false);
    };
    DXGI_OUTDUPL_FRAME_INFO mouse{};
    mouse.LastMouseUpdateTime.QuadPart = 1;
    mouse.PointerPosition.Visible = TRUE;
    // A physical output may deliver the pointer one frame late.
    if (present(visible) != DupFrameAction::Dib || !exclude ||
        FAILED(dup.updatePointer(mouse, !exclude)) ||
        present(visible) != DupFrameAction::Texture || !exclude)
        return false;
    mouse.PointerPosition.Visible = FALSE;
    if (FAILED(dup.updatePointer(mouse, !exclude)) ||
        present(visible) != DupFrameAction::Dib || present(visible) != DupFrameAction::Dib || !exclude)
        return false;

    dup.resetOutputState();
    // Hidden and unknown OS cursor observations break the streak. Neither
    // pointer-only acquisitions nor the previous output count as evidence.
    if (present(visible) != DupFrameAction::Dib ||
        present(hidden) != DupFrameAction::Texture ||
        present(visible) != DupFrameAction::Dib ||
        present({}) != DupFrameAction::Dib ||
        present(visible) != DupFrameAction::Dib ||
        dup.frameAction(false, exclude, visible, true, false) != DupFrameAction::Skip || !exclude ||
        present(visible) != DupFrameAction::Texture || exclude ||
        present(visible) != DupFrameAction::Texture)
        return false;

    // Late hardware updates use the in-video shape path, even if the
    // shape has to arrive separately. Never re-enable the viewer cursor.
    mouse.PointerPosition.Visible = TRUE;
    if (FAILED(dup.updatePointer(mouse, !exclude)) || present(visible) != DupFrameAction::Dib)
        return false;
    dup.pointerBytes.reset(new (std::nothrow) BYTE[4]);
    return present(visible) == DupFrameAction::Composite && !exclude;
}

static bool testModeAndCursor() {
    DEVMODEW original{}, current{};
    original.dmDisplayOrientation = DMDO_90;
    original.dmPelsWidth = 1080; original.dmPelsHeight = 1920;
    current = original;
    if (!sameDisplayMode(current, original)) return false;
    current.dmDisplayOrientation = DMDO_270;
    if (sameDisplayMode(current, original)) return false;
    current = original; current.dmDisplayFrequency++;
    if (sameDisplayMode(current, original)) return false;
    current = original; current.dmBitsPerPel++;
    if (sameDisplayMode(current, original)) return false;
    if (!directCursorExclusion(LR_CAPTURE_DXGI, true, true) ||
        directCursorExclusion(LR_CAPTURE_DXGI, true, false) ||
        directCursorExclusion(LR_CAPTURE_GDI, true, true) ||
        !directCursorExclusion(LR_CAPTURE_GDI, false, true))
        return false;
    for (bool haveShape : {false, true}) {
        if (duplicationCursor(true, false, haveShape) != DupCursor::Dib ||
            duplicationCursor(true, true, haveShape) != DupCursor::Texture ||
            duplicationCursor(false, false, haveShape) != DupCursor::Texture)
            return false;
    }
    if (!duplicationSeparatePlane(true, true, false) ||
        !duplicationSeparatePlane(true, false, true) ||
        duplicationSeparatePlane(true, false, false) ||
        duplicationSeparatePlane(false, false, true) ||
        !duplicationSeparatePlane(false, true, false))
        return false;
    // Pointer-only updates (LastPresentTime == 0) must never convert an unpresented DXGI texture.
    if (duplicationFrameAction(false, true, true, false, false, false, false) != DupFrameAction::Skip ||
        duplicationFrameAction(false, true, true, false, false, true, true) != DupFrameAction::Skip ||
        duplicationFrameAction(false, true, true, false, false, false, true) != DupFrameAction::InitialDib ||
        duplicationFrameAction(false, false, true, true, true, true, false) != DupFrameAction::Composite ||
        duplicationFrameAction(false, false, true, false, true, true, false) != DupFrameAction::Dib ||
        duplicationFrameAction(false, false, true, true, false, false, false) != DupFrameAction::Skip ||
        duplicationFrameAction(false, false, true, true, false, false, true) != DupFrameAction::InitialDib ||
        duplicationFrameAction(true, true, true, false, false, false, false) != DupFrameAction::Texture ||
        duplicationFrameAction(true, true, false, false, false, false, false) != DupFrameAction::Dib)
        return false;
    if (!pointerShapeFatal(DXGI_ERROR_ACCESS_LOST) ||
        !pointerShapeFatal(E_OUTOFMEMORY) ||
        pointerShapeFatal(DXGI_ERROR_MORE_DATA) ||
        pointerShapeFatal(DXGI_ERROR_INVALID_CALL))
        return false;
    if (!canRecoverDuplicationAccessLost(DXGI_ERROR_ACCESS_LOST, true, false, true, false, S_OK, 0) ||
        !canRecoverDuplicationAccessLost(DXGI_ERROR_ACCESS_LOST, true, false, true, false, S_OK, 2) ||
        canRecoverDuplicationAccessLost(DXGI_ERROR_ACCESS_LOST, true, false, true, false, S_OK, 3) ||
        canRecoverDuplicationAccessLost(DXGI_ERROR_ACCESS_LOST, false, false, true, false, S_OK, 0) ||
        canRecoverDuplicationAccessLost(DXGI_ERROR_ACCESS_LOST, true, false, false, true, S_OK, 0) ||
        canRecoverDuplicationAccessLost(DXGI_ERROR_ACCESS_LOST, true, false, true, false, DXGI_ERROR_DEVICE_RESET, 0) ||
        canRecoverDuplicationAccessLost(DXGI_ERROR_SESSION_DISCONNECTED, true, false, true, false, S_OK, 0) ||
        !canRecoverDuplicationAccessLost(DXGI_ERROR_ACCESS_LOST, true, true, false, true, S_OK, 0) ||
        canRecoverDuplicationAccessLost(DXGI_ERROR_ACCESS_LOST, true, true, true, false, S_OK, 0) ||
        canRecoverDuplicationAccessLost(DXGI_ERROR_ACCESS_LOST, true, true, false, false, S_OK, 0))
        return false;
    if (!desktopTargetAllowed(false, true, false) ||
        desktopTargetAllowed(false, false, true) ||
        !desktopTargetAllowed(true, false, true) ||
        desktopTargetAllowed(true, true, false) ||
        desktopTargetAllowed(true, false, false))
        return false;
    if (isDesktopNamed(nullptr, L"Default") || isWinlogonDesktop(nullptr))
        return false;
    return duplicationCursor(false, true, false) == DupCursor::Dib &&
           duplicationCursor(false, true, true) == DupCursor::Composite;
}

static constexpr bool testDuplicationWait() {
    using namespace std::chrono_literals;
    for (int attempt = 0; attempt <= 3; ++attempt) {
        const auto wait = duplicationWait(8, attempt, attempt * 1ms);
        if (wait.timeoutMs != 8 - attempt || !wait.retryAfterSkip) return false;
    }
    for (auto elapsed : {8ms, 9ms, 1000ms}) {
        const auto drain = duplicationWait(8, 4, elapsed);
        if (drain.timeoutMs != 0 || drain.retryAfterSkip) return false;
    }
    // Even with a frozen clock, both polling and timed grabs must terminate.
    for (int budget : {0, 16}) {
        for (int attempt = 0; attempt < 32; ++attempt) {
            const auto wait = duplicationWait(budget, attempt, 0ms);
            if (wait.timeoutMs != budget || wait.retryAfterSkip != (attempt < 31)) return false;
        }
    }
    return true;
}
static_assert(testDuplicationWait());

static bool testDuplicationRecoveryBudget() {
    bool deliveredInitial = false;
    int consecutiveRecoveries = 3;
    auto canRecover = [&] {
        return canRecoverDuplicationAccessLost(DXGI_ERROR_ACCESS_LOST, true, false, true, false,
                                               S_OK, consecutiveRecoveries);
    };
    recordDuplicationFrame(S_FALSE, deliveredInitial, consecutiveRecoveries);
    recordDuplicationFrame(LR_CAPTURE_LOST, deliveredInitial, consecutiveRecoveries);
    if (deliveredInitial || canRecover()) return false;
    recordDuplicationFrame(S_OK, deliveredInitial, consecutiveRecoveries);
    return deliveredInitial && consecutiveRecoveries == 0 && canRecover();
}

// Stack-owned WinRT test doubles track references without desktop capture.
template<class Interface> struct TestInspectable : Interface {
    ULONG refs = 1;
    HRESULT STDMETHODCALLTYPE QueryInterface(REFIID, void **out) override {
        *out = nullptr;
        return E_NOINTERFACE;
    }
    ULONG STDMETHODCALLTYPE AddRef() override { return ++refs; }
    ULONG STDMETHODCALLTYPE Release() override { return --refs; }
    HRESULT STDMETHODCALLTYPE GetIids(ULONG *, IID **) override { return E_NOTIMPL; }
    HRESULT STDMETHODCALLTYPE GetRuntimeClassName(HSTRING *) override { return E_NOTIMPL; }
    HRESULT STDMETHODCALLTYPE GetTrustLevel(TrustLevel *) override { return E_NOTIMPL; }
};

struct TestFrame : TestInspectable<wgc::Frame> {
    struct CloseProbe : TestInspectable<wgc::Closable> {
        int closes = 0;
        HRESULT STDMETHODCALLTYPE Close() override { ++closes; return S_OK; }
    } closeProbe;
    HRESULT STDMETHODCALLTYPE QueryInterface(REFIID id, void **out) override {
        if (id != wgc::closable) return TestInspectable::QueryInterface(id, out);
        closeProbe.AddRef();
        *out = &closeProbe;
        return S_OK;
    }
    HRESULT STDMETHODCALLTYPE Surface(IInspectable **) override { return E_NOTIMPL; }
    HRESULT STDMETHODCALLTYPE Time(int64_t *) override { return E_NOTIMPL; }
    HRESULT STDMETHODCALLTYPE ContentSize(wgc::Size *) override { return E_NOTIMPL; }
};

struct TestPool : TestInspectable<wgc::Pool> {
    TestFrame frames[5];
    int available = 0, taken = 0, calls = 0, failOnCall = 0;
    HRESULT STDMETHODCALLTYPE Recreate(IInspectable *, int, int, wgc::Size) override { return E_NOTIMPL; }
    HRESULT STDMETHODCALLTYPE Next(wgc::Frame **frame) override {
        *frame = nullptr;
        if (++calls == failOnCall) return E_FAIL;
        if (taken < available) {
            *frame = &frames[taken++];
            (*frame)->AddRef();
        }
        return S_OK;
    }
    HRESULT STDMETHODCALLTYPE Arrived(IUnknown *, int64_t *) override { return E_NOTIMPL; }
    HRESULT STDMETHODCALLTYPE RemoveArrived(int64_t) override { return E_NOTIMPL; }
    HRESULT STDMETHODCALLTYPE CreateSession(wgc::Item *, wgc::Session **) override { return E_NOTIMPL; }
};

static bool testWgcFrameDrain() {
    TestPool shortQueue;
    shortQueue.available = 2;
    Ptr<wgc::Frame> latest;
    if (wgc::drainFrames(&shortQueue, latest) != S_OK || latest.p != &shortQueue.frames[1] ||
        shortQueue.calls != 3 || shortQueue.frames[0].closeProbe.closes != 1)
        return false;
    wgc::close(latest.p);
    latest.reset();

    TestPool pool;
    if (wgc::drainFrames(&pool, latest) != S_FALSE || latest.p || pool.calls != 1) return false;
    pool.available = 5;
    if (wgc::drainFrames(&pool, latest) != S_OK || latest.p != &pool.frames[3] || pool.calls != 5)
        return false;
    for (int i = 0; i < 3; ++i)
        if (pool.frames[i].closeProbe.closes != 1 || pool.frames[i].refs != 1) return false;
    if (pool.frames[3].closeProbe.closes || pool.frames[3].refs != 2 || pool.frames[4].closeProbe.closes)
        return false;
    wgc::close(latest.p);
    latest.reset();
    pool.failOnCall = pool.calls + 2;
    return wgc::drainFrames(&pool, latest) == E_FAIL && !latest.p &&
           pool.frames[4].closeProbe.closes == 1 && pool.frames[4].refs == 1;
}

// Use process-created DIBs and a stock cursor without opening a desktop DC or HWND.
static int syntheticDIB() {
    DesktopDIB dib;
    if (FAILED(dib.open(96, 96))) return 1;
    memset(dib.pixels, 0x44, 96 * 96 * 4);
    CURSORINFO ci{sizeof ci};
    ci.hCursor = LoadCursorW(nullptr, MAKEINTRESOURCEW(32512));
    if (!ci.hCursor) return 2;
    ci.ptScreenPos = {32, 32};
    if (FAILED(dib.drawCursor(ci)) || !GdiFlush()) return 3;
    for (int i = 0; i < 96 * 96 * 4; ++i)
        if (static_cast<BYTE *>(dib.pixels)[i] != 0x44) return 4;
    ci.flags = CURSOR_SHOWING;
    if (FAILED(dib.drawCursor(ci)) || !GdiFlush()) return 5;
    for (int i = 0; i < 96 * 96 * 4; ++i)
        if (static_cast<BYTE *>(dib.pixels)[i] != 0x44) return 0;
    return 6;
}

extern "C" int lr_test_direct_capture_helpers() {
    if (!testWgcFrameDrain()) return 19;
    if (!testDuplicationRecoveryBudget()) return 18;
    if (!testCursorOwnership()) return 17;
    if (!testModeAndCursor()) return 14;
    if (directProcessorFailure(E_FAIL, S_OK) != S_FALSE ||
        directProcessorFailure(DXGI_ERROR_INVALID_CALL, S_OK) != S_FALSE ||
        directProcessorFailure(E_FAIL, DXGI_ERROR_DEVICE_RESET) != DXGI_ERROR_DEVICE_RESET ||
        directProcessorFailure(DXGI_ERROR_ACCESS_LOST, S_OK) != DXGI_ERROR_ACCESS_LOST ||
        directProcessorFailure(E_OUTOFMEMORY, S_OK) != E_OUTOFMEMORY)
        return 15;
    if (!testRestoreLifetime()) return 16;
    DXGI_OUTDUPL_POINTER_SHAPE_INFO s{};
    s.Type = DXGI_OUTDUPL_POINTER_SHAPE_TYPE_MONOCHROME;
    s.Width = 4; s.Height = 2; s.Pitch = 1;
    BYTE mono[] = {0x30, 0x50}; // black, white, pass-through, invert
    BYTE dest[16]; memset(dest, 30, sizeof dest);
    if (!DesktopDuplication::validShape(s, sizeof mono) || DesktopDuplication::validShape(s, 1)) return 7;
    DesktopDuplication::draw(s, mono, 0, 0, 4, 1, dest, 16);
    if (dest[0] || dest[4] != 255 || dest[8] != 30 || dest[12] != 225) return 8;
    BYTE pixels[] = {64,32,16,128, 8,16,32,255};
    memset(dest, 128, sizeof dest);
    s.Type = DXGI_OUTDUPL_POINTER_SHAPE_TYPE_COLOR;
    s.Width = 2; s.Height = 1; s.Pitch = 8;
    if (!DesktopDuplication::validShape(s, 8) || DesktopDuplication::validShape(s, 7)) return 9;
    DesktopDuplication::draw(s, pixels, 0, 0, 2, 1, dest, 16);
    if (dest[0] != 96 || dest[1] != 80 || dest[2] != 72 || dest[4] != 8) return 10;
    pixels[3] = 0;
    s.Type = DXGI_OUTDUPL_POINTER_SHAPE_TYPE_MASKED_COLOR;
    memset(dest, 128, sizeof dest);
    DesktopDuplication::draw(s, pixels, 1, 0, 1, 1, dest + 4, 16);
    if (dest[0] != 128 || dest[4] != (128 ^ 8)) return 11;
    DesktopDuplication::draw(s, pixels, 0, 0, 1, 1, dest, 16);
    if (dest[0] != 64 || dest[1] != 32 || dest[2] != 16) return 12;
    if (int stage = syntheticDIB()) return stage;
    auto proc = GetCurrentProcess();
    DWORD gdi = GetGuiResources(proc, GR_GDIOBJECTS);
    for (int i = 0; i < 32; ++i)
        if (int stage = syntheticDIB()) return stage;
    return GetGuiResources(proc, GR_GDIOBJECTS) > gdi ? 13 : 0;
}
