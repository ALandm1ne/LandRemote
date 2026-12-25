//go:build windows && cgo

#include "common.hpp"
#include "video_processor.hpp"
#include "decode_surface.h"
#include "viewer_keyboard.hpp"
#include "viewer_cursor.hpp"
#include <imm.h>
#include <shellapi.h>
#ifdef LANDREMOTE_OWN_WINDOW_TEST
#include <shlobj.h>
#endif
#include <vector>
extern "C" void goViewerFiles(uintptr_t, uint16_t*, int, int, int32_t, int32_t);
#include <dxgi1_2.h>
#include <dwmapi.h>
#include <windowsx.h>
#include <algorithm>
#include <memory>
#include <string>

// Center the aspect fit on whole physical pixels. For even clients, keep the
// letterbox symmetric so the client center maps to the video center.
static RECT videoViewport(int cw, int ch, int fw, int fh) {
    int vw = cw, vh = ch;
    if (int64_t(cw) * fh <= int64_t(ch) * fw) {
        vh = std::max(1, int(int64_t(cw) * fh / fw));
        if (ch % 2 == 0 && vh > 1) vh &= ~1;
    } else {
        vw = std::max(1, int(int64_t(ch) * fw / fh));
        if (cw % 2 == 0 && vw > 1) vw &= ~1;
    }
    int x = (cw - vw) / 2, y = (ch - vh) / 2;
    return {x, y, x + vw, y + vh};
}

