#include "theme_reveal_overlay.h"
#include <QGuiApplication>
#include <QPainter>
#include <QPainterPath>
#include <QQuickWindow>
#include <QScreen>
#include <cmath>

ThemeRevealOverlay::ThemeRevealOverlay(QQuickItem *parent) : QQuickPaintedItem(parent), animation(this)
{
    setVisible(false);
    setEnabled(false);
    animation.setDuration(360);
    animation.setEasingCurve(QEasingCurve::InOutCubic);
    animation.setStartValue(0.0);
    connect(&animation, &QVariantAnimation::valueChanged, this, [this](const QVariant &value) {
        radius = value.toReal();
        update();
    });
    connect(&animation, &QVariantAnimation::finished, this, &ThemeRevealOverlay::cancelReveal);
    connect(this, &QQuickItem::windowChanged, this, [this](QQuickWindow *next) {
        cancelReveal();
        if (watched) watched->removeEventFilter(this);
        disconnect(screenConnection);
        watched = next;
        if (next) {
            next->installEventFilter(this);
            screenConnection = connect(next, &QWindow::screenChanged, this, &ThemeRevealOverlay::cancelReveal);
        }
    });
    connect(this, &QQuickItem::widthChanged, this, &ThemeRevealOverlay::cancelReveal);
    connect(this, &QQuickItem::heightChanged, this, &ThemeRevealOverlay::cancelReveal);
}

bool ThemeRevealOverlay::eventFilter(QObject *object, QEvent *event)
{
    if (event->type() == QEvent::Resize || event->type() == QEvent::DevicePixelRatioChange
        || event->type() == QEvent::Hide || event->type() == QEvent::Destroy
        || event->type() == QEvent::PlatformSurface)
        cancelReveal();
    return QQuickPaintedItem::eventFilter(object, event);
}

void ThemeRevealOverlay::cancelReveal()
{
    animation.stop();
    setVisible(false);
    frame = {};
}

void ThemeRevealOverlay::captureAndReveal(qreal originX, qreal originY)
{
    if (!window() || !window()->isExposed() || animation.state() != QAbstractAnimation::Stopped) return;
    // Offscreen software scenes support grabWindow without a GPU or a physical desktop.
    if (QGuiApplication::platformName() != "windows"
        && window()->rendererInterface()->graphicsApi() != QSGRendererInterface::Software) return;
    // Synchronous on the GUI thread. QML changes the palette immediately after this returns.
    frame = window()->grabWindow();
    if (frame.isNull()) return;
    origin = QPointF(originX, originY);
    radius = 0;
    animation.setEndValue(std::hypot(qMax(originX, width() - originX), qMax(originY, height() - originY)));
    setVisible(true);
    update();
    animation.start();
}

void ThemeRevealOverlay::paint(QPainter *painter)
{
    if (frame.isNull()) return;
    QPainterPath mask;
    mask.setFillRule(Qt::OddEvenFill);
    mask.addRect(boundingRect());
    mask.addEllipse(origin, radius, radius);
    painter->setRenderHint(QPainter::Antialiasing);
    painter->setClipPath(mask);
    painter->drawImage(boundingRect(), frame);
}
