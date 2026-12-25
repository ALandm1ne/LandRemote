#include "shell.h"
#include "desktop_instance_win.h"
#ifdef Q_OS_WIN
#include "restart_manager_win.h"
#endif
#include <windows.h>
#include <QApplication>
#include <QCommandLineParser>
#include <QQmlApplicationEngine>
#include <QQuickStyle>
#include <QSurfaceFormat>

int main(int argc, char **argv)
{
    QApplication app(argc, argv);
    loadBundledFonts();
    app.setApplicationName("LandRemote");
    QCoreApplication::setApplicationVersion(QStringLiteral(LANDREMOTE_VERSION));
    app.setQuitOnLastWindowClosed(false);
    QIcon icon(":/desktop/landremote.ico");
    if (icon.availableSizes().isEmpty()) icon = QIcon(":/desktop/ui/mark.png");
    QGuiApplication::setWindowIcon(icon);
    QCommandLineParser cli;
    cli.setApplicationDescription(QObject::tr("LandRemote 设备工作台"));
    cli.addHelpOption();
    cli.addVersionOption();
    cli.addOption({"state-dir", QObject::tr("本地服务状态目录"), "dir"});
    cli.addOption({"autostart", QObject::tr("登录时自动启动")});
    cli.addOption({"instance-key", QObject::tr("隔离桌面实例"), "key"});
    cli.process(app);
    if (!cli.positionalArguments().isEmpty() || (cli.isSet("state-dir") && cli.value("state-dir").isEmpty())) return 2;
    auto key = cli.value("instance-key");
    if (cli.isSet("instance-key") && key.isEmpty()) return 2;
#ifdef LANDREMOTE_BUILD_TESTS
    if (key.isEmpty()) key = qEnvironmentVariable("LANDREMOTE_INSTANCE_KEY");
#endif
    const bool native = app.platformName() == "windows";
    DesktopInstance::GrantForeground grant;
    Shell::Foreground foreground;
    if (native) {
        grant = [](quint32 pid) { AllowSetForegroundWindow(pid); };
        foreground.activate = [](WId id) {
            auto target = reinterpret_cast<HWND>(id);
            if (!IsWindowEnabled(target)) target = GetLastActivePopup(target);
            return SetForegroundWindow(target) != FALSE;
        };
        foreground.flash = [](WId id) {
            FLASHWINFO info{sizeof(info), reinterpret_cast<HWND>(id), FLASHW_TRAY, 3, 0};
            FlashWindowEx(&info);
        };
    }
    DesktopInstance instance(grant);
    const auto domain = DesktopInstance::domain(cli.value("state-dir"), key);
    switch (instance.start(domain, cli.isSet("autostart"))) {
    case DesktopInstance::Result::Activated: return 0;
    case DesktopInstance::Result::Failed:
        qCritical("Unable to acquire the desktop instance or confirm activation.");
        return 1;
    case DesktopInstance::Result::Primary: break;
    }
    if (native) {
        auto format = QSurfaceFormat::defaultFormat();
        format.setSwapInterval(0);
        QSurfaceFormat::setDefaultFormat(format);
        QQuickWindow::setGraphicsApi(QSGRendererInterface::Direct3D11);
    }
    QQuickStyle::setStyle("Basic");
    Bridge bridge;
    bridge.setForegroundGrant(grant);
    Shell shell(bridge, foreground);
#ifdef Q_OS_WIN
    // Protect every window, including viewers using a different state directory from Setup.
    RestartManagerFilter restartManager(shell);
    app.installNativeEventFilter(&restartManager);
#endif
    QObject::connect(&instance, &DesktopInstance::activate, &shell, [&shell](bool automatic) {
        shell.present(automatic ? Shell::PresentationReason::Autostart : Shell::PresentationReason::Interactive);
    });
    QObject::connect(&shell, &Shell::shuttingDown, &instance, &DesktopInstance::beginShutdown);
    QQmlApplicationEngine engine;
    engine.setInitialProperties({{"bridge", QVariant::fromValue(&bridge)}, {"shell", QVariant::fromValue(&shell)}});
    engine.load(QUrl("qrc:/desktop/ui/Main.qml"));
    if (engine.rootObjects().isEmpty()) return 1;
    auto *window = qobject_cast<QQuickWindow *>(engine.rootObjects().first());
    if (!window) return 1;
    QObject::connect(&bridge, &Bridge::shutdownComplete, &app, &QCoreApplication::quit, Qt::QueuedConnection);
    shell.attach(window);
    // Avoid painting a light window before the first persisted dark-mode snapshot.
    QObject::connect(&bridge, &Bridge::changed, window, [&bridge, &shell, window, presented = window->isVisible()]() mutable {
        if (!presented && !shell.systemShuttingDown() && (bridge.preferencesAvailable() || !bridge.updateEnabled())) {
            presented = true;
            if (!window->isVisible()) window->show();
        }
    });
    bridge.open(cli.value("state-dir"), app.platformName() == "windows" ? window->winId() : 0);
    return app.exec();
}