struct LRWindow {
    HWND hwnd = nullptr, choose = nullptr, revoke = nullptr;
    bool clicked = false, revoked = false, controlViewer = false, overflow = false, marking = false;
    uintptr_t filesHandle = 0;
    bool audioEnabled = false, audioMuted = false;
    const wchar_t *viewerTitle = nullptr;
    CursorCache cursors;
    int cursorOwner = 0, cursorKind = LR_CURSOR_SYSTEM;
    HCURSOR cursorHandle = nullptr;
    bool cursorApplied = false;
    void refreshCursor();
    bool applyCursor(int hit, POINT screen, bool own);
    KeyboardRoute keyboard;
    std::array<uint8_t, 768> supportedKeys{}; // set once, from the transport scan mapping
    HHOOK hook = nullptr;
    HIMC savedIME = nullptr;
    bool keyboardConfigured = false, keyboardActive = false;
    void captureKeyboard(bool enable);
    void lockState() { queue({LR_LOCKS, (GetKeyState(VK_CAPITAL)&1) | ((GetKeyState(VK_NUMLOCK)&1)<<1) | ((GetKeyState(VK_SCROLL)&1)<<2)}); }
    int focus = -1;
    unsigned buttons = 0, first = 0, count = 0;
    static constexpr unsigned capacity = 512;
    LREvent events[capacity]{};
    uint64_t mark = 0;
    void queue(LREvent e) {
        if (overflow) return;
        unsigned tail = (first + count) % capacity;
        if (count && e.kind == LR_ABSOLUTE && events[(tail + capacity - 1) % capacity].kind == LR_ABSOLUTE) {
            events[(tail + capacity - 1) % capacity] = e;
        } else if (count == capacity) overflow = true;
        else { events[tail] = e; ++count; }
    }
    void setFocus(bool on) {
        if (focus != int(on)) {
            focus = on;
            if (!on) {
                cursorOwner = 0;
                refreshCursor();
                captureKeyboard(false);
            }
            queue({LR_FOCUS, 0, on});
        }
    }
    Ptr<ID3D11Device> dev;
    Ptr<ID3D11DeviceContext> ctx;
    Ptr<IDXGISwapChain> swap;
    Ptr<ID3D11Texture2D> back;
    Ptr<ID3D11Texture2D> upload;
    Ptr<ID3D11Texture2D> uploadStage;
    VideoProcessor video;
    Ptr<ID3D11VideoProcessorInputView> videoInput;
    Ptr<ID3D11VideoProcessorOutputView> videoOutput;
    landremote::decoder::SurfaceLease retained;
    LRViewerTransfers transfers{};
    bool hardwareVideo = false, surfaceViews = false, repaint = false;
    bool sizing = false;
    HRESULT paintError = S_OK;
    std::unique_ptr<uint32_t[]> pixels;
    size_t pixelCapacity = 0;
    int clientW = 0, clientH = 0, bufferW = 0, bufferH = 0;
    int frameW = W, frameH = H, renderW = 0, renderH = 0;
    RECT published{};
    bool viewer = false, viewportValid = false, fullscreen = false;
    std::array<bool,768> consumed{};
    DWORD savedStyle = 0, savedExStyle = 0;
    WINDOWPLACEMENT savedPlacement{sizeof(WINDOWPLACEMENT)};
#ifdef LANDREMOTE_OWN_WINDOW_TEST
    bool offscreenTest = false;
#endif
    ~LRWindow() {
        if (IsWindow(hwnd))
            DestroyWindow(hwnd);
        if (cursors.clock && cursors.owns(GetCursor()))
            SetCursor(systemCursor(1));
    }
};
HWND lr_hwnd(LRWindow *w) { return w->hwnd; }
constexpr int chooseID = 101, revokeID = 102;
static bool focused(HWND hwnd) {
    return GetForegroundWindow() == hwnd && !IsIconic(hwnd) && GetFocus() == hwnd;
}
bool LRWindow::applyCursor(int hit, POINT screen, bool own) {
    POINT p = screen;
    bool inside = viewportValid && ScreenToClient(hwnd, &p) && PtInRect(&published, p);
    auto route = routeCursor(controlViewer, hit, IsWindowVisible(hwnd), IsIconic(hwnd),
                             focus == 1 && focused(hwnd), inside, own, cursorOwner, cursorKind);
    if (route == CursorRoute::PassThrough)
        return false;
    HCURSOR selected = route == CursorRoute::Hide ? nullptr : cursorHandle ? cursorHandle : systemCursor(1);
    if (!cursorApplied || GetCursor() != selected)
        SetCursor(selected);
    cursorApplied = true;
    return true;
}
void LRWindow::refreshCursor() {
    if (!hwnd || (!cursorApplied && !cursorOwner))
        return;
    POINT p{};
    if (!GetCursorPos(&p))
        return;
    // Never assign a cursor to another application's window or a titlebar.
    if (WindowFromPoint(p) != hwnd) {
        cursorApplied = false;
        return;
    }
    int hit = int(SendMessageW(hwnd, WM_NCHITTEST, 0, MAKELPARAM(p.x, p.y)));
    if (!applyCursor(hit, p, true) && cursorApplied) {
        cursorApplied = false;
        DefWindowProcW(hwnd, WM_SETCURSOR, reinterpret_cast<WPARAM>(hwnd), MAKELPARAM(hit, WM_MOUSEMOVE));
    }
}
extern "C" void lr_refresh_cursor(LRWindow *w) { w->refreshCursor(); }
extern "C" void lr_window_cursor(LRWindow *w, int owner, int kind, int system, int width, int height, int x,
                                 int y, const uint8_t *rgba, size_t n) {
    w->cursorOwner = owner;
    w->cursorKind = kind;
    w->cursorHandle = nullptr;
    if (owner == LR_CURSOR_SEPARATE && kind == LR_CURSOR_SYSTEM)
        w->cursorHandle = systemCursor(system);
    if (owner == LR_CURSOR_SEPARATE && kind == LR_CURSOR_RGBA)
        w->cursorHandle = w->cursors.get(rgba, n, width, height, x, y, GetCursor());
    w->refreshCursor();
}
static void clientChanged(LRWindow &w, HWND hwnd) {
    w.viewportValid = false;
    w.repaint = true;
    w.refreshCursor();
    RECT r{};
    if (!IsIconic(hwnd))
        GetClientRect(hwnd, &r);
    w.clientW = r.right;
    w.clientH = r.bottom;
}
static HotkeyMods currentHotkeyMods(LPARAM lp) {
    auto down = [](int vk) { return (GetKeyState(vk) & 0x8000) != 0; };
    return hotkeyModsFromKeys(down(VK_LCONTROL), down(VK_RCONTROL), down(VK_LMENU), down(VK_RMENU),
                              (lp & (1LL << 29)) != 0, down(VK_SHIFT), down(VK_LWIN) || down(VK_RWIN));
}
static UINT resolveProcessKey(HWND hwnd, UINT scan) {
    using ImmGetVK = UINT(WINAPI *)(HWND);
    static const auto immGetVK = []() -> ImmGetVK {
        HMODULE m = GetModuleHandleW(L"imm32.dll");
        return m ? reinterpret_cast<ImmGetVK>(GetProcAddress(m, "ImmGetVirtualKey")) : nullptr;
    }();
    if (immGetVK && hwnd) {
        UINT vk = immGetVK(hwnd);
        if (vk != VK_PROCESSKEY && vk != 0) return vk;
    }
    return MapVirtualKeyW(scan, MAPVK_VSC_TO_VK_EX);
}
static bool refitFullscreen(LRWindow &w, HWND hwnd, const RECT *hint) {
    if (!w.viewer || !w.fullscreen || !IsWindow(hwnd) || IsIconic(hwnd)) return false;
    HMONITOR mon = hint ? MonitorFromRect(hint, MONITOR_DEFAULTTONEAREST) : nullptr;
    if (!mon) mon = MonitorFromWindow(hwnd, MONITOR_DEFAULTTONEAREST);
    MONITORINFO mi{sizeof(MONITORINFO)};
    if (!mon || !GetMonitorInfoW(mon, &mi)) return false;
    SetWindowPos(hwnd, nullptr, mi.rcMonitor.left, mi.rcMonitor.top,
                 mi.rcMonitor.right - mi.rcMonitor.left, mi.rcMonitor.bottom - mi.rcMonitor.top,
                 SWP_NOZORDER | SWP_NOACTIVATE | SWP_NOOWNERZORDER | SWP_FRAMECHANGED);
    clientChanged(w, hwnd);
    return true;
}
static bool toggleFullscreen(LRWindow &w, HWND hwnd) {
    if (!w.viewer || !IsWindow(hwnd) || IsIconic(hwnd)) return false;
    const bool visible = IsWindowVisible(hwnd) != FALSE;
    if (!w.fullscreen) {
        MONITORINFO mi{sizeof(MONITORINFO)};
        HMONITOR mon = MonitorFromWindow(hwnd, MONITOR_DEFAULTTONEAREST);
        WINDOWPLACEMENT wp{sizeof(WINDOWPLACEMENT)};
        if (!mon || !GetMonitorInfoW(mon, &mi) || !GetWindowPlacement(hwnd, &wp)) return false;
        const DWORD style = DWORD(GetWindowLongPtrW(hwnd, GWL_STYLE));
        const DWORD exStyle = DWORD(GetWindowLongPtrW(hwnd, GWL_EXSTYLE));
        w.savedStyle = style;
        w.savedExStyle = exStyle;
        w.savedPlacement = wp;
        w.fullscreen = true;
        SetWindowLongPtrW(hwnd, GWL_STYLE, LONG_PTR(style & ~(WS_OVERLAPPEDWINDOW | WS_MAXIMIZE)));
        SetWindowLongPtrW(hwnd, GWL_EXSTYLE,
                          LONG_PTR(exStyle & ~(WS_EX_DLGMODALFRAME | WS_EX_WINDOWEDGE | WS_EX_CLIENTEDGE | WS_EX_STATICEDGE)));
        UINT flags = SWP_NOOWNERZORDER | SWP_FRAMECHANGED | (visible ? 0u : (SWP_NOZORDER | SWP_NOACTIVATE));
        SetWindowPos(hwnd, HWND_TOP, mi.rcMonitor.left, mi.rcMonitor.top,
                     mi.rcMonitor.right - mi.rcMonitor.left, mi.rcMonitor.bottom - mi.rcMonitor.top, flags);
        clientChanged(w, hwnd);
        return true;
    }
    w.fullscreen = false;
    const DWORD curVis = DWORD(GetWindowLongPtrW(hwnd, GWL_STYLE)) & WS_VISIBLE;
    SetWindowLongPtrW(hwnd, GWL_STYLE, LONG_PTR((w.savedStyle & ~(WS_MAXIMIZE | WS_VISIBLE)) | curVis));
    SetWindowLongPtrW(hwnd, GWL_EXSTYLE, LONG_PTR(w.savedExStyle));
    WINDOWPLACEMENT restore = w.savedPlacement;
    if (!visible) restore.showCmd = SW_HIDE;
    else if (restore.showCmd == SW_HIDE) restore.showCmd = SW_SHOWNORMAL;
    SetWindowPlacement(hwnd, &restore);
    UINT flags = SWP_NOMOVE | SWP_NOSIZE | SWP_NOZORDER | SWP_NOOWNERZORDER | SWP_FRAMECHANGED |
                 (visible ? 0u : SWP_NOACTIVATE);
    SetWindowPos(hwnd, nullptr, 0, 0, 0, 0, flags);
    clientChanged(w, hwnd);
    return true;
}
static thread_local LRWindow *hookViewer = nullptr;
static constexpr UINT fullscreenMessage = WM_APP + 1;
extern "C" void lr_primary_pixels(int32_t *w, int32_t *h) {
    DEVMODEW dm{}; dm.dmSize = sizeof(dm);
    if (EnumDisplaySettingsW(nullptr, ENUM_CURRENT_SETTINGS, &dm)) {
        *w = dm.dmPelsWidth; *h = dm.dmPelsHeight;
    }
}
static constexpr UINT sendFilesMenuID = 0x0130;
extern "C" void lr_file_actions(LRWindow *w, uintptr_t handle) {
    if (!w->controlViewer || w->filesHandle == handle) return;
    w->filesHandle = handle;
    DragAcceptFiles(w->hwnd, handle != 0);
    if (auto menu = GetSystemMenu(w->hwnd, FALSE)) {
        if (handle) AppendMenuW(menu, MF_STRING, sendFilesMenuID, L"发送文件…");
        else DeleteMenu(menu, sendFilesMenuID, MF_BYCOMMAND);
    }
}
static constexpr UINT toggleAudioMuteMenuID = 0x0120;
extern "C" void lr_viewer_audio(LRWindow *w, int muted) {
    if (!w->viewer || (w->audioEnabled && w->audioMuted == bool(muted))) return;
    HMENU menu = GetSystemMenu(w->hwnd, FALSE);
    if (!w->audioEnabled && menu) {
        if (!w->controlViewer) AppendMenuW(menu, MF_SEPARATOR, 0, nullptr);
        AppendMenuW(menu, MF_STRING, toggleAudioMuteMenuID, L"Mute audio (Ctrl+Alt+M)");
    }
    w->audioEnabled = true;
    w->audioMuted = muted != 0;
    if (menu) CheckMenuItem(menu, toggleAudioMuteMenuID, MF_BYCOMMAND | (muted ? MF_CHECKED : MF_UNCHECKED));
    std::wstring title(w->viewerTitle);
    if (muted) title += L" [Muted]";
    SetWindowTextW(w->hwnd, title.c_str());
}
static constexpr UINT sendSASMenuID = 0x0110;
static void runShortcut(LRWindow &w, Shortcut cmd, bool fromHook) {
    if (cmd == Shortcut::fullscreen) {
        if (fromHook)
            PostMessageW(w.hwnd, fullscreenMessage, 0, 0);
        else
            toggleFullscreen(w, w.hwnd);
    } else if (cmd == Shortcut::mute) {
        w.queue({LR_TOGGLE_AUDIO_MUTE});
    } else if (cmd == Shortcut::sas) {
        if (w.controlViewer)
            w.queue({LR_SAS});
    } else
        w.queue({LR_BITRATE, cmd == Shortcut::increase ? 1 : cmd == Shortcut::decrease ? -1 : 0});
}
static PhysicalKey physical(UINT vk, UINT scan, bool ext) {
    if (vk == VK_CONTROL)
        vk = ext ? VK_RCONTROL : VK_LCONTROL;
    if (vk == VK_MENU)
        vk = ext ? VK_RMENU : VK_LMENU;
    if (vk == VK_SHIFT)
        vk = scan == 0x36 ? VK_RSHIFT : VK_LSHIFT;
    if (!scan) {
        UINT s = MapVirtualKeyW(vk, MAPVK_VK_TO_VSC_EX);
        scan = s & 255;
        ext = ext || (s >> 8) == 0xe0;
    }
    return {vk, scan, ext};
}
static bool routeKey(LRWindow &w, DWORD flags, PhysicalKey k, bool down, bool hook) {
    return w.keyboard.route(
        true, flags, k, down,
        [&](PhysicalKey key, bool d) { w.queue({LR_KEY, int(key.scan), d, key.ext, int(key.vk)}); },
        [&](Shortcut cmd) { runShortcut(w, cmd, hook); },
        (k.scan < 256 && w.supportedKeys[k.scan + (k.ext ? 256 : 0)]) ||
            (k.vk < 256 && w.supportedKeys[512 + k.vk]), w.audioEnabled);
}
static LRESULT CALLBACK viewerHook(int n, WPARAM msg, LPARAM lp) {
    auto *w = hookViewer;
    if (n == HC_ACTION && w && w->keyboardActive) {
        auto &k = *reinterpret_cast<const KBDLLHOOKSTRUCT *>(lp);
        if (!(k.flags & (LLKHF_INJECTED | LLKHF_LOWER_IL_INJECTED)) && IsWindowVisible(w->hwnd) &&
            !IsIconic(w->hwnd) && GetForegroundWindow() == w->hwnd && w->focus == 1 &&
            routeKey(*w, k.flags, physical(k.vkCode, k.scanCode, (k.flags & LLKHF_EXTENDED) != 0),
                     msg == WM_KEYDOWN || msg == WM_SYSKEYDOWN, true))
            return 1;
    }
    return CallNextHookEx(nullptr, n, msg, lp);
}
void LRWindow::captureKeyboard(bool enable) {
    enable = enable && keyboardConfigured && controlViewer && focus == 1 && IsWindowVisible(hwnd) &&
             !IsIconic(hwnd) && GetForegroundWindow() == hwnd;
    if (enable == keyboardActive)
        return;
    keyboardActive = enable;
    keyboard.reset();
    if (!enable) {
        if (hook) {
            UnhookWindowsHookEx(hook);
            hook = nullptr;
        }
        if (hookViewer == this)
            hookViewer = nullptr;
        ImmAssociateContext(hwnd, savedIME);
        savedIME = nullptr;
        return;
    }
    savedIME = ImmAssociateContext(hwnd, nullptr);
    for (UINT vk = 1; vk < 256; ++vk)
        if (GetAsyncKeyState(vk) & 0x8000)
            keyboard.preheld(vk);
#ifndef LANDREMOTE_OWN_WINDOW_TEST
    hookViewer = this;
    hook = SetWindowsHookExW(WH_KEYBOARD_LL, viewerHook, GetModuleHandleW(nullptr), 0);
#endif
    lockState();
}
extern "C" void lr_keyboard_map(LRWindow *w, const uint8_t *map) {
    std::copy_n(map, w->supportedKeys.size(), w->supportedKeys.begin());
    w->keyboardConfigured = true;
}
extern "C" int lr_keyboard_active(LRWindow *w, int active) {
    w->captureKeyboard(active != 0);
    return !w->keyboardActive || w->hook;
}
static bool keyMessage(UINT msg) {
    return msg == WM_KEYDOWN || msg == WM_SYSKEYDOWN || msg == WM_KEYUP || msg == WM_SYSKEYUP;
}
static bool handleViewerKey(LRWindow *w, HWND hwnd, UINT msg, WPARAM wp, LPARAM lp, HotkeyMods mods) {
    if (!keyMessage(msg))
        return false;
    const bool down = msg == WM_KEYDOWN || msg == WM_SYSKEYDOWN;
    const UINT scan = (lp >> 16) & 255;
    const UINT vk = wp == VK_PROCESSKEY ? resolveProcessKey(hwnd, scan) : UINT(wp);
    if (w->keyboardActive) {
        if (lockKey(vk)) {
            if (down && !(lp & (1LL << 30)))
                w->lockState();
            return true;
        }
        // Hook-owned edges never arrive here. Any others (injected, pre-focus,
        // emergency) are local; never forward them a second time via WM_KEY*.
        if (w->hook)
            return false;
        return routeKey(*w, 0, physical(vk, scan, ((lp >> 24) & 1) != 0), down, false);
    }
    unsigned slot = (scan ? scan : 512 + (vk & 255)) + ((scan && (lp & (1LL << 24))) ? 256 : 0);
    if (w->consumed[slot]) {
        if (!down || !(lp & (1LL<<30))) w->consumed[slot]=false;
        if (!down || (lp & (1LL<<30))) return true;
        // A new first-down means the old local hotkey was released outside this HWND.
    }
    auto cmd = shortcut(vk, mods, w->audioEnabled);
    if (down && cmd != Shortcut::none && (cmd != Shortcut::sas || w->controlViewer)) {
        if (!(lp & (1LL << 30))) {
            w->consumed[slot] = true;
            runShortcut(*w, cmd, false);
        }
        return true;
    }
    return false;
}
static bool canvasPoint(LRWindow *w, POINT p, LREvent &e) {
    const RECT &v = w->published;
    e.x = e.y = -1; // Button-up outside the picture still releases, without moving.
    if (!w->viewportValid || !PtInRect(&v, p)) return false;
    auto map = [](LONG offset, LONG extent, int src) -> int32_t {
        return extent <= 1 || src <= 1
                   ? 0
                   : int32_t((int64_t(offset) * (src - 1) + (extent - 1) / 2) / (extent - 1));
    };
    e.x = map(p.x - v.left, v.right - v.left, w->frameW);
    e.y = map(p.y - v.top, v.bottom - v.top, w->frameH);
    return true;
}
static bool canvas(LRWindow *w, LPARAM lp, LREvent &e) {
    return canvasPoint(w, {GET_X_LPARAM(lp), GET_Y_LPARAM(lp)}, e);
}
static void viewerDrop(LRWindow *w, HDROP drop) {
    UINT count = DragQueryFileW(drop, 0xffffffff, nullptr, 0);
    POINT point{};
    LREvent e{};
    bool inside = DragQueryPoint(drop, &point) && canvasPoint(w, point, e);
    std::vector<wchar_t> paths;
    if (w->filesHandle && count <= 256) {
        for (UINT i = 0; i < count; ++i) {
            UINT size = DragQueryFileW(drop, i, nullptr, 0);
            if (!size || paths.size() + size + 1 > 1024 * 1024) { paths.clear(); break; }
            size_t offset = paths.size();
            paths.resize(offset + size + 1);
            if (DragQueryFileW(drop, i, paths.data() + offset, size + 1) != size) { paths.clear(); break; }
        }
    }
    DragFinish(drop);
    if (!paths.empty())
        goViewerFiles(w->filesHandle, reinterpret_cast<uint16_t*>(paths.data()), int(paths.size()), inside, e.x, e.y);
}
// Pure translation: -1 leaves a local shortcut to DefWindowProc, 0 drops a repeat.
static int keyEdge(UINT msg, WPARAM wp, LPARAM lp, LREvent &e) {
    bool down = msg == WM_KEYDOWN || msg == WM_SYSKEYDOWN;
    if (msg == WM_SYSKEYDOWN && wp == VK_F4 && (lp & (1LL << 29))) return -1;
    if (down && (lp & (1LL << 30))) return 0;
    e = {LR_KEY, int((lp >> 16) & 255), down, int((lp >> 24) & 1), int(wp)};
    return 1;
}
static LRESULT controlMessage(LRWindow *w, HWND hwnd, UINT msg, WPARAM wp, LPARAM lp) {
    switch (msg) {
    case WM_SETCURSOR: {
        POINT p{};
        if(w->cursorOwner && reinterpret_cast<HWND>(wp)==hwnd && GetCursorPos(&p) && w->applyCursor(LOWORD(lp),p,WindowFromPoint(p)==hwnd))return TRUE;
        w->cursorApplied=false;break;
    }
    case WM_SHOWWINDOW:
        if (!wp) w->setFocus(false);
        break;
    case WM_KILLFOCUS:
        w->buttons = 0; w->setFocus(false); if (GetCapture() == hwnd) ReleaseCapture(); break;
    case WM_CAPTURECHANGED:
        if (w->buttons) w->setFocus(false); // unexpected capture loss invalidates the drag
        w->buttons = 0; w->setFocus(focused(hwnd)); break;
    case WM_SETFOCUS: case WM_ACTIVATE: case WM_SIZE:
        w->setFocus(focused(hwnd) && !(msg == WM_SIZE && wp == SIZE_MINIMIZED) && !(msg == WM_ACTIVATE && LOWORD(wp) == WA_INACTIVE)); break;
    case WM_KEYDOWN: case WM_SYSKEYDOWN: case WM_KEYUP: case WM_SYSKEYUP: {
        if (w->keyboardConfigured)
            break;
        LREvent e{}; int kind = keyEdge(msg, wp, lp, e);
        if (kind < 0) break;
        if (kind && focused(hwnd)) w->queue(e);
        return 0;
    }
    case WM_DROPFILES:
        viewerDrop(w, reinterpret_cast<HDROP>(wp));
        return 0;
    case WM_SYSCOMMAND:
        if ((wp & 0xfff0) == sendFilesMenuID && w->filesHandle) {
            goViewerFiles(w->filesHandle, nullptr, 0, 0, 0, 0);
            return 0;
        }
        if ((wp & 0xfff0) == sendSASMenuID) {
            if (w->controlViewer)
                w->queue({LR_SAS});
            return 0;
        }
        if ((wp & 0xfff0) == SC_KEYMENU) return 0;
        break;
    case WM_MOUSEMOVE: {
        LREvent e{LR_ABSOLUTE};
        if (focused(hwnd) && canvas(w, lp, e)) w->queue(e);
        return 0;
    }
    case WM_LBUTTONDOWN: case WM_LBUTTONUP: case WM_RBUTTONDOWN: case WM_RBUTTONUP:
    case WM_MBUTTONDOWN: case WM_MBUTTONUP: case WM_XBUTTONDOWN: case WM_XBUTTONUP: {
        bool down = msg == WM_LBUTTONDOWN || msg == WM_RBUTTONDOWN || msg == WM_MBUTTONDOWN || msg == WM_XBUTTONDOWN;
        int b = (msg == WM_LBUTTONDOWN || msg == WM_LBUTTONUP) ? 1 : (msg == WM_RBUTTONDOWN || msg == WM_RBUTTONUP) ? 2 :
                (msg == WM_MBUTTONDOWN || msg == WM_MBUTTONUP) ? 3 : GET_XBUTTON_WPARAM(wp) == XBUTTON1 ? 4 : 5;
        // Signed off-client releases are deliberately not clamped to the canvas.
        LREvent e{LR_BUTTON, b, down};
        if (focused(hwnd) && (canvas(w, lp, e) || !down)) {
            if (down && !w->buttons) SetCapture(hwnd);
            unsigned bit = 1u << b; w->buttons = down ? (w->buttons | bit) : (w->buttons & ~bit);
            w->queue(e); if (!w->buttons && GetCapture() == hwnd) ReleaseCapture();
        }
        return b >= 4 ? TRUE : 0;
    }
    case WM_MOUSEWHEEL: case WM_MOUSEHWHEEL: {
        LREvent e{LR_WHEEL}; (msg == WM_MOUSEWHEEL ? e.y : e.x) = GET_WHEEL_DELTA_WPARAM(wp);
        if (focused(hwnd)) w->queue(e); return 0;
    }
    }
    return DefWindowProcW(hwnd, msg, wp, lp);
}
// This challenge is painted only while a human-selected monitor is being
// verified. Never raise the window, move it, or capture anything else.
constexpr int markLeft = 240, markTop = 8, cellW = 9, cellH = 16;
static RECT markCell(int i) {
    int x = markLeft + (i%32)*cellW, y = markTop + (i/32)*cellH;
    return {x,y,x+cellW,y+cellH};
}
static HRESULT drawSurface(LRWindow &w, const LRDecodedSurface &f);
static LRESULT CALLBACK windowProc(HWND hwnd, UINT msg, WPARAM wp, LPARAM lp) {
    auto *w = reinterpret_cast<LRWindow *>(GetWindowLongPtrW(hwnd, GWLP_USERDATA));
    if (msg == WM_NCCREATE) {
        w = static_cast<LRWindow *>(reinterpret_cast<CREATESTRUCTW *>(lp)->lpCreateParams);
        SetWindowLongPtrW(hwnd, GWLP_USERDATA, reinterpret_cast<LONG_PTR>(w));
    } else if (w && msg == WM_COMMAND && w->choose && reinterpret_cast<HWND>(lp) == w->choose &&
               LOWORD(wp) == chooseID && HIWORD(wp) == BN_CLICKED) {
        w->clicked = true;
        return 0;
    } else if (w && msg == WM_COMMAND && w->revoke && reinterpret_cast<HWND>(lp) == w->revoke &&
               LOWORD(wp) == revokeID && HIWORD(wp) == BN_CLICKED) {
        w->revoked = true; return 0;
    } else if (w && w->retained.frame.texture && msg == WM_PAINT) {
        PAINTSTRUCT ps{};
        BeginPaint(hwnd, &ps);
        EndPaint(hwnd, &ps);
        w->viewportValid = false;
        w->repaint = true;
        // DefWindowProc owns the message loop during a border drag. The sink
        // cannot service its ticker until the drag ends. Paint on this HWND
        // thread and propagate rendering failures when the sink resumes.
        if (w->sizing && SUCCEEDED(w->paintError))
            w->paintError = drawSurface(*w, w->retained.frame);
        return 0;
    } else if (w && w->marking && msg == WM_PAINT) {
        PAINTSTRUCT ps{}; HDC dc = BeginPaint(hwnd, &ps);
        for (int i = 0; i < 64; ++i) { RECT r = markCell(i); FillRect(dc, &r, (HBRUSH)GetStockObject((w->mark >> i) & 1 ? WHITE_BRUSH : BLACK_BRUSH)); }
        EndPaint(hwnd, &ps); return 0;
    } else if (w && (msg == WM_CLOSE || msg == WM_DESTROY)) {
        w->setFocus(false);
    } else if (msg == WM_NCDESTROY && w) {
        w->setFocus(false);
        w->captureKeyboard(false);
        SetWindowLongPtrW(hwnd, GWLP_USERDATA, 0);
        w->hwnd = nullptr;
        w->choose = w->revoke = nullptr;
    } else if (w && msg == WM_DPICHANGED) {
        if (w->viewer) clientChanged(*w, hwnd);
        auto r = reinterpret_cast<const RECT *>(lp);
        if (w->viewer && w->fullscreen && refitFullscreen(*w, hwnd, r)) return 0;
        SetWindowPos(hwnd, nullptr, r->left, r->top, r->right - r->left, r->bottom - r->top,
                     SWP_NOZORDER | SWP_NOACTIVATE);
        return 0;
    } else if (w && msg == WM_DISPLAYCHANGE) {
        if (w->viewer && w->fullscreen) refitFullscreen(*w, hwnd, nullptr);
    } else if (w) {
        if (w->viewer) {
            if (msg == WM_SYSCOMMAND && (wp & 0xfff0) == toggleAudioMuteMenuID && w->audioEnabled) {
                w->queue({LR_TOGGLE_AUDIO_MUTE});
                return 0;
            }
            if (msg == fullscreenMessage) {
                if (w->keyboardActive && focused(hwnd))
                    toggleFullscreen(*w, hwnd);
                return 0;
            }
            if (msg == WM_ENTERSIZEMOVE || msg == WM_EXITSIZEMOVE)
                w->sizing = msg == WM_ENTERSIZEMOVE;
            if (msg == WM_SIZE) clientChanged(*w, hwnd);
            else if(keyMessage(msg) && handleViewerKey(w, hwnd, msg, wp, lp, currentHotkeyMods(lp))) return 0;
        }
        if (w->controlViewer) return controlMessage(w, hwnd, msg, wp, lp);
    }
    return DefWindowProcW(hwnd, msg, wp, lp);
}
static HRESULT openSwapChain(LRWindow &v) {
    RECT client{};
    if (!GetClientRect(v.hwnd, &client))
        return HRESULT_FROM_WIN32(GetLastError());
    v.clientW = v.bufferW = client.right;
    v.clientH = v.bufferH = client.bottom;
    DXGI_SWAP_CHAIN_DESC sc{};
    sc.BufferCount = 2;
    sc.BufferDesc.Width = v.bufferW;
    sc.BufferDesc.Height = v.bufferH;
    sc.BufferDesc.Format = DXGI_FORMAT_B8G8R8A8_UNORM;
    sc.BufferUsage = DXGI_USAGE_RENDER_TARGET_OUTPUT;
    sc.SampleDesc.Count = 1;
    sc.Windowed = TRUE;
    sc.OutputWindow = v.hwnd;
    HRESULT hr = E_FAIL;
    for (auto kind : {D3D_DRIVER_TYPE_HARDWARE, D3D_DRIVER_TYPE_WARP}) {
        hr = E_FAIL;
        if (kind == D3D_DRIVER_TYPE_HARDWARE)
            hr = D3D11CreateDevice(nullptr, kind, nullptr,
                                   D3D11_CREATE_DEVICE_BGRA_SUPPORT | D3D11_CREATE_DEVICE_VIDEO_SUPPORT,
                                   nullptr, 0, D3D11_SDK_VERSION, v.dev.put(), nullptr, v.ctx.put());
        if (FAILED(hr))
            hr = D3D11CreateDevice(nullptr, kind, nullptr, D3D11_CREATE_DEVICE_BGRA_SUPPORT,
                                   nullptr, 0, D3D11_SDK_VERSION, v.dev.put(), nullptr, v.ctx.put());
        if (FAILED(hr)) continue;
        v.hardwareVideo = kind == D3D_DRIVER_TYPE_HARDWARE &&
                          (v.dev->GetCreationFlags() & D3D11_CREATE_DEVICE_VIDEO_SUPPORT);
        Ptr<IDXGIDevice1> latency;
        if (SUCCEEDED(v.dev->QueryInterface(__uuidof(IDXGIDevice1), latency.out())))
            latency->SetMaximumFrameLatency(1);
        Ptr<IDXGIDevice> dev;
        CHECK(v.dev->QueryInterface(__uuidof(IDXGIDevice), dev.out()));
        Ptr<IDXGIAdapter> adapter;
        CHECK(dev->GetAdapter(adapter.put()));
        Ptr<IDXGIFactory> factory;
        CHECK(adapter->GetParent(__uuidof(IDXGIFactory), factory.out()));
        Ptr<IDXGIFactory2> flipFactory;
        if (SUCCEEDED(factory->QueryInterface(__uuidof(IDXGIFactory2), flipFactory.out()))) {
            DXGI_SWAP_CHAIN_DESC1 flip{};
            flip.Width = sc.BufferDesc.Width;
            flip.Height = sc.BufferDesc.Height;
            flip.Format = sc.BufferDesc.Format;
            flip.BufferUsage = sc.BufferUsage;
            flip.BufferCount = sc.BufferCount;
            flip.SampleDesc = sc.SampleDesc;
            for (auto effect : {DXGI_SWAP_EFFECT_FLIP_DISCARD, DXGI_SWAP_EFFECT_FLIP_SEQUENTIAL}) {
                flip.SwapEffect = effect;
                Ptr<IDXGISwapChain1> chain;
                hr = flipFactory->CreateSwapChainForHwnd(v.dev.p, v.hwnd, &flip, nullptr, nullptr, chain.put());
                if (SUCCEEDED(hr)) {
                    v.swap.reset();
                    chain->AddRef();
                    v.swap.p = chain.p;
                    return factory->MakeWindowAssociation(v.hwnd, DXGI_MWA_NO_ALT_ENTER);
                }
            }
        }
        sc.SwapEffect = DXGI_SWAP_EFFECT_DISCARD;
        hr = factory->CreateSwapChain(v.dev.p, &sc, v.swap.put());
        if (SUCCEEDED(hr))
            return factory->MakeWindowAssociation(v.hwnd, DXGI_MWA_NO_ALT_ENTER);
    }
    return hr;
}
static HRESULT openWindow(LRWindow *v, int role, bool show) {
    v->controlViewer = role == LR_VIEWER_SIM || role == LR_VIEWER_LIVE;
    const bool viewer = role == LR_VIEWER || v->controlViewer;
    v->viewer = viewer;
    WNDCLASSW wc{};
    wc.lpfnWndProc = windowProc;
    wc.hInstance = GetModuleHandleW(nullptr);
    wc.hCursor = LoadCursorW(nullptr, MAKEINTRESOURCEW(32512));
    wc.hbrBackground = (HBRUSH)GetStockObject(BLACK_BRUSH);
    wc.lpszClassName = L"LandRemoteP1";
    if (!RegisterClassW(&wc) && GetLastError() != ERROR_CLASS_ALREADY_EXISTS)
        return HRESULT_FROM_WIN32(GetLastError());
    DWORD style = viewer ? WS_OVERLAPPEDWINDOW : WS_CAPTION | WS_SYSMENU | WS_MINIMIZEBOX;
    RECT r{0, 0, viewer ? LR_FRAME_WIDTH : 560, viewer ? LR_FRAME_HEIGHT : 48};
    if (viewer) {
        RECT work{};
        if (SystemParametersInfoW(SPI_GETWORKAREA, 0, &work, 0) &&
            work.right > work.left && work.bottom > work.top) {
            auto fit = videoViewport((work.right - work.left) * 4 / 5, (work.bottom - work.top) * 4 / 5, W, H);
            r.right = fit.right - fit.left;
            r.bottom = fit.bottom - fit.top;
        }
    }
    AdjustWindowRect(&r, style, FALSE);
    const wchar_t *title = L"LandRemote | Select display";
    if (viewer)
        title = role == LR_VIEWER_SIM ? L"LandRemote | Desktop control (memory-sim)" :
                role == LR_VIEWER_LIVE ? L"LandRemote | Desktop control" : L"LandRemote | Read-only viewer";
    else if (role == LR_PICKER_CHECK)
        title = L"LandRemote | Picker check (no capture)";
    if (viewer) v->viewerTitle = title;
    v->hwnd = CreateWindowExW(0, wc.lpszClassName, title, style, CW_USEDEFAULT, CW_USEDEFAULT,
                              r.right - r.left, r.bottom - r.top, nullptr, nullptr, wc.hInstance, v);
    if (!v->hwnd)
        return HRESULT_FROM_WIN32(GetLastError());
    if (v->controlViewer) {
        if (auto menu = GetSystemMenu(v->hwnd, FALSE)) {
            AppendMenuW(menu, MF_SEPARATOR, 0, nullptr);
            AppendMenuW(menu, MF_STRING, sendSASMenuID, L"Send Ctrl+Alt+Del (Ctrl+Alt+End)");
        }
    }
    if (viewer) {
        CHECK(openSwapChain(*v));
    } else {
        v->choose = CreateWindowExW(0, L"BUTTON", L"Choose display...",
                                    WS_CHILD | WS_VISIBLE | WS_TABSTOP | BS_PUSHBUTTON, 12, 8, 210, 32,
                                    v->hwnd, reinterpret_cast<HMENU>(chooseID), wc.hInstance, nullptr);
        if (!v->choose)
            return HRESULT_FROM_WIN32(GetLastError());
        SendMessageW(v->choose, WM_SETFONT, reinterpret_cast<WPARAM>(GetStockObject(DEFAULT_GUI_FONT)), TRUE);
        if (role == LR_SHARE) {
            v->revoke = CreateWindowExW(0, L"BUTTON", L"Revoke control", WS_CHILD | WS_TABSTOP | BS_PUSHBUTTON,
                12, 8, 210, 32, v->hwnd, reinterpret_cast<HMENU>(revokeID), wc.hInstance, nullptr);
            if (!v->revoke) return HRESULT_FROM_WIN32(GetLastError());
            SendMessageW(v->revoke, WM_SETFONT, reinterpret_cast<WPARAM>(GetStockObject(DEFAULT_GUI_FONT)), TRUE);
        }
    }
    if (show) {
        ShowWindow(v->hwnd, SW_SHOWNOACTIVATE);
        if (!SetWindowPos(v->hwnd, nullptr, 0, 0, 0, 0,
                          SWP_NOMOVE | SWP_NOSIZE | SWP_NOZORDER | SWP_NOACTIVATE | SWP_SHOWWINDOW))
            return HRESULT_FROM_WIN32(GetLastError());
        UpdateWindow(v->hwnd);
        if (!viewer) {
            FLASHWINFO flash{sizeof(FLASHWINFO), v->hwnd, FLASHW_TRAY, 2, 0};
            FlashWindowEx(&flash);
        }
    }
    return S_OK;
}
static HRESULT showWindow(HWND hwnd, bool flashTray) {
    ShowWindow(hwnd, SW_SHOWNOACTIVATE);
    if (!SetWindowPos(hwnd, nullptr, 0, 0, 0, 0,
                      SWP_NOMOVE | SWP_NOSIZE | SWP_NOZORDER | SWP_NOACTIVATE | SWP_SHOWWINDOW))
        return HRESULT_FROM_WIN32(GetLastError());
    UpdateWindow(hwnd);
    if (flashTray) {
        FLASHWINFO flash{sizeof(FLASHWINFO), hwnd, FLASHW_TRAY, 2, 0};
        FlashWindowEx(&flash);
    }
    return S_OK;
}
static HRESULT makeWindow(LRWindow **out, int role, bool show) {
    auto w = new (std::nothrow) LRWindow;
    if (!w)
        return E_OUTOFMEMORY;
    HRESULT hr = openWindow(w, role, show);
    if (FAILED(hr))
        delete w;
    else
        *out = w;
    return hr;
}
extern "C" int32_t lr_window(LRWindow **out, int role) { return makeWindow(out, role, true); }
extern "C" int32_t lr_direct_share_window(LRWindow **out, int control_mode) {
    LRWindow *w = nullptr;
    CHECK(makeWindow(&w, LR_SHARE, false));
    lr_mark_sharing_mode(w, control_mode);
    HRESULT hr = showWindow(w->hwnd, false);
    if (FAILED(hr)) {
        delete w;
        return hr;
    }
    *out = w;
    return S_OK;
}
// ClientToScreen uses this window's logical units on its owner thread. The
// process DPI setter is only a request: compatibility shims can override it.
struct DpiApi {
    HMODULE user = GetModuleHandleW(L"user32.dll");
    template <class T> T get(const char *name) { return reinterpret_cast<T>(GetProcAddress(user, name)); }
    using Context = HANDLE(WINAPI *)(HWND);
    using Equal = BOOL(WINAPI *)(HANDLE, HANDLE);
    using Convert = BOOL(WINAPI *)(HWND, POINT *);
    Context context = get<Context>("GetWindowDpiAwarenessContext");
    Equal equal = get<Equal>("AreDpiAwarenessContextsEqual");
    Convert convert = get<Convert>("LogicalToPhysicalPointForPerMonitorDPI");
    bool perMonitor(HWND hwnd) const {
        HANDLE c = context ? context(hwnd) : nullptr;
        return c && equal && (equal(c, (HANDLE)INT_PTR(-3)) || equal(c, (HANDLE)INT_PTR(-4)));
    }
};
static const DpiApi dpi;
static bool physicalPoint(bool perMonitor, DpiApi::Convert convert, HWND hwnd, POINT &p) {
    return perMonitor || (convert && convert(hwnd, &p));
}

