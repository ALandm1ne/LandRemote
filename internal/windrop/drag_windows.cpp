//go:build windows && amd64 && cgo

#include <windows.h>
#include <ole2.h>
#include <stddef.h>
#include <new>
#include "drag_abi.h"
#include "_cgo_export.h"

static_assert(sizeof(uintptr_t) == 8);
static_assert(sizeof(LRDragRequestV1) == 56 && alignof(LRDragRequestV1) == 8);
static_assert(sizeof(LRDragResultV1) == 32 && alignof(LRDragResultV1) == 8);
#define CHECK_REQ(member, offset) static_assert(offsetof(LRDragRequestV1, member) == offset)
#define CHECK_RES(member, offset) static_assert(offsetof(LRDragResultV1, member) == offset)
CHECK_REQ(size,0); CHECK_REQ(flags,4); CHECK_REQ(operation,8);
CHECK_REQ(x,16); CHECK_REQ(y,20); CHECK_REQ(target_pid,24);
CHECK_REQ(reserved,28); CHECK_REQ(target_hwnd,32);
CHECK_REQ(data_object,40); CHECK_REQ(callback_id,48);
CHECK_RES(size,0); CHECK_RES(hr,4); CHECK_RES(effect,8); CHECK_RES(state,12);
CHECK_RES(operation,16); CHECK_RES(reason,24); CHECK_RES(reserved,28);
#undef CHECK_REQ
#undef CHECK_RES

namespace {
bool held(int key) { return (GetAsyncKeyState(key) & 0x8000) != 0; }

bool conflict() {
    return held(VK_CONTROL) || held(VK_SHIFT) || held(VK_MENU) ||
           held(VK_LWIN) || held(VK_RWIN) || held(VK_RBUTTON) ||
           held(VK_MBUTTON) || held(VK_XBUTTON1) || held(VK_XBUTTON2);
}

class Source final : public IDropSource, public IDropSourceNotify {
    LONG refs = 1;
    const uint64_t id;
public:
    explicit Source(uint64_t callback) : id(callback) {}
    HRESULT STDMETHODCALLTYPE QueryInterface(REFIID iid, void **out) override {
        if (!out) return E_POINTER;
        *out = nullptr;
        if (iid == IID_IUnknown || iid == IID_IDropSource) {
            *out = static_cast<IDropSource*>(this);
        } else if (iid == IID_IDropSourceNotify) {
            *out = static_cast<IDropSourceNotify*>(this);
        } else return E_NOINTERFACE;
        AddRef();
        return S_OK;
    }
    ULONG STDMETHODCALLTYPE AddRef() override { return InterlockedIncrement(&refs); }
    ULONG STDMETHODCALLTYPE Release() override {
        ULONG count = InterlockedDecrement(&refs);
        if (count == 0) delete this;
        return count;
    }
    HRESULT STDMETHODCALLTYPE QueryContinueDrag(BOOL escape, DWORD keys) override {
        POINT cursor{};
        HWND hit = nullptr;
        if (escape || conflict() || (keys & ~MK_LBUTTON) != 0) {
            lr_drag_callback_v1(id, 5, keys, 0, 0);
            return DRAGDROP_S_CANCEL;
        }
        if (!(keys & MK_LBUTTON) && GetPhysicalCursorPos(&cursor)) hit = WindowFromPhysicalPoint(cursor);
        switch (lr_drag_callback_v1(id, 1, keys, reinterpret_cast<uintptr_t>(hit), 0)) {
        case 0: return S_OK;
        case 1: return DRAGDROP_S_DROP;
        default: return DRAGDROP_S_CANCEL;
        }
    }
    HRESULT STDMETHODCALLTYPE GiveFeedback(DWORD effect) override {
        lr_drag_callback_v1(id, 2, 0, 0, effect);
        return DRAGDROP_S_USEDEFAULTCURSORS;
    }
    HRESULT STDMETHODCALLTYPE DragEnterTarget(HWND window) override {
        return lr_drag_callback_v1(id, 3, 0, reinterpret_cast<uintptr_t>(window), 0) == 0 ? S_OK : E_ABORT;
    }
    HRESULT STDMETHODCALLTYPE DragLeaveTarget() override {
        lr_drag_callback_v1(id, 4, 0, 0, 0);
        return S_OK;
    }
};

struct DragRefs {
    IDataObject *data;
    Source *source;
    ~DragRefs() { source->Release(); data->Release(); }
};
}

