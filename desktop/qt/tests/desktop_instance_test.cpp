#include "desktop_instance_win.h"
#include "shell.h"
#include <QApplication>
#include <QTemporaryDir>
#include <QTest>
#include <QSignalSpy>
#include <QUuid>
#include <iostream>
#include <thread>

namespace {
using Result = DesktopInstance::Result;
QString randomKey() { return QUuid::createUuid().toString(QUuid::WithoutBraces); }

// Only a fresh UUID can reach arbitration in a subprocess. The primary holds
// its mutex until the parent closes stdin. All foreground grants are recorded.
int candidate(const QString &key, const QString &mode)
{
    if (QUuid(key).isNull()) return 2;
    bool granted = false;
    DesktopInstance instance([&](quint32 pid) {
        if (!granted) std::cout << "grant " << pid << std::endl;
        granted = true;
    });
    const bool automatic = mode == "auto";
    const auto result = instance.start(DesktopInstance::domain({}, key), automatic);
    if (result == Result::Failed) return 3;
    if (result == Result::Activated) return granted == automatic ? 4 : 0;
    if (mode == "closing") instance.beginShutdown();
    std::cout << "primary" << std::endl;
    std::thread input([] {
        std::cin.get();
        QMetaObject::invokeMethod(qApp, &QCoreApplication::quit, Qt::QueuedConnection);
    });
    QCoreApplication::exec();
    input.join();
    return 10;
}

void launch(QProcess &process, const QString &key, const QString &mode = "interactive")
{
    process.start(QCoreApplication::applicationFilePath(), {"--candidate", key, mode});
}

bool awaitLine(QProcess &process, const QByteArray &expected)
{
    QDeadlineTimer deadline(6000);
    while (!deadline.hasExpired()) {
        if (!process.canReadLine() && !process.waitForReadyRead(deadline.remainingTime())) break;
        if (process.readLine().trimmed() == expected) return true;
    }
    return false;
}
}

class InstanceTest : public QObject {
    Q_OBJECT
private slots:
    void isolated() {
        QTemporaryDir a, b;
        QVERIFY(a.isValid() && b.isValid());
        const auto one = DesktopInstance::domain(a.path(), {});
        QCOMPARE(one, DesktopInstance::domain(a.path() + "/.", {}));
        QVERIFY(one.startsWith("state:") && one.size() == 70);
        const auto two = DesktopInstance::domain(b.path(), {});
        QVERIFY(one != two);
        DesktopInstance first({}), second({});
        QCOMPARE(first.start(one, false), Result::Primary);
        QCOMPARE(second.start(two, false), Result::Primary);
    }
    void activationBeforeAttach() {
        const auto key = randomKey();
        DesktopInstance primary({});
        QCOMPARE(primary.start(DesktopInstance::domain({}, key), false), Result::Primary);
        Bridge bridge;
        int foreground = 0, flashes = 0;
        Shell shell(bridge, {[&](WId) { ++foreground; return false; }, [&](WId) { ++flashes; }});
        QQuickWindow window;
        QSignalSpy activations(&primary, &DesktopInstance::activate);
        connect(&primary, &DesktopInstance::activate, &shell, [&](bool automatic) {
            QCOMPARE(QThread::currentThread(), qApp->thread());
            shell.present(automatic ? Shell::PresentationReason::Autostart : Shell::PresentationReason::Interactive);
        });
        for (auto mode : {"interactive", "auto"}) {
            QProcess client;
            launch(client, key, mode);
            QTRY_COMPARE_WITH_TIMEOUT(client.state(), QProcess::NotRunning, 6500);
            QCOMPARE(client.exitStatus(), QProcess::NormalExit);
            QCOMPARE(client.exitCode(), 0);
            if (QByteArray(mode) == "interactive")
                QCOMPARE(client.readAllStandardOutput().trimmed(), "grant " + QByteArray::number(QCoreApplication::applicationPid()));
            else QVERIFY(client.readAllStandardOutput().isEmpty());
        }
        QCOMPARE(activations.size(), 2);
        QVERIFY(!window.isVisible());
        shell.attach(&window, false);
        QVERIFY(window.isVisible());
        QCOMPARE(foreground, 1);
        QCOMPARE(flashes, 1);
        window.hide();
        QProcess silent;
        launch(silent, key, "auto");
        QTRY_COMPARE_WITH_TIMEOUT(silent.state(), QProcess::NotRunning, 6500);
        QCOMPARE(silent.exitCode(), 0);
        QTRY_VERIFY(window.isVisible());
        QCOMPARE(foreground, 1);
        QCOMPARE(flashes, 1);
    }
    void simultaneousStart() {
        const auto key = randomKey();
        QProcess clients[6];
        for (auto &c : clients) launch(c, key);
        QTRY_VERIFY_WITH_TIMEOUT(std::count_if(std::begin(clients), std::end(clients), [](auto &c) {
            return c.state() == QProcess::NotRunning;
        }) == 5, 7500);
        int primaries = 0;
        for (auto &c : clients) {
            if (c.state() == QProcess::Running) {
                QVERIFY(awaitLine(c, "primary"));
                ++primaries;
                c.closeWriteChannel();
                QVERIFY(c.waitForFinished(3000));
                QCOMPARE(c.exitCode(), 10);
            } else QCOMPARE(c.exitCode(), 0);
            QCOMPARE(c.exitStatus(), QProcess::NormalExit);
        }
        QCOMPARE(primaries, 1);
    }
    void restart_data() {
        QTest::addColumn<bool>("crash");
        QTest::newRow("orderly-release") << false;
        QTest::newRow("abandoned-owner") << true;
    }
    void restart() {
        QFETCH(bool, crash);
        const auto key = randomKey();
        QProcess owner, contender;
        launch(owner, key, "closing");
        QVERIFY(awaitLine(owner, "primary"));
        launch(contender, key);
        QVERIFY(awaitLine(contender, "grant " + QByteArray::number(owner.processId())));
        QVERIFY(!contender.waitForFinished(120));
        if (crash) owner.kill();
        else owner.closeWriteChannel();
        QVERIFY(owner.waitForFinished(3000));
        QVERIFY(awaitLine(contender, "primary"));
        contender.closeWriteChannel();
        QVERIFY(contender.waitForFinished(3000));
        QCOMPARE(contender.exitCode(), 10);
    }
    void noDuplicateOnTimeout() {
        const auto key = randomKey();
        DesktopInstance owner({});
        QCOMPARE(owner.start(DesktopInstance::domain({}, key), false), Result::Primary);
        // Block our test GUI thread while the synthetic secondary waits for ACK.
        QSignalSpy late(&owner, &DesktopInstance::activate);
        QProcess contender;
        launch(contender, key);
        QVERIFY(contender.waitForFinished(6500));
        QCOMPARE(contender.exitCode(), 3);
        QVERIFY(!contender.readAllStandardOutput().contains("primary"));
        QCoreApplication::processEvents();
        QCOMPARE(late.size(), 0);
    }
};

int main(int argc, char **argv)
{
    if (qgetenv("QT_QPA_PLATFORM") != "offscreen") return 2;
    QApplication app(argc, argv);
    if (argc == 4 && app.arguments().at(1) == "--candidate")
        return candidate(app.arguments().at(2), app.arguments().at(3));
    InstanceTest tests;
    return QTest::qExec(&tests, argc, argv);
}
#include "desktop_instance_test.moc"
