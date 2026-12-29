#include "frameless_win.h"
#ifdef Q_OS_WIN
#include <QEvent>
#include <QGuiApplication>
#include <QPointer>
#include <QQuickWindow>
#include <windowsx.h>
#include <commctrl.h>
#include <dwmapi.h>
#include <shellapi.h>

Frameless::ChromeStyle Frameless::chromeStyleForState(QWindow::Visibility state, LONG_PTR style)
{
    // Qt can rewrite the style during a transition. Only change the bits we own.
    constexpr LONG_PTR frame = WS_THICKFRAME | WS_CAPTION;
    constexpr LONG_PTR chrome = frame | WS_MAXIMIZEBOX | WS_MINIMIZEBOX | WS_SYSMENU;
    if (state == QWindow::FullScreen)
        return {style & ~frame, 1, 0xfffffffeu, 0}; // DWMWCP_DONOTROUND, DWMWA_COLOR_NONE
    return {style | chrome, 2, 0xffffffffu, 1}; // DWMWCP_ROUND, DWMWA_COLOR_DEFAULT
}

LPCWSTR Frameless::resizeCursorId(int hit)
{
    switch (hit) {
    case HTLEFT: case HTRIGHT: return IDC_SIZEWE;
    case HTTOP: case HTBOTTOM: return IDC_SIZENS;
    case HTTOPLEFT: case HTBOTTOMRIGHT: return IDC_SIZENWSE;
    case HTTOPRIGHT: case HTBOTTOMLEFT: return IDC_SIZENESW;
    default: return nullptr;
    }
}

int Frameless::sizingEdgeToHit(WPARAM edge)
{
    switch (edge) {
    case WMSZ_LEFT: return HTLEFT;
    case WMSZ_RIGHT: return HTRIGHT;
    case WMSZ_TOP: return HTTOP;
    case WMSZ_TOPLEFT: return HTTOPLEFT;
    case WMSZ_TOPRIGHT: return HTTOPRIGHT;
    case WMSZ_BOTTOM: return HTBOTTOM;
    case WMSZ_BOTTOMLEFT: return HTBOTTOMLEFT;
    case WMSZ_BOTTOMRIGHT: return HTBOTTOMRIGHT;
    default: return HTNOWHERE;
    }
}

void Frameless::ResizeState::systemCommand(WPARAM command)
{
    switch (command & 0xfff0) {
    case SC_SIZE:
        // A directionless command can follow an explicit non-client press.
        if (const int hit = sizingEdgeToHit(command & 0xf); hit != HTNOWHERE) pendingResizeHit = hit;
        break;
    case SC_MOVE:
        hoverHit = pendingResizeHit = sizingHit = HTNOWHERE;
        break;
    }
}

void Frameless::ResizeState::enter()
{
    inSizeMove = true;
    if (pendingResizeHit != HTNOWHERE) sizingHit = pendingResizeHit;
}

void Frameless::ResizeState::sizing(WPARAM edge)
{
    if (const int hit = sizingEdgeToHit(edge); hit != HTNOWHERE) sizingHit = hit;
}

QSize Frameless::resizeBorder(UINT dpi)
{
    if (!dpi) dpi = 96;
    const int padding = GetSystemMetricsForDpi(SM_CXPADDEDBORDER, dpi);
    const int floor = MulDiv(4, dpi, 96);
    return {qMax(floor, GetSystemMetricsForDpi(SM_CXSIZEFRAME, dpi) + padding),
            qMax(floor, GetSystemMetricsForDpi(SM_CYSIZEFRAME, dpi) + padding)};
}

