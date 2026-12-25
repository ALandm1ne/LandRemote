#include "frameless_win.h"
#include "remote_viewer_win.h"
#include <QGuiApplication>
#include <QQuickWindow>
#include <QTest>
#include <dwmapi.h>

class FramelessTest : public QObject {
    Q_OBJECT

public:
    static void initMain() {
        // CTest defaults to offscreen, where Frameless::attach is a no-op.
        qputenv("QT_QPA_PLATFORM", "windows");
    }

private:
    static void checkDwm(HWND hwnd, DWORD corner, DWORD border) {
        DWORD value = 0;
        if (SUCCEEDED(DwmGetWindowAttribute(hwnd, 33, &value, sizeof(value))))
            QCOMPARE(value, corner);
        if (SUCCEEDED(DwmGetWindowAttribute(hwnd, 34, &value, sizeof(value))))
            QCOMPARE(value, border);
    }

private slots:
    void dpiBorders() {
        for (UINT dpi : {96, 120, 144, 168, 192}) {
            const auto border = Frameless::resizeBorder(dpi);
            const int padding = GetSystemMetricsForDpi(SM_CXPADDEDBORDER, dpi);
            QCOMPARE(border.width(), qMax(MulDiv(4, dpi, 96), GetSystemMetricsForDpi(SM_CXSIZEFRAME, dpi) + padding));
            QCOMPARE(border.height(), qMax(MulDiv(4, dpi, 96), GetSystemMetricsForDpi(SM_CYSIZEFRAME, dpi) + padding));
        }
    }
    void resizeCursorMapping() {
        // Resource identifiers are integer-valued pointers, never strings.
        for (int hit : {HTLEFT, HTRIGHT}) QVERIFY(Frameless::resizeCursorId(hit) == IDC_SIZEWE);
        for (int hit : {HTTOP, HTBOTTOM}) QVERIFY(Frameless::resizeCursorId(hit) == IDC_SIZENS);
        for (int hit : {HTTOPLEFT, HTBOTTOMRIGHT}) QVERIFY(Frameless::resizeCursorId(hit) == IDC_SIZENWSE);
        for (int hit : {HTTOPRIGHT, HTBOTTOMLEFT}) QVERIFY(Frameless::resizeCursorId(hit) == IDC_SIZENESW);
        for (int hit : {HTCLIENT, HTCAPTION, HTMAXBUTTON, HTNOWHERE, HTBORDER, HTERROR})
            QVERIFY(!Frameless::resizeCursorId(hit));
    }
    void sizingEdgeMapping() {
        QCOMPARE(Frameless::sizingEdgeToHit(WMSZ_LEFT), HTLEFT);
        QCOMPARE(Frameless::sizingEdgeToHit(WMSZ_RIGHT), HTRIGHT);
        QCOMPARE(Frameless::sizingEdgeToHit(WMSZ_TOP), HTTOP);
        QCOMPARE(Frameless::sizingEdgeToHit(WMSZ_TOPLEFT), HTTOPLEFT);
        QCOMPARE(Frameless::sizingEdgeToHit(WMSZ_TOPRIGHT), HTTOPRIGHT);
        QCOMPARE(Frameless::sizingEdgeToHit(WMSZ_BOTTOM), HTBOTTOM);
        QCOMPARE(Frameless::sizingEdgeToHit(WMSZ_BOTTOMLEFT), HTBOTTOMLEFT);
        QCOMPARE(Frameless::sizingEdgeToHit(WMSZ_BOTTOMRIGHT), HTBOTTOMRIGHT);
        QCOMPARE(Frameless::sizingEdgeToHit(0), HTNOWHERE);
        QCOMPARE(Frameless::sizingEdgeToHit(WMSZ_BOTTOMRIGHT + 1), HTNOWHERE);
        QCOMPARE(Frameless::sizingEdgeToHit(SC_SIZE | WMSZ_LEFT), HTNOWHERE);
    }
    void outsideWindowIsNotResize() {
        const QRect bounds(-300, -100, 600, 400);
        for (auto state : {QWindow::Windowed, QWindow::Maximized, QWindow::FullScreen}) {
            for (QPoint p : {QPoint(-301, 0), QPoint(300, 0), QPoint(0, -101), QPoint(0, 300),
                             QPoint(-301, -101), QPoint(300, 300)})
                QCOMPARE(Frameless::hitTest(p, bounds, {8, 8}, state, {}, {}), HTNOWHERE);
        }
    }
    void sizingDirectionAndExit() {
        Frameless::ResizeState state;
        state.pendingResizeHit = HTTOPRIGHT;
        state.systemCommand(SC_SIZE);
        state.enter();
        QVERIFY(state.inSizeMove);
        QCOMPARE(state.sizingHit, HTTOPRIGHT);
        state.hoverHit = HTLEFT;
        state.cancel(); // Capture changes inside the modal loop do not end sizing.
        state.sizing(0);
        QCOMPARE(state.sizingHit, HTTOPRIGHT);
        state.sizing(WMSZ_BOTTOMRIGHT);
        QCOMPARE(state.sizingHit, HTBOTTOMRIGHT);
        state.exit();
        QVERIFY(!state.inSizeMove);
        QCOMPARE(state.pendingResizeHit, HTNOWHERE);
        QCOMPARE(state.hoverHit, HTNOWHERE);
        QCOMPARE(state.sizingHit, HTNOWHERE);
    }
    void moveAndCancel() {
        Frameless::ResizeState state;
        state.pendingResizeHit = HTBOTTOM;
        state.systemCommand(SC_SIZE | WMSZ_LEFT);
        QCOMPARE(state.pendingResizeHit, HTLEFT);
        state.cancel();
        QCOMPARE(state.pendingResizeHit, HTNOWHERE);
        state.enter();
        QCOMPARE(state.sizingHit, HTNOWHERE);
        state.exit();
        state.systemCommand(SC_SIZE | WMSZ_TOP);
        state.systemCommand(SC_MOVE | HTCAPTION);
        state.enter();
        QVERIFY(state.inSizeMove);
        QCOMPARE(state.pendingResizeHit, HTNOWHERE);
        QCOMPARE(state.sizingHit, HTNOWHERE);
        state.exit();
        state.systemCommand(SC_SIZE);
        state.enter();
        state.sizing(WMSZ_BOTTOMLEFT); // Keyboard sizing selects an edge after entry.
        QCOMPARE(state.sizingHit, HTBOTTOMLEFT);
    }
    void resizeAndSnap() {
        const QRect bounds(-1920, -120, 960, 1080);
        const QRectF button(-1050, -120, 44, 48), caption(-1920, -120, 500, 48);
        auto hit = [&](int x, int y, bool zoomed = false) {
            return Frameless::hitTest(bounds.topLeft() + QPoint(x, y), bounds, {8, 10},
                                      zoomed ? QWindow::Maximized : QWindow::Windowed, button, caption);
        };
        QCOMPARE(hit(7, 9), HTTOPLEFT);
        QCOMPARE(hit(8, 9), HTTOP);
        QCOMPARE(hit(952, 9), HTTOPRIGHT);
        QCOMPARE(hit(7, 100), HTLEFT);
        QCOMPARE(hit(952, 100), HTRIGHT);
        QCOMPARE(hit(0, 1070), HTBOTTOMLEFT);
        QCOMPARE(hit(400, 1070), HTBOTTOM);
        QCOMPARE(hit(959, 1079), HTBOTTOMRIGHT);
        QCOMPARE(hit(100, 10), HTCAPTION);
        QCOMPARE(hit(499, 47), HTCAPTION);
        QCOMPARE(hit(500, 47), HTCLIENT);
        QCOMPARE(hit(499, 48), HTCLIENT);
        QCOMPARE(hit(870, 0, true), HTMAXBUTTON);
        QCOMPARE(hit(913, 47), HTMAXBUTTON);
        QCOMPARE(hit(914, 47), HTCLIENT);
        QCOMPARE(hit(913, 48), HTCLIENT);
        QCOMPARE(hit(900, 20), HTMAXBUTTON);
        QCOMPARE(hit(900, 1), HTTOP);
        QCOMPARE(hit(900, 1, true), HTMAXBUTTON);
        QCOMPARE(hit(959, 1079, true), HTCLIENT);
        QCOMPARE(hit(500, 120), HTCLIENT);
    }
    void viewerControlCenter() {
        // Only the caption can initiate a native drag. The adjacent controls
        // receive client clicks, except for the native snap target.
        for (int width : {400, 960}) {
            const int buttonWidth = width < 520 ? 34 : 44;
            const QRect bounds(0, 0, width, 600);
            const QRectF maximize(width - 2 * buttonWidth, 0, buttonWidth, 37);
            const QRectF controlCenter(width - 3 * buttonWidth - 96, 0, 96, 37);
            const QRectF caption(0, 0, controlCenter.left(), 38);
            for (auto visibility : {QWindow::Windowed, QWindow::Maximized}) {
                auto hit = [&](int x) {
                    return Frameless::hitTest({x, 19}, bounds, {8, 10}, visibility, maximize, caption);
                };
                QCOMPARE(hit(int(controlCenter.left()) - 1), HTCAPTION);
                QCOMPARE(hit(int(controlCenter.left())), HTCLIENT);
                QCOMPARE(hit(int(controlCenter.center().x())), HTCLIENT);
                QCOMPARE(hit(int(controlCenter.right()) + buttonWidth / 2), HTCLIENT);
                QCOMPARE(hit(int(maximize.center().x())), HTMAXBUTTON);
            }
        }
    }
    void fullscreenOwnsEveryEdge() {
        const QRect bounds(0, 0, 1920, 1080);
        const QRectF button(1820, 0, 44, 38), caption(0, 0, 1500, 38);
        for (int x : {0, 1, bounds.width() / 2, 1840, 1919}) {
            for (int y : {0, 1, 19, 540, 1079})
                QCOMPARE(Frameless::hitTest({x,y}, bounds, {8,10}, QWindow::FullScreen, button, caption), HTCLIENT);
        }
    }
    void chromeStyleForState() {
        constexpr LONG_PTR other = WS_POPUP | WS_VISIBLE | WS_CLIPCHILDREN;
        constexpr LONG_PTR controls = WS_MAXIMIZEBOX | WS_MINIMIZEBOX | WS_SYSMENU;
        constexpr LONG_PTR chrome = WS_THICKFRAME | WS_CAPTION | controls;
        const auto full = Frameless::chromeStyleForState(QWindow::FullScreen, other | chrome);
        QCOMPARE(full.style, other | controls);
        QCOMPARE(full.cornerPreference, 1u);
        QCOMPARE(full.borderColor, 0xfffffffeu);
        QCOMPARE(full.frameMargin, 0);
        QCOMPARE(Frameless::chromeStyleForState(QWindow::FullScreen, other).style, other);
        for (auto state : {QWindow::Windowed, QWindow::Maximized}) {
            const auto restored = Frameless::chromeStyleForState(state, other);
            QCOMPARE(restored.style, other | chrome);
            QCOMPARE(restored.cornerPreference, 2u);
            QCOMPARE(restored.borderColor, 0xffffffffu);
            QCOMPARE(restored.frameMargin, 1);
            QCOMPARE(Frameless::chromeStyleForState(state, full.style).style, restored.style);
        }
    }
    void nativeFullscreen() {
        QCOMPARE(QGuiApplication::platformName(), QStringLiteral("windows"));
        QQuickWindow window;
        window.setFlags(Qt::Window | Qt::FramelessWindowHint | Qt::WindowDoesNotAcceptFocus);
        window.setGeometry(60, 60, 480, 320);
        window.setProperty("maximizeButtonRect", QRectF(360, 0, 44, 40));
        window.create();
        const auto hwnd = reinterpret_cast<HWND>(window.winId());
        // Exercise the real window manager without flashing a fullscreen test window.
        const BOOL cloak = TRUE;
        DwmSetWindowAttribute(hwnd, DWMWA_CLOAK, &cloak, sizeof(cloak));
        Frameless::attach(&window);
        window.showNormal();
        QTRY_COMPARE(window.visibility(), QWindow::Windowed);
        const auto style = [hwnd] { return GetWindowLongPtrW(hwnd, GWL_STYLE); };
        const auto hit = [hwnd](int x, int y) {
            POINT p{x, y};
            if (!ClientToScreen(hwnd, &p)) return LRESULT(HTNOWHERE);
            return SendMessageW(hwnd, WM_NCHITTEST, 0, MAKELPARAM(p.x, p.y));
        };
        constexpr LONG_PTR frame = WS_THICKFRAME | WS_CAPTION;
        constexpr LONG_PTR chrome = frame | WS_MAXIMIZEBOX | WS_MINIMIZEBOX | WS_SYSMENU;
        QCOMPARE(style() & chrome, chrome);
        for (auto target : {QWindow::Windowed, QWindow::Maximized}) {
            if (target == QWindow::Maximized) window.showMaximized();
            QTRY_COMPARE(window.visibility(), target);
            const QRect original = window.geometry();
            window.showFullScreen();
            QCoreApplication::processEvents();
            QTRY_COMPARE(window.visibility(), QWindow::FullScreen);
            QCOMPARE(style() & frame, 0);
            checkDwm(hwnd, 1, 0xfffffffeu);

            MONITORINFO info{sizeof(info)};
            QVERIFY(GetMonitorInfoW(MonitorFromWindow(hwnd, MONITOR_DEFAULTTONEAREST), &info));
            NCCALCSIZE_PARAMS params{};
            params.rgrc[0] = info.rcMonitor;
            QCOMPARE(SendMessageW(hwnd, WM_NCCALCSIZE, TRUE, reinterpret_cast<LPARAM>(&params)), 0);
            QVERIFY(EqualRect(&params.rgrc[0], &info.rcMonitor));
            RECT client{};
            QVERIFY(GetClientRect(hwnd, &client));
            POINT origin{};
            QVERIFY(ClientToScreen(hwnd, &origin));
            QCOMPARE(origin.x, info.rcMonitor.left);
            QCOMPARE(origin.y, info.rcMonitor.top);
            QCOMPARE(client.right, info.rcMonitor.right - info.rcMonitor.left);
            QCOMPARE(client.bottom, info.rcMonitor.bottom - info.rcMonitor.top);
            QCOMPARE(hit(0, 0), HTCLIENT);
            QCOMPARE(hit(client.right - 1, client.bottom - 1), HTCLIENT);

            if (target == QWindow::Maximized) window.showMaximized();
            else window.showNormal();
            QCoreApplication::processEvents();
            QTRY_COMPARE(window.visibility(), target);
            QCOMPARE(window.geometry(), original);
            QCOMPARE(style() & chrome, chrome);
            checkDwm(hwnd, 2, 0xffffffffu);
            const qreal dpr = window.devicePixelRatio();
            QCOMPARE(hit(qRound(382 * dpr), qRound(20 * dpr)), HTMAXBUTTON);
            if (target == QWindow::Windowed) {
                QCOMPARE(hit(0, 0), HTTOPLEFT);
                QCOMPARE(hit(0, 100), HTLEFT);
            } else {
                QCOMPARE(hit(0, 0), HTCLIENT);
            }
        }
        Frameless::detach(&window);
    }
    void workArea() {
        const QRect monitor(-1920, -200, 1920, 1080);
        const auto proposed = monitor.adjusted(-12, -12, 12, 12);
        const auto work = monitor.adjusted(0, 0, 0, -48);
        QCOMPARE(Frameless::clientArea(proposed, monitor, work, true, {}), work);
        QCOMPARE(Frameless::clientArea(proposed, monitor, work, true, Qt::BottomEdge), work);
        QCOMPARE(Frameless::clientArea(proposed, monitor, monitor, true, Qt::LeftEdge), monitor.adjusted(2,0,0,0));
        QCOMPARE(Frameless::clientArea(proposed, monitor, monitor, true, Qt::RightEdge), monitor.adjusted(0,0,-2,0));
        QCOMPARE(Frameless::clientArea(proposed, monitor, monitor, true, Qt::TopEdge), monitor.adjusted(0,2,0,0));
        QCOMPARE(Frameless::clientArea(proposed, monitor, monitor, true, Qt::BottomEdge), monitor.adjusted(0,0,0,-2));
        const auto snapped = work.adjusted(0,0,-960,0);
        QCOMPARE(Frameless::clientArea(snapped, monitor, work, false, Qt::LeftEdge), snapped);
    }
    void viewerInitialWindow() {
        const QRect work(-1920, -120, 1920, 1080);
        auto bounds = [&](QSize remote, QRect saved = {}) {
            return RemoteViewerWin::initialWindowBounds(work, remote, {400,300}, 38, 1.5, saved);
        };
        QCOMPARE(bounds({}), QRect(-1728, -12, 1536, 864));
        // 38 logical pixels of chrome become 57 physical pixels. The remaining
        // 807 high canvas is 1435 pixels wide at the first frame's aspect.
        const QSize remote(2560, 1440);
        QCOMPARE(bounds(remote), QRect(-1678, -12, 1435, 864));
        const QRect saved(-1760, 0, 900, 550);
        QCOMPARE(bounds(remote, saved), saved);
        QCOMPARE(bounds(remote, {-6000, 1400, 800, 600}), QRect(-1920, 360, 800, 600));
        QCOMPARE(bounds(remote, {4200, -800, 30, 20}), QRect(-600, -120, 600, 450));
        QCOMPARE(bounds(remote, {4200, 1800, 3840, 2160}), work);
        QCOMPARE(bounds(remote, {50, 40, -1, 10}), bounds(remote));
        const QRect tiny(40, 30, 480, 360);
        QCOMPARE(RemoteViewerWin::initialWindowBounds(tiny, remote, {400,300}, 38, 1.5, saved), tiny);
    }
};
QTEST_MAIN(FramelessTest)
#include "frameless_win_test.moc"
