#include "remote_viewer_win.h"
#include "frameless_win.h"
#include <landremote/render/viewport_geometry.h>
#include <QCoreApplication>
#include <QImage>
#include <QGuiApplication>
#include <QQuickItem>
#include <QScreen>
#include <QTimer>
#include <shellscalingapi.h>
#include <algorithm>
#include <limits>
#include <utility>

namespace {
constexpr auto windowBoundsKey = "viewer/windowBoundsPx";

QRect physicalWindowBounds(HWND hwnd)
{
    RECT r{};
    if (!GetWindowRect(hwnd, &r)) return {};
    return {r.left, r.top, r.right - r.left, r.bottom - r.top};
}

struct WorkAreas {
    QVector<HMONITOR> monitors;
    QVector<QRect> rects;
    int primary = -1;

    static BOOL CALLBACK collect(HMONITOR monitor, HDC, LPRECT, LPARAM context)
    {
        MONITORINFO info{sizeof(info)};
        if (GetMonitorInfoW(monitor, &info)) {
            auto &areas = *reinterpret_cast<WorkAreas *>(context);
            const RECT r = info.rcWork;
            if (info.dwFlags & MONITORINFOF_PRIMARY) areas.primary = int(areas.monitors.size());
            areas.monitors.append(monitor);
            areas.rects.append(QRect(r.left, r.top, r.right - r.left, r.bottom - r.top));
        }
        return TRUE;
    }

    int index(HWND hwnd) const
    {
        return hwnd ? int(monitors.indexOf(MonitorFromWindow(hwnd, MONITOR_DEFAULTTONULL))) : -1;
    }
};

// Indexed by HID usage, matching internal/wininput/scancode.go. E0 is bit 8.
constexpr unsigned scans[256] = {
    0x000, 0x000, 0x000, 0x000, 0x01e, 0x030, 0x02e, 0x020, 0x012, 0x021, 0x022, 0x023, 0x017, 0x024, 0x025, 0x026,
    0x032, 0x031, 0x018, 0x019, 0x010, 0x013, 0x01f, 0x014, 0x016, 0x02f, 0x011, 0x02d, 0x015, 0x02c, 0x002, 0x003,
    0x004, 0x005, 0x006, 0x007, 0x008, 0x009, 0x00a, 0x00b, 0x01c, 0x001, 0x00e, 0x00f, 0x039, 0x00c, 0x00d, 0x01a,
    0x01b, 0x02b, 0x02b, 0x027, 0x028, 0x029, 0x033, 0x034, 0x035, 0x03a, 0x03b, 0x03c, 0x03d, 0x03e, 0x03f, 0x040,
    0x041, 0x042, 0x043, 0x044, 0x057, 0x058, 0x137, 0x046, 0x045, 0x152, 0x147, 0x149, 0x153, 0x14f, 0x151, 0x14d,
    0x14b, 0x150, 0x148, 0x145, 0x135, 0x037, 0x04a, 0x04e, 0x11c, 0x04f, 0x050, 0x051, 0x04b, 0x04c, 0x04d, 0x047,
    0x048, 0x049, 0x052, 0x053, 0x056, 0x15d, 0x000, 0x000, 0x064, 0x065, 0x066, 0x067, 0x068, 0x069, 0x06a, 0x06b,
    0x06c, 0x06d, 0x06e, 0x076, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x120,
    0x130, 0x12e, 0x000, 0x000, 0x000, 0x07e, 0x000, 0x073, 0x070, 0x07d, 0x079, 0x07b, 0x000, 0x000, 0x000, 0x000,
    0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000,
    0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000,
    0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000,
    0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000,
    0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000,
    0x01d, 0x02a, 0x038, 0x15b, 0x11d, 0x036, 0x138, 0x15c, 0x16a, 0x169, 0x167, 0x168, 0x165, 0x166, 0x132, 0x119,
    0x110, 0x124, 0x122, 0x16c, 0x16d, 0x16b, 0x121, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000, 0x000,
};
unsigned usage(PhysicalKey k)
{
    constexpr unsigned consumer[] = {0xe8,0xe9,0xea,0xeb,0xec,0xed,0xee,0x7f,0x81,0x80,
                                      0xef,0xf0,0xf1,0xf2,0xf3,0xf4,0xf5,0xf6};
    if (k.vk >= VK_BROWSER_BACK && k.vk <= VK_LAUNCH_APP2) return consumer[k.vk-VK_BROWSER_BACK];
    if (k.vk == VK_SNAPSHOT) return 0x46;
    if (k.vk == VK_PAUSE) return 0x48;
    if (k.vk == VK_NUMLOCK) return 0x53;
    if (!k.scan || k.scan > 255) return 0;
    const auto it = std::find(std::begin(scans),std::end(scans),k.scan | (k.ext ? 256 : 0));
    return it == std::end(scans) ? 0 : unsigned(it-scans);
}

HCURSOR bitmapCursor(const QJsonObject &shape)
{
    const int w = shape["width"].toInt(), h = shape["height"].toInt();
    const int x = shape["hotX"].toInt(), y = shape["hotY"].toInt();
    if (w <= 0 || h <= 0 || w > 256 || h > 256 || x < 0 || x >= w || y < 0 || y >= h) return nullptr;
    auto bytes = QByteArray::fromBase64(shape["rgba"].toString().toLatin1());
    if (bytes.size() != w*h*4) return nullptr;
    QImage image(reinterpret_cast<const uchar *>(bytes.constData()),w,h,w*4,QImage::Format_RGBA8888);
    auto bgra = image.convertToFormat(QImage::Format_ARGB32_Premultiplied);
    BITMAPINFO info{};
    info.bmiHeader = {sizeof(BITMAPINFOHEADER),w,-h,1,32,BI_RGB};
    void *pixels{};
    HBITMAP color = CreateDIBSection(nullptr,&info,DIB_RGB_COLORS,&pixels,nullptr,0);
    QByteArray maskBits(((w+15)/16)*2*h, 0);
    HBITMAP mask = CreateBitmap(w,h,1,1,maskBits.constData());
    HCURSOR cursor{};
    if (pixels && mask) {
        memcpy(pixels,bgra.constBits(),size_t(w*h*4));
        ICONINFO icon{FALSE,DWORD(x),DWORD(y),mask,color};
        cursor = CreateIconIndirect(&icon);
    }
    if (mask) DeleteObject(mask);
    if (color) DeleteObject(color);
    return cursor;
}
}