int Frameless::hitTest(QPoint p, QRect bounds, QSize border, QWindow::Visibility visibility,
                       QRectF maximizeButton, QRectF caption)
{
    if (!bounds.contains(p)) return HTNOWHERE;
    if (visibility == QWindow::FullScreen) return HTCLIENT;
    if (visibility != QWindow::Maximized) {
        const bool left = p.x() < bounds.left() + border.width();
        const bool right = p.x() > bounds.right() - border.width();
        if (p.y() < bounds.top() + border.height()) return left ? HTTOPLEFT : right ? HTTOPRIGHT : HTTOP;
        if (p.y() > bounds.bottom() - border.height()) return left ? HTBOTTOMLEFT : right ? HTBOTTOMRIGHT : HTBOTTOM;
        if (left) return HTLEFT;
        if (right) return HTRIGHT;
    }
    // Win32 excludes the right and bottom edges, even at fractional DPI.
    const auto inside = [p](const QRectF &r) {
        return p.x() >= r.left() && p.x() < r.right() && p.y() >= r.top() && p.y() < r.bottom();
    };
    if (inside(maximizeButton)) return HTMAXBUTTON;
    return inside(caption) ? HTCAPTION : HTCLIENT;
}

QRect Frameless::clientArea(QRect proposed, QRect monitor, QRect work, bool maximized, Qt::Edges autoHide)
{
    if (!maximized) return proposed; // Snapped windows keep their proposed bounds.
    const auto gap = [autoHide](Qt::Edge edge) { return autoHide.testFlag(edge) ? 2 : 0; };
    return work.intersected(monitor.adjusted(gap(Qt::LeftEdge), gap(Qt::TopEdge),
                                            -gap(Qt::RightEdge), -gap(Qt::BottomEdge)));
}

namespace {
constexpr UINT_PTR chromeId = 1;
struct Chrome final : QObject, Frameless::ResizeState {
    Chrome(HWND handle, QQuickWindow *w)
        : hwnd(handle), window(w), border(Frameless::resizeBorder(GetDpiForWindow(handle))) {}
    ~Chrome() override {
        if (window) window->removeEventFilter(this);
    }

    bool eventFilter(QObject *, QEvent *event) override;
    void restoreResizeCursorIfNeeded();
    void refresh();
    void syncFullscreen();

    HWND hwnd;
    QPointer<QQuickWindow> window;
    QSize border;
    bool updatingChrome = false, lastFullscreen = false;
    quint64 layoutGeneration = 0;
    bool layoutPending = false;
    bool dark = false, hover = false, pressed = false, captionHover = false;

    void caption(bool hot) {
        if (window && hot != captionHover && window->property("captionHovered").isValid())
            window->setProperty("captionHovered", hot);
        captionHover = hot;
    }