struct Region {
    HRGN h;
    explicit Region(RECT rect = {}) : h(CreateRectRgnIndirect(&rect)) {}
    ~Region() {
        if (h) DeleteObject(h);
    }
    Region(const Region &) = delete;
};
static BOOL CALLBACK addMonitor(HMONITOR, HDC, LPRECT rect, LPARAM param) {
    auto dest = reinterpret_cast<HRGN>(param);
    Region r(*rect);
    return r.h && CombineRgn(dest, dest, r.h, RGN_OR) != ERROR;
}
static bool cloaked(HWND hwnd) {
    DWORD cloak = 0;
    return SUCCEEDED(DwmGetWindowAttribute(hwnd, DWMWA_CLOAKED, &cloak, sizeof(cloak))) && cloak != 0;
}
static bool occludes(LONG_PTR style, bool hasAttributes, DWORD flags, BYTE alpha) {
    if (!(style & WS_EX_LAYERED)) return true; // Includes non-activating topmost windows.
    // Known global translucency cannot completely hide the picture. A color key
    // or click-through hit-test style alone does not prove any pixel is transparent.
    // Fail closed for unknown per-pixel opacity, without reading another window.
    return !hasAttributes || !(flags & LWA_ALPHA) || alpha == 255;
}
static int subtractCover(HRGN visible, HRGN cover) {
    return CombineRgn(visible, visible, cover, RGN_DIFF);
}
static bool pictureVisible(HWND hwnd, RECT picture) {
    if (!IsWindowVisible(hwnd) || IsIconic(hwnd) || cloaked(hwnd) || IsRectEmpty(&picture)) return false;
    POINT origin{};
    if (!ClientToScreen(hwnd, &origin)) return false;
    OffsetRect(&picture, origin.x, origin.y);
    Region visible(picture), monitors, cover;
    if (!visible.h || !monitors.h || !cover.h ||
        !EnumDisplayMonitors(nullptr, nullptr, addMonitor, reinterpret_cast<LPARAM>(monitors.h)) ||
        CombineRgn(visible.h, visible.h, monitors.h, RGN_AND) <= NULLREGION)
        return false;
    unsigned steps = 0;
    for (HWND top = GetWindow(hwnd, GW_HWNDPREV); top; top = GetWindow(top, GW_HWNDPREV)) {
        if (++steps > 4096) return false; // Z order changed underneath the walk.
        RECT bounds{}, intersection{};
        if (!IsWindowVisible(top) || IsIconic(top) || !GetWindowRect(top, &bounds) ||
            !IntersectRect(&intersection, &picture, &bounds) || cloaked(top))
            continue;
        LONG_PTR style = GetWindowLongPtrW(top, GWL_EXSTYLE);
        BYTE alpha = 255;
        DWORD flags = 0;
        bool attrs = (style & WS_EX_LAYERED) && GetLayeredWindowAttributes(top, nullptr, &alpha, &flags);
        if (!occludes(style, attrs, flags, alpha)) continue;
        // A shaped window does not cover the holes in its bounding rectangle.
        if (GetWindowRgn(top, cover.h) != ERROR) {
            if (OffsetRgn(cover.h, bounds.left, bounds.top) == ERROR) return false;
        } else {
            RECT frame{};
            if (dpi.perMonitor(hwnd) &&
                SUCCEEDED(DwmGetWindowAttribute(top, DWMWA_EXTENDED_FRAME_BOUNDS, &frame, sizeof(frame))))
                bounds = frame;
            if (!SetRectRgn(cover.h, bounds.left, bounds.top, bounds.right, bounds.bottom)) return false;
        }
        if (subtractCover(visible.h, cover.h) <= NULLREGION) return false;
    }
    return true;
}
static bool visibleViewport(const LRWindow &w, RECT view) {
#ifdef LANDREMOTE_OWN_WINDOW_TEST
    if (w.offscreenTest) return true;
#endif
    return pictureVisible(w.hwnd, view);
}
#ifdef LANDREMOTE_OWN_WINDOW_TEST
static HRESULT renderFrame(LRWindow &w, const uint8_t *nv, int fw, int fh);
// Simulate the higher-Z list and regions; never put a real covering window on screen.
static bool testOcclusion() {
    RECT full{11, 22, 111, 122};
    Region a(full), b(full), left({11, 22, 61, 122}), right({61, 22, 111, 122});
    return occludes(WS_EX_TOPMOST | WS_EX_NOACTIVATE, false, 0, 255) &&
           !occludes(WS_EX_LAYERED | WS_EX_TRANSPARENT, true, LWA_ALPHA, 0) &&
           occludes(WS_EX_LAYERED | WS_EX_TRANSPARENT, true, LWA_ALPHA, 255) &&
           subtractCover(a.h, b.h) == NULLREGION && subtractCover(b.h, left.h) > NULLREGION &&
           subtractCover(b.h, right.h) == NULLREGION;
}
static bool checkMapping(int cw, int ch, int fw, int fh) {
    LRWindow w;
    w.frameW = fw;
    w.frameH = fh;
    w.viewportValid = true;
    RECT v = w.published = videoViewport(cw, ch, fw, fh);
    auto point = [&](int x, int y, int sx, int sy) {
        LREvent e{};
        return canvas(&w, MAKELPARAM(x, y), e) == (sx >= 0) && e.x == sx && e.y == sy;
    };
    return point(v.left, v.top, 0, 0) && point(v.right - 1, v.top, fw - 1, 0) &&
           point(v.left, v.bottom - 1, 0, fh - 1) && point(v.right - 1, v.bottom - 1, fw - 1, fh - 1) &&
           point(cw / 2, ch / 2, fw / 2 + 1, fh / 2 + 1) && point(v.left - 1, v.top, -1, -1) &&
           point(v.right, v.top, -1, -1) && point(v.left, v.top - 1, -1, -1) &&
           point(v.left, v.bottom, -1, -1);
}
static BOOL WINAPI testScale(HWND, POINT *p) {
    p->x = p->x * 3 / 2;
    p->y = p->y * 3 / 2;
    return TRUE;
}
static BOOL WINAPI testCannotScale(HWND, POINT *) { return FALSE; }
static bool testDpiDecision() {
    POINT p{40, 20};
    return physicalPoint(true, testScale, nullptr, p) && p.x == 40 && p.y == 20 &&
           physicalPoint(false, testScale, nullptr, p) && p.x == 60 && p.y == 30 &&
           !physicalPoint(false, nullptr, nullptr, p) &&
           !physicalPoint(false, testCannotScale, nullptr, p);
}
extern "C" int lr_test_viewer_files(uintptr_t callback) {
    LRWindow w;
    if (FAILED(openWindow(&w, LR_VIEWER_SIM, false)) || IsWindowVisible(w.hwnd)) return 1;
    lr_file_actions(&w, callback);
    auto menu = GetSystemMenu(w.hwnd, FALSE);
    if (GetMenuState(menu, sendFilesMenuID, MF_BYCOMMAND) == UINT(-1)) return 2;
    SendMessageW(w.hwnd, WM_SYSCOMMAND, sendFilesMenuID, 0);
    w.viewportValid = true;
    w.published = {10, 20, 210, 120};
    w.frameW = 800;
    w.frameH = 400;
    for (POINT pt : {POINT{209, 119}, POINT{9, 20}}) {
        const wchar_t paths[] = L"D:\\fixture\\文.txt\0D:\\fixture\\b.txt\0";
        auto handle = GlobalAlloc(GHND, sizeof(DROPFILES) + sizeof(paths));
        if (!handle) return 3;
        auto drop = static_cast<DROPFILES*>(GlobalLock(handle));
        if (!drop) { GlobalFree(handle); return 4; }
        drop->pFiles = sizeof(DROPFILES); drop->pt = pt; drop->fWide = TRUE;
        memcpy(drop + 1, paths, sizeof(paths));
        GlobalUnlock(handle);
        SendMessageW(w.hwnd, WM_DROPFILES, reinterpret_cast<WPARAM>(handle), 0);
    }
    lr_file_actions(&w, 0);
    return GetMenuState(menu, sendFilesMenuID, MF_BYCOMMAND) == UINT(-1) ? 0 : 5;
}
extern "C" int lr_test_viewer_audio() {
    for (int role : {LR_VIEWER, LR_VIEWER_SIM, LR_VIEWER_LIVE}) {
        LRWindow w;
        if (FAILED(openWindow(&w, role, false))) return 1;
        HMENU menu = GetSystemMenu(w.hwnd, FALSE);
        HotkeyMods mods{true, true, false, false};
        if (GetMenuState(menu, toggleAudioMuteMenuID, MF_BYCOMMAND) != UINT(-1) ||
            handleViewerKey(&w, w.hwnd, WM_KEYDOWN, 'M', 0, mods)) return 2;
        lr_viewer_audio(&w, 1);
        wchar_t title[100]{};
        GetWindowTextW(w.hwnd, title, 100);
        if (std::wstring(title) != std::wstring(w.viewerTitle) + L" [Muted]" ||
            !(GetMenuState(menu, toggleAudioMuteMenuID, MF_BYCOMMAND) & MF_CHECKED)) return 3;
        LREvent e{};
        while (lr_next_event(&w, &e) > 0) {}
        if (!handleViewerKey(&w, w.hwnd, WM_KEYDOWN, 'M', 0, mods) ||
            !handleViewerKey(&w, w.hwnd, WM_KEYDOWN, 'M', LPARAM(1) << 30, mods) ||
            !handleViewerKey(&w, w.hwnd, WM_KEYUP, 'M', 0, mods) ||
            lr_next_event(&w, &e) != 1 || e.kind != LR_TOGGLE_AUDIO_MUTE || lr_next_event(&w, &e)) return 4;
        SendMessageW(w.hwnd, WM_SYSCOMMAND, toggleAudioMuteMenuID, 0);
        if (lr_next_event(&w, &e) != 1 || e.kind != LR_TOGGLE_AUDIO_MUTE) return 5;
        lr_viewer_audio(&w, 0);
        GetWindowTextW(w.hwnd, title, 100);
        if (std::wstring(title) != w.viewerTitle || GetMenuState(menu, toggleAudioMuteMenuID, MF_BYCOMMAND) & MF_CHECKED) return 6;
        if (handleViewerKey(&w, w.hwnd, WM_SYSKEYDOWN, 'M', 0,
                hotkeyModsFromKeys(true, false, false, true, true, false, false))) return 7;
        if (w.controlViewer) {
            routeKey(w, 0, {VK_LCONTROL, 0x1d, false}, true, true);
            routeKey(w, 0, {VK_LMENU, 0x38, false}, true, true);
            if (!routeKey(w, 0, {'M', 0x32, false}, true, true) || lr_next_event(&w, &e) != 1 ||
                e.kind != LR_TOGGLE_AUDIO_MUTE) return 8;
        }
    }
    return 0;
}
// No desktop capture, foreground activation, window input, or OS input injection.
extern "C" int lr_test_hidden_control_primitives() {
    LRWindow w;
    if (FAILED(openWindow(&w, LR_VIEWER_SIM, false)) || IsWindowVisible(w.hwnd)) return 1;
    RECT r; LREvent e{};
    if (!GetClientRect(w.hwnd, &r) || canvas(&w, MAKELPARAM(1, 1), e)) return 2;
    if (!testOcclusion() || pictureVisible(w.hwnd, r)) return 15;
    if (!testDpiDecision()) return 16;
    if (!checkMapping(1280, 720, 3840, 2160) || !checkMapping(1200, 900, 2560, 1440)) return 11;
    std::unique_ptr<uint8_t[]> pattern(new (std::nothrow) uint8_t[RAW]);
    if (!pattern) return 12;
    constexpr BYTE colors[][3] = {
        {63, 102, 240}, {173, 42, 26}, {32, 240, 118}, {235, 128, 128}, {16, 128, 128}};
    for (unsigned y = 0; y < H; ++y)
        for (unsigned x = 0; x < W; x += 2) {
            const auto &c = colors[5 * x / W];
            pattern[y * W + x] = pattern[y * W + x + 1] = c[0];
            if (!(y % 2)) {
                size_t uv = W * H + y / 2 * W + x;
                pattern[uv] = c[1];
                pattern[uv + 1] = c[2];
            }
        }
    if (lr_present(&w, pattern.get(), RAW, W, H) != S_FALSE || w.viewportValid) return 15;
    w.offscreenTest = true; // Only this hidden test can publish an offscreen viewport.
    if (auto hr = lr_present(&w, pattern.get(), RAW, W, H); hr != S_OK || !w.viewportValid)
        return hr == S_FALSE ? 121 : 122;
    RECT outer{};
    if (!GetWindowRect(w.hwnd, &outer) ||
        !SetWindowPos(w.hwnd, nullptr, 0, 0, outer.right - outer.left - r.right + 1200,
                      outer.bottom - outer.top - r.bottom + 900,
                      SWP_NOMOVE | SWP_NOZORDER | SWP_NOACTIVATE))
        return 10;
    if (canvas(&w, MAKELPARAM(600, 450), e) || w.clientW != 1200 || w.clientH != 900) return 10;
    if (lr_present(&w, pattern.get(), RAW, W, H) != S_OK || !canvas(&w, MAKELPARAM(600, 450), e) ||
        e.x != W / 2 || e.y != H / 2 || canvas(&w, MAKELPARAM(0, 112), e) ||
        !canvas(&w, MAKELPARAM(1199, 786), e) || e.x != W - 1 || e.y != H - 1)
        return 11;
    // Verify invalidation even on a DPI notification with unchanged dimensions.
    GetWindowRect(w.hwnd, &outer);
    SendMessageW(w.hwnd, WM_DPICHANGED, 0, reinterpret_cast<LPARAM>(&outer));
    if (w.viewportValid || canvas(&w, MAKELPARAM(600, 450), e)) return 10;
    if (FAILED(renderFrame(w, pattern.get(), W, H)) || IsWindowVisible(w.hwnd)) return 123;
    auto readDesc = videoTexture(w.bufferW, w.bufferH, DXGI_FORMAT_B8G8R8A8_UNORM);
    readDesc.Usage = D3D11_USAGE_STAGING;
    readDesc.CPUAccessFlags = D3D11_CPU_ACCESS_READ;
    Ptr<ID3D11Texture2D> readback;
    if (FAILED(w.dev->CreateTexture2D(&readDesc, nullptr, readback.put()))) return 13;
    w.ctx->CopyResource(readback.p, w.back.p);
    D3D11_MAPPED_SUBRESOURCE rm{};
    if (FAILED(w.ctx->Map(readback.p, 0, D3D11_MAP_READ, 0, &rm))) return 13;
    auto px = [&](int x, int y) { return static_cast<const uint8_t *>(rm.pData) + size_t(y) * rm.RowPitch + x * 4; };
    constexpr BYTE expected[][3] = {
        {0, 0, 255}, {0, 255, 0}, {255, 0, 0}, {255, 255, 255}, {0, 0, 0}}; // BGR
    bool colorOK = true;
    for (int patch = 0; patch < 5; ++patch)
        for (int k = 0; k < 3; ++k)
            if (abs(int(px(120 + 240 * patch, 450)[k]) - expected[patch][k]) > 4 || px(600, 8)[k] > 4)
                colorOK = false;
    w.ctx->Unmap(readback.p, 0);
    if (!colorOK) return 14;
    if (lr_present(&w, pattern.get(), RAW, W, H) != S_OK || IsWindowVisible(w.hwnd)) return 124;
    // The cached image is not evidence of visibility: our hidden HWND loses
    // presentation even without a new decoded frame.
    w.offscreenTest = false;
    if (lr_recheck_presented(&w, pattern.get(), RAW, W, H) != S_FALSE || w.viewportValid) return 25;
    w.offscreenTest = true;
    bool gpu = w.videoOutput.p != nullptr;
    {
        while (lr_next_event(&w, &e) > 0) {}
        MONITORINFO mi{sizeof(MONITORINFO)};
        HMONITOR mon = MonitorFromWindow(w.hwnd, MONITOR_DEFAULTTONEAREST);
        if (!mon || !GetMonitorInfoW(mon, &mi)) return 18;
        const int monW = mi.rcMonitor.right - mi.rcMonitor.left;
        const int monH = mi.rcMonitor.bottom - mi.rcMonitor.top;
        const UINT fScan = MapVirtualKeyW('F', MAPVK_VK_TO_VSC);
        const LPARAM fLP = (LPARAM(fScan) << 16) | 1;
        // AltGr (LCtrl+RAlt without LAlt/RCtrl) must not trigger fullscreen; LCtrl+LAlt and RCtrl+RAlt must.
        auto altGr = hotkeyModsFromKeys(true, false, false, true, true, false, false);
        auto lCtrlLAlt = hotkeyModsFromKeys(true, false, true, false, false, false, false);
        auto rCtrlRAlt = hotkeyModsFromKeys(false, true, false, true, false, false, false);
        if (altGr.alt || !lCtrlLAlt.ctrl || !lCtrlLAlt.alt || !rCtrlRAlt.ctrl || !rCtrlRAlt.alt) return 19;
        // Non-matching modifiers must pass through untouched.
        if (handleViewerKey(&w, w.hwnd, WM_KEYDOWN, 'F', fLP, {true, true, true, false}) ||
            handleViewerKey(&w, w.hwnd, WM_KEYDOWN, 'F', fLP, {true, false, false, false}) ||
            handleViewerKey(&w, w.hwnd, WM_KEYDOWN, 'F', fLP, altGr) || w.fullscreen)
            return 19;
        // Ctrl+Alt+F enters borderless fullscreen without leaking key events or showing a hidden window.
        if (!handleViewerKey(&w, w.hwnd, WM_KEYDOWN, 'F', fLP, lCtrlLAlt) ||
            !w.fullscreen || IsWindowVisible(w.hwnd) || w.viewportValid ||
            (GetWindowLongPtrW(w.hwnd, GWL_STYLE) & WS_OVERLAPPEDWINDOW) != 0 ||
            w.clientW != monW || w.clientH != monH || lr_next_event(&w, &e) != 0)
            return 20;
        if (lr_recheck_presented(&w, pattern.get(), RAW, W, H) != S_OK || !w.viewportValid ||
            IsWindowVisible(w.hwnd)) return 26; // still the same presentation, not a new frame
        // Auto-repeat stays consumed without toggling back; WM_CHAR is not blanket-suppressed.
        if (!handleViewerKey(&w, w.hwnd, WM_KEYDOWN, 'F', (1LL << 30) | fLP, lCtrlLAlt) ||
            !w.fullscreen || handleViewerKey(&w, w.hwnd, WM_CHAR, 'a', 0x001e0001, {false, false, false, false}))
            return 21;
        // Focus loss preserves consumed F-up suppression; releasing F after refocus still drops the unmatched up.
        SendMessageW(w.hwnd, WM_KILLFOCUS, 0, 0);
        if (!handleViewerKey(&w, w.hwnd, WM_KEYUP, 'F', fLP, {false, false, false, false}) ||
            handleViewerKey(&w, w.hwnd, WM_KEYUP, 'F', fLP, {false, false, false, false}))
            return 22;
        // Display/DPI notifications while fullscreen keep monitor bounds without showing/activating a hidden viewer.
        RECT shrunk{mi.rcMonitor.left, mi.rcMonitor.top, mi.rcMonitor.left + 640, mi.rcMonitor.top + 480};
        SendMessageW(w.hwnd, WM_DPICHANGED, 0, reinterpret_cast<LPARAM>(&shrunk));
        SendMessageW(w.hwnd, WM_DISPLAYCHANGE, 32, MAKELPARAM(monW, monH));
        if (!w.fullscreen || IsWindowVisible(w.hwnd) || w.clientW != monW || w.clientH != monH) return 24;
        // IME VK_PROCESSKEY + WM_SYSKEYDOWN exits fullscreen and restores exact client size.
        if (!handleViewerKey(&w, w.hwnd, WM_SYSKEYDOWN, VK_PROCESSKEY, (1LL << 29) | fLP, rCtrlRAlt) ||
            w.fullscreen || IsWindowVisible(w.hwnd) || w.viewportValid ||
            (GetWindowLongPtrW(w.hwnd, GWL_STYLE) & WS_OVERLAPPEDWINDOW) != WS_OVERLAPPEDWINDOW ||
            w.clientW != 1200 || w.clientH != 900 ||
            !handleViewerKey(&w, w.hwnd, WM_SYSKEYUP, 'F', fLP, {false, false, false, false}) ||
            lr_recheck_presented(&w, pattern.get(), RAW, W, H) != S_OK || !w.viewportValid || IsWindowVisible(w.hwnd))
            return 23;
    }
    SetWindowLongPtrW(w.hwnd, GWL_STYLE, WS_POPUP);
    if (!SetWindowPos(w.hwnd, nullptr, 0, 0, 0, 0,
                      SWP_NOMOVE | SWP_NOZORDER | SWP_NOACTIVATE | SWP_FRAMECHANGED) ||
        IsIconic(w.hwnd) || w.clientW || w.clientH || w.viewportValid ||
        canvas(&w, MAKELPARAM(0, 0), e) || lr_present(&w, pattern.get(), RAW, W, H) != S_FALSE)
        return 17;
    if (keyEdge(WM_SYSKEYDOWN,VK_F4,1LL<<29,e)!=-1 || keyEdge(WM_KEYDOWN,'A',1LL<<30,e)!=0 ||
        keyEdge(WM_SYSKEYUP,VK_MENU,0x1380000,e)!=1 || e.code!=0x38 || !e.extended || e.down) return 3;
    while(lr_next_event(&w,&e)>0) {}
    w.queue({LR_BUTTON,1,1}); for (int i=0;i<2000;++i) w.queue({LR_ABSOLUTE,0,0,0,0,i,i}); w.queue({LR_BUTTON,1,0});
    if (lr_next_event(&w,&e)!=1 || e.kind!=LR_BUTTON || !e.down || lr_next_event(&w,&e)!=1 || e.kind!=LR_ABSOLUTE || e.x!=1999 ||
        lr_next_event(&w,&e)!=1 || e.kind!=LR_BUTTON || e.down || lr_next_event(&w,&e)!=0) return 4;
    for (unsigned i=0;i<=w.capacity;++i) w.queue({LR_KEY});
    if (lr_next_event(&w,&e)!=-1) return 5;
    LRWindow host;
    if (FAILED(openWindow(&host, LR_SHARE,false)) || IsWindowVisible(host.hwnd) || toggleFullscreen(host, host.hwnd)) return 6;
    lr_mark_sharing_mode(&host,LR_SIM);
    if (IsWindowVisible(host.hwnd) || (GetWindowLongPtrW(host.choose,GWL_STYLE)&WS_VISIBLE) || !(GetWindowLongPtrW(host.revoke,GWL_STYLE)&WS_VISIBLE)) return 7;
    SendMessageW(host.hwnd,WM_COMMAND,MAKEWPARAM(revokeID,BN_CLICKED),reinterpret_cast<LPARAM>(host.revoke));
    if (!lr_take_revoke_click(&host) || lr_take_revoke_click(&host)) return 8;
    lr_mark_revoked(&host);
    return IsWindowEnabled(host.revoke) ? 9 : (gpu ? 0 : -1);
}
extern "C" int32_t lr_test_hidden_picker_window(LRWindow **out) { return makeWindow(out, LR_PICKER_CHECK, false); }
extern "C" int32_t lr_test_hidden_viewer(LRWindow **out) {
    CHECK(makeWindow(out, LR_VIEWER_SIM, false));
    (*out)->offscreenTest = true;
    return S_OK;
}
extern "C" int lr_test_resize_viewer(LRWindow *w) {
    return SetWindowPos(w->hwnd, nullptr, 0, 0, 601, 451, SWP_NOMOVE | SWP_NOZORDER | SWP_NOACTIVATE)
        && !w->viewportValid && lr_surface_needs_repaint(w);
}
extern "C" void lr_test_disable_shared_device(LRWindow *w) { w->hardwareVideo = false; }
// Exercise our own window procedure only; never send keyboard/mouse input.
extern "C" void lr_test_hidden_click_notification(LRWindow *w) {
    if (w->choose && !IsWindowVisible(w->hwnd))
        SendMessageW(w->hwnd, WM_COMMAND, MAKEWPARAM(chooseID, BN_CLICKED), reinterpret_cast<LPARAM>(w->choose));
}
#endif
// Because the viewer is started on a different machine, the host app may no
// longer be foreground when ICE finishes. Do not steal focus or open a picker
// on connection alone. If focus changes after a click, allow a fresh click.
extern "C" int lr_take_choose_click(LRWindow *w) {
    if (!w->clicked) return 0;
    w->clicked = false;
    if (!w->choose || GetForegroundWindow() != w->hwnd || IsIconic(w->hwnd)) return -1;
    SetWindowTextW(w->choose, L"Waiting for Windows picker...");
    return 1;
}
extern "C" int lr_next_event(LRWindow *w, LREvent *e) {
    if (w->overflow) return -1;
    if (!w->count) return 0;
    *e = w->events[w->first]; w->first = (w->first + 1) % w->capacity; --w->count; return 1;
}
extern "C" void lr_mark_sharing_mode(LRWindow *w, int mode) {
    w->marking = false;
    InvalidateRect(w->hwnd, nullptr, TRUE);
    ShowWindow(w->choose, SW_HIDE);
    if (mode != LR_READ_ONLY) ShowWindow(w->revoke, SW_SHOWNA);
    SetWindowTextW(w->hwnd, mode == LR_SIM ? L"LandRemote | Screen sharing (control-sim) - Revoke or close to stop" :
        mode == LR_DESKTOP ? L"LandRemote | Screen sharing (desktop control) - Revoke or close to stop" : L"LandRemote | Screen sharing - close this window to stop");
}
extern "C" int lr_take_revoke_click(LRWindow *w) { bool v=w->revoked; w->revoked=false; return v; }
extern "C" void lr_mark_revoked(LRWindow *w) {
    EnableWindow(w->revoke, FALSE); SetWindowTextW(w->hwnd, L"LandRemote | Screen sharing (control revoked - read-only)");
}
extern "C" void lr_show_display_mark(LRWindow *w, uint64_t mark) {
    w->mark = mark; w->marking = true;
    SetWindowTextW(w->hwnd, L"LandRemote | Keep this window visible to verify the selected display");
    InvalidateRect(w->hwnd, nullptr, TRUE); UpdateWindow(w->hwnd);
}
int lr_check_mark(LRWindow *w, const uint8_t *raw, RECT dest, int width, int height, int sw, int sh) {
    if (!w->marking || IsIconic(w->hwnd)) return false;
    bool aware = dpi.perMonitor(w->hwnd);
    for (int i=0;i<64;++i) {
        RECT r = markCell(i);
        POINT tl{r.left, r.top}, br{r.right, r.bottom};
        for (POINT *corner : {&tl, &br})
            if (!ClientToScreen(w->hwnd, corner) || !physicalPoint(aware, dpi.convert, w->hwnd, *corner))
                return HRESULT_FROM_WIN32(ERROR_NOT_SUPPORTED);
        POINT p{tl.x + (br.x - tl.x) / 2, tl.y + (br.y - tl.y) / 2};
        if (p.x < 0 || p.y < 0 || p.x >= sw || p.y >= sh) return false;
        int x = dest.left + int(int64_t(p.x) * (dest.right - dest.left) / sw);
        int y = dest.top + int(int64_t(p.y) * (dest.bottom - dest.top) / sh);
        if (x < 0 || y < 0 || x >= width || y >= height) return false;
        auto luma = raw[size_t(y) * width + x];
        if ((w->mark >> i) & 1 ? luma < 210 : luma > 40) return false;
    }
    return true;
}
extern "C" int lr_reveal_viewer(LRWindow *w) {
    if (!w || !w->viewer || !w->hwnd || GetWindowThreadProcessId(w->hwnd, nullptr) != GetCurrentThreadId())
        return 0;
    HWND h = w->hwnd;
    if (!IsWindowVisible(h) || IsIconic(h))
        ShowWindow(h, IsIconic(h) ? SW_RESTORE : SW_SHOW);
    if (GetForegroundWindow() != h) SetForegroundWindow(h);
    if (GetForegroundWindow() == h && !IsIconic(h)) return 1;
    // Windows may refuse foreground activation. Offer the taskbar indication;
    // do not bypass that policy or report a foreground switch that didn't happen.
    FLASHWINFO flash{sizeof(FLASHWINFO), h, FLASHW_TRAY, 2, 0};
    FlashWindowEx(&flash);
    return 0;
}
extern "C" int lr_pump(LRWindow *w) {
    MSG msg;
    for (int i=0; i<512 && PeekMessageW(&msg, nullptr, 0, 0, PM_REMOVE); ++i) {
        if (!w && msg.message == WM_QUIT) return 0;
        if (w && w->viewer && msg.hwnd == w->hwnd && keyMessage(msg.message) &&
            handleViewerKey(w, msg.hwnd, msg.message, msg.wParam, msg.lParam, currentHotkeyMods(msg.lParam)))
            continue;
        TranslateMessage(&msg);
        DispatchMessageW(&msg);
    }
    if (!w) return 1; // pumped the capture thread; the local GUI owns the controls
    if (w->controlViewer) w->setFocus(focused(w->hwnd));
    return IsWindow(w->hwnd) != 0;
}
static HRESULT videoViews(LRWindow &w, int fw, int fh, bool surface) {
    w.videoOutput.reset();
    w.videoInput.reset();
    HRESULT hr = w.video.open(w.dev.p, w.ctx.p, fw, fh, w.bufferW, w.bufferH, false);
    if (hr != S_OK) return hr;
    if (surface)
        return w.video.outputView(w.back.p, w.videoOutput);
    D3D11_TEXTURE2D_DESC old{};
    if (w.upload.p) w.upload->GetDesc(&old);
    if (old.Width != UINT(fw) || old.Height != UINT(fh) || !w.uploadStage.p) {
        auto desc = videoTexture(fw, fh, DXGI_FORMAT_NV12);
        hr = w.dev->CreateTexture2D(&desc, nullptr, w.upload.put());
        if (FAILED(hr)) return videoProcessingUnsupported(hr) ? S_FALSE : hr;
        desc.Usage = D3D11_USAGE_STAGING;
        desc.CPUAccessFlags = D3D11_CPU_ACCESS_WRITE;
        hr = w.dev->CreateTexture2D(&desc, nullptr, w.uploadStage.put());
        if (FAILED(hr)) {
            w.upload.reset();
            return videoProcessingUnsupported(hr) ? S_FALSE : hr;
        }
    }
    hr = w.video.inputView(w.upload.p, 0, w.videoInput);
    if (FAILED(hr)) return videoProcessingUnsupported(hr) ? S_FALSE : hr;
    hr = w.video.outputView(w.back.p, w.videoOutput);
    return videoProcessingUnsupported(hr) ? S_FALSE : hr;
}