thread_local RemoteViewerWin *RemoteViewerWin::owner = nullptr;
thread_local HHOOK RemoteViewerWin::hook_ = nullptr;
thread_local unsigned RemoteViewerWin::viewers_ = 0;

RemoteViewerWin::RemoteViewerWin(QQuickWindow *w, QQuickItem *canvas)
    : hwnd_(QGuiApplication::platformName() == "windows" ? reinterpret_cast<HWND>(w->winId()) : nullptr),
      window_(w), canvas_(canvas)
{
    if (hwnd_) {
        ++viewers_;
        installHook();
    }
    lockSync_.setSingleShot(true);
    saveBounds_.setSingleShot(true);
    saveBounds_.setTimerType(Qt::PreciseTimer);
    saveBounds_.setInterval(500);
    QObject::connect(&saveBounds_, &QTimer::timeout, &saveBounds_, [this] { saveWindowBounds(); });
    QObject::connect(&lockSync_, &QTimer::timeout, &lockSync_, [this] {
        // USER may not have dequeued the key message on the first GUI turn.
        if (lockSync_.interval() == 0) lockSync_.start(16);
        syncLocks();
    });
    QCoreApplication::instance()->installNativeEventFilter(this);
}

RemoteViewerWin::~RemoteViewerWin()
{
    setCapture(false);
    if (hwnd_ && --viewers_ == 0) uninstallHook();
    QCoreApplication::instance()->removeNativeEventFilter(this);
    if (canvasCursor_ && GetCursor() == effectiveCursor()) setCanvasCursor(false);
    if (owned_) retiredCursors_.append(owned_);
    if (retiredCursors_.contains(GetCursor())) SetCursor(LoadCursorW(nullptr, IDC_ARROW));
    reapRetiredCursors();
}

bool RemoteViewerWin::foreground() const
{
    return IsWindowVisible(hwnd_) && !IsIconic(hwnd_) && GetForegroundWindow() == hwnd_;
}

