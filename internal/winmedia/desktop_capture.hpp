#pragma once
#include "video_processor.hpp"
#include "damage.hpp"
#include <dxgi1_5.h>
#include <algorithm>
#include <chrono>
#include <memory>

inline bool isDesktopNamed(HDESK desktop, const wchar_t *expected) {
    wchar_t name[256]{};
    DWORD bytes = 0;
    return desktop && expected &&
           GetUserObjectInformationW(desktop, UOI_NAME, name, sizeof name, &bytes) &&
           !_wcsicmp(name, expected);
}

inline bool isDefaultDesktop(HDESK desktop) { return isDesktopNamed(desktop, L"Default"); }
inline bool isWinlogonDesktop(HDESK desktop) { return isDesktopNamed(desktop, L"Winlogon"); }

struct CaptureThreadDesktop {
    struct Assignment {
        HDESK previous = nullptr, attached = nullptr;
        HANDLE thread = nullptr;
        PTP_WAIT exited = nullptr;
        ~Assignment() {
            if (attached) CloseDesktop(attached);
            if (exited) CloseThreadpoolWait(exited);
            if (thread) CloseHandle(thread);
        }
        static void CALLBACK threadExited(PTP_CALLBACK_INSTANCE, void *p, PTP_WAIT, TP_WAIT_RESULT) {
            delete static_cast<Assignment *>(p);
        }
        HRESULT watch() {
            thread = OpenThread(SYNCHRONIZE, FALSE, GetCurrentThreadId());
            if (!thread) return LR_CAPTURE_LOST;
            exited = CreateThreadpoolWait(threadExited, this, nullptr);
            return exited ? S_OK : E_OUTOFMEMORY;
        }
    };
    Assignment *assignment = nullptr;
    static inline thread_local Assignment *pending = nullptr;

    // The callback cannot run while the owner thread is executing this code.
    // If COM still owns a window, retry after RoUninitialize. If Windows still
    // has the handle assigned then, the wait closes it after the thread exits.
    static void retry(BOOL (WINAPI *setDesktop)(HDESK) = SetThreadDesktop) {
        if (!pending) return;
        if (setDesktop(pending->previous)) {
            SetThreadpoolWait(pending->exited, nullptr, nullptr);
            delete pending;
            pending = nullptr;
        } else {
            SetThreadpoolWait(pending->exited, pending->thread, nullptr);
        }
    }
    HRESULT bind() {
        retry();
        HDESK original = GetThreadDesktop(GetCurrentThreadId()); // borrowed
        if (!original || pending) return LR_CAPTURE_LOST;
        if (isDefaultDesktop(original)) return S_OK;
        // Bind the ordinary desktop even when the physical console is locked
        // at startup. Opening a capture still requires an active Default.
        HDESK input = OpenDesktopW(L"Default", 0, FALSE, DESKTOP_READOBJECTS | DESKTOP_CREATEWINDOW | GENERIC_READ);
        if (!input) return LR_CAPTURE_LOST;
        std::unique_ptr<Assignment> next(new (std::nothrow) Assignment);
        if (!next) {
            CloseDesktop(input);
            return E_OUTOFMEMORY;
        }
        next->attached = input;
        next->previous = original;
        CHECK(next->watch());
        if (!SetThreadDesktop(input)) return LR_CAPTURE_LOST;
        assignment = next.release();
        return S_OK;
    }
    ~CaptureThreadDesktop() {
        if (assignment) {
            pending = assignment;
            retry();
        }
    }
};

struct CaptureBitmap {
    HBITMAP value;
    ~CaptureBitmap() { if (value) DeleteObject(value); }
};

inline bool sameDisplayMode(const DEVMODEW &a, const DEVMODEW &b) {
    return a.dmPelsWidth == b.dmPelsWidth && a.dmPelsHeight == b.dmPelsHeight &&
           a.dmDisplayOrientation == b.dmDisplayOrientation && a.dmBitsPerPel == b.dmBitsPerPel &&
           a.dmDisplayFrequency == b.dmDisplayFrequency && a.dmDisplayFlags == b.dmDisplayFlags;
}

