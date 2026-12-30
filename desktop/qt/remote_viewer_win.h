#pragma once
#include "viewer_shortcuts.h"
#include <QAbstractNativeEventFilter>
#include <QElapsedTimer>
#include <QJsonObject>
#include <QPointer>
#include <QQuickWindow>
#include <QVector>
#include <QSettings>
#include <QTimer>
#include <functional>
#include <memory>
#include <optional>
#include <imm.h>

class RemoteViewerWin final : public QAbstractNativeEventFilter {
public:
    explicit RemoteViewerWin(QQuickWindow *window, QQuickItem *canvas = nullptr);
    ~RemoteViewerWin();
    void setShortcuts(const ShortcutMap &map) { route_.bindings = map; }
    void setCapture(bool enable);
    void releasePressedKeys();
    bool setRelativeMouse(bool enable);
    bool relativeMouseActive() const { return mouseLock_ != nullptr; }
    void refreshHook();
    void setCanvasCursor(bool enable);
    void setLocalCursorOverlay(bool enabled);
    void updateCursor(const QJsonObject &shape);
    static QSettings viewerSettings();
    static QRect initialWindowBounds(QRect workAreaPx, QSize remotePx, QSize minimumLogical,
                                     qreal titleHeightLogical, qreal dpr, QRect savedPx = {});
    static int selectWorkArea(const QVector<QRect> &areasPx, QRect savedPx,
                              int workbench, int current, int primary);
    bool restoreWindowBounds(HWND workbench, std::optional<QRect> savedPx);
    QRect normalWindowBounds() const;
    void tightenWindowBounds(QSize videoPx);
    void clampWindowBounds();
    void cancelTightening() { provisionalBoundsPx_ = {}; }
    void setRememberBounds(bool remember);
    void saveWindowBounds();
    std::function<void(QRect)> boundsChanged;
    QJsonObject monitor() const;
    bool foreground() const;
    std::function<void(unsigned,bool,int)> key;
    std::function<void(int dx, int dy, int buttons, int wheelX, int wheelY)> relativeDelta;
    std::function<void()> toggleRelative;
    std::function<void()> captureLost;
    std::function<void(Shortcut)> shortcutAction;
    std::function<void(Shortcut,bool)> panAction;
    std::function<bool(QPointF)> hitClientPixel;
    bool capturing() const { return captureActive_; }
    bool audioAvailable = false;
    void syncLocks();
private:
    bool normalWindow() const;
    bool placeWindow(QRect savedPx, QSize videoPx, HWND workbench = nullptr);
    HCURSOR effectiveCursor() const;
    bool insideCanvas(POINT screenPos) const;
    bool refreshCanvasCursor();
    void reapRetiredCursors();
    bool nativeEventFilter(const QByteArray &, void *, qintptr *) override;
    static LRESULT CALLBACK keyboardProc(int code, WPARAM msg, LPARAM data);
    static void installHook();
    static void uninstallHook();
    void rescanKeys();
    void loseCapture();
    void readRawMouse(const MSG &msg);
    void flushMotion();
    bool clientClip(RECT &rect) const;
    // A low-level callback receives no hook identifier. Share one hook per
    // GUI thread and dispatch only to the viewer with an active capture lease.
    static thread_local HHOOK hook_;
    static thread_local unsigned viewers_;
    static thread_local RemoteViewerWin *owner;
    HWND hwnd_;
    QQuickWindow *window_;
    QPointer<QQuickItem> canvas_;
    QRect provisionalBoundsPx_, dragStartPx_, pendingBoundsPx_;
    QTimer saveBounds_;
    bool rememberBounds_ = true, clampAfterDrag_ = false;
    bool captureActive_ = false;
    HIMC ime_{};
    KeyboardRoute route_;
    viewer::GameShortcuts gameShortcuts_;
    struct MouseLock;
    std::unique_ptr<MouseLock> mouseLock_;
    QTimer mouseHeartbeat_, motionTimer_;
    QElapsedTimer lastMotion_;
    int pendingDx_ = 0, pendingDy_ = 0;
    HANDLE mouseDevice_{};
    int mouseButtons_ = 0;
    HCURSOR cursor_{}, owned_{};
    QVector<HCURSOR> retiredCursors_;
    bool canvasCursor_ = false;
    bool cursorInVideo_ = false;
    bool localCursorOverlay_ = false;
    int locks_ = -1;
    QTimer lockSync_;
};
