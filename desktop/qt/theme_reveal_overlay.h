#pragma once
#include <QImage>
#include <QQuickPaintedItem>
#include <QVariantAnimation>

class ThemeRevealOverlay : public QQuickPaintedItem {
    Q_OBJECT
public:
    explicit ThemeRevealOverlay(QQuickItem *parent = nullptr);
    Q_INVOKABLE void captureAndReveal(qreal originX, qreal originY);
    Q_INVOKABLE void cancelReveal();
    void paint(QPainter *painter) override;
private:
    bool eventFilter(QObject *object, QEvent *event) override;
    QPointer<QQuickWindow> watched;
    QMetaObject::Connection screenConnection;
    QImage frame;
    QPointF origin;
    qreal radius = 0;
    QVariantAnimation animation;
};