    void button(bool hot, bool down) {
        if (window && hot != hover) window->setProperty("maximizeHovered", hot);
        if (window && (down && hot) != (pressed && hover)) window->setProperty("maximizePressed", down && hot);
        hover = hot;
        pressed = down;
    }
};

LRESULT CALLBACK chromeProc(HWND, UINT, WPARAM, LPARAM, UINT_PTR, DWORD_PTR);

// Comctl32 v5 does not export GetWindowSubclass by name. Keep the lookup
// local to the window thread, including during reentrant surface destruction.
thread_local QHash<HWND, Chrome *> frames;

QRect pixels(RECT r) { return {r.left, r.top, r.right - r.left, r.bottom - r.top}; }

void syncMotionPreference(QQuickWindow *window)
{
    BOOL animations = TRUE;
    if (window && window->metaObject()->indexOfProperty("reducedMotion") >= 0
        && SystemParametersInfoW(SPI_GETCLIENTAREAANIMATION, 0, &animations, 0))
        window->setProperty("reducedMotion", !animations);
}

void maximizeArea(RECT &r)
{
    MONITORINFO info{sizeof(info)};
    if (!GetMonitorInfoW(MonitorFromRect(&r, MONITOR_DEFAULTTONEAREST), &info)) return;
    Qt::Edges edges;
    for (auto edge : {ABE_LEFT, ABE_TOP, ABE_RIGHT, ABE_BOTTOM}) {
        APPBARDATA bar{sizeof(bar)};
        bar.uEdge = edge;
        bar.rc = info.rcMonitor;
        if (SHAppBarMessage(ABM_GETAUTOHIDEBAREX, &bar))
            edges |= edge == ABE_LEFT ? Qt::LeftEdge : edge == ABE_TOP ? Qt::TopEdge :
                     edge == ABE_RIGHT ? Qt::RightEdge : Qt::BottomEdge;
    }
    const auto area = Frameless::clientArea(pixels(r), pixels(info.rcMonitor), pixels(info.rcWork), true, edges);
    r = {area.x(), area.y(), area.right() + 1, area.bottom() + 1};
}

QWindow::Visibility frameState(HWND hwnd, const Chrome &chrome)
{
    auto *w = chrome.window.data();
    if (!w || w->visibility() == QWindow::FullScreen || w->windowState() == Qt::WindowFullScreen)
        return QWindow::FullScreen;
    // The native zoom state changes before Qt delivers windowStateChanged.
    return IsZoomed(hwnd) ? QWindow::Maximized : QWindow::Windowed;
}

void Chrome::syncFullscreen()
{
    if (window && !updatingChrome && lastFullscreen != (frameState(hwnd, *this) == QWindow::FullScreen))
        refresh();
}

void Chrome::refresh()
{
    if (!window || updatingChrome) return;
    // Both style and frame changes synchronously dispatch messages and can destroy the surface.
    QPointer<Chrome> guard(this);
    updatingChrome = true;
    const auto state = frameState(hwnd, *this);
    lastFullscreen = state == QWindow::FullScreen;
    border = Frameless::resizeBorder(GetDpiForWindow(hwnd));
    const auto style = GetWindowLongPtrW(hwnd, GWL_STYLE);
    const auto policy = Frameless::chromeStyleForState(state, style);
    if (style != policy.style) SetWindowLongPtrW(hwnd, GWL_STYLE, policy.style);
    if (!guard) return;

    Frameless::applyTheme(hwnd, dark);
    // Older DWM versions can reject these Windows 11 attributes.
    DwmSetWindowAttribute(hwnd, 33, &policy.cornerPreference, sizeof(policy.cornerPreference));
    DwmSetWindowAttribute(hwnd, 34, &policy.borderColor, sizeof(policy.borderColor));
    const int m = policy.frameMargin;
    const MARGINS margins{m, m, m, m};
    DwmExtendFrameIntoClientArea(hwnd, &margins);
    SetWindowPos(hwnd, nullptr, 0, 0, 0, 0, SWP_NOMOVE | SWP_NOSIZE | SWP_NOACTIVATE | SWP_NOZORDER | SWP_FRAMECHANGED);
    if (guard) updatingChrome = false;
}

int hit(HWND hwnd, const Chrome &chrome, LPARAM coords, bool client = false)
{
    const auto state = frameState(hwnd, chrome);
    POINT p{GET_X_LPARAM(coords), GET_Y_LPARAM(coords)};
    RECT bounds{};
    auto *w = chrome.window.data();
    if (!w || (!client && !ScreenToClient(hwnd, &p)) || !GetClientRect(hwnd, &bounds)) return HTNOWHERE;
    const qreal scale = w->devicePixelRatio();
    const QRectF button = w->property("maximizeButtonRect").toRectF();
    return Frameless::hitTest({p.x, p.y}, pixels(bounds), chrome.border,
        state == QWindow::Windowed && w->visibility() == QWindow::Maximized ? QWindow::Maximized : state,
        QRectF(button.topLeft() * scale, button.size() * scale),
        QRectF(0, 0, w->property("captionEnd").toReal() * scale, w->property("captionHeight").toReal() * scale));
}

bool applyResizeCursor(int hit)
{
    const auto id = Frameless::resizeCursorId(hit);
    const auto cursor = id ? LoadCursorW(nullptr, id) : nullptr;
    if (!cursor) return false;
    if (GetCursor() != cursor) SetCursor(cursor);
    return true;
}

bool windowed(HWND hwnd, const Chrome &chrome)
{
    // Qt can maximize a frameless window without setting the native zoom bit.
    return frameState(hwnd, chrome) == QWindow::Windowed && chrome.window->visibility() != QWindow::Maximized;
}

void trackLeave(HWND hwnd)
{
    TRACKMOUSEEVENT track{sizeof(track), TME_LEAVE | TME_NONCLIENT, hwnd, 0};
    TrackMouseEvent(&track);
}

void Chrome::restoreResizeCursorIfNeeded()
{
    if (sizingHit == HTNOWHERE && hoverHit == HTNOWHERE) return;
    if (!windowed(hwnd, *this)) {
        hoverHit = HTNOWHERE;
        return;
    }
    // Capture can move the pointer off the original edge during native sizing.
    if (sizingHit != HTNOWHERE) {
        applyResizeCursor(sizingHit);
        return;
    }
    POINT p{};
    if (GetCursorPos(&p) && WindowFromPoint(p) == hwnd) {
        const int live = hit(hwnd, *this, MAKELPARAM(p.x, p.y));
        if (applyResizeCursor(live)) {
            hoverHit = live;
            return;
        }
    }
    hoverHit = HTNOWHERE;
}

bool Chrome::eventFilter(QObject *, QEvent *event)
{
    if (event->type() == QEvent::CursorChange) restoreResizeCursorIfNeeded();
    return false;
}

void toggle(HWND hwnd)
{
    const auto *chrome = frames.value(hwnd);
    if (chrome && chrome->window && chrome->window->visibility() == QWindow::Maximized)
        Frameless::restore(chrome->window);
    else
        SendMessageW(hwnd, WM_SYSCOMMAND, SC_MAXIMIZE, 0);
}

LRESULT CALLBACK chromeProc(HWND hwnd, UINT msg, WPARAM wp, LPARAM lp, UINT_PTR id, DWORD_PTR data)
{
    auto &chrome = *reinterpret_cast<Chrome *>(data);
    switch (msg) {
    case WM_NCCALCSIZE:
        if (frameState(hwnd, chrome) == QWindow::Maximized) {
            auto &rect = wp ? reinterpret_cast<NCCALCSIZE_PARAMS *>(lp)->rgrc[0] : *reinterpret_cast<RECT *>(lp);
            maximizeArea(rect);
        }
        return 0;
    case WM_NCHITTEST:
        if (chrome.layoutPending) return HTNOWHERE;
        return hit(hwnd, chrome, lp);
    case WM_SETCURSOR:
        if (reinterpret_cast<HWND>(wp) == hwnd && windowed(hwnd, chrome)) {
            const int target = chrome.sizingHit != HTNOWHERE ? chrome.sizingHit : LOWORD(lp);
            if (applyResizeCursor(target)) return TRUE;
        }
        break;
    case WM_NCMOUSEMOVE:
        // Non-client caption movement never reaches the viewer's QML HoverHandler.
        chrome.caption(wp == HTCAPTION);
        chrome.button(wp == HTMAXBUTTON, chrome.pressed);
        chrome.hoverHit = Frameless::resizeCursorId(int(wp)) && windowed(hwnd, chrome) ? int(wp) : HTNOWHERE;
        if (chrome.hoverHit != HTNOWHERE || wp == HTMAXBUTTON || wp == HTCAPTION) trackLeave(hwnd);
        if (chrome.hoverHit != HTNOWHERE)
            applyResizeCursor(chrome.sizingHit != HTNOWHERE ? chrome.sizingHit : chrome.hoverHit);
        break; // Keep native hover processing for the Win11 Snap Layout flyout.
    case WM_NCMOUSELEAVE:
        chrome.hoverHit = HTNOWHERE;
        chrome.caption(false);
        chrome.button(false, chrome.pressed);
        break;
    case WM_NCLBUTTONDBLCLK:
        if (wp == HTCAPTION) { toggle(hwnd); return 0; }
        [[fallthrough]];
    case WM_NCLBUTTONDOWN:
        if (wp == HTMAXBUTTON) {
            chrome.button(true, true);
            SetCapture(hwnd);
            return 0;
        }
        if (Frameless::resizeCursorId(int(wp)) && windowed(hwnd, chrome)) {
            chrome.pendingResizeHit = int(wp);
            applyResizeCursor(chrome.pendingResizeHit);
        }
        break; // DefSubclassProc may run the entire move/size loop before returning.
    case WM_SYSCOMMAND:
        chrome.systemCommand(wp);
        if ((wp & 0xfff0) == SC_SIZE && windowed(hwnd, chrome)) applyResizeCursor(chrome.pendingResizeHit);
        break;
    case WM_ENTERSIZEMOVE:
        chrome.enter();
        if (chrome.sizingHit != HTNOWHERE) chrome.restoreResizeCursorIfNeeded();
        break;
    case WM_SIZING:
        chrome.sizing(wp);
        if (chrome.sizingHit != HTNOWHERE) chrome.restoreResizeCursorIfNeeded();
        break;
    case WM_SIZE:
    case WM_WINDOWPOSCHANGED: {
        const auto result = DefSubclassProc(hwnd, msg, wp, lp);
        if (msg == WM_WINDOWPOSCHANGED) {
            if (auto *current = frames.value(hwnd)) current->syncFullscreen();
        }
        if (auto *current = frames.value(hwnd); current && current->sizingHit != HTNOWHERE)
            current->restoreResizeCursorIfNeeded();
        return result;
    }
    case WM_EXITSIZEMOVE: {
        const auto result = DefSubclassProc(hwnd, msg, wp, lp);
        auto *current = frames.value(hwnd);
        if (!current) return result;
        current->exit();
        POINT p{};
        if (GetCursorPos(&p) && WindowFromPoint(p) == hwnd) {
            const int live = hit(hwnd, *current, MAKELPARAM(p.x, p.y));
            if (applyResizeCursor(live)) {
                current->hoverHit = live;
                trackLeave(hwnd);
            } else {
                SendMessageW(hwnd, WM_SETCURSOR, reinterpret_cast<WPARAM>(hwnd), MAKELPARAM(live, WM_MOUSEMOVE));
            }
        }
        return result;
    }
    case WM_MOUSEMOVE:
        if (chrome.pressed) {
            chrome.button(hit(hwnd, chrome, lp, true) == HTMAXBUTTON, true);
            return 0;
        }
        break;
    case WM_NCLBUTTONUP:
    case WM_LBUTTONUP:
        if (chrome.pressed) {
            const bool inside = hit(hwnd, chrome, lp, msg == WM_LBUTTONUP) == HTMAXBUTTON;
            chrome.button(false, false);
            if (GetCapture() == hwnd) ReleaseCapture();
            if (inside) toggle(hwnd);
            return 0;
        }
        if (msg == WM_NCLBUTTONUP && wp == HTMAXBUTTON) return 0;
        break;
    case WM_CANCELMODE:
    case WM_CAPTURECHANGED:
        if (msg == WM_CANCELMODE || reinterpret_cast<HWND>(lp) != hwnd) chrome.cancel();
        chrome.button(false, false);
        break;
    case WM_DPICHANGED:
    case WM_SETTINGCHANGE:
    case WM_DISPLAYCHANGE:
    case WM_DWMCOMPOSITIONCHANGED: {
        // Suspend both non-client and viewer hit tests before Qt can dispatch
        // reentrant input. DefSubclassProc leaves the suggested rect to Qt.
        const bool relayout = msg == WM_DPICHANGED || msg == WM_DISPLAYCHANGE ||
                              (msg == WM_SETTINGCHANGE && wp == SPI_SETWORKAREA);
        QPointer<Chrome> guarded(&chrome);
        if (relayout && chrome.window) {
            chrome.layoutPending = true;
            ++chrome.layoutGeneration;
            chrome.window->setProperty("_lrWorkspacePending", true);
        }
        const auto generation = guarded ? guarded->layoutGeneration : 0;
        const auto result = DefSubclassProc(hwnd, msg, wp, lp);
        if (msg == WM_SETTINGCHANGE && guarded) syncMotionPreference(guarded->window);
        if (relayout && guarded) {
            // Wait for screen, DPR and geometry notifications from this turn.
            // Repeated transitions invalidate earlier queued completions.
            QMetaObject::invokeMethod(guarded, [guarded, generation] {
                if (!guarded || generation != guarded->layoutGeneration) return;
                guarded->refresh();
                if (!guarded || generation != guarded->layoutGeneration || !guarded->window) return;
                guarded->layoutPending = false;
                guarded->window->setProperty("_lrWorkspacePending", false);
                if (guarded && guarded->sizingHit != HTNOWHERE) guarded->restoreResizeCursorIfNeeded();
            }, Qt::QueuedConnection);
            return result;
        }
        if (auto *current = frames.value(hwnd)) current->refresh();
        if (auto *current = frames.value(hwnd); current && current->sizingHit != HTNOWHERE)
            current->restoreResizeCursorIfNeeded();
        return result;
    }
    case WM_NCDESTROY:
        RemoveWindowSubclass(hwnd, chromeProc, id);
        delete frames.take(hwnd);
        break;
    }
    return DefSubclassProc(hwnd, msg, wp, lp);
}
}