static HRESULT renderCPU(LRWindow &w, const uint8_t *nv, int fw, int fh, RECT view) {
    size_t count = size_t(w.bufferW) * w.bufferH;
    if (count > w.pixelCapacity) {
        auto pixels = new (std::nothrow) uint32_t[count];
        if (!pixels) return E_OUTOFMEMORY;
        w.pixels.reset(pixels);
        w.pixelCapacity = count;
    }
    int vw = view.right - view.left, vh = view.bottom - view.top;
    if (vw != w.bufferW || vh != w.bufferH)
        std::fill_n(w.pixels.get(), count, 0xff000000u);
    for (int y = 0; y < vh; y++) {
        int sy = int(int64_t(y) * fh / vh);
        const auto luma = nv + size_t(sy) * fw;
        const auto uv = nv + (size_t(fh) + sy / 2) * fw;
        auto dst = w.pixels.get() + size_t(y + view.top) * w.bufferW + view.left;
        for (int x = 0; x < vw; x++) {
            int sx = int(int64_t(x) * fw / vw);
            int l = 298 * (int(luma[sx]) - 16);
            int u = int(uv[sx & ~1]) - 128, v = int(uv[(sx & ~1) + 1]) - 128;
            dst[x] = 0xff000000u | (unsigned(clip((l + 459 * v + 128) >> 8)) << 16) |
                     (unsigned(clip((l - 55 * u - 136 * v + 128) >> 8)) << 8) |
                     clip((l + 541 * u + 128) >> 8);
        }
    }
    w.ctx->UpdateSubresource(w.back.p, 0, nullptr, w.pixels.get(), w.bufferW * 4, 0);
    ++w.transfers.cpu_uploads;
    return S_OK;
}

