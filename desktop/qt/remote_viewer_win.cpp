#include "remote_viewer_win.h"
#include "frameless_win.h"
#include <landremote/render/viewport_geometry.h>
#include <QCoreApplication>
#include <QImage>
#include <QGuiApplication>
#include <QQuickItem>
#include <QScreen>
#include <QTimer>
#include <QtMath>
#include <shellscalingapi.h>
#include <algorithm>
#include <atomic>
#include <limits>
#include <utility>

namespace {
constexpr auto windowBoundsKey = "viewer/windowBoundsPx";

RECT virtualDesktop()
{
    const int x = GetSystemMetrics(SM_XVIRTUALSCREEN), y = GetSystemMetrics(SM_YVIRTUALSCREEN);
    return {x, y, x + GetSystemMetrics(SM_CXVIRTUALSCREEN), y + GetSystemMetrics(SM_CYVIRTUALSCREEN)};
}

// Raw Input has one registration per process and usage. Do not replace
// another consumer or remove one that took over after us.
constexpr DWORD mouseFlags = RIDEV_INPUTSINK | RIDEV_DEVNOTIFY;
bool mouseRegistrationMatches(HWND hwnd)
{
    RAWINPUTDEVICE devices[64]{};
    UINT size = UINT(std::size(devices));
    const auto count = GetRegisteredRawInputDevices(devices, &size, sizeof(RAWINPUTDEVICE));
    if (count > std::size(devices)) return false;
    for (UINT i = 0; i < count; ++i) {
        const auto &d = devices[i];
        if (d.usUsagePage == 1 && (d.usUsage == 2 || d.usUsage == 0))
            return hwnd && d.usUsage == 2 && d.hwndTarget == hwnd && d.dwFlags == mouseFlags;
    }
    return !hwnd;
}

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

// Only this worker writes the desktop clip. A blocked GUI, stalled pipe
// or lost foreground must never leave the user confined to the viewer.
struct RemoteViewerWin::MouseLock {
    HWND hwnd{};
    RECT rect{};
    HANDLE stop = CreateEventW(nullptr, TRUE, FALSE, nullptr);
    HANDLE ready = CreateEventW(nullptr, TRUE, FALSE, nullptr);
    HANDLE worker{};
    std::atomic<ULONGLONG> pulse{};
    std::atomic<bool> active{false};
    inline static std::atomic<bool> clipFault{false};
    bool registered = false;

    bool start(HWND target, RECT bounds)
    {
        if (!stop || !ready || clipFault || !mouseRegistrationMatches(nullptr)) return false;
        hwnd = target;
        rect = bounds;
        RAWINPUTDEVICE mouse{1, 2, mouseFlags, hwnd};
        registered = RegisterRawInputDevices(&mouse, 1, sizeof(mouse));
        if (!registered) return false;
        pulse = GetTickCount64();
        worker = CreateThread(nullptr, 0, watch, this, 0, nullptr);
        return worker && WaitForSingleObject(ready, 250) == WAIT_OBJECT_0 && active;
    }

    ~MouseLock()
    {
        if (worker) {
            SetEvent(stop);
            WaitForSingleObject(worker, INFINITE);
            CloseHandle(worker);
        }
        if (registered && mouseRegistrationMatches(hwnd)) {
            RAWINPUTDEVICE remove{1, 2, RIDEV_REMOVE, nullptr};
            RegisterRawInputDevices(&remove, 1, sizeof(remove));
        }
        if (ready) CloseHandle(ready);
        if (stop) CloseHandle(stop);
    }

    bool current() const
    {
        const auto last = pulse.load();
        return GetTickCount64() - last < 75 && GetForegroundWindow() == hwnd
            && IsWindowVisible(hwnd) && !IsIconic(hwnd);
    }

    static DWORD WINAPI watch(void *context)
    {
        auto &self = *static_cast<MouseLock *>(context);
        // Both exits still work if Windows drops the low-level hook.
        constexpr UINT mods = MOD_NOREPEAT | MOD_CONTROL | MOD_ALT;
        const bool toggle = RegisterHotKey(nullptr, 1, mods, 'G');
        const bool emergency = RegisterHotKey(nullptr, 2, mods | MOD_SHIFT, VK_ESCAPE);
        if (toggle && emergency) {
            const auto desktop = virtualDesktop();
            RECT actual{};
            if (self.current() && GetClipCursor(&actual) && EqualRect(&actual, &desktop)
                && ClipCursor(&self.rect)) {
                self.active = GetClipCursor(&actual) && EqualRect(&actual, &self.rect);
                SetEvent(self.ready);
                while (self.active && self.current() && GetClipCursor(&actual) && EqualRect(&actual, &self.rect)) {
                    if (MsgWaitForMultipleObjects(1, &self.stop, FALSE, 10, QS_HOTKEY) != WAIT_TIMEOUT)
                        break;
                }
                self.active = false;
                self.unclip();
            }
        }
        if (toggle) UnregisterHotKey(nullptr, 1);
        if (emergency) UnregisterHotKey(nullptr, 2);
        SetEvent(self.ready);
        return 0;
    }