struct CaptureGeometry {
    int sourceW, sourceH;
    RECT dest;
};

// The caller validates the even output dimensions. Only a final odd pixel
// may be cropped. A smaller negotiated size must show the entire desktop.
inline CaptureGeometry fitCapture(int sw, int sh, int w, int h) {
    if (w == (sw & ~1) && h == (sh & ~1))
        return {w, h, {0, 0, w, h}};
    int dw = w, dh = h;
    if (int64_t(w) * sh > int64_t(h) * sw)
        dw = std::max(2, int(int64_t(h) * sw / sh) & ~1);
    else
        dh = std::max(2, int(int64_t(w) * sh / sw) & ~1);
    int x = ((w - dw) / 2) & ~1, y = ((h - dh) / 2) & ~1;
    return {sw, sh, {x, y, x + dw, y + dh}};
}

enum class DupCursor { Texture, Composite, Dib };

inline DupCursor duplicationCursor(bool exclude, bool separatePlane, bool haveShape) {
    if (exclude) return separatePlane ? DupCursor::Texture : DupCursor::Dib;
    if (!separatePlane) return DupCursor::Texture;
    return haveShape ? DupCursor::Composite : DupCursor::Dib;
}

inline bool directCursorExclusion(int backend, bool loginDesktop, bool requested) {
    return requested && (!loginDesktop || backend == LR_CAPTURE_DXGI);
}

// When excluding the cursor, a hidden OS pointer (for example Windows hiding
// the cursor while typing) is not baked into the desktop surface and can stay
// on the fast GPU DXGI texture instead of falling back to GDI BitBlt.
inline bool duplicationSeparatePlane(bool exclude, bool pointerVisible, bool cursorHidden) {
    return pointerVisible || (exclude && cursorHidden);
}

struct DesktopCursorObservation {
    CURSORINFO ci{sizeof ci};
    bool ok = false;
    void read() { ok = GetCursorInfo(&ci) != FALSE; }
    bool hidden() const {
        return ok && (!ci.hCursor || (ci.flags & (CURSOR_SHOWING | CURSOR_SUPPRESSED)) != CURSOR_SHOWING);
    }
};

inline bool inputDesktopNamed(const wchar_t *expected) {
    HDESK input = OpenInputDesktop(0, FALSE, DESKTOP_READOBJECTS);
    if (!input) return false;
    bool ok = isDesktopNamed(input, expected);
    CloseDesktop(input);
    return ok;
}

inline bool defaultInputDesktopActive() { return inputDesktopNamed(L"Default"); }
inline bool winlogonInputDesktopActive() { return inputDesktopNamed(L"Winlogon"); }

inline bool desktopTargetAllowed(bool allowLogin, bool defaultActive, bool winlogonActive) {
    return allowLogin ? winlogonActive : defaultActive;
}

inline bool canRecoverDuplicationAccessLost(HRESULT hr, bool unchanged, bool loginDesktop,
                                            bool defaultActive, bool winlogonActive,
                                            HRESULT deviceStatus, int consecutiveRecoveries) {
    return hr == DXGI_ERROR_ACCESS_LOST && unchanged && desktopTargetAllowed(loginDesktop, defaultActive, winlogonActive) &&
           SUCCEEDED(deviceStatus) && consecutiveRecoveries < 3;
}

inline void recordDuplicationFrame(HRESULT hr, bool &deliveredInitial, int &consecutiveRecoveries) {
    if (hr == S_OK) {
        deliveredInitial = true;
        consecutiveRecoveries = 0;
    }
}

struct DuplicationWait {
    int timeoutMs;
    bool retryAfterSkip;
};

// All pointer-only wakeups share one deadline. A timed grab gets one final
// poll at expiry, while an explicit poll can drain up to 32 queued updates.
inline constexpr DuplicationWait duplicationWait(int budgetMs, int attempt, std::chrono::milliseconds elapsed) {
    const int remainingMs = elapsed.count() >= budgetMs ? 0 : budgetMs - int(elapsed.count());
    return {remainingMs, attempt + 1 < 32 && (budgetMs == 0 || remainingMs > 0)};
}

