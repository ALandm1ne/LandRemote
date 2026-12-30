#include "shell.h"
#include "frameless_win.h"
#include "theme_reveal_overlay.h"
#include <QApplication>
#include <QDir>
#include <QFontDatabase>
#include <QPainter>
#include <QLabel>
#include <QWidgetAction>
#include <QKeyEvent>
#include <QPlatformSurfaceEvent>
#ifdef Q_OS_WIN
#include <windows.h>
#endif

void loadBundledFonts() {
    QDir fonts(QCoreApplication::applicationDirPath() + "/fonts");
#ifdef LANDREMOTE_SOURCE_FONTS_DIR
    if (!fonts.exists())
        fonts.setPath(QStringLiteral(LANDREMOTE_SOURCE_FONTS_DIR));
#endif

    QString scFamily;
    bool inter = false;
    for (const auto &file : fonts.entryList({"*.ttf", "*.otf"}, QDir::Files)) {
        const int id = QFontDatabase::addApplicationFont(fonts.filePath(file));
        const auto families = QFontDatabase::applicationFontFamilies(id);
        if (families.isEmpty()) {
            qWarning() << "Cannot register bundled font" << file;
            continue;
        }
        inter |= families.contains("Inter");
        if (file.startsWith("NotoSansSC-"))
            scFamily = families.first();
    }
    if (!scFamily.isEmpty())
        QFontDatabase::addApplicationFallbackFontFamily(QChar::Script_Han, scFamily);
    else
        scFamily = QStringLiteral("Noto Sans SC");
    QFont::insertSubstitutions("Inter", {scFamily, "Noto Sans SC", "Noto Sans CJK SC", "Microsoft YaHei UI"});
    QFont::insertSubstitutions("JetBrains Mono", {"Inter", scFamily, "Microsoft YaHei UI"});
    QGuiApplication::setFont(QFont(inter ? "Inter" : "Microsoft YaHei UI"));
}

Shell::Shell(Bridge &backend, Foreground adapter) : bridge(backend), foreground(std::move(adapter)) {
    static const int overlayType = qmlRegisterType<ThemeRevealOverlay>("LandRemote.Chrome", 1, 0, "ThemeRevealOverlay");
    Q_UNUSED(overlayType);
    auto *header = new QWidgetAction(this);
    auto *label = new QLabel;
    label->setObjectName("traySharingHeader");
    label->setTextFormat(Qt::PlainText);
    label->setFocusPolicy(Qt::NoFocus);
    label->setAttribute(Qt::WA_TransparentForMouseEvents);
    header->setDefaultWidget(label);
    status = header;
    connect(status, &QAction::changed, label, [this, label] { label->setText(status->text()); });
    status->setObjectName("trayInboundStatus");
    // Skip the label during menu keyboard navigation. Give the widget its own
    // secondary ink below, independent of the menu's disabled action palette.
    status->setEnabled(false);
    revoke = new QAction(tr("切换为仅观看"), this);
    disconnectInbound = new QAction(tr("停止共享"), this);
    revoke->setObjectName("trayRevoke");
    disconnectInbound->setObjectName("trayDisconnect");
    connect(revoke, &QAction::triggered, this, [this] { bridge.setControlPolicy("read-only"); });
    connect(disconnectInbound, &QAction::triggered, &bridge, &Bridge::disconnectSession);
    connect(&bridge, &Bridge::changed, this, &Shell::syncControls);
    connect(&bridge, &Bridge::updateLaunching, this, &Shell::exitApp);
    connect(qApp, &QCoreApplication::aboutToQuit, this, &Shell::cleanupTray);
    menu = std::make_unique<QMenu>();
    menu->addAction(status);
    menu->addAction(revoke);
    menu->addAction(disconnectInbound);
    auto *stopAudio = menu->addAction(tr("紧急关闭声音共享"), &bridge, &Bridge::stopHostAudio);
    stopAudio->setObjectName("trayHostAudioStop");
    connect(&bridge, &Bridge::hostAudioChanged, this, [this, stopAudio] {
        const auto audio = bridge.hostAudio();
        const auto state = audio.value("state").toString();
        const auto result = state == "closing" ? tr("关闭中") : state == "off" ? tr("已关闭")
            : state == "unconfirmed" || state == "blocked" ? audio.value("reason").toString() : QString{};
        stopAudio->setText(result.isEmpty() ? tr("紧急关闭声音共享") : tr("紧急关闭声音共享 · %1").arg(result));
    });
    menu->addSeparator();
    toggle = menu->addAction(tr("显示工作台"), this, [this] {
        if (window && window->isVisible() && window->windowState() != Qt::WindowMinimized && trayAvailable())
            hideToTray();
        else present(PresentationReason::Interactive);
    });
    toggle->setObjectName("trayToggle");
    exitViewerFullscreen = menu->addAction(tr("退出远控全屏"), this, &Shell::exitViewerFullscreenRequested);
    exitViewerFullscreen->setObjectName("trayExitViewerFullscreen");
    exitViewerFullscreen->setVisible(false);
    menu->addAction(tr("设置…"), this, [this] {
        present(PresentationReason::Interactive);
        if (!exiting) emit settingsRequested();
    })->setObjectName("traySettings");
    updatesAction = menu->addAction(tr("检查更新…"), this, [this] {
        if (exiting || !updatesAction->isEnabled()) return;
        present(PresentationReason::Interactive);
        if (bridge.update().value("state") == "ready") emit installUpdateRequested();
        else emit updatesRequested();
    });
    updatesAction->setObjectName("trayUpdates");
    menu->addSeparator();
    menu->addAction(tr("退出 LandRemote"), this, &Shell::exitApp)->setObjectName("trayExit");
    for (auto *action : menu->actions())
        if (!action->isSeparator()) action->setParent(this);
    connect(menu.get(), &QMenu::aboutToShow, this, &Shell::syncTray);
    syncControls();
}
Shell::~Shell() {
    cleanupTray();
#ifdef Q_OS_WIN
    Frameless::detach(window);
#endif
}