    void unclip() const
    {
        RECT actual{};
        const auto desktop = virtualDesktop();
        for (int i = 0; i < 3; ++i) {
            if (i) Sleep(10);
            if (!GetClipCursor(&actual)) continue;
            if (!EqualRect(&actual, &rect)) return; // somebody else changed it
            if (ClipCursor(nullptr) && GetClipCursor(&actual)
                && (!EqualRect(&actual, &rect) || EqualRect(&actual, &desktop))) return;
        }
        clipFault = true;
        qCritical("Unable to verify viewer cursor release. Further clipping disabled.");
    }
};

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
    mouseHeartbeat_.setTimerType(Qt::PreciseTimer);
    mouseHeartbeat_.setInterval(25);
    QObject::connect(&mouseHeartbeat_, &QTimer::timeout, &mouseHeartbeat_, [this] {
        if (!mouseLock_) return;
        if (!mouseLock_->active || !mouseLock_->current() || GetFocus() != hwnd_) loseCapture();
        else mouseLock_->pulse = GetTickCount64();
    });
    motionTimer_.setTimerType(Qt::PreciseTimer);
    motionTimer_.setInterval(1);
    motionTimer_.setSingleShot(true);
    QObject::connect(&motionTimer_, &QTimer::timeout, &motionTimer_, [this] { flushMotion(); });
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
    route_.rescan([this](UINT vk) {
                      const bool down = (GetAsyncKeyState(vk) & 0x8000) != 0;
                      gameShortcuts_.rescan(vk, down);
                      return down;
                  },
                  [this](PhysicalKey k) { key(usage(k),false,locks_); });
}

void RemoteViewerWin::releasePressedKeys()
{
    route_.releaseAndReset([this](PhysicalKey k) { key(usage(k),false,locks_); });
    // Ignore repeats and ups for the previous mode's still-held keys.
    route_.rescan([this](UINT vk) { return gameShortcuts_.held(vk); }, [](PhysicalKey){});
}

void RemoteViewerWin::loseCapture()
{
    if (!captureActive_) return;
    setCapture(false);
    if (captureLost) captureLost();
}

bool RemoteViewerWin::clientClip(RECT &rect) const
{
    RECT client{};
    POINT origin{};
    if (!GetClientRect(hwnd_, &client) || !ClientToScreen(hwnd_, &origin)) return false;
    QRect bounds(0, 0, client.right, client.bottom);
    if (window_->visibility() == QWindow::Windowed) {
        const QSize border = Frameless::resizeBorder(GetDpiForWindow(hwnd_));
        bounds.adjust(border.width(), border.height(), -border.width(), -border.height());
    }
    if (canvas_) {
        const auto scene = canvas_->mapRectToScene(canvas_->boundingRect());
        const auto dpr = window_->devicePixelRatio();
        const int x = qCeil(scene.left() * dpr), y = qCeil(scene.top() * dpr);
        bounds &= QRect(x, y, qFloor(scene.right() * dpr) - x, qFloor(scene.bottom() * dpr) - y);
    }
    if (bounds.isEmpty()) return false;
    bounds.translate(origin.x, origin.y);
    const RECT visible{bounds.left(), bounds.top(), bounds.right() + 1, bounds.bottom() + 1};
    const auto desktop = virtualDesktop();
    return IntersectRect(&rect, &desktop, &visible);
}

bool RemoteViewerWin::setRelativeMouse(bool enable)
{
    if (enable == relativeMouseActive()) return true;
    if (!enable) {
        mouseHeartbeat_.stop();
        motionTimer_.stop();
        lastMotion_.invalidate();
        pendingDx_ = pendingDy_ = 0;
        mouseLock_.reset();
        mouseDevice_ = nullptr;
        mouseButtons_ = 0;
        if (!refreshCanvasCursor() && !GetCursor()) SetCursor(LoadCursorW(nullptr, IDC_ARROW));
        releasePressedKeys();
        return true;
    }
    RECT bounds{};
    if (!captureActive_ || owner != this || !foreground() || GetFocus() != hwnd_
        || !relativeDelta || !clientClip(bounds)) return false;
    releasePressedKeys();
    auto lock = std::make_unique<MouseLock>();
    if (!lock->start(hwnd_, bounds) || !foreground() || GetFocus() != hwnd_) return false;
    mouseLock_ = std::move(lock);
    SetCursor(nullptr);
    mouseHeartbeat_.start();
    return true;
}

