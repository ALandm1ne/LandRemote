#pragma once
#include <QtGlobal>
#ifdef Q_OS_WIN
#include <QRect>
#include <QWindow>
#include <windows.h>
class QQuickWindow;
namespace Frameless {
struct ChromeStyle {
    LONG_PTR style;
    DWORD cornerPreference;
    COLORREF borderColor;
    int frameMargin; // Physical pixels on each of the four edges.
};
ChromeStyle chromeStyleForState(QWindow::Visibility state, LONG_PTR style);

LPCWSTR resizeCursorId(int hit);
int sizingEdgeToHit(WPARAM edge);
bool allowsClientCursor(HWND hwnd, POINT screenPos);

struct ResizeState {
    int hoverHit = HTNOWHERE;
    int pendingResizeHit = HTNOWHERE;
    int sizingHit = HTNOWHERE;
    bool inSizeMove = false;

    void systemCommand(WPARAM command);
    void enter();
    void sizing(WPARAM edge);
    void cancel() { if (!inSizeMove) pendingResizeHit = HTNOWHERE; }
    void exit() { *this = {}; }
};

QSize resizeBorder(UINT dpi);
int hitTest(QPoint point, QRect bounds, QSize border, QWindow::Visibility visibility,
            QRectF maximizeButton, QRectF caption);
QRect clientArea(QRect proposed, QRect monitor, QRect work, bool maximized, Qt::Edges autoHide);
void attach(QQuickWindow *window);
void detach(QQuickWindow *window);
void restore(QQuickWindow *window);
bool applyTheme(HWND hwnd, bool dark);
}
#endif