void Shell::attach(QQuickWindow *w, bool registerTray)
{
    window = w;
    bridge.setDialogOwner(w);
    wasMaximized = w->windowStates().testFlag(Qt::WindowMaximized);
    connect(w, &QWindow::windowStateChanged, this, [this](Qt::WindowState state) {
        if (state != Qt::WindowMinimized) wasMaximized = state == Qt::WindowMaximized;
        syncTray();
    });
    connect(w, &QWindow::screenChanged, this, &Shell::currentScreenChanged);
    emit currentScreenChanged();
    window->installEventFilter(this);
#ifdef Q_OS_WIN
    Frameless::attach(window);
#endif
    connect(w, &QWindow::visibleChanged, this, &Shell::syncControls);
    syncTheme(darkMode);
    syncControls();
    if (pending) {
        const auto reason = *pending;
        pending.reset();
        present(reason);
    }
    // A headless QPA (or a synthetic native-window test) never registers a tray.
    if (!registerTray || QGuiApplication::platformName() != "windows") return;
    auto badge = QGuiApplication::windowIcon().pixmap(32);
    {
        QPainter p(&badge);
        p.setRenderHint(QPainter::Antialiasing);
        p.setPen(QPen(Qt::white, 2)); p.setBrush(QColor("#D12F3D"));
        p.drawEllipse(QRect(16, 16, 14, 14));
    }
    sharingIcon = QIcon(badge);
    tray = std::make_unique<QSystemTrayIcon>(QGuiApplication::windowIcon());
    tray->setContextMenu(menu.get());
    syncControls();
    connect(tray.get(), &QSystemTrayIcon::activated, this, [this](auto reason) {
        if (reason == QSystemTrayIcon::Trigger || reason == QSystemTrayIcon::DoubleClick)
            present(PresentationReason::Interactive);
    });
    tray->show(); syncTray();
    connect(&checkTray, &QTimer::timeout, this, &Shell::syncTray);
    checkTray.start(3000);
}

void Shell::setFullscreenViewerCount(int count) {
    exitViewerFullscreen->setText(count > 1 ? tr("退出全部远控全屏（%1）").arg(count) : tr("退出远控全屏"));
    exitViewerFullscreen->setVisible(count > 0 && !exiting);
}