void RemoteViewerWin::flushMotion()
{
    motionTimer_.stop();
    const int dx = std::exchange(pendingDx_, 0), dy = std::exchange(pendingDy_, 0);
    if (!dx && !dy) return;
    if (!mouseLock_ || !mouseLock_->active || !mouseLock_->current() || GetFocus() != hwnd_) {
        loseCapture();
        return;
    }
    lastMotion_.start();
    relativeDelta(dx, dy, mouseButtons_, 0, 0);
}

void RemoteViewerWin::readRawMouse(const MSG &msg)
{
    // Read exactly this sample, never ahead of queued keyboard edges.
    RAWINPUT data{};
    UINT size = sizeof(data);
    const UINT n = GetRawInputData(reinterpret_cast<HRAWINPUT>(msg.lParam), RID_INPUT,
                                   &data, &size, sizeof(RAWINPUTHEADER));
    const auto &h = data.header;
    const auto &m = data.data.mouse;
    const auto flags = m.usButtonFlags;
    const int wheel = static_cast<SHORT>(m.usButtonData);
    // MOUSE_MOVE_RELATIVE is zero. Reject absolute, virtual desktop and
    // changed attributes instead of interpreting screen positions as counts.
    if (n != sizeof(RAWINPUTHEADER) + sizeof(RAWMOUSE) || h.dwSize != n || h.dwType != RIM_TYPEMOUSE
        || h.wParam != RIM_INPUT || !h.hDevice || (mouseDevice_ && mouseDevice_ != h.hDevice)
        || (m.usFlags & ~MOUSE_MOVE_NOCOALESCE) != MOUSE_MOVE_RELATIVE || (flags & ~0xfff)
        || m.lLastX < -32767 || m.lLastX > 32767 || m.lLastY < -32767 || m.lLastY > 32767
        || ((flags & (RI_MOUSE_WHEEL | RI_MOUSE_HWHEEL)) && (!wheel || wheel < -1200 || wheel > 1200))) {
        loseCapture();
        return;
    }
    mouseDevice_ = h.hDevice;
    // Add counts in a single bounded slot, capped at 1 kHz between
    // discrete edges. Never replace relative movement with the last sample.
    pendingDx_ += m.lLastX;
    pendingDy_ += m.lLastY;
    if (qAbs(pendingDx_) > 32767 || qAbs(pendingDy_) > 32767) {
        loseCapture();
        return;
    }
    if (flags || !lastMotion_.isValid() || lastMotion_.nsecsElapsed() >= 1000000) {
        flushMotion();
        if (!mouseLock_) return;
    } else if ((pendingDx_ || pendingDy_) && !motionTimer_.isActive()) {
        motionTimer_.start();
    }
    // Preserve down and up in the same report, even for a stationary mouse.
    for (int i = 0; i < 10; ++i) {
        if (!(flags & (1 << i))) continue;
        const int bit = 1 << (i / 2);
        mouseButtons_ = (i % 2) ? mouseButtons_ & ~bit : mouseButtons_ | bit;
        relativeDelta(0, 0, mouseButtons_, 0, 0);
        if (!mouseLock_) return;
    }
    const int wx = (flags & RI_MOUSE_HWHEEL) ? wheel : 0;
    const int wy = (flags & RI_MOUSE_WHEEL) ? wheel : 0;
    if (wx || wy) relativeDelta(0, 0, mouseButtons_, wx, wy);
}

void RemoteViewerWin::refreshHook()
{
    if (!hwnd_) return;
    uninstallHook();
    installHook();
    if (!owner) return;
    if (hook_) owner->rescanKeys();
    else owner->loseCapture();
}

void RemoteViewerWin::setCapture(bool enable)
{
    enable = enable && foreground();
    if (captureActive_ == enable) return;
    if (!enable) {
        captureActive_ = false;
        owner = nullptr;
        setRelativeMouse(false);
        lockSync_.stop();
        ImmAssociateContext(hwnd_,ime_);
        route_.releaseAndReset([this](PhysicalKey k) { key(usage(k),false,locks_); });
        return;
    }
    installHook();
    if (!hook_) return;
    if (owner) owner->loseCapture();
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
    if (mask != locks_) {
        flushMotion();
        if (captureActive_) { locks_ = mask; key(0,false,mask); }
    }
}