static HRESULT prepareTarget(LRWindow &w, int fw, int fh, bool surface) {
    if (w.bufferW != w.clientW || w.bufferH != w.clientH) {
        w.videoOutput.reset();
        w.back.reset();
        w.ctx->ClearState();
        w.ctx->Flush();
        CHECK(w.swap->ResizeBuffers(0, w.clientW, w.clientH, DXGI_FORMAT_UNKNOWN, 0));
        w.bufferW = w.clientW; w.bufferH = w.clientH;
        w.renderW = w.renderH = 0;
    }
    if (!w.back.p)
        CHECK(w.swap->GetBuffer(0, __uuidof(ID3D11Texture2D), w.back.out()));
    if (w.renderW != fw || w.renderH != fh || w.surfaceViews != surface) {
        HRESULT hr = videoViews(w, fw, fh, surface);
        if (surface && hr == S_FALSE) return DXGI_ERROR_UNSUPPORTED;
        CHECK(hr);
        w.renderW = fw; w.renderH = fh;
        w.surfaceViews = surface;
    }
    return S_OK;
}

static HRESULT renderFrame(LRWindow &w, const uint8_t *nv, int fw, int fh) {
    CHECK(prepareTarget(w, fw, fh, false));
    auto view = videoViewport(w.bufferW, w.bufferH, fw, fh);
    if (w.videoOutput.p) {
        D3D11_MAPPED_SUBRESOURCE m{};
        HRESULT hr = w.ctx->Map(w.uploadStage.p, 0, D3D11_MAP_WRITE, 0, &m);
        if (SUCCEEDED(hr)) {
            auto dst = static_cast<uint8_t *>(m.pData);
            // Upload Y then UV planes respecting D3D11 staging row pitch.
            for (int row = 0; row < fh + fh / 2; ++row)
                memcpy(dst + size_t(row) * m.RowPitch, nv + size_t(row) * fw, fw);
            w.ctx->Unmap(w.uploadStage.p, 0);
            w.ctx->CopyResource(w.upload.p, w.uploadStage.p);
            ++w.transfers.cpu_uploads;
            hr = w.video.blit(w.videoInput.p, w.videoOutput.p, {0, 0, fw, fh},
                              view, {0, 0, w.bufferW, w.bufferH});
        }
        if (videoProcessingUnsupported(hr))
            w.videoOutput.reset();
        else
            CHECK(hr);
    }
    if (!w.videoOutput.p)
        CHECK(renderCPU(w, nv, fw, fh, view));
    return S_OK;
}

