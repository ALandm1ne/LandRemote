#pragma once
#include "bridge.h"
#include <QMenu>
#include <QPointer>
#include <QQuickWindow>
#include <QScreen>
#include <QSystemTrayIcon>
#include <memory>
#include <optional>

void loadBundledFonts();

class Shell : public QObject {
    Q_OBJECT
    Q_PROPERTY(bool trayAvailable READ trayAvailable NOTIFY trayChanged)
    Q_PROPERTY(bool systemShuttingDown READ systemShuttingDown NOTIFY systemShuttingDownChanged)
    Q_PROPERTY(QScreen *currentScreen READ currentScreen NOTIFY currentScreenChanged)
public:
    enum class PresentationReason { Interactive, Autostart };
    struct Foreground {
        std::function<bool(WId)> activate;
        std::function<void(WId)> flash;
    };
    explicit Shell(Bridge &bridge, Foreground foreground = {});
    ~Shell() override;
    void attach(QQuickWindow *window, bool registerTray = true);
    virtual bool trayAvailable() const;
    void present(PresentationReason reason);
    void cleanupTray();
    Q_INVOKABLE void syncTheme(bool dark);
    Q_INVOKABLE void setViewerFullscreen(bool fullscreen);
    QScreen *currentScreen() const { return window ? window->screen() : nullptr; }
    Q_INVOKABLE void closeWindow();
    Q_INVOKABLE void hideToTray();
    Q_INVOKABLE void exitApp();
    bool hasActiveSession() const;
    bool systemShuttingDown() const { return systemShutdown; }
    void exitForSystemShutdown();
    void notifySystemResume();
signals:
    void systemShuttingDownChanged();
    void settingsRequested();
    void exitViewerFullscreenRequested();
    void updatesRequested();
    void installUpdateRequested();
    void shuttingDown();
    void trayChanged();
    void currentScreenChanged();
private:
    bool eventFilter(QObject *watched, QEvent *event) override;
    void updateMarker(bool reachable);
    void syncControls();
    void syncTray();
    Bridge &bridge;
    Foreground foreground;
    std::optional<PresentationReason> pending;
    QPointer<QQuickWindow> window;
    std::unique_ptr<QMenu> menu;
    std::unique_ptr<QSystemTrayIcon> tray;
    QAction *status, *revoke, *disconnectInbound, *toggle;
    QAction *updatesAction = nullptr;
    QAction *exitViewerFullscreen = nullptr;
    QIcon sharingIcon;
    QTimer checkTray;
    bool hadTray = false, hiddenToTray = false, exiting = false;
    bool systemShutdown = false;
    bool wasMaximized = false, darkMode = false;
};