QSettings RemoteViewerWin::viewerSettings()
{
    return QSettings(QSettings::IniFormat, QSettings::UserScope, "LandRemote", "LandRemoteQt");
}

QRect RemoteViewerWin::initialWindowBounds(QRect workAreaPx, QSize remotePx, QSize minimumLogical,
                                          qreal titleHeightLogical, qreal dpr, QRect savedPx)
{
    using namespace landremote::render;
    const auto pixels = [](QRect r) { return Rect{r.x(), r.y(), r.width(), r.height()}; };
    std::optional<Rect> saved;
    if (savedPx.isValid()) saved = pixels(savedPx);
    // Frameless::attach gives the whole normal window to the client. Only
    // the QML title bar occupies space outside the canvas.
    const auto r = ComputeInitialWindowRect(pixels(workAreaPx), remotePx.width(), remotePx.height(),
                                            qRound(titleHeightLogical * dpr), 0, 0, 0, saved,
                                            qRound(minimumLogical.width() * dpr),
                                            qRound(minimumLogical.height() * dpr));
    return {r.x, r.y, r.width, r.height};
}

int RemoteViewerWin::selectWorkArea(const QVector<QRect> &areas, QRect saved,
                                    int workbench, int current, int primary)
{
    if (!saved.isValid()) {
        for (int i : {workbench, current, primary})
            if (i >= 0 && i < areas.size() && areas[i].isValid()) return i;
        return -1;
    }
    // MonitorFromRect includes taskbars. Rank only usable work areas. Use
    // signed 64-bit edges for monitors that no longer exist in this topology.
    int best = -1;
    qint64 largest = 0;
    double nearest = std::numeric_limits<double>::infinity();
    for (int i = 0; i < areas.size(); ++i) {
        const QRect r = areas[i];
        if (!r.isValid()) continue;
        const auto dx = qint64(qMin(r.right(), saved.right())) + 1 - qMax(r.left(), saved.left());
        const auto dy = qint64(qMin(r.bottom(), saved.bottom())) + 1 - qMax(r.top(), saved.top());
        const auto overlap = dx > 0 && dy > 0 ? dx * dy : 0;
        const auto distance = (dx < 0 ? double(dx) * dx : 0) + (dy < 0 ? double(dy) * dy : 0);
        if (overlap > largest || (!largest && distance < nearest)) {
            largest = overlap;
            nearest = distance;
            best = i;
        }
    }
    return best;
}

bool RemoteViewerWin::placeWindow(QRect saved, QSize videoPx, HWND workbench)
{
    WorkAreas areas;
    if (!EnumDisplayMonitors(nullptr, nullptr, WorkAreas::collect, reinterpret_cast<LPARAM>(&areas))) return false;
    const int index = selectWorkArea(areas.rects, saved, areas.index(workbench), areas.index(hwnd_), areas.primary);
    if (index < 0) return false;
    const auto work = areas.rects[index];
    const auto *title = window_->findChild<QQuickItem *>("viewerTitleBar");
    const auto place = [&](qreal dpr) {
        // Qt also enforces its own minimum during SetWindowPos.
        const QSize minimum{qMin(400, int(work.width() / dpr)), qMin(300, int(work.height() / dpr))};
        window_->setMinimumSize(minimum);
        auto bounds = initialWindowBounds(work, videoPx, {400, 300}, title ? title->height() : 0, dpr, saved);
        const QRect prior = physicalWindowBounds(hwnd_);
        if (!videoPx.isEmpty()) {
            // Extreme aspect ratios may otherwise grow past the provisional
            // 80% margin in an attempt to satisfy both minima.
            bounds.setSize(bounds.size().boundedTo(prior.size()));
            bounds.moveCenter(prior.center());
        }
        return bounds.isValid() && (bounds == prior || SetWindowPos(hwnd_, nullptr, bounds.x(), bounds.y(),
                                              bounds.width(), bounds.height(), SWP_NOZORDER | SWP_NOACTIVATE));
    };
    auto dpr = window_->effectiveDevicePixelRatio();
    const auto currentDpi = GetDpiForWindow(hwnd_);
    UINT dpiX = 0, dpiY = 0;
    if (currentDpi && SUCCEEDED(GetDpiForMonitor(areas.monitors[index], MDT_EFFECTIVE_DPI, &dpiX, &dpiY)) && dpiX)
        dpr *= qreal(dpiX) / currentDpi;
    if (!place(dpr)) return false;
    // A cross-monitor WM_DPICHANGED can replace the requested restore rect.
    return currentDpi == GetDpiForWindow(hwnd_) || place(window_->effectiveDevicePixelRatio());
}