bool Frameless::allowsClientCursor(HWND hwnd, POINT screenPos)
{
    if (!hwnd) return false;
    const auto capture = GetCapture();
    if ((capture && capture != hwnd) || WindowFromPoint(screenPos) != hwnd) return false;
    if (const auto *chrome = frames.value(hwnd)) {
        if (chrome->inSizeMove || chrome->sizingHit != HTNOWHERE || chrome->pressed) return false;
        return hit(hwnd, *chrome, MAKELPARAM(screenPos.x, screenPos.y)) == HTCLIENT;
    }
    RECT client{};
    return ScreenToClient(hwnd, &screenPos) && GetClientRect(hwnd, &client) && PtInRect(&client, screenPos);
}

bool Frameless::applyTheme(HWND hwnd, bool dark)
{
    if (auto *chrome = frames.value(hwnd)) chrome->dark = dark;
    const BOOL value = dark;
    return SUCCEEDED(DwmSetWindowAttribute(hwnd, 20, &value, sizeof(value)));
}

void Frameless::restore(QQuickWindow *window)
{
    // A native caption gesture uses Win32 zoom, while showMaximized() can
    // maximize a frameless window entirely in Qt. Restore through the same API.
    if (window->handle() && QGuiApplication::platformName() == "windows") {
        const auto hwnd = reinterpret_cast<HWND>(window->winId());
        if (IsZoomed(hwnd)) {
            SendMessageW(hwnd, WM_SYSCOMMAND, SC_RESTORE, 0);
            return;
        }
    }
    window->showNormal();
}