static HRESULT publish(LRWindow *w, int fw, int fh, bool surface) {
    HRESULT hr = w->swap->Present(0, 0);
#ifdef LANDREMOTE_OWN_WINDOW_TEST
    // A genuinely hidden HWND can never prove on-screen presentation. For the
    // offscreen geometry test only, a rendered backbuffer is its display sink.
    if (w->offscreenTest && !IsWindowVisible(w->hwnd) && hr == DXGI_STATUS_OCCLUDED) hr = S_OK;
#endif
    if (hr == S_OK && w->bufferW == w->clientW && w->bufferH == w->clientH) {
        RECT v = videoViewport(w->bufferW, w->bufferH, fw, fh);
        if (!visibleViewport(*w, v)) return S_FALSE;
        w->published = v;
        w->viewportValid = true;
        w->frameW = fw;
        w->frameH = fh;
        if (surface) ++w->transfers.surface_presents;
        else ++w->transfers.byte_presents;
    }
    return hr == DXGI_STATUS_OCCLUDED || (hr == S_OK && !w->viewportValid) ? S_FALSE : hr;
}
extern "C" int32_t lr_present(LRWindow *w, const uint8_t *nv, size_t length, int fw, int fh) {
    if (!nv || !length || length != frameBytes(fw, fh)) return E_INVALIDARG;
    if (!w) return E_POINTER;
    if (!w->swap.p) return E_UNEXPECTED;
    lr_retire_surface(w);
    if (IsIconic(w->hwnd) || !w->clientW || !w->clientH) return S_FALSE;
    CHECK(renderFrame(*w, nv, fw, fh));
    return publish(w, fw, fh, false);
}