bool RemoteViewerWin::restoreWindowBounds(HWND workbench, std::optional<QRect> savedPx)
{
    if (!hwnd_) return window_->geometry().isValid();
    // Only the legacy path (no negotiated preferences) consults the INI.
    const QRect saved = savedPx ? *savedPx : viewerSettings().value(windowBoundsKey).toRect();
    if (!placeWindow(saved, {}, workbench)) return false;
    const auto normal = physicalWindowBounds(hwnd_);
    provisionalBoundsPx_ = saved.isValid() ? QRect{} : normal;
    return normal.isValid();
}

bool RemoteViewerWin::normalWindow() const
{
    return hwnd_ && window_->visibility() == QWindow::Windowed && window_->windowState() == Qt::WindowNoState &&
           !IsZoomed(hwnd_) && !IsIconic(hwnd_);
}

QRect RemoteViewerWin::normalWindowBounds() const
{
    return normalWindow() ? physicalWindowBounds(hwnd_) : QRect{};
}

void RemoteViewerWin::tightenWindowBounds(QSize videoPx)
{
    if (videoPx.isEmpty()) return;
    // First trusted frame only. Never replace saved bounds, a user move/resize,
    // or a transition to maximized, fullscreen or minimized.
    const auto provisional = std::exchange(provisionalBoundsPx_, QRect{});
    if (provisional.isEmpty() || !normalWindow() || physicalWindowBounds(hwnd_) != provisional) return;
    placeWindow({}, videoPx);
}

void RemoteViewerWin::clampWindowBounds()
{
    // Do not fight USER32's move loop while crossing a DPI boundary.
    if (dragStartPx_.isValid()) {
        clampAfterDrag_ = true;
        return;
    }
    const auto current = normalWindowBounds();
    if (current.isValid()) placeWindow(current, {});
}

void RemoteViewerWin::setRememberBounds(bool remember)
{
    rememberBounds_ = remember;
    if (!remember) {
        saveBounds_.stop();
        pendingBoundsPx_ = {};
    }
}

void RemoteViewerWin::saveWindowBounds()
{
    saveBounds_.stop();
    // A fullscreen or minimized close may still have a pending *normal*
    // rectangle from a completed drag. Never sample the transient geometry.
    const auto bounds = std::exchange(pendingBoundsPx_, QRect{});
    if (!rememberBounds_ || !bounds.isValid()) return;
    if (boundsChanged) boundsChanged(bounds);
    else viewerSettings().setValue(windowBoundsKey, bounds);
}

QJsonObject RemoteViewerWin::monitor() const
{
    if (!hwnd_) return {};
    MONITORINFOEXW info{};
    info.cbSize = sizeof(info);
    HMONITOR monitor = MonitorFromWindow(hwnd_, MONITOR_DEFAULTTONEAREST);
    if (!GetMonitorInfoW(monitor,&info)) return {};
    DEVMODEW mode{};
    mode.dmSize = sizeof(mode);
    if (!EnumDisplaySettingsExW(info.szDevice,ENUM_CURRENT_SETTINGS,&mode,0)) return {};
    QJsonObject metrics{{"controllerWidth",int(mode.dmPelsWidth)},{"controllerHeight",int(mode.dmPelsHeight)}};
    if (mode.dmDisplayFrequency > 1)
        metrics["controllerRefreshHz"] = int(mode.dmDisplayFrequency);
    UINT x=0,y=0;
    if (SUCCEEDED(GetDpiForMonitor(monitor,MDT_EFFECTIVE_DPI,&x,&y)) && x > 0)
        metrics["controllerDpiPercent"] = MulDiv(x,100,96);
    return metrics;
}

void RemoteViewerWin::installHook()
{
    if (!hook_) hook_ = SetWindowsHookExW(WH_KEYBOARD_LL,keyboardProc,GetModuleHandleW(nullptr),0);
}