enum class DupFrameAction { Skip, InitialDib, Dib, Texture, Composite };

// DXGI AcquireNextFrame succeeds with LastPresentTime == 0 on pointer-only
// updates (and on the initial acquire before DWM presents); the returned
// texture must never be converted as a desktop image.
inline DupFrameAction duplicationFrameAction(bool desktopUpdated, bool exclude, bool separatePlane,
                                             bool haveShape, bool haveCachedDesktop,
                                             bool deliveredInitial, bool initialWaitElapsed) {
    auto fromCursor = [](DupCursor mode) {
        switch (mode) {
        case DupCursor::Dib: return DupFrameAction::Dib;
        case DupCursor::Composite: return DupFrameAction::Composite;
        default: return DupFrameAction::Texture;
        }
    };
    if (desktopUpdated) return fromCursor(duplicationCursor(exclude, separatePlane, haveShape));
    if (exclude) return (!deliveredInitial && initialWaitElapsed) ? DupFrameAction::InitialDib : DupFrameAction::Skip;
    if (haveCachedDesktop) return fromCursor(duplicationCursor(false, separatePlane, haveShape));
    return (deliveredInitial || initialWaitElapsed) ? DupFrameAction::InitialDib : DupFrameAction::Skip;
}

inline bool duplicationMetadataFatal(HRESULT hr) {
    switch (uint32_t(hr)) {
    case uint32_t(E_OUTOFMEMORY):
    case uint32_t(DXGI_ERROR_ACCESS_LOST):
    case uint32_t(DXGI_ERROR_SESSION_DISCONNECTED):
    case uint32_t(DXGI_ERROR_DEVICE_HUNG):
    case uint32_t(DXGI_ERROR_DEVICE_REMOVED):
    case uint32_t(DXGI_ERROR_DEVICE_RESET):
    case uint32_t(DXGI_ERROR_DRIVER_INTERNAL_ERROR):
        return true;
    default:
        return false;
    }
}

// Failure of the optional video processor on a healthy device can use BGRA
// staging, including drivers that return E_FAIL for unsupported input views.
inline HRESULT directProcessorFailure(HRESULT operation, HRESULT deviceStatus) {
    if (FAILED(deviceStatus)) return deviceStatus;
    switch (uint32_t(operation)) {
    case uint32_t(E_OUTOFMEMORY):
    case uint32_t(E_ACCESSDENIED):
    case uint32_t(DXGI_ERROR_ACCESS_LOST):
    case uint32_t(DXGI_ERROR_SESSION_DISCONNECTED):
    case uint32_t(DXGI_ERROR_DEVICE_HUNG):
    case uint32_t(DXGI_ERROR_DEVICE_REMOVED):
    case uint32_t(DXGI_ERROR_DEVICE_RESET):
    case uint32_t(DXGI_ERROR_DRIVER_INTERNAL_ERROR):
        return operation;
    default:
        return S_FALSE;
    }
}