LRESULT CALLBACK RemoteViewerWin::keyboardProc(int code, WPARAM msg, LPARAM data)
{
    auto *w = owner;
    if (code == HC_ACTION && w && w->mouseLock_ && (!w->mouseLock_->active || !w->mouseLock_->current())) {
        w->loseCapture();
        return CallNextHookEx(nullptr,code,msg,data);
    }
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
        const bool down = msg == WM_KEYDOWN || msg == WM_SYSKEYDOWN;
        const bool locked = w->relativeMouseActive();
        switch (w->gameShortcuts_.handle(k.vk, down, e.flags, locked)) {
        case viewer::GameAction::Toggle:
            if (!locked) w->releasePressedKeys();
            if (w->toggleRelative) w->toggleRelative();
            if (locked && w->relativeMouseActive()) w->loseCapture();
            return 1;
        case viewer::GameAction::Release:
            w->loseCapture();
            return 1;
        case viewer::GameAction::System:
            w->loseCapture();
            return CallNextHookEx(nullptr,code,msg,data);
        case viewer::GameAction::Consume: return 1;
        case viewer::GameAction::None: break;
        }
        if (locked) {
            w->flushMotion();
            if (!w->captureActive_) return CallNextHookEx(nullptr,code,msg,data);
        }
        w->syncLocks();
        if (!down && w->panAction && !(e.flags & (LLKHF_INJECTED | LLKHF_LOWER_IL_INJECTED))) {
            const auto pan = panShortcut(k.vk);
            if (pan != Shortcut::none) w->panAction(pan, false);
            if (k.vk == VK_LCONTROL || k.vk == VK_RCONTROL || k.vk == VK_LMENU || k.vk == VK_RMENU)
                w->panAction(Shortcut::none, false);
        }
        const bool consumed = w->route_.route(true,e.flags,k,down,
            [w](PhysicalKey p,bool down){ w->key(usage(p),down,w->locks_); },
            [w](Shortcut cmd) {
                if (cmd == Shortcut::sas && w->relativeMouseActive()) w->loseCapture();
                if (cmd >= Shortcut::panLeft) w->panAction(cmd, true);
                else w->shortcutAction(cmd);
            }, usage(k) != 0, w->audioAvailable, /*bitrateHotkeys=*/false, bool(w->panAction));
        // USER must see Alt for local task switching. The viewer filters
        // the resulting menu activation while capture is active.
        if (consumed && !(locked && (k.vk == VK_LMENU || k.vk == VK_RMENU))) return 1;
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
    if (mouseLock_) {
        SetCursor(nullptr);
        reapRetiredCursors();
        return true;
    }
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
    if (msg->message == WM_KILLFOCUS || msg->message == WM_CLOSE || msg->message == WM_DESTROY
        || (msg->message == WM_ACTIVATE && LOWORD(msg->wParam) == WA_INACTIVE)
        || (msg->message == WM_SIZE && msg->wParam == SIZE_MINIMIZED)
        || (msg->message == WM_SHOWWINDOW && !msg->wParam)) loseCapture();
    if (mouseLock_) {
        if (!mouseLock_->active || !mouseLock_->current() || GetFocus() != hwnd_
            || msg->message == WM_ENTERSIZEMOVE || msg->message == WM_DPICHANGED
            || msg->message == WM_DISPLAYCHANGE || msg->message == WM_CANCELMODE
            || msg->message == WM_INPUT_DEVICE_CHANGE || msg->message == WM_MOVE || msg->message == WM_SIZE) {
            loseCapture();
        } else if (msg->message == WM_INPUT) {
            // RIDEV_INPUTSINK notifications never grant background input.
            if (GET_RAWINPUT_CODE_WPARAM(msg->wParam) == RIM_INPUT) readRawMouse(*msg);
            else loseCapture();
            *result = DefWindowProcW(hwnd_, msg->message, msg->wParam, msg->lParam);
            return true;
        } else if (msg->message == WM_SETCURSOR) {
            SetCursor(nullptr);
            *result = TRUE;
            return true;
        } else if (msg->message >= WM_MOUSEFIRST && msg->message <= WM_MOUSELAST) {
            // Suppress duplicate Qt pointer events just for this viewer.
            *result = 0;
            return true;
        }
    }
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
    if (msg->message == WM_ACTIVATE && LOWORD(msg->wParam) != WA_INACTIVE) refreshHook();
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