void Shell::syncTheme(bool dark) {
    darkMode = dark;
    // QMenu can resolve palette() against the application palette on repolish.
    // Supply the same explicit colors for the menu and its item subcontrols.
    const auto surface = dark ? "#1A1B1E" : "#FFFFFF";
    const auto ink = dark ? "#F5F5F7" : "#1D1D1F";
    const auto line = dark ? "#2C2F36" : "#E0E2E7";
    const auto hover = dark ? "#282B31" : "#EBECEF";
    const auto disabled = dark ? "#6F7580" : "#86868B";
    menu->setStyleSheet(QStringLiteral(
        "QMenu { background: %1; color: %2; padding: 5px; border: 1px solid %3;"
        " border-radius: 10px; font: 13px 'Inter', 'Noto Sans SC', 'Microsoft YaHei UI'; }"
        "QMenu::item { padding: 7px 22px; border-radius: 5px; color: %2; }"
        "QMenu::item:selected:enabled { background: %4; color: %2; }"
        "QMenu::item:disabled { color: %5; }"
        "QLabel#traySharingHeader, QLabel#traySharingHeader:disabled { padding: 7px 22px; color: %6; background: %1;"
        " font: 13px 'Inter', 'Noto Sans SC', 'Microsoft YaHei UI'; }"
        "QMenu::separator { height: 1px; background: %3; margin: 4px; }")
        .arg(surface, ink, line, hover, disabled, dark ? "#9A9FA8" : "#6E6E73"));
#ifdef Q_OS_WIN
    if (window && window->handle() && QGuiApplication::platformName() == "windows")
        Frameless::applyTheme(reinterpret_cast<HWND>(window->winId()), dark);
#endif
}