void RemoteViewerWin::uninstallHook()
{
    if (hook_) UnhookWindowsHookEx(hook_);
    hook_ = nullptr;
}

void RemoteViewerWin::rescanKeys()
{
    route_.rescan([](UINT vk) { return (GetAsyncKeyState(vk) & 0x8000) != 0; },
                  [this](PhysicalKey k) { key(usage(k),false,locks_); });
}

void RemoteViewerWin::refreshHook()
{
    if (!hwnd_) return;
    uninstallHook();
    installHook();
    if (!owner) return;
    if (hook_) owner->rescanKeys();
    else owner->setCapture(false);
}

void RemoteViewerWin::setCapture(bool enable)
{
    enable = enable && foreground();
    if (captureActive_ == enable) return;
    if (!enable) {
        captureActive_ = false;
        owner = nullptr;
        lockSync_.stop();
        ImmAssociateContext(hwnd_,ime_);
        route_.releaseAndReset([this](PhysicalKey k) { key(usage(k),false,locks_); });
        return;
    }
    installHook();
    if (!hook_) return;
    if (owner) owner->setCapture(false);
    captureActive_ = true;
    owner = this;
    route_.reset();
    ime_ = ImmAssociateContext(hwnd_,nullptr);
    rescanKeys();
    locks_ = -1;
    syncLocks();
}

void RemoteViewerWin::syncLocks()
{
    if (!captureActive_ || !foreground()) return;
    int mask = (GetKeyState(VK_CAPITAL)&1) | ((GetKeyState(VK_NUMLOCK)&1)<<1) | ((GetKeyState(VK_SCROLL)&1)<<2);
    if (mask != locks_) { locks_ = mask; key(0,false,mask); }
}

LRESULT CALLBACK RemoteViewerWin::keyboardProc(int code, WPARAM msg, LPARAM data)
{
    auto *w = owner;
    if (code == HC_ACTION && w && w->captureActive_ && w->foreground()) {
        auto &e = *reinterpret_cast<KBDLLHOOKSTRUCT *>(data);
        PhysicalKey k{UINT(e.vkCode),UINT(e.scanCode),bool(e.flags & LLKHF_EXTENDED)};
        if (k.vk == VK_CONTROL) k.vk = k.ext ? VK_RCONTROL : VK_LCONTROL;
        if (k.vk == VK_MENU) k.vk = k.ext ? VK_RMENU : VK_LMENU;
        if (k.vk == VK_SHIFT) k.vk = k.scan == 0x36 ? VK_RSHIFT : VK_LSHIFT;
        if (!k.scan) {
            auto scan = MapVirtualKeyW(k.vk,MAPVK_VK_TO_VSC_EX);
            k.scan = scan & 255;
            k.ext |= (scan >> 8) == 0xe0;
        }
        w->syncLocks();
        const bool down = msg == WM_KEYDOWN || msg == WM_SYSKEYDOWN;
        if (!down && w->panAction && !(e.flags & (LLKHF_INJECTED | LLKHF_LOWER_IL_INJECTED))) {
            const auto pan = panShortcut(k.vk);
            if (pan != Shortcut::none) w->panAction(pan, false);
            if (k.vk == VK_LCONTROL || k.vk == VK_RCONTROL || k.vk == VK_LMENU || k.vk == VK_RMENU)
                w->panAction(Shortcut::none, false);
        }
        if (w->route_.route(true,e.flags,k,down,
            [w](PhysicalKey p,bool down){ w->key(usage(p),down,w->locks_); },
            [w](Shortcut cmd) {
                if (cmd >= Shortcut::panLeft) w->panAction(cmd, true);
                else w->shortcutAction(cmd);
            }, usage(k) != 0, w->audioAvailable, /*bitrateHotkeys=*/false, bool(w->panAction))) return 1;
        if (lockKey(k.vk) && (!w->lockSync_.isActive() || w->lockSync_.interval() != 0))
            w->lockSync_.start(0);
    }
    return CallNextHookEx(nullptr,code,msg,data);
}

HCURSOR RemoteViewerWin::effectiveCursor() const
{
    if (cursor_) return cursor_;
    if (localCursorOverlay_ && cursorInVideo_) return LoadCursorW(nullptr, IDC_ARROW);
    return nullptr;
}