struct DesktopDIB {
    HDC dc = nullptr;
    HBITMAP bitmap = nullptr;
    HGDIOBJ previous = nullptr;
    void *pixels = nullptr;
    void reset() {
        if (previous) {
            SelectObject(dc, previous);
            previous = nullptr;
        }
        if (dc) {
            DeleteDC(dc);
            dc = nullptr;
        }
        if (bitmap) {
            DeleteObject(bitmap);
            bitmap = nullptr;
        }
        pixels = nullptr;
    }
    ~DesktopDIB() { reset(); }
    HRESULT open(int w, int h) {
        if (previous) return S_OK;
        dc = CreateCompatibleDC(nullptr);
        BITMAPINFO info{};
        info.bmiHeader.biSize = sizeof(BITMAPINFOHEADER);
        info.bmiHeader.biWidth = w;
        info.bmiHeader.biHeight = -h;
        info.bmiHeader.biPlanes = 1;
        info.bmiHeader.biBitCount = 32;
        info.bmiHeader.biCompression = BI_RGB;
        if (!dc) return LR_CAPTURE_LOST;
        bitmap = CreateDIBSection(dc, &info, DIB_RGB_COLORS, &pixels, nullptr, 0);
        if (!bitmap || !pixels) return LR_CAPTURE_LOST;
        auto old = SelectObject(dc, bitmap);
        if (!old || old == HGDI_ERROR) return LR_CAPTURE_LOST;
        previous = old;
        return S_OK;
    }
    HRESULT drawCursor(const CURSORINFO &cursor) {
        if ((cursor.flags & (CURSOR_SHOWING | CURSOR_SUPPRESSED)) != CURSOR_SHOWING || !cursor.hCursor)
            return S_OK;
        ICONINFO icon{};
        if (!GetIconInfo(cursor.hCursor, &icon)) return LR_CAPTURE_LOST;
        CaptureBitmap mask{icon.hbmMask}, color{icon.hbmColor};
        // Without DI_DEFAULTSIZE, zero dimensions use the cursor resource's actual size.
        return DrawIconEx(dc, cursor.ptScreenPos.x - int(icon.xHotspot),
                          cursor.ptScreenPos.y - int(icon.yHotspot), cursor.hCursor, 0, 0,
                          0, nullptr, DI_NORMAL) ? S_OK : LR_CAPTURE_LOST;
    }
    HRESULT grab(int w, int h, bool exclude, const char **stage = nullptr, HRESULT *detail = nullptr) {
        auto fail = [&](const char *where) {
            if (stage) *stage = where;
            DWORD err = GetLastError();
            if (detail) *detail = err ? HRESULT_FROM_WIN32(err) : LR_CAPTURE_LOST;
            return LR_CAPTURE_LOST;
        };
        if (FAILED(open(w, h))) return fail("dib-open");
        HDC desktop = GetDC(nullptr);
        if (!desktop) return fail("dib-getdc");
        BOOL copied = BitBlt(dc, 0, 0, w, h, desktop, 0, 0, SRCCOPY);
        DWORD copyErr = copied ? ERROR_SUCCESS : GetLastError();
        ReleaseDC(nullptr, desktop);
        if (!copied) {
            SetLastError(copyErr);
            return fail("dib-bitblt");
        }
        if (!exclude) {
            CURSORINFO cursor{sizeof cursor};
            if (!GetCursorInfo(&cursor)) return fail("dib-cursor");
            if (FAILED(drawCursor(cursor))) return fail("dib-draw-cursor");
        }
        return GdiFlush() ? S_OK : fail("dib-flush");
    }
};

inline HRESULT captureDevice(IDXGIAdapter *adapter, Ptr<ID3D11Device> &dev,
                             Ptr<ID3D11DeviceContext> &ctx) {
    auto open = [&](UINT flags) {
        return D3D11CreateDevice(adapter, adapter ? D3D_DRIVER_TYPE_UNKNOWN : D3D_DRIVER_TYPE_HARDWARE,
                                 nullptr, D3D11_CREATE_DEVICE_BGRA_SUPPORT | flags, nullptr, 0,
                                 D3D11_SDK_VERSION, dev.put(), nullptr, ctx.put());
    };
    HRESULT hr = open(D3D11_CREATE_DEVICE_VIDEO_SUPPORT);
    return FAILED(hr) ? open(0) : hr;
}

struct DesktopDuplication {
    Ptr<IDXGIOutputDuplication> output;
    DXGI_FORMAT acquiredFormat = DXGI_FORMAT_UNKNOWN;
    DamageScratch damage;
    LUID adapterLuid{};
    bool hasAdapterLuid = false;
    bool pointerVisible = false;
    bool sawMouseUpdate = false;
    unsigned unconfirmedFrames = 0;
    bool hasDesktop = false;
    ULONGLONG openedTick = 0;
    POINT position{};
    DXGI_OUTDUPL_POINTER_SHAPE_INFO shape{};
    std::unique_ptr<BYTE[]> pointerBytes;
    Ptr<ID3D11Texture2D> desktop, composite, patch;
    UINT patchW = 0, patchH = 0;