extern "C" int32_t lr_do_drag_drop_v1(const LRDragRequestV1 *r, LRDragResultV1 *out) {
    if (!r || !out || r->size != sizeof(*r) || out->size != sizeof(*out) ||
        r->flags != 1 || r->reserved || !r->operation || !r->target_pid ||
        !r->target_hwnd || !r->data_object || !r->callback_id) return -1;
    try {
        Source *source = new (std::nothrow) Source(r->callback_id);
        if (!source) return -2;
        auto data = reinterpret_cast<IDataObject*>(r->data_object);
        data->AddRef();
        DragRefs refs{data, source};
        DWORD effect = DROPEFFECT_NONE;
        HRESULT hr = DoDragDrop(data, source, DROPEFFECT_COPY, &effect);
        // Only the Go extraction state machine can decide completion.
        uint32_t state = 9; // Unknown
        if (hr == DRAGDROP_S_CANCEL) state = 2;
        if (hr == DRAGDROP_S_DROP) state = effect == DROPEFFECT_COPY ? 3 : 1;
        *out = {sizeof(*out), static_cast<int32_t>(hr), effect, state, r->operation, 0, 0};
        return 0;
    } catch (...) { return -3; }
}

// Keep dispatching on this STA while an async or delayed target is reading.
// Bound each pass so cancellation cannot starve under message pressure.
extern "C" int lr_pump_drag() {
    if (MsgWaitForMultipleObjectsEx(0, nullptr, 25, QS_ALLINPUT, MWMO_INPUTAVAILABLE) == WAIT_FAILED)
        return 0;
    MSG m{};
    for (int i=0; i<64 && PeekMessageW(&m, nullptr, 0, 0, PM_REMOVE); ++i) {
        if (m.message == WM_QUIT) return 0;
        TranslateMessage(&m);
        DispatchMessageW(&m);
    }
    return 1;
}

namespace {
struct Card {
    HWND window;
    ~Card() {
        if (GetCapture() == window) ReleaseCapture();
        DestroyWindow(window);
    }
};

int arm(HWND card, uint64_t callback) {
    POINT down{};
    bool pressed = false;
    ShowWindow(card, SW_SHOWNOACTIVATE);
    while (lr_drag_current_v1(callback)) {
        if (!IsWindowVisible(card) || held(VK_ESCAPE) || conflict()) return 0;
        if (MsgWaitForMultipleObjectsEx(0, nullptr, 25, QS_ALLINPUT, MWMO_INPUTAVAILABLE) == WAIT_FAILED)
            return -1;
        MSG m{};
        for (int i=0; i<64 && PeekMessageW(&m, nullptr, 0, 0, PM_REMOVE); ++i) {
            if (m.message == WM_QUIT) return 0;
            if (m.hwnd == card) {
                if (m.message == WM_CLOSE || m.message == WM_CANCELMODE || m.message == WM_LBUTTONUP)
                    return 0;
                if (m.message == WM_LBUTTONDOWN && !pressed) {
                    if (!held(VK_LBUTTON) || conflict() || GetCapture() ||
                        !GetCursorPos(&down) || WindowFromPoint(down) != card) return 0;
                    SetCapture(card);
                    if (GetCapture() != card) return 0;
                    pressed = true;
                    continue;
                }
            }
            TranslateMessage(&m);
            DispatchMessageW(&m);
        }
        if (pressed) {
            POINT at{};
            if (GetCapture() != card || !held(VK_LBUTTON) || !GetCursorPos(&at)) return 0;
            if (labs(at.x-down.x) >= GetSystemMetrics(SM_CXDRAG) ||
                labs(at.y-down.y) >= GetSystemMetrics(SM_CYDRAG)) return conflict() ? 0 : 1;
        }
    }
    return 0;
}
}

extern "C" int lr_source_card(int32_t x, int32_t y, uint64_t callback) {
    try {
        if (!callback || held(VK_LBUTTON) || conflict() || GetCapture()) return 0;
        MONITORINFO monitor{};
        monitor.cbSize = sizeof(monitor);
        if (!GetMonitorInfoW(MonitorFromPoint({x,y}, MONITOR_DEFAULTTONULL), &monitor)) return -1;
        RECT w = monitor.rcWork;
        constexpr LONG width=208, height=48, gap=24;
        LONG left = x+gap+width <= w.right ? x+gap : x-gap-width;
        LONG top = y-height/2;
        if (top<w.top) top=w.top;
        if (top+height>w.bottom) top=w.bottom-height;
        if (left<w.left || top<w.top) return -1;
        HWND window = CreateWindowExW(WS_EX_NOACTIVATE | WS_EX_TOOLWINDOW | WS_EX_TOPMOST,
            L"STATIC", L"Drag files to the selected target",
            WS_POPUP | WS_BORDER | SS_CENTER | SS_CENTERIMAGE | SS_NOTIFY,
            left, top, width, height, nullptr, nullptr, GetModuleHandleW(nullptr), nullptr);
        if (!window) return -1;
        Card card{window};
        return arm(window, callback);
    } catch (...) { return -1; }
}