bool RemoteViewerWin::insideCanvas(POINT point) const
{
    if (!ScreenToClient(hwnd_, &point)) return false;
    if (!canvas_) {
        RECT client{};
        return GetClientRect(hwnd_, &client) && PtInRect(&client, point);
    }
    if (hitClientPixel) return hitClientPixel({double(point.x), double(point.y)});
    const auto scene = QPointF(point.x, point.y) / window_->devicePixelRatio();
    return canvas_->contains(canvas_->mapFromScene(scene));
}

void RemoteViewerWin::setCanvasCursor(bool enable)
{
    if (!canvasCursor_ && !enable) return;
    canvasCursor_ = enable;
    refreshCanvasCursor();
}

bool RemoteViewerWin::refreshCanvasCursor()
{
    POINT p{};
    if (!hwnd_ || !GetCursorPos(&p) || !Frameless::allowsClientCursor(hwnd_, p))
        return false;
    const auto desired = canvasCursor_ && insideCanvas(p) ? effectiveCursor() : LoadCursorW(nullptr, IDC_ARROW);
    if (GetCursor() != desired) SetCursor(desired);
    reapRetiredCursors();
    return true;
}

void RemoteViewerWin::reapRetiredCursors()
{
    retiredCursors_.removeIf([](HCURSOR cursor) {
        if (GetCursor() == cursor) return false;
        return DestroyCursor(cursor) != FALSE;
    });
}

void RemoteViewerWin::setLocalCursorOverlay(bool enabled)
{
    if (localCursorOverlay_ == enabled) return;
    localCursorOverlay_ = enabled;
    if (canvasCursor_) refreshCanvasCursor();
}

bool RemoteViewerWin::nativeEventFilter(const QByteArray &, void *message, qintptr *result)
{
    const auto *msg = static_cast<MSG *>(message);
    if (!hwnd_ || msg->hwnd != hwnd_) return false;
    if (msg->message == WM_ENTERSIZEMOVE) {
        cancelTightening();
        dragStartPx_ = physicalWindowBounds(hwnd_);
    } else if (msg->message == WM_EXITSIZEMOVE) {
        const auto start = std::exchange(dragStartPx_, QRect{});
        if (std::exchange(clampAfterDrag_, false)) clampWindowBounds();
        if (rememberBounds_ && normalWindow()) {
            const auto bounds = physicalWindowBounds(hwnd_);
            if (start.isValid() && bounds.isValid() && bounds != start) {
                pendingBoundsPx_ = bounds;
                saveBounds_.start();
            }
        }
    }
    if (msg->message == WM_ACTIVATE) {
        if (LOWORD(msg->wParam) == WA_INACTIVE) setCapture(false);
        else refreshHook();
    }
    if (msg->message == WM_SYSCOMMAND && (msg->wParam & 0xfff0) == SC_KEYMENU && captureActive_ && foreground()) {
        *result = 0;
        return true;
    }
    if (msg->message == WM_SETCURSOR && LOWORD(msg->lParam) == HTCLIENT && canvasCursor_ &&
        refreshCanvasCursor()) {
        *result = TRUE;
        return true;
    }
    return false;
}

void RemoteViewerWin::updateCursor(const QJsonObject &shape)
{
    cursorInVideo_ = shape["inVideo"].toBool();
    const auto old = owned_;
    owned_ = cursor_ = nullptr;
    if (shape["visible"].toBool()) {
        constexpr int ids[] = {0,32512,32513,32514,32515,32516,32642,32643,32644,32645,32646,
                               32648,32649,32650,32651,32671,32672};
        int id = shape["system"].toInt();
        if (id > 0 && id < int(std::size(ids))) cursor_ = LoadCursorW(nullptr,MAKEINTRESOURCEW(ids[id]));
        else cursor_ = owned_ = bitmapCursor(shape);
        if (!cursor_) cursor_ = LoadCursorW(nullptr,IDC_ARROW);
    }
    // Outside the canvas a shape update must not displace a still-selected bitmap.
    if (old) retiredCursors_.append(old);
    if (!canvasCursor_ || !refreshCanvasCursor()) reapRetiredCursors();
}