    void resetOutputState() {
        output.reset();
        acquiredFormat = DXGI_FORMAT_UNKNOWN;
        desktop.reset();
        composite.reset();
        patch.reset();
        patchW = patchH = 0;
        hasDesktop = false;
        pointerVisible = false;
        sawMouseUpdate = false;
        unconfirmedFrames = 0;
        pointerBytes.reset();
    }
    HRESULT open(HMONITOR monitor, int width, int height, Ptr<ID3D11Device> &dev,
                 Ptr<ID3D11DeviceContext> &ctx, bool highPrecision = false, bool allowPQ = false) {
        return openImpl(monitor, width, height, nullptr, dev, ctx, highPrecision, allowPQ);
    }
    HRESULT reopenOutput(HMONITOR monitor, int width, int height, ID3D11Device *existingDev) {
        if (!existingDev || !hasAdapterLuid) return DXGI_ERROR_UNSUPPORTED;
        resetOutputState();
        Ptr<ID3D11Device> unusedDev;
        Ptr<ID3D11DeviceContext> unusedCtx;
        return openImpl(monitor, width, height, existingDev, unusedDev, unusedCtx, false, false);
    }
    HRESULT openImpl(HMONITOR monitor, int width, int height, ID3D11Device *existingDev,
                     Ptr<ID3D11Device> &dev, Ptr<ID3D11DeviceContext> &ctx,
                     bool highPrecision, bool allowPQ) {
        Ptr<IDXGIFactory1> factory;
        CHECK(CreateDXGIFactory1(__uuidof(IDXGIFactory1), factory.out()));
        for (UINT i = 0;; ++i) {
            Ptr<IDXGIAdapter1> adapter;
            HRESULT hr = factory->EnumAdapters1(i, adapter.put());
            if (hr == DXGI_ERROR_NOT_FOUND) return DXGI_ERROR_UNSUPPORTED;
            CHECK(hr);
            DXGI_ADAPTER_DESC1 ad{};
            CHECK(adapter->GetDesc1(&ad));
            if (existingDev &&
                (ad.AdapterLuid.LowPart != adapterLuid.LowPart ||
                 ad.AdapterLuid.HighPart != adapterLuid.HighPart))
                continue;
            for (UINT j = 0;; ++j) {
                Ptr<IDXGIOutput> candidate;
                hr = adapter->EnumOutputs(j, candidate.put());
                if (hr == DXGI_ERROR_NOT_FOUND) break;
                CHECK(hr);
                DXGI_OUTPUT_DESC desc{};
                CHECK(candidate->GetDesc(&desc));
                if (desc.Monitor != monitor || !desc.AttachedToDesktop) continue;
                Ptr<IDXGIOutput1> out;
                CHECK(candidate->QueryInterface(__uuidof(IDXGIOutput1), out.out()));
                ID3D11Device *targetDev = existingDev;
                if (!targetDev) {
                    CHECK(captureDevice(adapter.p, dev, ctx));
                    targetDev = dev.p;
                }
                if (highPrecision) {
                    Ptr<IDXGIOutput5> extended;
                    CHECK(out->QueryInterface(__uuidof(IDXGIOutput5), extended.out()));
                    // Offer RGB10 only on a verified full-range PQ/BT.2020 output.
                    constexpr DXGI_FORMAT formats[] = {DXGI_FORMAT_R16G16B16A16_FLOAT,
                        DXGI_FORMAT_B8G8R8A8_UNORM, DXGI_FORMAT_R10G10B10A2_UNORM};
                    CHECK(extended->DuplicateOutput1(targetDev, 0, allowPQ ? 3 : 2, formats, output.put()));
                } else {
                    CHECK(out->DuplicateOutput(targetDev, output.put()));
                }
                DXGI_OUTDUPL_DESC format{};
                output->GetDesc(&format);
                // GDI supplies oriented pixels on rotated outputs.
                if ((format.Rotation != DXGI_MODE_ROTATION_IDENTITY &&
                     format.Rotation != DXGI_MODE_ROTATION_UNSPECIFIED) ||
                    format.ModeDesc.Width != UINT(width) || format.ModeDesc.Height != UINT(height))
                    return DXGI_ERROR_UNSUPPORTED;
                acquiredFormat = format.ModeDesc.Format;
                if (highPrecision && acquiredFormat != DXGI_FORMAT_R16G16B16A16_FLOAT &&
                    !(allowPQ && acquiredFormat == DXGI_FORMAT_R10G10B10A2_UNORM))
                    return DXGI_ERROR_UNSUPPORTED;
                adapterLuid = ad.AdapterLuid;
                hasAdapterLuid = true;
                openedTick = GetTickCount64();
                return S_OK;
            }
        }
    }
    static bool validShape(const DXGI_OUTDUPL_POINTER_SHAPE_INFO &s, UINT n) {
        if (!s.Width || !s.Height || uint64_t(s.Pitch) * s.Height > n) return false;
        if (s.Type == DXGI_OUTDUPL_POINTER_SHAPE_TYPE_MONOCHROME)
            return s.Height % 2 == 0 && (uint64_t(s.Width) + 7) / 8 <= s.Pitch;
        return (s.Type == DXGI_OUTDUPL_POINTER_SHAPE_TYPE_COLOR ||
                s.Type == DXGI_OUTDUPL_POINTER_SHAPE_TYPE_MASKED_COLOR) &&
               uint64_t(s.Width) * 4 <= s.Pitch;
    }
    HRESULT updatePointer(const DXGI_OUTDUPL_FRAME_INFO &frame, bool needShape) {
        if (frame.LastMouseUpdateTime.QuadPart) {
            sawMouseUpdate = true;
            position = frame.PointerPosition.Position; // top-left, already hotspot-adjusted
            pointerVisible = frame.PointerPosition.Visible;
        }
        if (!frame.PointerShapeBufferSize) return S_OK;
        if (!needShape) {
            pointerBytes.reset();
            return S_OK;
        }
        UINT size = frame.PointerShapeBufferSize;
        if (size > 16U * 1024 * 1024) {
            pointerBytes.reset();
            return S_OK;
        }
        std::unique_ptr<BYTE[]> data(new (std::nothrow) BYTE[size]);
        if (!data) return E_OUTOFMEMORY;
        UINT used = 0;
        DXGI_OUTDUPL_POINTER_SHAPE_INFO nextShape{};
        HRESULT hr = output->GetFramePointerShape(size, data.get(), &used, &nextShape);
        if (FAILED(hr)) {
            pointerBytes.reset();
            return duplicationMetadataFatal(hr) ? hr : S_OK;
        }
        if (!used || used > size || !validShape(nextShape, used)) {
            pointerBytes.reset();
            return S_OK;
        }
        shape = nextShape;
        pointerBytes = std::move(data);
        return S_OK;
    }
    DupFrameAction frameAction(bool desktopUpdated, bool &exclude, const DesktopCursorObservation &cursor,
                               bool deliveredInitial, bool initialWaitElapsed) {
        // The first presentation can precede DXGI's first pointer update.
        // Only count fresh desktops with a known visible OS cursor. Once we
        // include it, later hardware pointer updates use the compositor.
        if (desktopUpdated && exclude && !sawMouseUpdate) {
            if (pointerVisible || !cursor.ok || cursor.hidden())
                unconfirmedFrames = 0;
            else if (++unconfirmedFrames == 2)
                exclude = false;
        }
        bool separatePlane = duplicationSeparatePlane(exclude, pointerVisible, cursor.hidden());
        return duplicationFrameAction(desktopUpdated, exclude, separatePlane, bool(pointerBytes),
                                      hasDesktop && desktop.p, deliveredInitial, initialWaitElapsed);
    }
    HRESULT cacheDesktop(ID3D11Device *dev, ID3D11DeviceContext *ctx, ID3D11Texture2D *src,
                         int width, int height) {
        if (!desktop.p) {
            auto full = videoTexture(width, height, DXGI_FORMAT_B8G8R8A8_UNORM);
            full.BindFlags = D3D11_BIND_RENDER_TARGET;
            CHECK(dev->CreateTexture2D(&full, nullptr, desktop.put()));
        }
        ctx->CopyResource(desktop.p, src);
        return S_OK;
    }
    static void draw(const DXGI_OUTDUPL_POINTER_SHAPE_INFO &s, const BYTE *data,
                     UINT x, UINT y, UINT w, UINT h, BYTE *dest, UINT pitch) {
        for (UINT row = 0; row < h; ++row) {
            auto src = data + size_t(row + y) * s.Pitch;
            auto p = dest + size_t(row) * pitch;
            for (UINT col = x; col < x + w; ++col, p += 4) {
                if (s.Type == DXGI_OUTDUPL_POINTER_SHAPE_TYPE_MONOCHROME) {
                    BYTE bit = BYTE(0x80 >> (col % 8));
                    bool keep = src[col / 8] & bit;
                    bool invert = src[size_t(s.Height / 2) * s.Pitch + col / 8] & bit;
                    for (int k = 0; k < 3; ++k)
                        p[k] = (keep ? p[k] : 0) ^ (invert ? 255 : 0);
                } else {
                    auto pixel = src + size_t(col) * 4;
                    BYTE a = pixel[3];
                    for (int k = 0; k < 3; ++k) {
                        if (s.Type == DXGI_OUTDUPL_POINTER_SHAPE_TYPE_MASKED_COLOR)
                            p[k] = a ? p[k] ^ pixel[k] : pixel[k];
                        else
                            p[k] = BYTE((pixel[k] * a + p[k] * (255 - a) + 127) / 255);
                    }
                }
            }
        }
    }
    HRESULT withPointer(ID3D11Device *dev, ID3D11DeviceContext *ctx, ID3D11Texture2D *desktop,
                        int width, int height, ID3D11Texture2D **image) {
        *image = desktop;
        if (!pointerVisible) return S_OK;
        if (!pointerBytes) return LR_CAPTURE_LOST;
        UINT h = shape.Type == DXGI_OUTDUPL_POINTER_SHAPE_TYPE_MONOCHROME ? shape.Height / 2 : shape.Height;
        int left = std::max<LONG>(0, position.x), top = std::max<LONG>(0, position.y);
        int right = int(std::min<int64_t>(width, int64_t(position.x) + shape.Width));
        int bottom = int(std::min<int64_t>(height, int64_t(position.y) + h));
        if (left >= right || top >= bottom) return S_OK;
        UINT w = UINT(right - left), rows = UINT(bottom - top);
        if (!composite.p) {
            auto full = videoTexture(width, height, DXGI_FORMAT_B8G8R8A8_UNORM);
            full.BindFlags = D3D11_BIND_RENDER_TARGET;
            CHECK(dev->CreateTexture2D(&full, nullptr, composite.put()));
        }
        if (!patch.p || patchW < w || patchH < rows) {
            auto stage = videoTexture(w, rows, DXGI_FORMAT_B8G8R8A8_UNORM);
            stage.Usage = D3D11_USAGE_STAGING;
            stage.CPUAccessFlags = D3D11_CPU_ACCESS_READ | D3D11_CPU_ACCESS_WRITE;
            CHECK(dev->CreateTexture2D(&stage, nullptr, patch.put()));
            patchW = w;
            patchH = rows;
        }
        D3D11_BOX box{UINT(left), UINT(top), 0, UINT(right), UINT(bottom), 1};
        ctx->CopyResource(composite.p, desktop);
        ctx->CopySubresourceRegion(patch.p, 0, 0, 0, 0, desktop, 0, &box);
        D3D11_MAPPED_SUBRESOURCE m{};
        CHECK(ctx->Map(patch.p, 0, D3D11_MAP_READ_WRITE, 0, &m));
        draw(shape, pointerBytes.get(), UINT(left - position.x), UINT(top - position.y),
             w, rows, static_cast<BYTE *>(m.pData), m.RowPitch);
        ctx->Unmap(patch.p, 0);
        D3D11_BOX source{0, 0, 0, w, rows, 1};
        ctx->CopySubresourceRegion(composite.p, 0, left, top, 0, patch.p, 0, &source);
        *image = composite.p;
        return S_OK;
    }
};