void Frameless::attach(QQuickWindow *window)
{
    if (QGuiApplication::platformName() != "windows" || !window->handle()
        || !window->flags().testFlag(Qt::FramelessWindowHint)) return;
    const auto hwnd = reinterpret_cast<HWND>(window->winId());
    if (frames.contains(hwnd)) return;
    auto *chrome = new Chrome(hwnd, window);
    if (!SetWindowSubclass(hwnd, chromeProc, chromeId, reinterpret_cast<DWORD_PTR>(chrome))) {
        delete chrome;
        return;
    }
    frames.insert(hwnd, chrome);
    syncMotionPreference(window);
    window->installEventFilter(chrome);
    // Quick may update the cursor during frame-synchronous input without a CursorChange.
    QObject::connect(window, &QQuickWindow::afterAnimating, chrome, &Chrome::restoreResizeCursorIfNeeded);
    QObject::connect(window, &QWindow::visibilityChanged, chrome, &Chrome::syncFullscreen);
    QObject::connect(window, &QWindow::windowStateChanged, chrome, &Chrome::syncFullscreen);
    chrome->refresh();
}

void Frameless::detach(QQuickWindow *window)
{
    if (QGuiApplication::platformName() != "windows" || !window || !window->handle()) return;
    const auto hwnd = reinterpret_cast<HWND>(window->winId());
    if (auto *chrome = frames.take(hwnd)) {
        RemoveWindowSubclass(hwnd, chromeProc, chromeId);
        delete chrome;
    }
}
#endif
