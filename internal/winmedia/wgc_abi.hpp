// Minimal Windows.Graphics.Capture ABI not included in the portable MinGW SDK.
// Method order/IIDs from Microsoft Windows metadata (windows-rs, Graphics/Capture).
// Only used on Windows x64. Desktop capture binds the primary HMONITOR; the picker is a separate source.
#pragma once
#include <inspectable.h>
#include <roapi.h>
#include <winstring.h>
#include <asyncinfo.h>
#include <utility>
namespace wgc {
struct Size {
    int32_t w, h;
};
struct Item : IInspectable {
    virtual HRESULT STDMETHODCALLTYPE Name(HSTRING *) = 0;
    virtual HRESULT STDMETHODCALLTYPE GetSize(Size *) = 0;
    virtual HRESULT STDMETHODCALLTYPE Closed(IUnknown *, int64_t *) = 0;
    virtual HRESULT STDMETHODCALLTYPE RemoveClosed(int64_t) = 0;
};
struct ItemInterop : IUnknown {
    virtual HRESULT STDMETHODCALLTYPE CreateForWindow(HWND, REFIID, void **) = 0;
    virtual HRESULT STDMETHODCALLTYPE CreateForMonitor(HMONITOR, REFIID, void **) = 0;
};
constexpr GUID itemInterop = {0x3628e81b, 0x3cac, 0x4c60, {0xb7, 0xf4, 0x23, 0xce, 0x0e, 0x0c, 0x33, 0x56}};
constexpr GUID itemIID = {0x79c3f95b, 0x31f7, 0x4ec2, {0xa4, 0x64, 0x63, 0x2e, 0xf5, 0xd3, 0x07, 0x60}};
struct Operation : IInspectable {
    virtual HRESULT STDMETHODCALLTYPE SetCompleted(IUnknown *) = 0;
    virtual HRESULT STDMETHODCALLTYPE GetCompleted(IUnknown **) = 0;
    virtual HRESULT STDMETHODCALLTYPE Results(Item **) = 0;
};
struct Picker : IInspectable {
    virtual HRESULT STDMETHODCALLTYPE Pick(Operation **) = 0;
};
struct Owner : IUnknown {
    virtual HRESULT STDMETHODCALLTYPE Initialize(HWND) = 0;
};
struct Frame : IInspectable {
    virtual HRESULT STDMETHODCALLTYPE Surface(IInspectable **) = 0;
    virtual HRESULT STDMETHODCALLTYPE Time(int64_t *) = 0;
    virtual HRESULT STDMETHODCALLTYPE ContentSize(Size *) = 0;
};
struct SessionStatics : IInspectable {
    virtual HRESULT STDMETHODCALLTYPE Supported(unsigned char *) = 0;
};
constexpr GUID sessionStatics = {
    0x2224a540, 0x5974, 0x49aa, {0xb2, 0x32, 0x08, 0x82, 0x53, 0x6f, 0x4c, 0xb5}};
struct Session : IInspectable {
    virtual HRESULT STDMETHODCALLTYPE Start() = 0;
};
// Microsoft Windows metadata: IInspectable slots 0..5, getter 6, setter 7.
// WinRT Boolean is one byte, not Win32 BOOL.
struct Session2 : IInspectable {
    virtual HRESULT STDMETHODCALLTYPE get_IsCursorCaptureEnabled(unsigned char *) = 0;
    virtual HRESULT STDMETHODCALLTYPE put_IsCursorCaptureEnabled(unsigned char) = 0;
};
constexpr GUID session2IID = {0x2c39ae40, 0x7d2e, 0x5044, {0x80, 0x4e, 0x8b, 0x67, 0x99, 0xd4, 0xcf, 0x9e}};
struct Session3 : IInspectable {
    virtual HRESULT STDMETHODCALLTYPE get_IsBorderRequired(unsigned char *) = 0;
    virtual HRESULT STDMETHODCALLTYPE put_IsBorderRequired(unsigned char) = 0;
};
constexpr GUID session3IID = {0xf2cdd966, 0x22ae, 0x5ea1, {0x95, 0x96, 0x3a, 0x28, 0x93, 0x44, 0xc3, 0xbe}};
inline void disableBorder(Session *session) {
    Ptr<Session3> options;
    if (SUCCEEDED(session->QueryInterface(session3IID, options.out())))
        options->put_IsBorderRequired(0);
}
enum class CursorProbe { InVideo, Separate, FreshSession };
// A failed write/readback leaves the current session in an unknown state.
// Only a fresh default session can then safely be advertised as in-video.
template<class Options> CursorProbe excludeCursor(Options *options) {
    if (!options) return CursorProbe::InVideo;
    unsigned char enabled = 1;
    if (SUCCEEDED(options->put_IsCursorCaptureEnabled(0)) &&
        SUCCEEDED(options->get_IsCursorCaptureEnabled(&enabled)) && enabled == 0)
        return CursorProbe::Separate;
    return CursorProbe::FreshSession;
}
struct Pool : IInspectable {
    virtual HRESULT STDMETHODCALLTYPE Recreate(IInspectable *, int, int, Size) = 0;
    virtual HRESULT STDMETHODCALLTYPE Next(Frame **) = 0;
    virtual HRESULT STDMETHODCALLTYPE Arrived(IUnknown *, int64_t *) = 0;
    virtual HRESULT STDMETHODCALLTYPE RemoveArrived(int64_t) = 0;
    virtual HRESULT STDMETHODCALLTYPE CreateSession(Item *, Session **) = 0;
};
struct PoolFactory : IInspectable {
    virtual HRESULT STDMETHODCALLTYPE FreeThreaded(IInspectable *, int, int, Size, Pool **) = 0;
};
struct Access : IUnknown {
    virtual HRESULT STDMETHODCALLTYPE Interface(REFIID, void **) = 0;
};
struct Closable : IInspectable {
    virtual HRESULT STDMETHODCALLTYPE Close() = 0;
};
constexpr GUID owner = {0x3e68d4bd, 0x7135, 0x4d10, {0x80, 0x18, 0x9f, 0xb6, 0xd9, 0xf3, 0x3f, 0xa1}};
constexpr GUID picker = {0x5a1711b3, 0xad79, 0x4b4a, {0x93, 0x36, 0x13, 0x18, 0xfd, 0xde, 0x35, 0x39}};
constexpr GUID poolFactory = {
    0x589b103f, 0x6bbc, 0x5df5, {0xa9, 0x91, 0x02, 0xe2, 0x8b, 0x3b, 0x66, 0xd5}};
constexpr GUID access = {0xa9b3d012, 0x3df2, 0x4ee3, {0xb8, 0xd1, 0x86, 0x95, 0xf4, 0x57, 0xd3, 0xc1}};
constexpr GUID closable = {0x30d5a829, 0x7fa4, 0x4026, {0x83, 0xbb, 0xd7, 0x5b, 0xae, 0x4e, 0xa9, 0x9e}};
constexpr GUID closedHandler = {
    0xe9c610c0, 0xa68c, 0x5bd9, {0x80, 0x21, 0x85, 0x89, 0x34, 0x6e, 0xee, 0xe2}};
inline HRESULT close(IUnknown *p) {
    if (p) {
        Ptr<Closable> c;
        HRESULT hr = p->QueryInterface(closable, c.out());
        return FAILED(hr) ? hr : c->Close();
    }
    return S_OK;
}
inline HRESULT drainFrames(Pool *pool, Ptr<Frame> &latest) {
    for (int i = 0; i < 4; ++i) {
        Ptr<Frame> next;
        HRESULT hr = pool->Next(next.put());
        if (FAILED(hr)) {
            close(latest.p);
            latest.reset();
            return hr;
        }
        if (!next.p) break;
        hr = close(latest.p);
        if (FAILED(hr)) {
            close(next.p);
            latest.reset();
            return hr;
        }
        std::swap(latest.p, next.p);
    }
    return latest.p ? S_OK : S_FALSE;
}
struct Str {
    HSTRING s = nullptr;
    HRESULT set(const wchar_t *p) { return WindowsCreateString(p, (UINT32)wcslen(p), &s); }
    ~Str() { WindowsDeleteString(s); }
};
} // namespace wgc
extern "C" HRESULT WINAPI CreateDirect3D11DeviceFromDXGIDevice(IDXGIDevice *, IInspectable **);