extern "C" ID3D11Device *lr_viewer_video_device(LRWindow *w) {
    if (!w->hardwareVideo || !w->bufferW || !w->bufferH) return nullptr;
    if (prepareTarget(*w, W, H, true) != S_OK) return nullptr;
    return w->dev.p;
}
extern "C" void lr_retire_surface(LRWindow *w) {
    lr_release_surface(&w->retained.frame);
    w->viewportValid = false;
    w->repaint = false;
    w->paintError = S_OK;
}
static HRESULT blitSurface(LRWindow &w, const LRDecodedSurface &f) {
    D3D11_TEXTURE2D_DESC desc{};
    f.texture->GetDesc(&desc);
    CHECK(prepareTarget(w, desc.Width, desc.Height, true));
    // This view only lives through the blit. The sample owns the pool slot.
    Ptr<ID3D11VideoProcessorInputView> input;
    CHECK(w.video.inputView(f.texture, f.subresource, input));
    RECT src{f.x, f.y, f.x + f.width, f.y + f.height};
    return w.video.blit(input.p, w.videoOutput.p, src,
                        videoViewport(w.bufferW, w.bufferH, f.width, f.height),
                        {0, 0, w.bufferW, w.bufferH});
}
static HRESULT drawSurface(LRWindow &w, const LRDecodedSurface &f) {
    w.viewportValid = false;
    w.repaint = false;
    if (!f.texture || IsIconic(w.hwnd) || !w.clientW || !w.clientH) return S_FALSE;
    CHECK(blitSurface(w, f));
    return publish(&w, f.width, f.height, true);
}
#ifdef LANDREMOTE_OWN_WINDOW_TEST
// A white aperture in slice 1. Selecting slice 0 or sampling the coded frame
// produces black at the checked locations. Read back only this test backbuffer.
extern "C" int32_t lr_test_slice_aperture(LRWindow *w) {
    if (!lr_viewer_video_device(w)) return S_FALSE;
    constexpr UINT side = 64;
    std::array<BYTE, side * side * 3 / 2> black{}, patch{};
    std::fill_n(black.data(), side * side, 16);
    std::fill(black.begin() + side * side, black.end(), 128);
    patch = black;
    for (unsigned y = 32; y < 48; ++y)
        std::fill_n(patch.data() + y * side + 32, 16, 235);
    D3D11_SUBRESOURCE_DATA planes[] = {{black.data(), side, 0}, {patch.data(), side, 0}};
    auto desc = videoTexture(side, side, DXGI_FORMAT_NV12);
    desc.ArraySize = 2;
    Ptr<ID3D11Texture2D> texture;
    CHECK(w->dev->CreateTexture2D(&desc, planes, texture.put()));
    LRDecodedSurface frame{nullptr, texture.p, 1, 32, 32, 16, 16, 0};
    CHECK(blitSurface(*w, frame));
    w->back->GetDesc(&desc);
    desc.Usage = D3D11_USAGE_STAGING;
    desc.CPUAccessFlags = D3D11_CPU_ACCESS_READ;
    desc.BindFlags = desc.MiscFlags = 0;
    Ptr<ID3D11Texture2D> staging;
    CHECK(w->dev->CreateTexture2D(&desc, nullptr, staging.put()));
    w->ctx->CopyResource(staging.p, w->back.p);
    D3D11_MAPPED_SUBRESOURCE mapped{};
    CHECK(w->ctx->Map(staging.p, 0, D3D11_MAP_READ, 0, &mapped));
    const auto row = static_cast<const BYTE *>(mapped.pData) + (w->bufferH / 2) * size_t(mapped.RowPitch);
    const RECT view = videoViewport(w->bufferW, w->bufferH, 16, 16);
    const int inset = (view.right - view.left) / 8;
    const bool good = row[(view.left + inset) * 4] >= 245 && row[(view.right - inset - 1) * 4] >= 245
                   && (view.left == 0 || row[0] <= 8);
    w->ctx->Unmap(staging.p, 0);
    return good ? S_OK : E_FAIL;
}
#endif
extern "C" int32_t lr_present_surface(LRWindow *w, LRDecodedSurface *lease) {
    // Both decoder and VP submit on the same protected immediate context. The
    // previous blit precedes decoder reuse of that slot, without a CPU fence.
    HRESULT hr = drawSurface(*w, *lease);
    if (SUCCEEDED(hr)) std::swap(w->retained.frame, *lease);
    else lr_retire_surface(w);
    lr_release_surface(lease);
    return hr;
}
extern "C" int lr_surface_needs_repaint(LRWindow *w) {
    return (w->repaint || FAILED(w->paintError)) && w->retained.frame.texture;
}
extern "C" int32_t lr_recheck_surface(LRWindow *w) {
    CHECK(w->paintError);
    CHECK(w->dev->GetDeviceRemovedReason());
    if (!w->viewportValid || w->repaint) return drawSurface(*w, w->retained.frame);
    w->viewportValid = visibleViewport(*w, w->published);
    return w->viewportValid ? S_OK : S_FALSE;
}
extern "C" void lr_viewer_transfers(LRWindow *w, LRViewerTransfers *out) {
    *out = w->transfers;
}
extern "C" int32_t lr_recover_viewer(LRWindow *w) {
    if (SUCCEEDED(w->dev->GetDeviceRemovedReason())) return S_OK;
    lr_retire_surface(w);
    w->videoInput.reset();
    w->videoOutput.reset();
    w->video.processor.reset();
    w->video.formats.reset();
    w->video.context.reset();
    w->video.device.reset();
    w->upload.reset();
    w->uploadStage.reset();
    w->back.reset();
    w->swap.reset();
    w->ctx->ClearState();
    w->ctx->Flush();
    w->ctx.reset();
    w->dev.reset();
    w->renderW = w->renderH = 0;
    return openSwapChain(*w);
}
extern "C" int32_t lr_recheck_presented(LRWindow *w, const uint8_t *nv, size_t length, int fw, int fh) {
    if (!nv || !length || length != frameBytes(fw, fh)) return E_INVALIDARG;
    if (!w) return E_POINTER;
    // WM_SIZE/DPI invalidates pointer geometry, not keyboard ownership. Publish
    // the new viewport only after an actual Present of the same decoded pixels.
    if (!w->viewportValid)
        return lr_present(w, nv, length, fw, fh);
    CHECK(w->dev->GetDeviceRemovedReason());
    w->viewportValid = visibleViewport(*w, w->published);
    return w->viewportValid ? S_OK : S_FALSE;
}
extern "C" void lr_free_window(LRWindow *w) { delete w; }