bool Shell::trayAvailable() const {
    if (!tray || !tray->isVisible() || !QSystemTrayIcon::isSystemTrayAvailable()) return false;
#ifdef Q_OS_WIN
    // Qt 6.8's Windows backend reports support even on a desktop with no shell.
    // Do not leave a hidden process accepting sessions without a way back in.
    // This finds the taskbar on our own desktop; no desktop switch or Explorer restart.
    return FindWindowW(L"Shell_TrayWnd", nullptr) != nullptr;
#else
    return true;
#endif
}
void Shell::updateMarker(bool reachable) {
    // Never manufacture an HWND (especially during teardown), or use a cached HWND.
    if (!window || QGuiApplication::platformName() != "windows" || !window->handle()) return;
    const auto hwnd = reinterpret_cast<HWND>(window->winId());
    if (!hwnd) return;
    constexpr auto key = L"LandRemote.HostControls.v1";
    const HANDLE desired = reachable && !exiting && bridge.ownedHostAvailable() && bridge.controlPolicy() != "unavailable"
        ? reinterpret_cast<HANDLE>(1) : nullptr;
    if (GetPropW(hwnd, key) == desired) return;
    if (desired)
        SetPropW(hwnd, key, desired);
    else
        RemovePropW(hwnd, key);
}
bool Shell::eventFilter(QObject *watched, QEvent *event) {
    if (watched == window && event->type() == QEvent::KeyPress) {
        auto *key = static_cast<QKeyEvent *>(event);
        if (!exiting && key->key() == Qt::Key_F4 && key->modifiers() == Qt::AltModifier && window->property("hasModal").toBool()) {
            if (!key->isAutoRepeat()) QMetaObject::invokeMethod(window, "requestClose");
            return true;
        }
    }
    if (watched == window && event->type() == QEvent::PlatformSurface) {
        const auto kind = static_cast<QPlatformSurfaceEvent *>(event)->surfaceEventType();
        if (kind == QPlatformSurfaceEvent::SurfaceCreated) {
#ifdef Q_OS_WIN
            Frameless::attach(window);
            if (QGuiApplication::platformName() == "windows")
                Frameless::applyTheme(reinterpret_cast<HWND>(window->winId()), darkMode);
#endif
            syncTray();
        } else {
            updateMarker(false);
#ifdef Q_OS_WIN
            Frameless::detach(window);
#endif
        }
    }
    return QObject::eventFilter(watched, event);
}
void Shell::syncControls() {
    status->setText(bridge.inboundStatus());
    revoke->setEnabled(bridge.canRevokeControl() && !bridge.busy());
    disconnectInbound->setEnabled(bridge.canDisconnect() && !bridge.busy());
    const auto update = bridge.update();
    const auto phase = update.value("state").toString();
    const bool installing = phase == "authorizing" || phase == "draining" || phase == "launching" || phase == "applying";
    const bool checking = update.value("checkingInBackground").toBool();
    updatesAction->setEnabled(!installing && !checking);
    if (checking) {
        updatesAction->setText(tr("正在后台复查更新…"));
    } else if (phase == "ready") {
        auto version = update.value("latestVersion").toString();
        if (version.startsWith('v', Qt::CaseInsensitive)) version.remove(0, 1);
        updatesAction->setText(version.isEmpty() ? tr("重启以更新") : tr("重启以更新 (v%1)").arg(version));
    } else {
        updatesAction->setText(installing ? tr("正在安装更新…") : tr("检查更新…"));
    }
    if (tray) {
        const auto tip = tr("LandRemote · %1").arg(status->text());
        if (tray->toolTip() != tip) {
            tray->setToolTip(tip);
            tray->setIcon(bridge.canDisconnect() ? sharingIcon : QGuiApplication::windowIcon());
        }
    }
    syncTray();
}
void Shell::syncTray() {
    const bool available = !exiting && trayAvailable();
    // The media child observes this property every frame. Transfer reachability
    // back to the workbench before publishing loss of the notification area.
    if (hiddenToTray && !available && window && !exiting) {
        hiddenToTray = false;
        present(PresentationReason::Autostart);
    }
    if (window && window->isVisible()) hiddenToTray = false;
    toggle->setText(window && window->isVisible() && window->windowState() != Qt::WindowMinimized && available
                    ? tr("隐藏到托盘") : tr("显示工作台"));
    updateMarker(window && (window->isVisible() || available));
    if (hadTray == available) return;
    hadTray = available; emit trayChanged();
}
void Shell::present(PresentationReason reason) {
    if (exiting) return;
    if (!window) {
        if (!pending || reason == PresentationReason::Interactive) pending = reason;
        return;
    }
    hiddenToTray = false;
    const bool gentle = reason == PresentationReason::Autostart;
    if (!window->isVisible() || window->windowState() == Qt::WindowMinimized) {
        window->setProperty("_q_showWithoutActivating", gentle);
        if (wasMaximized) window->showMaximized();
        else window->showNormal();
        window->setProperty("_q_showWithoutActivating", false);
    }
    if (gentle || !foreground.activate) return;
    // QML popups retain their focus scope. Native file dialogs have their own HWND.
    auto *target = QGuiApplication::modalWindow();
    if (!target) target = window;
    if (!foreground.activate(target->winId()) && foreground.flash) foreground.flash(target->winId());
}
void Shell::closeWindow() {
    if (bridge.hideOnWindowClose()) hideToTray();
    else exitApp();
}
void Shell::hideToTray() {
    if (exiting) return;
    if (tray) tray->show();
    if (window && trayAvailable()) {
        hiddenToTray = true;
        window->hide();
    } else exitApp();
}
void Shell::exitApp() {
    cleanupTray();
}
void Shell::notifySystemResume() {
    if (!exiting) bridge.notifySystemResume();
}
bool Shell::hasActiveSession() const {
    // Restart Manager can query while the last viewer descriptor is still cached.
    return !bridge.updateHandoffCommitted() && (bridge.hasActiveViewer() || bridge.canDisconnect());
}
void Shell::exitForSystemShutdown() {
    if (systemShutdown) return;
    systemShutdown = true;
    emit systemShuttingDownChanged();
    exitApp();
    if (window) window->close();
    if (!bridge.waitForShutdown())
        qWarning("Desktop bridge did not shut down cleanly during system shutdown.");
    QCoreApplication::quit();
}
void Shell::cleanupTray() {
    if (exiting) return;
    exiting = true;
    setFullscreenViewerCount(0);
    emit shuttingDown();
    checkTray.stop();
    updateMarker(false);
    if (tray) {
        tray->hide();
        tray->setContextMenu(nullptr);
    }
    menu->close();
    if (window && !systemShutdown) {
        if (bridge.updateHandoffCommitted()) window->close();
        else window->hide();
    }
    bridge.shutdown();
}
