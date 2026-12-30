#ifdef LANDREMOTE_VIEWER_REPLAY
#include "../../decoder/tests/fixture.h"
#include <QQuickGraphicsConfiguration>
#endif
#include "shell.h"
#include "frameless_win.h"
#include "restart_manager_win.h"
#include "theme_reveal_overlay.h"
#include "remote_viewer_controller.h"
#include "viewer_surface.h"
#include <QLocalServer>
#include <QLocalSocket>
#include <QtEndian>
#include <QUuid>
#include <QApplication>
#include <QClipboard>
#include <QDesktopServices>
#include <QFontInfo>
#include <QFontDatabase>
#include <QAbstractEventDispatcher>
#include <QDir>
#include <QFile>
#include <QJsonArray>
#include <QJsonDocument>
#include <QMimeData>
#include <QImageReader>
#include <QJSValue>
#include <QLabel>
#include <QPointer>
#include <QVariantAnimation>
#include <QQmlApplicationEngine>
#include <QQmlComponent>
#include <QQmlExpression>
#include <QSettings>
#include <QSignalSpy>
#include <QScopedValueRollback>
#include <QTemporaryDir>
#include <QTest>
#include <QWheelEvent>
#include <windows.h>
#include <commctrl.h>
#include <QScopeGuard>

// Neither the hidden marker HWND nor the private replay desktop can own the
// real pointer. Substitute only its position and target in the test executable.
// Qt's DLLs, the native cursor handles and the deployed shell still use USER32.
struct TestPointer {
    HWND hwnd;
    POINT client;
    POINT screen() const {
        auto p = client;
        ClientToScreen(hwnd, &p);
        return p;
    }
};
static thread_local TestPointer *testPointer{};
static BOOL WINAPI testGetCursorPos(POINT *p)
{
    static const auto real = reinterpret_cast<decltype(&GetCursorPos)>(
        GetProcAddress(GetModuleHandleW(L"user32.dll"), "GetCursorPos"));
    if (!testPointer) return real(p);
    *p = testPointer->screen();
    return TRUE;
}
static HWND WINAPI testWindowFromPoint(POINT p)
{
    static const auto real = reinterpret_cast<decltype(&WindowFromPoint)>(
        GetProcAddress(GetModuleHandleW(L"user32.dll"), "WindowFromPoint"));
    if (!testPointer) return real(p);
    const auto expected = testPointer->screen();
    return p.x == expected.x && p.y == expected.y ? testPointer->hwnd : nullptr;
}
extern "C" {
    decltype(&GetCursorPos) __imp_GetCursorPos = testGetCursorPos;
    decltype(&WindowFromPoint) __imp_WindowFromPoint = testWindowFromPoint;
}

// Installed below the chrome subclass so the real press is processed without
// ever asking DefWindowProc to enter a blocking move/size loop.
static LRESULT CALLBACK stopSizing(HWND hwnd, UINT msg, WPARAM wp, LPARAM lp, UINT_PTR, DWORD_PTR)
{
    if (msg == WM_NCLBUTTONDOWN || (msg == WM_SYSCOMMAND && (wp & 0xfff0) == SC_SIZE)) return 0;
    // A hidden window has no Qt mouse target. Give its client a distinct cursor
    // so the test can observe the WM_SETCURSOR handoff on exit.
    if (msg == WM_SETCURSOR && LOWORD(lp) == HTCLIENT) {
        SetCursor(LoadCursorW(nullptr, IDC_IBEAM));
        return TRUE;
    }
    return DefSubclassProc(hwnd, msg, wp, lp);
}

static void nativeResizeCursors(QQuickWindow *w)
{
    const auto hwnd = reinterpret_cast<HWND>(w->winId());
    const auto saved = GetCursor();
    TestPointer pointer{hwnd, {100, 100}};
    QScopedValueRollback scope(testPointer, &pointer);
    Frameless::detach(w);
    QVERIFY(Frameless::allowsClientCursor(hwnd, pointer.screen()));
    QVERIFY(SetWindowSubclass(hwnd, stopSizing, 2, 0));
    const auto cleanup = qScopeGuard([&] {
        RemoveWindowSubclass(hwnd, stopSizing, 2);
        SetCursor(saved);
    });
    Frameless::attach(w);
    RECT r{};
    QVERIFY(GetClientRect(hwnd, &r));
    const LONG x = r.right - 1, y = r.bottom - 1;
    const struct { POINT p; int hit; WPARAM edge; LPCWSTR cursor; } edges[] = {
        {{0, y/2}, HTLEFT, WMSZ_LEFT, IDC_SIZEWE}, {{x, y/2}, HTRIGHT, WMSZ_RIGHT, IDC_SIZEWE},
        {{x/2, 0}, HTTOP, WMSZ_TOP, IDC_SIZENS}, {{x/2, y}, HTBOTTOM, WMSZ_BOTTOM, IDC_SIZENS},
        {{0, 0}, HTTOPLEFT, WMSZ_TOPLEFT, IDC_SIZENWSE}, {{x, y}, HTBOTTOMRIGHT, WMSZ_BOTTOMRIGHT, IDC_SIZENWSE},
        {{x, 0}, HTTOPRIGHT, WMSZ_TOPRIGHT, IDC_SIZENESW}, {{0, y}, HTBOTTOMLEFT, WMSZ_BOTTOMLEFT, IDC_SIZENESW}
    };
    const auto arrow = LoadCursorW(nullptr, IDC_ARROW);
    const auto local = LoadCursorW(nullptr, IDC_CROSS);
    const auto setCursor = [hwnd](int hit) {
        return SendMessageW(hwnd, WM_SETCURSOR, reinterpret_cast<WPARAM>(hwnd), MAKELPARAM(hit, WM_MOUSEMOVE));
    };
    const auto qtOverwrite = [w, local] {
        SetCursor(local);
        QEvent change(QEvent::CursorChange);
        QCoreApplication::sendEvent(w, &change);
    };
    for (const auto &edge : edges) {
        pointer.client = edge.p;
        const auto p = pointer.screen();
        const auto coords = MAKELPARAM(p.x, p.y);
        const auto cursor = LoadCursorW(nullptr, edge.cursor);
        QVERIFY(cursor);
        QCOMPARE(SendMessageW(hwnd, WM_NCHITTEST, 0, coords), edge.hit);
        QVERIFY(!Frameless::allowsClientCursor(hwnd, p));
        SetCursor(arrow);
        QCOMPARE(setCursor(edge.hit), TRUE);
        QCOMPARE(GetCursor(), cursor);
        SendMessageW(hwnd, WM_NCMOUSEMOVE, edge.hit, coords);
        qtOverwrite();
        QCOMPARE(GetCursor(), cursor);
        SetCursor(local);
        w->afterAnimating();
        QCOMPARE(GetCursor(), cursor);

        SendMessageW(hwnd, WM_NCLBUTTONDOWN, edge.hit, coords);
        SendMessageW(hwnd, WM_ENTERSIZEMOVE, 0, 0);
        SendMessageW(hwnd, WM_NCMOUSELEAVE, 0, 0);
        pointer.client = {x/2, y/2};
        QVERIFY(!Frameless::allowsClientCursor(hwnd, pointer.screen()));
        qtOverwrite();
        QCOMPARE(GetCursor(), cursor); // Press supplied the edge before the first WM_SIZING.
        RECT proposed{};
        QVERIFY(GetWindowRect(hwnd, &proposed));
        SendMessageW(hwnd, WM_SIZING, edge.edge, reinterpret_cast<LPARAM>(&proposed));
        SetCursor(local);
        SendMessageW(hwnd, WM_SIZE, SIZE_RESTORED, MAKELPARAM(r.right, r.bottom));
        QCOMPARE(GetCursor(), cursor);
        SetCursor(local);
        WINDOWPOS pos{hwnd, nullptr, 0, 0, 0, 0, SWP_NOSIZE | SWP_NOMOVE | SWP_NOZORDER | SWP_NOACTIVATE};
        SendMessageW(hwnd, WM_WINDOWPOSCHANGED, 0, reinterpret_cast<LPARAM>(&pos));
        QCOMPARE(GetCursor(), cursor);
        SetCursor(local);
        w->afterAnimating();
        QCOMPARE(GetCursor(), cursor);
        SetCursor(local);
        QCOMPARE(setCursor(HTCLIENT), TRUE);
        QCOMPARE(GetCursor(), cursor);
        qtOverwrite();
        QCOMPARE(GetCursor(), cursor);
        SendMessageW(hwnd, WM_EXITSIZEMOVE, 0, 0);
        QVERIFY(Frameless::allowsClientCursor(hwnd, pointer.screen()));
        QCOMPARE(GetCursor(), LoadCursorW(nullptr, IDC_IBEAM));
        qtOverwrite();
        QCOMPARE(GetCursor(), local);
    }
    // Exit on another edge, then revalidate hover even without a leave.
    SendMessageW(hwnd, WM_SYSCOMMAND, SC_SIZE | WMSZ_TOP, 0);
    SendMessageW(hwnd, WM_ENTERSIZEMOVE, 0, 0);
    QCOMPARE(GetCursor(), LoadCursorW(nullptr, IDC_SIZENS));
    pointer.client = {0, y/2};
    SendMessageW(hwnd, WM_EXITSIZEMOVE, 0, 0);
    QCOMPARE(GetCursor(), LoadCursorW(nullptr, IDC_SIZEWE));
    qtOverwrite();
    QCOMPARE(GetCursor(), LoadCursorW(nullptr, IDC_SIZEWE));
    pointer.client = {x/2, y/2};
    qtOverwrite();
    QCOMPARE(GetCursor(), local);
    SendMessageW(hwnd, WM_SYSCOMMAND, SC_SIZE | WMSZ_RIGHT, 0);
    SendMessageW(hwnd, WM_CANCELMODE, 0, 0);
    SendMessageW(hwnd, WM_ENTERSIZEMOVE, 0, 0);
    qtOverwrite();
    QCOMPARE(GetCursor(), local);
    QVERIFY(!Frameless::allowsClientCursor(hwnd, pointer.screen()));
    SendMessageW(hwnd, WM_EXITSIZEMOVE, 0, 0);
}

// An isolated, never-switched desktop has no OS foreground window. Supply
// just that observation to the statically linked viewer in the replay exe.
// Qt's DLLs and the deployable viewer still import USER32 directly.
static thread_local HWND replayForeground{};
static bool onReplayDesktop()
{
    wchar_t name[128]{};
    DWORD bytes{};
    if (!GetUserObjectInformationW(GetThreadDesktop(GetCurrentThreadId()),UOI_NAME,name,sizeof(name),&bytes))
        return false;
    const QString expected = qEnvironmentVariable("LANDREMOTE_TEST_DESKTOP");
    return expected.startsWith("LandRemote-replay-") && QString::fromWCharArray(name) == expected;
}
static HWND WINAPI testForegroundWindow()
{
    static const auto systemForeground = reinterpret_cast<decltype(&GetForegroundWindow)>(
        GetProcAddress(GetModuleHandleW(L"user32.dll"),"GetForegroundWindow"));
    return replayForeground ? replayForeground : systemForeground();
}
// Observe actual USER hook installations. Drive the registered callback with
// synthetic edges, ending those calls at a sentinel instead of a real chain.
static HOOKPROC installedKeyboardProc{};
static HHOOK installedKeyboardHook{};
static unsigned hookInstalls{};
static bool syntheticKey{};
static HHOOK WINAPI testSetHook(int kind, HOOKPROC proc, HINSTANCE module, DWORD thread)
{
    static const auto real = reinterpret_cast<decltype(&SetWindowsHookExW)>(
        GetProcAddress(GetModuleHandleW(L"user32.dll"),"SetWindowsHookExW"));
    auto hook = real(kind,proc,module,thread);
    if (kind == WH_KEYBOARD_LL && hook) {
        ++hookInstalls;
        installedKeyboardHook = hook;
        installedKeyboardProc = proc;
    }
    return hook;
}
static BOOL WINAPI testUnhook(HHOOK hook)
{
    static const auto real = reinterpret_cast<decltype(&UnhookWindowsHookEx)>(
        GetProcAddress(GetModuleHandleW(L"user32.dll"),"UnhookWindowsHookEx"));
    BOOL ok = real(hook);
    if (ok && hook == installedKeyboardHook) {
        installedKeyboardHook = nullptr;
        installedKeyboardProc = nullptr;
    }
    return ok;
}
static LRESULT WINAPI testCallNext(HHOOK hook, int code, WPARAM msg, LPARAM data)
{
    static const auto real = reinterpret_cast<decltype(&CallNextHookEx)>(
        GetProcAddress(GetModuleHandleW(L"user32.dll"),"CallNextHookEx"));
    return syntheticKey ? 42 : real(hook,code,msg,data);
}
extern "C" {
    decltype(&GetForegroundWindow) __imp_GetForegroundWindow = testForegroundWindow;
    decltype(&SetWindowsHookExW) __imp_SetWindowsHookExW = testSetHook;
    decltype(&UnhookWindowsHookEx) __imp_UnhookWindowsHookEx = testUnhook;
    decltype(&CallNextHookEx) __imp_CallNextHookEx = testCallNext;
}

static LRESULT hookEdge(DWORD vk, DWORD scan, bool down)
{
    KBDLLHOOKSTRUCT k{vk,scan,down ? 0ul : DWORD(LLKHF_UP)};
    QScopedValueRollback injecting(syntheticKey,true);
    return installedKeyboardProc(HC_ACTION,down ? WM_KEYDOWN : WM_KEYUP,reinterpret_cast<LPARAM>(&k));
}

static QJsonObject sessionState(bool readOnly)
{
    return {{"phase","connected"},{"readOnly",readOnly},{"controlAuthorized",!readOnly},
            {"audioAvailable",false},{"audioMuted",false},{"peerId","fixture"},{"peerName","QA"},
            {"reason",""},{"hostWidth",0},{"hostHeight",0}};
}

// Repeater delegates and children assigned through a page's default property
// can have different QObject owners. Scope lookups to the visible page.
template<typename Predicate>
static QQuickItem *visibleItem(QQuickItem *item, const Predicate &matches)
{
    if (!item->isVisible()) return nullptr;
    if (matches(item)) return item;
    for (auto *child : item->childItems())
        if (auto *match = visibleItem(child, matches)) return match;
    return nullptr;
}

static QQuickItem *buttonWithText(QQuickItem *item, const QString &text)
{
    return visibleItem(item, [&](QQuickItem *child) {
        return child->property("text") == text && child->metaObject()->indexOfSignal("clicked()") >= 0;
    });
}

static QPoint centerOf(QQuickItem *item)
{
    return item->mapToScene(item->boundingRect().center()).toPoint();
}

// Accumulate partial frames so tests can assert the exact payload bytes sent by Qt.
struct ViewerWire {
    QLocalSocket *peer;
    QByteArray buffer;
    QMultiMap<int,QByteArray> payloads;
    qsizetype count(int type) {
        buffer += peer->readAll();
        while (buffer.size() >= 8) {
            const auto size = qFromLittleEndian<quint32>(buffer.constData());
            if (buffer.size() < size + 8) break;
            payloads.insert(qFromLittleEndian<quint16>(buffer.constData()+4),buffer.sliced(8,size));
            buffer.remove(0,size+8);
        }
        return payloads.count(type);
    }
    void send(viewer::Message type, const QJsonObject &data) {
        peer->write(viewer::frame(type,QJsonDocument(data).toJson(QJsonDocument::Compact)));
        peer->flush();
    }
};

struct Fixture {
    QTemporaryDir dir{QDir::current().filePath("synthetic state XXXXXX")}; // build tree, tests only
    explicit Fixture(const QByteArray &scenario) {
        QFile f(dir.filePath("synthetic.fixture"));
        if (!dir.isValid() || !f.open(QIODevice::WriteOnly) || f.write(scenario) != scenario.size()) qFatal("fixture creation failed");
    }
    QByteArray trace() const {
        QFile f(dir.filePath("synthetic.trace"));
        return f.open(QIODevice::ReadOnly) ? f.readAll() : QByteArray{};
    }
    QStringList operations() const {
        QStringList list;
        for (const auto &line : trace().split('\n')) {
            auto op = QJsonDocument::fromJson(line).object().value("op").toString();
            if (!op.isEmpty()) list.append(op);
        }
        return list;
    }
    QList<QJsonObject> requests(const QString &operation) const {
        QList<QJsonObject> result;
        for (const auto &line : trace().split('\n')) {
            const auto request = QJsonDocument::fromJson(line).object();
            if (request["op"] == operation) result.append(request);
        }
        return result;
    }
};

// Simulates tray availability without constructing or probing a real tray icon.
class SyntheticTrayShell final : public Shell {
public:
    using Shell::Shell;
    bool reachable = true;
    bool trayAvailable() const override { return reachable; }
};

struct Workbench {
    Fixture fixture;
    const QByteArray previousAudioFixture = qgetenv("SYNTHETIC_AUDIO_FIXTURE");
    Bridge bridge;
    SyntheticTrayShell shell{bridge};
    QQmlApplicationEngine engine;
    QQuickWindow *window = nullptr;
    QSignalSpy stopped{&bridge, &Bridge::shutdownComplete};

    explicit Workbench(const QByteArray &scenario) : fixture(scenario) {
        qputenv("SYNTHETIC_AUDIO_FIXTURE", fixture.dir.path().toLocal8Bit());
        engine.setInitialProperties({{"bridge", QVariant::fromValue(&bridge)}, {"shell", QVariant::fromValue(&shell)}});
        engine.load(QUrl("qrc:/desktop/ui/Main.qml"));
        window = qobject_cast<QQuickWindow *>(engine.rootObjects().value(0));
        if (!window) return;
        shell.attach(window, false);
        window->show();
        bridge.open(fixture.dir.path());
    }
    ~Workbench() {
        if (previousAudioFixture.isNull()) qunsetenv("SYNTHETIC_AUDIO_FIXTURE");
        else qputenv("SYNTHETIC_AUDIO_FIXTURE", previousAudioFixture);
    }
    bool visible(const char *name) const {
        const auto *obj = window->findChild<QObject *>(name);
        return obj && obj->property("visible").toBool();
    }
    QQuickWindow *viewerWindow(const QString &deviceId) const {
        const auto windows = window->property("viewerWindows").value<QJSValue>();
        return qobject_cast<QQuickWindow *>(windows.property(deviceId).toQObject());
    }
};

class ShellTest : public QObject {
    Q_OBJECT
    QUrl openedRelease;
    Q_INVOKABLE void captureReleaseUrl(const QUrl &url) { openedRelease = url; }
    static bool click(QQuickWindow *window, const char *name) {
        auto *item = window->findChild<QQuickItem *>(name);
        return item && item->isVisible() && item->isEnabled() && QMetaObject::invokeMethod(item, "click");
    }
    static void wheelAt(QQuickWindow *window, const QPointF &position) {
        // Qt 6.8's offscreen QPA rescales QTest::wheelEvent positions at high DPI.
        // Deliver the same logical point used for the mouse and zoom anchor.
        QWheelEvent event(position, window->mapToGlobal(position), {}, {0, 120},
                          Qt::NoButton, Qt::NoModifier, Qt::NoScrollPhase, false);
        QCoreApplication::sendEvent(window, &event);
    }
    static QStringList choiceLabels(QObject *picker) {
        QStringList labels;
        for (int i = 0; i < picker->property("count").toInt(); ++i) {
            QString label;
            if (!QMetaObject::invokeMethod(picker, "textAt", Q_RETURN_ARG(QString, label), Q_ARG(int, i))) return {};
            labels.append(label);
        }
        return labels;
    }
    static bool chooseOption(QQuickItem *picker, const QString &label) {
        if (!picker || !picker->isVisible() || !picker->isEnabled()) return false;
        const int index = choiceLabels(picker).indexOf(label);
        return index >= 0 && QMetaObject::invokeMethod(picker, "activated", Q_ARG(int, index));
    }
    static QStringList settingsPrimaries(QQuickWindow *window) {
        QStringList names;
        for (const auto *name : {"settingsDoneButton", "settingsSaveButton", "settingsSaveCloseButton",
                                 "checkUpdateBtn", "downloadUpdateBtn", "applyUpdateBtn", "updateCancelButton",
                                 "diagExport", "diagUpload", "clearUpdateTokenBtn", "unsavedSaveButton", "updateConfirmProceedButton"}) {
            const auto *button = window->findChild<QQuickItem *>(name);
            if (button && button->isVisible() && button->isEnabled() && button->property("variant") == "primary")
                names.append(name);
        }
        return names;
    }
    void saveFixtureImage(QQuickWindow *window, const QString &name) {
        if (qEnvironmentVariableIntValue("LANDREMOTE_QT_TEST_IMAGES") != 1) return;
        QCOMPARE(QGuiApplication::platformName(), "offscreen");
        QCOMPARE(qgetenv("QT_QUICK_BACKEND"), "software");
        QTest::qWait(100);
        // Only our synthetic offscreen scene, never a screen/desktop grab.
        QVERIFY(window->grabWindow().save(QDir::current().filePath(name)));
    }
    static void runOnPrivateDesktop(QStringList cases, const QString &backend) {
        QTemporaryDir temp(QDir::current().filePath("viewer desktop XXXXXX"));
        QVERIFY(temp.isValid());
        const auto name = QString("LandRemote-replay-%1").arg(QUuid::createUuid().toString(QUuid::WithoutBraces)).toStdWString();
        HDESK desktop = CreateDesktopW(name.c_str(),nullptr,nullptr,0,
            DESKTOP_CREATEWINDOW | DESKTOP_CREATEMENU | DESKTOP_ENUMERATE | DESKTOP_HOOKCONTROL |
            DESKTOP_READOBJECTS | DESKTOP_WRITEOBJECTS,nullptr);
        QVERIFY(desktop);
        auto log = temp.filePath("replay.txt");
        QProcess child;
        auto env = QProcessEnvironment::systemEnvironment();
        env.insert("QT_QPA_PLATFORM","windows");
        env.insert("QT_QUICK_BACKEND",backend);
        env.insert("LANDREMOTE_TEST_DESKTOP",QString::fromStdWString(name));
        child.setProcessEnvironment(env);
        child.setCreateProcessArgumentsModifier([&](QProcess::CreateProcessArguments *args){
            args->startupInfo->lpDesktop = const_cast<wchar_t *>(name.c_str());
        });
        cases << "-o" << log + ",txt";
        child.start(QCoreApplication::applicationFilePath(),cases);
        bool exited = child.waitForFinished(30000);
        if (!exited) { child.kill(); child.waitForFinished(); }
        CloseDesktop(desktop);
        QFile file(log);
        QByteArray output;
        if (file.open(QIODevice::ReadOnly)) output = file.readAll();
        QVERIFY2(exited && child.exitStatus() == QProcess::NormalExit && child.exitCode() == 0,output.constData());
        QVERIFY(output.contains("PASS") && !output.contains("SKIP"));
    }
private slots:
    void init() {
        QTest::failOnWarning(QRegularExpression(".*(qrc:/desktop/|QQml|QML ).*"));
    }
#ifdef LANDREMOTE_VIEWER_REPLAY
    void privateDesktopReplay() {
        runOnPrivateDesktop({"replayWindow","viewerCursorLifetime","residentKeyboard"}, "rhi");
    }

    void replayWindow_data() {
        QTest::addColumn<bool>("readOnly");
        QTest::newRow("read-only") << true;
        QTest::newRow("control") << false;
    }

    void viewerCursorLifetime() {
        QVERIFY(onReplayDesktop());
        QQuickWindow window;
        window.resize(400, 300);
        window.setFlags(Qt::Window | Qt::FramelessWindowHint);
        window.create();
        Frameless::attach(&window);
        const auto hwnd = reinterpret_cast<HWND>(window.winId());
        TestPointer pointer{hwnd, {100, 100}};
        QScopedValueRollback scope(testPointer, &pointer);
        QQuickItem canvas(window.contentItem());
        canvas.setY(30);
        canvas.setSize({400, 270});
        const auto arrow = LoadCursorW(nullptr, IDC_ARROW);
        const auto resize = LoadCursorW(nullptr, IDC_SIZEWE);
        const QJsonObject bitmap{{"visible", true}, {"width", 2}, {"height", 2}, {"hotX", 0}, {"hotY", 0},
                                 {"rgba", QString::fromLatin1(QByteArray(16, char(0xff)).toBase64())}};
        auto validCursor = [](HCURSOR cursor) {
            ICONINFO info{};
            if (!GetIconInfo(cursor, &info)) return false;
            if (info.hbmColor) DeleteObject(info.hbmColor);
            if (info.hbmMask) DeleteObject(info.hbmMask);
            return true;
        };
        HCURSOR selected{};
        {
            RemoteViewerWin viewer(&window, &canvas);
            viewer.setCanvasCursor(true);
            viewer.updateCursor({{"visible", false}, {"inVideo", true}});
            QCOMPARE(GetCursor(), HCURSOR{});
            viewer.setLocalCursorOverlay(true);
            QCOMPARE(GetCursor(), arrow);
            viewer.setLocalCursorOverlay(false);
            QCOMPARE(GetCursor(), HCURSOR{});
            SetCursor(arrow);
            viewer.setCanvasCursor(true); // Unchanged frame/heartbeat must not reapply.
            QCOMPARE(GetCursor(), arrow);

            viewer.updateCursor(bitmap);
            selected = GetCursor();
            QVERIFY(selected && selected != arrow && validCursor(selected));
            pointer.client = {1, 100};
            viewer.updateCursor({{"visible", true}, {"system", 12}});
            QCOMPARE(GetCursor(), selected);
            QVERIFY(validCursor(selected));
            SetCursor(resize);
            viewer.updateCursor(bitmap);
            QVERIFY(!validCursor(selected));
            QCOMPARE(GetCursor(), resize);
        }
        QCOMPARE(GetCursor(), resize); // Teardown must not replace a native cursor.
        {
            RemoteViewerWin viewer(&window, &canvas);
            pointer.client = {100, 100};
            viewer.updateCursor(bitmap);
            viewer.setCanvasCursor(true);
            selected = GetCursor();
            QVERIFY(selected && selected != arrow && validCursor(selected));
            pointer.client = {1, 100};
            viewer.updateCursor({}); // Still-selected retired handle at shutdown.
        }
        QCOMPARE(GetCursor(), arrow);
        QVERIFY(!validCursor(selected));
        Frameless::detach(&window);
    }

    void residentKeyboard() {
        QVERIFY(onReplayDesktop());
        QQuickWindow window;
        auto graphics = window.graphicsConfiguration();
        graphics.setAutomaticPipelineCache(false);
        window.setGraphicsConfiguration(graphics);
        window.show();
        QTRY_VERIFY(window.isExposed());
        const auto hwnd = reinterpret_cast<HWND>(window.winId());
        QScopedValueRollback foreground(replayForeground,hwnd);
        auto native = [&](UINT message, WPARAM param, qintptr &result) {
            MSG msg{hwnd,message,param};
            return QAbstractEventDispatcher::instance()->filterNativeEvent("windows_generic_MSG",&msg,&result);
        };
        auto edge = hookEdge;
        QVERIFY(!installedKeyboardHook);
        QList<int> masks;
        QList<unsigned> usages;
        auto input = std::make_unique<RemoteViewerWin>(&window);
        QVERIFY(installedKeyboardHook);
        auto installs = hookInstalls;
        input->key = [&](unsigned usage,bool,int mask) {
            if (usage) usages.append(usage);
            else masks.append(mask);
        };
        qintptr result = -1;
        QVERIFY(!native(WM_SYSCOMMAND,SC_KEYMENU,result));
        input->syncLocks();
        QVERIFY(masks.isEmpty());
        input->setCapture(true);
        QCOMPARE(masks.size(),1);
        QVERIFY(native(WM_SYSCOMMAND,SC_KEYMENU | 1,result));
        QCOMPARE(result,0);
        {
            QScopedValueRollback background(replayForeground,GetDesktopWindow());
            QVERIFY(!native(WM_SYSCOMMAND,SC_KEYMENU,result));
            QCOMPARE(edge('A',0x1e,true),42);
            QVERIFY(usages.isEmpty());
        }
        QVERIFY(!native(WM_SYSCOMMAND,SC_CLOSE,result));
        QVERIFY(!native(WM_ACTIVATE,WA_INACTIVE,result));
        QVERIFY(!native(WM_SYSCOMMAND,SC_KEYMENU,result));
        QCOMPARE(edge('A',0x1e,true),42);
        QVERIFY(usages.isEmpty());
        QVERIFY(installedKeyboardHook);
        input->setCapture(true);
        QCOMPARE(masks.size(),2);
        QCOMPARE(hookInstalls,installs);
        QVERIFY(!native(WM_ACTIVATE,WA_ACTIVE,result));
        QCOMPARE(hookInstalls,++installs);
        input->refreshHook();
        QCOMPARE(hookInstalls,++installs);
        QVERIFY(installedKeyboardHook);
        // Model USER changing this private thread's toggle bits after the hook
        // passes the edge. No heartbeat or unrelated key can drive these checks.
        for (UINT vk : {VK_CAPITAL,VK_NUMLOCK,VK_SCROLL}) {
            const UINT scan = MapVirtualKeyW(vk,MAPVK_VK_TO_VSC);
            const auto previous = masks.last();
            for (int i = 0; i < 10; ++i) QCOMPARE(edge(vk,scan,true),42);
            if (vk == VK_SCROLL) {
                QTest::qWait(25);
                QCOMPARE(masks.last(),previous);
                QCOMPARE(edge(vk,scan,false),42);
            }
            BYTE state[256]{};
            QVERIFY(GetKeyboardState(state));
            state[vk] ^= 1;
            QVERIFY(SetKeyboardState(state));
            const int bit = vk == VK_CAPITAL ? 1 : vk == VK_NUMLOCK ? 2 : 4;
            QTRY_COMPARE_WITH_TIMEOUT(masks.last(),previous ^ bit,100);
            if (vk != VK_SCROLL) QCOMPARE(edge(vk,scan,false),42);
        }
        QVERIFY(usages.isEmpty());
        QCOMPARE(masks.size(),5);
        input->setCapture(false);
        const auto inactiveMask = masks.last();
        BYTE state[256]{};
        QVERIFY(GetKeyboardState(state));
        state[VK_CAPITAL] ^= 1;
        QVERIFY(SetKeyboardState(state));
        QCOMPARE(edge(VK_CAPITAL,0x3a,true),42);
        input->syncLocks();
        QTest::qWait(30);
        QCOMPARE(masks.size(),5);
        input->setCapture(true);
        QCOMPARE(masks.size(),6);
        QCOMPARE(masks.last(),inactiveMask ^ 1);
        QCOMPARE(hookInstalls,installs);
        // Destroy the capturing viewer with a pending timer and another
        // resident. The remaining viewer can immediately acquire the hook.
        QQuickWindow other;
        other.setGraphicsConfiguration(graphics);
        RemoteViewerWin remaining(&other);
        QCOMPARE(edge(VK_CAPITAL,0x3a,false),42);
        input.reset();
        QVERIFY(installedKeyboardHook);
        QCOMPARE(edge('A',0x1e,true),42);
        other.show();
        QTRY_VERIFY(other.isExposed());
        replayForeground = reinterpret_cast<HWND>(other.winId());
        remaining.key = [&](unsigned usage,bool,int) { if (usage) usages.append(usage); };
        remaining.setCapture(true);
        QCOMPARE(edge('A',0x1e,true),1);
        QCOMPARE(edge('A',0x1e,false),1);
        QCOMPARE(usages,QList<unsigned>({4,4}));
        QTest::qWait(30);
    }

    void replayWindow() {
        QFETCH(bool, readOnly);
        QVERIFY(onReplayDesktop());
        const auto corpus = proof::load(qEnvironmentVariable("LANDREMOTE_TEST_CORPUS"));
        RemoteViewerController::registerTypes();
        QQuickWindow::setGraphicsApi(QSGRendererInterface::Direct3D11);
        QLocalServer server;
        QVERIFY(server.listen("landremote-qt-viewer-"+QUuid::createUuid().toString(QUuid::WithoutBraces)));
        QQmlApplicationEngine engine;
        engine.setInitialProperties({{"descriptor",QVariantMap{{"pipeName",server.fullServerName()},{"token",QString(64,'a')},
                                                                {"readOnly",readOnly},{"deviceName","Synthetic replay"}}}});
        engine.load(QUrl("qrc:/desktop/ui/RemoteViewerWindow.qml"));
        QVERIFY(!engine.rootObjects().isEmpty());
        auto *w = qobject_cast<QQuickWindow *>(engine.rootObjects().first());
        QVERIFY(w);
        auto graphics = w->graphicsConfiguration();
        graphics.setAutomaticPipelineCache(false);
        w->setGraphicsConfiguration(graphics);
        QVERIFY(QMetaObject::invokeMethod(w,"start"));
        auto *client = w->findChild<RemoteViewerController *>();
        auto *surface = w->findChild<ViewerSurface *>();
        QVERIFY(client && surface);
        QTRY_VERIFY(server.hasPendingConnections());
        auto *peer = server.nextPendingConnection();
        QTRY_VERIFY(peer->bytesAvailable() >= 8);
        const auto hello = peer->readAll();
        QCOMPARE(qFromLittleEndian<quint16>(hello.constData()+4),quint16(viewer::Hello));
        auto send = [&](viewer::Message type, QJsonObject object) {
            peer->write(viewer::frame(type,QJsonDocument(object).toJson(QJsonDocument::Compact)));
            peer->flush();
        };
        QTRY_VERIFY(w->isExposed() && w->isActive());
        const auto beforeConnected = hookInstalls;
        send(viewer::SessionState,sessionState(readOnly));
        QTRY_COMPARE(client->session()["phase"].toString(),"connected");
        QCOMPARE(hookInstalls,beforeConnected + 1);
        auto repeated = sessionState(readOnly);
        repeated["reason"] = "duplicate";
        send(viewer::SessionState,repeated);
        QTRY_COMPARE(client->session()["reason"].toString(),"duplicate");
        QCOMPARE(hookInstalls,beforeConnected + 1);
        QScopedValueRollback foreground(replayForeground,reinterpret_cast<HWND>(w->winId()));
        auto nativeHit = [&](int x, int y) {
            POINT point{x,y};
            ClientToScreen(replayForeground,&point);
            return SendMessageW(replayForeground,WM_NCHITTEST,0,MAKELPARAM(point.x,point.y));
        };
        QCOMPARE(nativeHit(0,0),HTTOPLEFT);
        QCOMPARE(nativeHit(40,qRound(20*w->devicePixelRatio())),HTCAPTION);
        const auto maximize = w->property("maximizeButtonRect").toRectF().center() * w->devicePixelRatio();
        QCOMPARE(nativeHit(qRound(maximize.x()),qRound(maximize.y())),HTMAXBUTTON);
        TestPointer pointer{replayForeground, {100, 100}};
        QScopedValueRollback pointerScope(testPointer, &pointer);
        // Probe the viewer's actual native event filter on this private desktop.
        MSG cursorMessage{};
        cursorMessage.hwnd = replayForeground;
        cursorMessage.message = WM_SETCURSOR;
        cursorMessage.wParam = reinterpret_cast<WPARAM>(replayForeground);
        cursorMessage.lParam = MAKELPARAM(HTCLIENT,WM_MOUSEMOVE);
        auto canvasOwnsCursor = [&] {
            qintptr result = 0;
            return QAbstractEventDispatcher::instance()->filterNativeEvent("windows_generic_MSG",&cursorMessage,&result);
        };
        QTRY_VERIFY(w->isActive() && surface->hasActiveFocus() && !client->localUiActive());
        QVERIFY(!canvasOwnsCursor());
        std::optional<bool> firstCursorOwnership;
        connect(surface,&landremote::render::D3D11SurfaceItem::framePresented,client,
                [&] { firstCursorOwnership = canvasOwnsCursor(); },Qt::SingleShotConnection);
        auto cropShown = [&] {
            return surface->shownLayout() && surface->shownLayout()->revision == client->geometryRevision();
        };
        auto checkViewport = [&](int wheelTag) {
            QTRY_VERIFY(cropShown());
            const auto dpr = w->effectiveDevicePixelRatio();
            const QSize canvas(qRound(surface->width() * dpr), qRound(surface->height() * dpr));
            QCOMPARE(surface->physicalSize(),canvas);
            const auto fit = landremote::render::fitViewportPixels(canvas.width(),canvas.height(),LR_FRAME_WIDTH,LR_FRAME_HEIGHT);
            const QRectF rect(fit.x / dpr,fit.y / dpr,fit.width / dpr,fit.height / dpr);
            QCOMPARE(surface->frameWidth(),int(LR_FRAME_WIDTH));
            QCOMPARE(surface->frameHeight(),int(LR_FRAME_HEIGHT));
            QCOMPARE(surface->viewportRect(),rect);
            const auto stats = surface->feed()->stats();
            QCOMPARE(QSize(stats.lastTextureWidth,stats.lastTextureHeight),QSize(fit.width,fit.height));
            QVERIFY(stats.lastNearest);
            if (!readOnly) {
                // The first and last physical pixel must reach the remote desktop edges.
                client->pointer("wheel",rect.topLeft(),0,false,wheelTag,0);
                client->pointer("wheel",rect.bottomRight() - QPointF(1/dpr,1/dpr),0,false,wheelTag+1,0);
                client->pointer("wheel",rect.topLeft() - QPointF(1/dpr,1/dpr),0,false,wheelTag+2,0);
            }
        };
        constexpr qint64 base = 1796754898000000001LL;
        QPointF hudWheel, zoomedWheel;
        QSize maximizedSize;
        // Deliver logical scene coordinates directly, including on scaled monitors.
        auto wheelAt = [w](QPoint point, int tag) {
            QWheelEvent wheel(point,w->mapToGlobal(point),{},{tag,120},
                              Qt::NoButton,Qt::NoModifier,Qt::NoScrollPhase,false);
            QCoreApplication::sendEvent(w,&wheel);
        };
        const auto resize = LoadCursorW(nullptr, IDC_SIZEWE);
        QSignalSpy presentations(surface, &ViewerSurface::framePresented);
        for (int i=0; i<int(corpus.units.size()); ++i) {
            if (!readOnly && i == 18) {
                pointer.client = {1, 100};
                QCOMPARE(nativeHit(1, 100), HTLEFT);
                const auto p = pointer.screen();
                SendMessageW(replayForeground, WM_NCMOUSEMOVE, HTLEFT, MAKELPARAM(p.x, p.y));
                presentations.clear();
            }
            if (!readOnly && i == 33) {
                QVERIFY(!presentations.isEmpty());
                QVERIFY(!canvasOwnsCursor());
                QCOMPARE(GetCursor(), resize);
                SendMessageW(replayForeground, WM_NCMOUSELEAVE, 0, 0);
                pointer.client = {100, 100};
                QVERIFY(canvasOwnsCursor());
            }
            if (i == 14) w->resize(641,401);
            if (i == 34) {
                checkViewport(101);
                // Exercise the real canvas with a presented frame and (in control mode) a live input lease.
                auto *hud = w->findChild<QQuickItem *>("statusHud");
                QVERIFY(hud && hud->isVisible());
                const QPoint body = centerOf(hud);
                QVERIFY(surface->viewportRect().contains(surface->mapFromScene(body)));
                QSignalSpy uiChanges(client, &RemoteViewerController::localUiChanged);
                QTest::mouseMove(w,body);
                QVERIFY(!client->localUiActive());
                QTest::mouseClick(w,Qt::LeftButton,{},body);
                QTest::mouseClick(w,Qt::RightButton,{},body);
                if (!readOnly) {
                    hudWheel = client->normalized(surface->mapFromScene(body)).value();
                    wheelAt(body,304);
                }
                QTest::mouseMove(w,hud->mapToScene({10,8}).toPoint());
                QCOMPARE(uiChanges.count(),0);
                QCOMPARE(hookInstalls,beforeConnected + 1);
                surface->setActualSize(true);
                surface->setZoomFactor(2);
            }
            if (i == 39 && !readOnly) {
                auto *bar = w->findChild<QQuickItem *>("horizontalScrollBar");
                QVERIFY(bar && bar->isVisible());
                const QPoint thumb = centerOf(bar);
                QTest::mouseMove(w,thumb);
                QTest::mousePress(w,Qt::LeftButton,{},thumb);
                QVERIFY(bar->property("pressed").toBool() && client->localUiActive());
                QTest::mouseMove(w,thumb + QPoint(20,0));
                QTest::mouseRelease(w,Qt::LeftButton,{},thumb + QPoint(20,0));
                QTest::mouseMove(w,{w->width()/2,w->height()/2});
                QTRY_VERIFY(!client->localUiActive());
                // Subsequent presented frames renew the input lease after local UI use.
            }
            if (i == 45) {
                QTRY_VERIFY(cropShown());
                const auto stats = surface->feed()->stats();
                const auto layout = *surface->shownLayout();
                const auto crop = landremote::render::ComputeBlitSource(layout, 2);
                QVERIFY(crop);
                QVERIFY(stats.lastTextureWidth >= crop->sourceRectPx.width && stats.lastTextureWidth <= crop->sourceRectPx.width + 2);
                QVERIFY(stats.lastTextureHeight >= crop->sourceRectPx.height && stats.lastTextureHeight <= crop->sourceRectPx.height + 2);
                QCOMPARE(layout.effectiveScale, 2.);
                QVERIFY(!stats.lastNearest);
                if (!readOnly) {
                    const QPoint canvasPoint(w->width()/2,w->height()/2);
                    const auto rect = surface->viewportRect();
                    QTest::mousePress(w,Qt::LeftButton,{},canvasPoint);
                    QTest::mouseMove(w,canvasPoint + QPoint(12,0));
                    QTest::mouseRelease(w,Qt::LeftButton,{},canvasPoint + QPoint(12,0));
                    wheelAt(canvasPoint,303);
                    QCOMPARE(surface->viewportRect(),rect);
                    const auto local = surface->mapFromScene(canvasPoint) * w->effectiveDevicePixelRatio();
                    const auto hit = landremote::render::ClientPxToRemoteNormalized(layout,local.x(),local.y());
                    QVERIFY(hit.insideVideo);
                    zoomedWheel = {hit.normX,hit.normY};
                }
                surface->setActualSize(false);
                // Exercise both native restore paths with the same synthetic stream.
                if (readOnly) {
                    w->showMaximized();
                    QTRY_COMPARE(w->visibility(),QWindow::Maximized);
                    maximizedSize = w->size();
                }
                client->toggleFullscreen();
                QTRY_COMPARE(w->visibility(),QWindow::FullScreen);
                MONITORINFO monitor{sizeof(monitor)};
                QVERIFY(GetMonitorInfoW(MonitorFromWindow(replayForeground,MONITOR_DEFAULTTONEAREST),&monitor));
                RECT bounds{};
                QVERIFY(GetClientRect(replayForeground,&bounds));
                QCOMPARE(bounds.right,monitor.rcMonitor.right-monitor.rcMonitor.left);
                QCOMPARE(bounds.bottom,monitor.rcMonitor.bottom-monitor.rcMonitor.top);
                for (int x : {0,int(bounds.right/2),int(bounds.right-1)}) {
                    QCOMPARE(nativeHit(x,0),HTCLIENT);
                    QCOMPARE(nativeHit(x,bounds.bottom-1),HTCLIENT);
                }
                QCOMPARE(nativeHit(40,20),HTCLIENT);
            }
            const auto &au = corpus.units[i];
            QByteArray data(32,0);
            qToLittleEndian<qint64>(base+i,data.data()+8);
            qToLittleEndian<quint64>(i+1,data.data()+16);
            data[24] = i == 0 ? 3 : 1;
            data += corpus.bytes.sliced(au.start,au.size);
            peer->write(viewer::frame(viewer::Video,data));
            peer->flush();
            QTest::qWait(i ? 22 : 120);
        }
        QTRY_VERIFY2_WITH_TIMEOUT(surface->frameWidth() > 0,qPrintable(client->error()),4000);
        checkViewport(201);
        client->toggleFullscreen();
        if (readOnly) {
            QTRY_COMPARE(w->visibility(),QWindow::Maximized);
            QTRY_COMPARE(w->size(),maximizedSize);
            w->showNormal();
        }
        QTRY_COMPARE(w->visibility(),QWindow::Windowed);
        QTRY_COMPARE(w->size(),QSize(641,401));
        // No further AUs. Every crop must make it all the way through swap
        // without clearing the visible surface or manufacturing a new seq.
        QSignalSpy lost(surface, &ViewerSurface::surfaceLost);
        client->setScaleMode("actual_1to1");
        QTRY_VERIFY(cropShown());
        QVERIFY(surface->shownLayout()->is1To1PixelExact);
        client->setScrollPosition(123. / LR_FRAME_WIDTH, 87. / LR_FRAME_HEIGHT);
        QTRY_VERIFY(cropShown());
        QCOMPARE(surface->shownLayout()->sourceRectPx.x, 123.);
        QCOMPARE(surface->shownLayout()->sourceRectPx.y, 87.);
        QCOMPARE(client->normalized({0,0}), std::optional<QPointF>(QPointF(123./(LR_FRAME_WIDTH-1),87./(LR_FRAME_HEIGHT-1))));
        client->setScaleMode("fill");
        QTRY_VERIFY(cropShown());
        QCOMPARE(surface->shownLayout()->mode, landremote::render::ScaleMode::Fill);
        client->setScaleMode("fit");
        QTRY_VERIFY(cropShown());
        QCOMPARE(lost.count(),0);
        QCOMPARE(surface->frameWidth(),int(LR_FRAME_WIDTH));
        QCOMPARE(surface->frameHeight(),int(LR_FRAME_HEIGHT));
        QCOMPARE(surface->feed()->stats().rejected,quint64(0));
        QVERIFY(firstCursorOwnership.has_value());
        QCOMPARE(*firstCursorOwnership,!readOnly);
        HCURSOR local = LoadCursorW(nullptr,IDC_CROSS);
        HCURSOR hand = LoadCursorW(nullptr,IDC_HAND);
        SetCursor(local);
        int serial = 0;
        auto sendCursor = [&](QJsonObject cursor) {
            for (auto field : {"width","height","hotX","hotY"}) cursor.insert(field,0);
            send(viewer::Cursor,cursor);
            send(viewer::Telemetry,{{"fps",++serial},{"bitrateKbps",0},{"rttMs",0},{"width",LR_FRAME_WIDTH},
                                    {"height",LR_FRAME_HEIGHT},{"droppedFrames",0},{"pipeDrops",0}});
            QTRY_COMPARE_WITH_TIMEOUT(client->telemetry()["fps"].toInt(),serial,1000);
        };
        sendCursor({{"reset",true},{"visible",false}});
        QCOMPARE(canvasOwnsCursor(),!readOnly);
        QCOMPARE(GetCursor(),readOnly ? local : nullptr);
        sendCursor({{"visible",true},{"system",12}});
        QCOMPARE(canvasOwnsCursor(),!readOnly);
        QCOMPARE(GetCursor(),readOnly ? local : hand);
        QTest::qWait(250); // one 190 ms heartbeat with no new frame
        QCOMPARE(canvasOwnsCursor(),!readOnly);
        QCOMPARE(GetCursor(),readOnly ? local : hand);
        if (!readOnly) {
            // Even a client hit in the title bar is outside the mapped canvas.
            const auto title = w->findChild<QQuickItem *>("viewerTitleBar");
            QVERIFY(title);
            pointer.client = {qRound(w->property("captionEnd").toReal() * w->devicePixelRatio()) + 2,
                              qRound(title->height() * w->devicePixelRatio() / 2)};
            QCOMPARE(nativeHit(pointer.client.x, pointer.client.y), HTCLIENT);
            QVERIFY(!canvasOwnsCursor());

            pointer.client = {1, 100};
            const auto p = pointer.screen();
            SendMessageW(replayForeground, WM_NCMOUSEMOVE, HTLEFT, MAKELPARAM(p.x, p.y));
            sendCursor({{"visible",false},{"inVideo",true}});
            client->setLocalCursorOverlay(true);
            QCOMPARE(GetCursor(), resize);
            client->setLocalCursorOverlay(false);
            client->setLocalUiActive(true);
            client->setLocalUiActive(false);
            QVERIFY(!canvasOwnsCursor());
            QCOMPARE(GetCursor(), resize);

            SendMessageW(replayForeground, WM_ENTERSIZEMOVE, 0, 0);
            RECT proposed{};
            QVERIFY(GetWindowRect(replayForeground, &proposed));
            SendMessageW(replayForeground, WM_SIZING, WMSZ_LEFT, reinterpret_cast<LPARAM>(&proposed));
            SendMessageW(replayForeground, WM_NCMOUSELEAVE, 0, 0);
            pointer.client = {100, 100};
            sendCursor({{"visible",true},{"system",2}});
            QTest::qWait(250);
            QVERIFY(!canvasOwnsCursor());
            QCOMPARE(GetCursor(), resize);
            SendMessageW(replayForeground, WM_EXITSIZEMOVE, 0, 0);
            QCOMPARE(GetCursor(), LoadCursorW(nullptr, IDC_IBEAM));
            QVERIFY(canvasOwnsCursor());

            client->setLocalUiActive(true);
            QVERIFY(!canvasOwnsCursor());
            SetCursor(local);
            sendCursor({{"visible",false}});
            QCOMPARE(GetCursor(),local);
            client->setLocalUiActive(false);
            QVERIFY(canvasOwnsCursor());
            QCOMPARE(GetCursor(),HCURSOR{});
            sendCursor({{"visible",true},{"system",12}});
            send(viewer::SessionState,sessionState(true));
            QTRY_VERIFY(client->session()["readOnly"].toBool());
            QVERIFY(!canvasOwnsCursor());
            sendCursor({{"visible",true},{"system",2}});
            send(viewer::SessionState,sessionState(false));
            QTRY_VERIFY(!client->session()["readOnly"].toBool());
            QVERIFY(canvasOwnsCursor());
            QCOMPARE(GetCursor(),HCURSOR{});
        }
        const auto beforeReconnect = hookInstalls;
        auto reconnecting = sessionState(readOnly);
        reconnecting["phase"] = "reconnecting";
        send(viewer::SessionState,reconnecting);
        QTRY_COMPARE(client->session()["phase"].toString(),"reconnecting");
        QCOMPARE(hookInstalls,beforeReconnect);
        send(viewer::SessionState,sessionState(readOnly));
        QTRY_COMPARE(client->session()["phase"].toString(),"connected");
        QCOMPARE(hookInstalls,beforeReconnect + 1);
        // Native double-click maximization also needs to survive fullscreen.
        SendMessageW(replayForeground,WM_NCLBUTTONDBLCLK,HTCAPTION,0);
        QTRY_COMPARE(w->visibility(),QWindow::Maximized);
        const auto zoomed = w->size();
        client->toggleFullscreen();
        QTRY_COMPARE(w->visibility(),QWindow::FullScreen);
        client->toggleFullscreen();
        QTRY_COMPARE(w->visibility(),QWindow::Maximized);
        QTRY_COMPARE(w->size(),zoomed);
        SendMessageW(replayForeground,WM_NCLBUTTONDBLCLK,HTCAPTION,0);
        QTRY_COMPARE_WITH_TIMEOUT(w->visibility(),QWindow::Windowed,500);
        QTRY_COMPARE_WITH_TIMEOUT(w->size(),QSize(641,401),500);
        client->closeSession();
        QTest::qWait(50);
        auto replies = peer->readAll();
        quint64 last = 0;
        int shown = 0;
        QList<int> mappedWheels;
        QList<QPair<int,bool>> buttons;
        bool hidden = false, closed = false, heartbeat = false;
        while (replies.size() >= 8) {
            quint32 n = qFromLittleEndian<quint32>(replies.constData());
            QVERIFY(replies.size() >= 8+n);
            auto kind = qFromLittleEndian<quint16>(replies.constData()+4);
            auto obj = QJsonDocument::fromJson(replies.sliced(8,n)).object();
            if (kind == viewer::PresentReceipt) {
                if (obj["shown"].toBool()) {
                    quint64 seq = obj["seq"].toInteger();
                    QVERIFY(seq && seq >= last && seq <= 60);
                    QCOMPARE(obj["receivedNs"].toInteger(),base+qint64(seq)-1);
                    QCOMPARE(obj["width"].toInt(),LR_FRAME_WIDTH);
                    QCOMPARE(obj["height"].toInt(),LR_FRAME_HEIGHT);
                    if (seq != last) ++shown;
                    else if (obj["active"].toBool()) heartbeat = true;
                    last = seq;
                } else if (shown) hidden = true;
            }
            if (kind == viewer::CloseSession) closed = true;
            if (kind == viewer::Pointer && obj["kind"] == "button")
                buttons.append({obj["button"].toInt(),obj["down"].toBool()});
            if (kind == viewer::Pointer && obj["kind"] == "wheel") {
                const int tag = obj["wheelX"].toInt();
                const double edge = tag % 100 == 1 ? 0.0 : 1.0;
                const auto expected = tag == 304 ? hudWheel : tag == 303 ? zoomedWheel : QPointF(edge,edge);
                QCOMPARE(obj["x"].toDouble(),expected.x());
                QCOMPARE(obj["y"].toDouble(),expected.y());
                if (tag == 303 || tag == 304) QCOMPARE(obj["wheelY"].toInt(),120);
                mappedWheels.append(tag);
            }
            replies.remove(0,n+8);
        }
        QList<QPair<int,bool>> expectedButtons;
        if (!readOnly) expectedButtons = {{1,true},{1,false},{2,true},{2,false},{1,true},{1,false}};
        QCOMPARE(buttons,expectedButtons);
        QCOMPARE(mappedWheels,(readOnly ? QList<int>{} : QList<int>{101,102,304,303,201,202}));
        QVERIFY(heartbeat);
        QVERIFY2(shown >= 20 && last >= 50 && hidden && closed,
                 qPrintable(QString("shown=%1 last=%2 hidden=%3 closed=%4").arg(shown).arg(last).arg(hidden).arg(closed)));
    }
#endif
    void wireFormat() {
        using namespace viewer;
        landremote::render::FrameMeta meta{-9007199254740993LL,1796754898000000001LL,
                                           18446744073709551615ULL,true,2560,1600};
        QByteArray payload = receipt(meta,true,false);
        QVERIFY(payload.contains("\"captureNs\":-9007199254740993,"));
        QVERIFY(payload.contains("\"receivedNs\":1796754898000000001,"));
        QVERIFY(payload.contains("\"seq\":18446744073709551615,"));
        auto bytes = frame(PresentReceipt,payload);
        QCOMPARE(bytes.left(8).toHex(), QByteArray::number(payload.size(),16)+"00000002000000");
        QCOMPARE(bytes.mid(8),payload);
        QCOMPARE(frame(ClearInput,"{}").toHex(),"02000000050000007b7d");
        QCOMPARE(int(SetMediaPrefs),13);
        QCOMPARE(int(SetAudioVolume),14);
        QCOMPARE(int(SetHudPrefs),15);
        QCOMPARE(int(MediaState),22);
        QCOMPARE(int(SetClipboardSync),25);
        QCOMPARE(int(ClipboardState),26);
    }

private:
    void multiViewerLifecycle(const QByteArray &scenario) {
        const QString a(64, '1'), b(64, '2');
        const auto prefix = "landremote-qt-viewer-" + QString::fromLatin1(scenario) + "-";
        QLocalServer serverA, serverB;
        QVERIFY(serverA.listen(prefix + a));
        QVERIFY(serverB.listen(prefix + b));
        Workbench ui(scenario);
        auto *w = ui.window;
        auto &bridge = ui.bridge;
        QVERIFY(w);
        QSignalSpy starts(&bridge, &Bridge::viewerSessionStarted);
        QSignalSpy stops(&bridge, &Bridge::viewerSessionEndedFor);
        QSignalSpy last(&bridge, &Bridge::viewerSessionEnded);
        QTRY_VERIFY(bridge.available() && !bridge.busy());
        QCOMPARE(bridge.devices().size(), 2);
        const auto focused = [&](const QString &expected) {
            int owners = 0;
            for (const auto &value : bridge.viewerSessions()) {
                const auto row = value.toMap();
                const bool active = row["deviceId"].toString() == expected;
                if (row["focused"].toBool() != active || row["audioActive"].toBool() != active) return false;
                owners += active;
            }
            return owners == (expected.isEmpty() ? 0 : 1);
        };
        w->setProperty("selectedId", a);
        QVERIFY(click(w, "deviceAction"));
        QTRY_VERIFY(serverA.hasPendingConnections());
        ViewerWire wireA{serverA.nextPendingConnection()};
        QTRY_COMPARE(wireA.count(viewer::Hello), 1);
        wireA.send(viewer::SessionState, sessionState(false));
        QPointer<QQuickWindow> first = ui.viewerWindow(a);
        QVERIFY(first && first->isVisible());
        QTRY_VERIFY(first->property("canControl").toBool() && focused(a) && !bridge.busy());
        QCOMPARE(bridge.devices().at(1).toMap()["phase"].toString(), "ready");
        w->setProperty("selectedId", b);
        QVERIFY(click(w, "readOnlyAction"));
        QTRY_VERIFY(serverB.hasPendingConnections());
        ViewerWire wireB{serverB.nextPendingConnection()};
        QTRY_COMPARE(wireB.count(viewer::Hello), 1);
        wireB.send(viewer::SessionState, sessionState(true));
        QPointer<QQuickWindow> second = ui.viewerWindow(b);
        QVERIFY(second && first && second != first && second->isVisible() && first->isVisible());
        QTRY_VERIFY(second->isActive() && focused(b) && !bridge.busy());
        QCOMPARE(starts.size(), 2);
        QCOMPARE(bridge.viewerSessions().size(), 2);
        for (const auto &row : bridge.viewerSessions()) QVERIFY(!row.toMap().contains("token"));
        const auto firstSession = starts.at(0).first().toMap()["sessionId"].toString();
        const auto secondSession = starts.at(1).first().toMap()["sessionId"].toString();
        QVERIFY(!firstSession.isEmpty() && !secondSession.isEmpty() && firstSession != secondSession);
        QVERIFY(stops.isEmpty() && last.isEmpty());

        auto *list = w->findChild<QQuickItem *>("deviceList");
        QVERIFY(list);
        const auto rowItem = [&](const QString &name) {
            return visibleItem(list, [&](QQuickItem *item) { return item->objectName() == name; });
        };
        const auto badge = [&](const QString &id) {
            const auto *item = rowItem("viewerStatus." + id);
            return item ? item->property("text").toString() : QString{};
        };
        QTRY_COMPARE(badge(a), "控制中");
        QTRY_COMPARE(badge(b), "只读观察");
        QVERIFY(rowItem("revealViewer." + a) && rowItem("revealViewer." + b));
        auto reconnecting = sessionState(false);
        reconnecting["phase"] = "reconnecting";
        wireA.send(viewer::SessionState, reconnecting);
        QTRY_COMPARE(badge(a), "重连中");
        QCOMPARE(badge(b), "只读观察");
        wireA.send(viewer::SessionState, sessionState(false));
        QTRY_COMPARE(badge(a), "控制中");
        saveFixtureImage(w, "viewer-multi-workbench.png");

        // Leaving the viewer set revokes both, even while the workbench
        // selection still points at a live session.
        w->requestActivate();
        QTRY_VERIFY(w->isActive() && focused({}) && !bridge.busy());
        w->setProperty("selectedId", a);
        QVERIFY(click(w, "deviceAction"));
        QTRY_VERIFY(first->isActive() && focused(a) && !bridge.busy());
        const auto reveals = ui.fixture.requests("reveal");
        QCOMPARE(reveals.size(), 1);
        QCOMPARE(reveals.first()["deviceId"].toString(), a);
        QCOMPARE(ui.fixture.requests("start").size(), 2);
        second->requestActivate();
        QTRY_VERIFY(second->isActive() && focused(b) && !bridge.busy());
        const auto focus = ui.fixture.requests("set-focused-viewer");
        QVERIFY(!focus.isEmpty());
        QCOMPARE(focus.last()["deviceId"].toString(), b);
        QCOMPARE(focus.last()["sessionId"].toString(), secondSession);

        auto *exit = ui.shell.findChild<QAction *>("trayExitViewerFullscreen");
        auto *controllerA = first->findChild<RemoteViewerController *>();
        auto *controllerB = second->findChild<RemoteViewerController *>();
        QVERIFY(exit && controllerA && controllerB && controllerA != controllerB);
        controllerA->toggleFullscreen();
        controllerB->toggleFullscreen();
        QTRY_VERIFY(first->visibility() == QWindow::FullScreen && second->visibility() == QWindow::FullScreen);
        QTRY_VERIFY(exit->isVisible());
        exit->trigger();
        QTRY_COMPARE(first->visibility(), QWindow::Windowed);
        QTRY_COMPARE(second->visibility(), QWindow::Windowed);
        QTRY_VERIFY(!exit->isVisible() && !bridge.busy());

        bridge.setAudioMuted(true);
        QTRY_VERIFY(bridge.audioMuted() && !bridge.busy());
        QCOMPARE(bridge.viewerSessions().size(), 2); // ACK without membership.
        QCOMPARE(ui.viewerWindow(a), first.data());
        QCOMPARE(ui.viewerWindow(b), second.data());
        first->close();
        QTRY_COMPARE(stops.size(), 1);
        QCOMPARE(stops.first().first().toString(), a);
        QTRY_VERIFY(!first && !ui.viewerWindow(a));
        QVERIFY(last.isEmpty() && bridge.hasActiveViewer() && bridge.canDisconnect());
        QVERIFY(second && second->isVisible() && ui.viewerWindow(b) == second);
        QCOMPARE(bridge.viewerSessions().size(), 1);
        QCOMPARE(bridge.viewerSessions().first().toMap()["sessionId"].toString(), secondSession);
        const auto requests = ui.fixture.requests("stop-viewer");
        QCOMPARE(requests.size(), 1);
        QCOMPARE(requests.first()["deviceId"].toString(), a);
        QCOMPARE(requests.first()["sessionId"].toString(), firstSession);
        QCOMPARE(wireB.count(viewer::CloseSession), 0);
        reconnecting["readOnly"] = true;
        reconnecting["controlAuthorized"] = false;
        wireB.send(viewer::SessionState, reconnecting);
        QTRY_COMPARE(badge(b), "重连中");
        wireB.send(viewer::SessionState, sessionState(true));
        QTRY_COMPARE(badge(b), "只读观察");

        bridge.stopViewerFor(b);
        QTRY_COMPARE(last.size(), 1);
        QCOMPARE(stops.size(), 2);
        QCOMPARE(stops.last().first().toString(), b);
        QTRY_VERIFY(!second && !ui.viewerWindow(b));
        QVERIFY(bridge.viewerSessions().isEmpty() && !bridge.hasActiveViewer());
        QCOMPARE(starts.size(), 2);
        QCOMPARE(ui.fixture.requests("stop-viewer").size(), 2);
        QVERIFY(bridge.canDisconnect() && w->isVisible());
        bridge.shutdown();
        QTRY_COMPARE(ui.stopped.size(), 1);
    }
private slots:
    void viewerLifecycle_data() {
        QTest::addColumn<QByteArray>("scenario");
        QTest::newRow("normal") << QByteArray("viewer");
        QTest::newRow("other-peer-settings") << QByteArray("viewer-warning");
        QTest::newRow("multi-host") << QByteArray("multi-viewer-") + QUuid::createUuid().toByteArray(QUuid::Id128);
    }
    void viewerLifecycle() {
        QFETCH(QByteArray, scenario);
        if (scenario.startsWith("multi-viewer-")) return multiViewerLifecycle(scenario);
        Fixture f(scenario);
        Bridge b;
        QSignalSpy started(&b,&Bridge::viewerSessionStarted), ended(&b,&Bridge::viewerSessionEnded);
        SyntheticTrayShell shell(b);
        QQmlApplicationEngine engine;
        engine.setInitialProperties({{"bridge",QVariant::fromValue(&b)},{"shell",QVariant::fromValue(&shell)}});
        engine.load(QUrl("qrc:/desktop/ui/Main.qml"));
        QVERIFY(!engine.rootObjects().isEmpty());
        auto *workbench = qobject_cast<QQuickWindow *>(engine.rootObjects().first());
        QVERIFY(workbench);
        shell.attach(workbench,false);
        workbench->show();
        b.open(f.dir.path());
        QTRY_VERIFY(b.available());
        workbench->setProperty("selectedId","synthetic-id");
        auto *watch = workbench->findChild<QObject *>("readOnlyAction");
        QVERIFY(watch && watch->property("visible").toBool());
        QVERIFY(QMetaObject::invokeMethod(watch,"clicked"));
        QTRY_VERIFY(!b.busy());
        QCOMPARE(started.size(),1);
        QCOMPARE(started.first().first().toMap()["deviceId"].toString(), "synthetic-id");
        if (scenario == "viewer-warning") {
            QCOMPARE(b.devices().size(), 2);
            QVERIFY(b.message().contains("other-id"));
        }
        QVERIFY(f.trace().contains("\"readOnly\":true"));
        QVERIFY(started.first().first().toMap()["readOnly"].toBool());
        // The same one-use descriptor in the next snapshot must not reopen it.
        QTRY_COMPARE_WITH_TIMEOUT(f.operations().count("snapshot"),2,4000);
        QCOMPARE(started.size(),1);
        auto *viewer = workbench->property("viewer").value<QQuickWindow *>();
        QVERIFY(viewer && viewer->isVisible() && !viewer->transientParent());
        auto *controller = viewer->findChild<RemoteViewerController *>();
        auto *button = viewer->findChild<QQuickItem *>("fullscreenButton");
        QVERIFY(controller && button);
        QCOMPARE(button->property("hint").toString(), "Ctrl+Alt+F");
        auto custom = b.defaultViewerShortcuts();
        custom["fullscreen"] = "Ctrl+Shift+F11";
        custom["mute"] = "disabled";
        QTRY_VERIFY(!b.busy());
        b.setViewerShortcuts(custom);
        QTRY_COMPARE(controller->shortcuts(), custom);
        QCOMPARE(button->property("hint").toString(), "Ctrl+Shift+F11");
        auto *mute = viewer->findChild<QQuickItem *>("audioMenuMute");
        QVERIFY(mute && mute->property("hint").toString().isEmpty());
        auto *exitFullscreen = shell.findChild<QAction *>("trayExitViewerFullscreen");
        auto *hint = viewer->findChild<QQuickItem *>("fullscreenExitHint");
        QVERIFY(exitFullscreen && hint);
        QCOMPARE(exitFullscreen->text(), "退出远控全屏");
        QVERIFY(!exitFullscreen->isVisible() && !hint->isVisible());
        custom["fullscreen"] = "disabled";
        QTRY_VERIFY(!b.busy());
        b.setViewerShortcuts(custom);
        QTRY_COMPARE(controller->shortcuts(), custom);
        const auto bounds = viewer->geometry();
        QVERIFY(click(viewer, "quickSettingsButton"));
        QTRY_VERIFY(button->isVisible());
        QVERIFY(click(viewer, "fullscreenButton"));
        QTRY_COMPARE(viewer->visibility(), QWindow::FullScreen);
        QTRY_VERIFY(exitFullscreen->isVisible() && hint->isVisible());
        QVERIFY(hint->property("text").toString().contains("系统托盘「退出远控全屏」"));
        QVERIFY(!hint->isEnabled());
        QCOMPARE(hint->opacity(), 1.);
        QTest::keyClick(viewer, Qt::Key_Escape);
        QTest::keyClick(viewer, Qt::Key_F11, Qt::ControlModifier | Qt::ShiftModifier);
        QTRY_VERIFY(!hint->isVisible());
        QCOMPARE(hint->opacity(), 0.);
        QCOMPARE(viewer->visibility(), QWindow::FullScreen);
        QVERIFY(exitFullscreen->isVisible() && !button->isVisible());
        exitFullscreen->trigger();
        QTRY_COMPARE(viewer->visibility(), QWindow::Windowed);
        QTRY_COMPARE(viewer->geometry(), bounds);
        QVERIFY(!exitFullscreen->isVisible());
        // Removing the tray while its action is the only exit must restore the
        // previous geometry. Do not accept a subsequent entry until reachable.
        controller->toggleFullscreen();
        QTRY_VERIFY(exitFullscreen->isVisible() && hint->isVisible());
        shell.reachable = false;
        emit b.changed();
        QTRY_COMPARE(viewer->visibility(), QWindow::Windowed);
        QTRY_COMPARE(viewer->geometry(), bounds);
        QVERIFY(!exitFullscreen->isVisible() && !hint->isVisible());
        QVERIFY(click(viewer, "quickSettingsButton"));
        QTRY_VERIFY(button->isVisible() && !button->isEnabled());
        shell.reachable = true;
        emit b.changed();
        QTRY_VERIFY(button->isEnabled());
        QTest::keyClick(viewer, Qt::Key_Escape);
        viewer->close();
        QTRY_COMPARE(ended.size(),1);
        QVERIFY(workbench->isVisible());
        QVERIFY(b.canDisconnect());
        QCOMPARE(f.operations().count("disconnect"),0);
        QCOMPARE(f.operations().count("stop-viewer"),1);
        QSignalSpy done(&b,&Bridge::shutdownComplete);
        b.shutdown(); QTRY_COMPARE(done.size(),1);
    }

    void pointerMovePacing() {
        using namespace viewer;
        using namespace std::chrono_literals;
        WriteQueue queue;
        auto now = WriteQueue::Clock::time_point{};
        quint64 ticket = 0;
        auto move = [&](int x) { return queue.enqueue({Pointer, QByteArray::number(x), ++ticket, true}); };
        QVERIFY(move(0));
        auto first = queue.take(now);
        QVERIFY(first && first->bytes == "0");
        for (int x = 1; x <= 5; ++x) {
            now += 1ms;
            QVERIFY(move(x));
            QVERIFY(!queue.take(now));
        }
        QVERIFY(queue.deadline() && *queue.deadline() == now + 1ms);
        now += 1ms;
        auto last = queue.take(now);
        QVERIFY(last && last->bytes == "5");
        now += 20ms;
        QVERIFY(move(6));
        auto idle = queue.take(now);
        QVERIFY(idle && idle->bytes == "6");

        for (auto type : {Pointer, Pointer, Pointer, Key, PresentReceipt, SendSAS, FileDrop, ClearInput, CloseSession}) {
            QVERIFY(move(7));
            QVERIFY(move(8));
            QVERIFY(!queue.take(now));
            QVERIFY(queue.enqueue({type, "barrier", ++ticket, false}));
            auto before = queue.take(now);
            QVERIFY(before && before->bytes == "8");
            auto barrier = queue.take(now);
            QVERIFY(barrier && barrier->type == type && barrier->bytes == "barrier");
            QVERIFY(!queue.take(now + 10ms));
        }
    }

    void pointerMoveCoalescing() {
        using namespace viewer;
        QLocalServer server;
        QVERIFY(server.listen("landremote-qt-viewer-" + QUuid::createUuid().toString(QUuid::WithoutBraces)));
        ViewerPipeClient client([](auto) {}, [](auto, auto) {}, [] {});
        auto bytes = [](Message type, const QJsonObject &payload) {
            return frame(type, QJsonDocument(payload).toJson(QJsonDocument::Compact));
        };
        QByteArray expected = bytes(Hello, {});
        auto move = [](int n) -> QJsonObject { return {{"kind","move"},{"x",n / 1000.0},{"y",0.5}}; };
        auto moves = [&](int first, int last) {
            for (int i = first; i <= last; ++i) client.send(Pointer, move(i));
            expected += bytes(Pointer, move(last));
        };
        auto barrier = [&](Message type, QJsonObject data = {}) {
            client.send(type, data);
            expected += bytes(type, data);
        };
        // Queue before starting the writer so the result is independent of thread scheduling.
        moves(0, 700);
        barrier(Pointer, {{"kind","button"},{"button",1},{"down",true}});
        moves(701, 705);
        barrier(Pointer, {{"kind","wheel"},{"wheelY",120}});
        moves(706, 710);
        barrier(Pointer, {{"kind","button"},{"button",1},{"down",false}});
        moves(711, 715);
        barrier(Key, {{"usage",4},{"down",true}});
        moves(716, 717);
        client.sendClearInput();
        expected += bytes(ClearInput, {});
        moves(718, 719);
        barrier(SendSAS);
        client.start(server.fullServerName(), {});
        QTRY_VERIFY(server.hasPendingConnections());
        auto *peer = server.nextPendingConnection();
        peer->write(bytes(SessionState, sessionState(false)));
        peer->flush();
        QTRY_COMPARE(peer->bytesAvailable(), expected.size());
        QCOMPARE(peer->readAll(), expected);

        // The live writer must deliver the tail without another enqueue to wake it.
        QByteArray burst;
        QObject collector;
        connect(peer, &QLocalSocket::readyRead, &collector, [&] { burst += peer->readAll(); });
        for (int i = 720; i <= 999; ++i) client.send(Pointer, move(i));
        QTRY_VERIFY_WITH_TIMEOUT(burst.endsWith(bytes(Pointer, move(999))), 1500);
        client.send(CloseSession);
        QTRY_VERIFY(burst.endsWith(bytes(CloseSession, {})));
    }

    void fullscreenWithoutPresentation() {
        // Offscreen QPA has no HWND. Exercise both the hook and QML on the same
        // never-switched desktop, with no global key injection or video corpus.
        if (QGuiApplication::platformName() == "offscreen")
            return runOnPrivateDesktop({"fullscreenWithoutPresentation","workspaceWindow"}, "software");
        QVERIFY(onReplayDesktop());
        RemoteViewerController::registerTypes();
        QLocalServer server;
        QVERIFY(server.listen("landremote-qt-viewer-" + QUuid::createUuid().toString(QUuid::WithoutBraces)));
        QQmlApplicationEngine engine;
        const QVariantMap descriptor{{"pipeName",server.fullServerName()},{"readOnly",false},{"token",QString(64,'a')}};
        engine.setInitialProperties({{"descriptor",descriptor}});
        engine.load(QUrl("qrc:/desktop/ui/RemoteViewerWindow.qml"));
        auto *window = qobject_cast<QQuickWindow *>(engine.rootObjects().value(0));
        QVERIFY(window && QMetaObject::invokeMethod(window,"start"));
        auto *surface = window->findChild<ViewerSurface *>();
        auto *mouse = window->findChild<QQuickItem *>("canvasMouse");
        auto *client = window->findChild<RemoteViewerController *>();
        QVERIFY(surface && mouse && client);
        const auto hwnd = reinterpret_cast<HWND>(window->winId());
        QScopedValueRollback foreground(replayForeground,hwnd);
        QTRY_VERIFY(server.hasPendingConnections());
        ViewerWire wire{server.nextPendingConnection()};
        wire.send(viewer::SessionState,sessionState(false));
        QTRY_VERIFY(window->property("canControl").toBool() && window->isExposed());

        auto chord = [&](bool captured, QWindow::Visibility expected) {
            QTest::mouseMove(window,centerOf(mouse));
            QTRY_VERIFY(window->isActive() && surface->hasActiveFocus() && !client->localUiActive());
            QVERIFY(mouse->property("containsMouse").toBool());
            QSignalSpy changes(window, &QWindow::visibilityChanged);
            // Only edges passed on by the installed callback can reach Qt.
            auto edge = [&](DWORD vk, DWORD scan, int key, bool down, Qt::KeyboardModifiers mods, bool repeat = false) {
                QVERIFY(installedKeyboardProc);
                const auto result = hookEdge(vk,scan,down);
                QCOMPARE(result,captured ? 1 : 42);
                if (result == 42) QTest::simulateEvent(window,down,key,mods,{},repeat);
            };
            const auto ctrlAlt = Qt::ControlModifier | Qt::AltModifier;
            edge(VK_LCONTROL,0x1d,Qt::Key_Control,true,Qt::ControlModifier);
            edge(VK_LMENU,0x38,Qt::Key_Alt,true,ctrlAlt);
            edge('F',0x21,Qt::Key_F,true,ctrlAlt);
            edge('F',0x21,Qt::Key_F,true,ctrlAlt,true);
            edge('F',0x21,Qt::Key_F,false,ctrlAlt);
            edge(VK_LMENU,0x38,Qt::Key_Alt,false,Qt::ControlModifier);
            edge(VK_LCONTROL,0x1d,Qt::Key_Control,false,Qt::NoModifier);
            QTRY_COMPARE(window->visibility(),expected);
            QCoreApplication::processEvents();
            QCOMPARE(changes.count(),1);
            QCOMPARE(QGuiApplication::keyboardModifiers(),Qt::NoModifier);
        };
        chord(false,QWindow::FullScreen);
        chord(false,QWindow::Windowed);
        QCOMPARE(wire.count(viewer::Key),0);
        QCOMPARE(wire.count(viewer::PresentReceipt),0);

        // One swap establishes capture. No more frames arrive, even after reactivation.
        surface->framePresented({0,0,1,false,1280,720});
        QTRY_COMPARE(wire.count(viewer::Key),1); // Lock-state sync on capture.
        const auto sync = QJsonDocument::fromJson(wire.payloads.value(viewer::Key)).object();
        QCOMPARE(sync["usage"].toInt(-1),0);
        chord(true,QWindow::FullScreen);
        QTRY_COMPARE(wire.count(viewer::Key),5);
        // The passive fullscreen hint must not swallow either edge of Esc.
        QVERIFY(installedKeyboardProc);
        QCOMPARE(hookEdge(VK_ESCAPE, 0x01, true), 1);
        QCOMPARE(hookEdge(VK_ESCAPE, 0x01, false), 1);
        QTRY_COMPARE(wire.count(viewer::Key),7);
        QCOMPARE(window->visibility(), QWindow::FullScreen);
        QList<int> edges;
        for (const auto &bytes : wire.payloads.values(viewer::Key)) {
            const auto key = QJsonDocument::fromJson(bytes).object();
            const int usage = key["usage"].toInt();
            if (usage) edges.prepend(key["down"].toBool() ? usage : -usage);
        }
        QCOMPARE(edges,QList<int>({0xe0,0xe2,-0xe0,-0xe2,0x29,-0x29})); // Ctrl, Alt and Escape.

        const auto clears = wire.count(viewer::ClearInput);
        QWindow other;
        other.show();
        replayForeground = reinterpret_cast<HWND>(other.winId());
        SetActiveWindow(replayForeground);
        QTRY_VERIFY(other.isActive() && !window->isActive());
        QTRY_VERIFY(wire.count(viewer::ClearInput) > clears);
        const auto receipts = wire.count(viewer::PresentReceipt);
        replayForeground = hwnd;
        SetActiveWindow(hwnd);
        QTRY_VERIFY(window->isActive());
        chord(false,QWindow::Windowed);
        QTest::qWait(230); // Cross a heartbeat while the presentation lease is still revoked.
        QCOMPARE(wire.count(viewer::PresentReceipt),receipts);
        wire.send(viewer::SessionState,sessionState(true));
        QTRY_VERIFY(client->session()["readOnly"].toBool());
        chord(false,QWindow::FullScreen);
        client->closeSession();
        QTRY_COMPARE(wire.count(viewer::CloseSession),1);
        QCOMPARE(wire.count(viewer::Key),7);
    }

    void workspaceWindow() {
        QVERIFY(onReplayDesktop());
        QQuickWindow window;
        window.setFlags(Qt::Window | Qt::FramelessWindowHint);
        window.create();
        Frameless::attach(&window);
        RemoteViewerWin native(&window);
        QVector<QRect> saves;
        native.boundsChanged = [&](QRect r) { saves.append(r); };
        const auto hwnd = reinterpret_cast<HWND>(window.winId());
        const auto physical = [hwnd] {
            RECT rect{};
            GetWindowRect(hwnd, &rect);
            return QRect(rect.left,rect.top,rect.right-rect.left,rect.bottom-rect.top);
        };
        QVERIFY(native.restoreWindowBounds(nullptr, QRect{}));
        const auto provisional = physical();
        QVERIFY(provisional.isValid());
        window.showNormal();
        QTRY_VERIFY(window.isExposed());
        native.saveWindowBounds();
        QVERIFY(saves.isEmpty());
        native.tightenWindowBounds({1920,1080});
        const auto adjusted = physical();
        QVERIFY(adjusted.width() <= provisional.width() && adjusted.height() <= provisional.height());
        native.tightenWindowBounds({1080,1920});
        QCOMPARE(physical(), adjusted);
        QVERIFY(native.restoreWindowBounds(nullptr, adjusted));
        native.tightenWindowBounds({400,1600});
        QCOMPARE(physical(), adjusted);

        auto drag = [&](int delta) {
            SendMessageW(hwnd, WM_ENTERSIZEMOVE, 0, 0);
            const auto r = physical().translated(delta, 0);
            QVERIFY(SetWindowPos(hwnd, nullptr, r.x(), r.y(), 0, 0, SWP_NOSIZE | SWP_NOACTIVATE | SWP_NOZORDER));
            SendMessageW(hwnd, WM_EXITSIZEMOVE, 0, 0);
        };
        QVERIFY(native.restoreWindowBounds(nullptr, QRect{}));
        drag(6);
        auto moved = physical();
        native.tightenWindowBounds({480,1600});
        QCOMPARE(physical(), moved);
        drag(8);
        moved = physical();
        QVERIFY(saves.isEmpty());
        QTRY_COMPARE(saves.size(), 1);
        QCOMPARE(saves.last(), moved);
        drag(-8);
        native.setRememberBounds(false);
        native.saveWindowBounds();
        QCOMPARE(saves.size(), 1);
        native.setRememberBounds(true);
        drag(-6);
        const auto normal = physical();
        window.showFullScreen();
        QTRY_COMPARE(window.visibility(), QWindow::FullScreen);
        native.saveWindowBounds();
        QCOMPARE(saves.size(), 2);
        QCOMPARE(saves.last(), normal);
        Frameless::detach(&window);
    }

    void viewerViewport() {
        RemoteViewerController::registerTypes();
        QLocalServer server;
        QVERIFY(server.listen("landremote-qt-viewer-" + QUuid::createUuid().toString(QUuid::WithoutBraces)));
        QQmlApplicationEngine engine;
        const QVariantMap descriptor{{"pipeName",server.fullServerName()},{"readOnly",true},{"token",QString(64,'a')}};
        engine.setInitialProperties({{"descriptor",descriptor}});
        engine.load(QUrl("qrc:/desktop/ui/RemoteViewerWindow.qml"));
        QVERIFY(!engine.rootObjects().isEmpty());
        auto *window = qobject_cast<QQuickWindow *>(engine.rootObjects().first());
        QVERIFY(window && QMetaObject::invokeMethod(window,"start"));
        auto *surface = window->findChild<landremote::render::D3D11SurfaceItem *>();
        auto *client = window->findChild<RemoteViewerController *>();
        auto *button = window->findChild<QQuickItem *>("viewportModeButton");
        auto *h = window->findChild<QQuickItem *>("horizontalScrollBar");
        auto *v = window->findChild<QQuickItem *>("verticalScrollBar");
        QVERIFY(surface && client && button && h && v);
        QTRY_VERIFY(server.hasPendingConnections());
        auto *peer = server.nextPendingConnection();
        peer->write(viewer::frame(viewer::SessionState,QJsonDocument(sessionState(true)).toJson()));
        peer->flush();
        QTRY_COMPARE(client->session()["phase"].toString(),"connected");
        QTRY_VERIFY(window->isExposed());
        auto *titleBar = window->findChild<QQuickItem *>("viewerTitleBar");
        auto *quick = window->findChild<QQuickItem *>("quickSettingsButton");
        auto *popup = window->findChild<QObject *>("quickSettingsMenu");
        auto *drop = window->findChild<QQuickItem *>("canvasDropArea");
        QVERIFY(titleBar && quick && popup && drop);
        for (const auto *name : {"fullscreenHandle","fullscreenBar","fullscreenBarHover","exitFullscreenButton"})
            QVERIFY(!window->findChild<QObject *>(name));
        QVERIFY(window->flags().testFlag(Qt::FramelessWindowHint));
        QVERIFY(titleBar->isVisible());
        const auto titleDpr = window->effectiveDevicePixelRatio();
        QCOMPARE(titleBar->height(),qRound(36 * titleDpr) / titleDpr);
        QCOMPARE(surface->y(),titleBar->height());
        QCOMPARE(drop->position(),surface->position());
        QCOMPARE(drop->size(),surface->size());
        QCOMPARE(quick->parentItem(),titleBar);
        QCOMPARE(quick->property("text").toString(),"控制中心");
        QCOMPARE(quick->height(),titleBar->height()-1);
        auto *background = quick->property("background").value<QQuickItem *>();
        QVERIFY(background);
        QTest::mouseMove(window,centerOf(surface));
        QTRY_COMPARE(background->property("color").value<QColor>().alpha(),0);
        QCOMPARE(background->property("radius").toReal(),5.);
        auto previous = centerOf(quick);
        for (const auto *name : {"minimizeButton","maximizeButton","closeButton"}) {
            auto *control = window->findChild<QQuickItem *>(name);
            QVERIFY(control && control->isVisible());
            if (control->objectName() == "minimizeButton")
                QCOMPARE(quick->x()+quick->width(),control->mapToItem(titleBar,QPointF()).x());
            const auto center = centerOf(control);
            QVERIFY(center.x() > previous.x() && center.y() < titleBar->height());
            previous = center;
        }
        QVERIFY(window->property("maximizeButtonRect").toRectF().contains(
            centerOf(window->findChild<QQuickItem *>("maximizeButton"))));
        const auto normalGeometry = window->geometry();
        QTest::mouseMove(window,centerOf(quick));
        QTRY_VERIFY(client->localUiActive());
        QTRY_VERIFY(background->property("color").value<QColor>().alpha() > 0);
        QTest::mouseClick(window,Qt::LeftButton,{},centerOf(quick));
        QTRY_VERIFY(popup->property("opened").toBool());
        QCOMPARE(window->property("captionHeight").toReal(),0.);
        QVERIFY(window->property("maximizeButtonRect").toRectF().isEmpty());
        QCOMPARE(popup->property("x").toReal() + popup->property("width").toReal(),quick->x()+quick->width());
        QCOMPARE(popup->property("y").toReal(),titleBar->height()+6);
        auto *heading = window->findChild<QQuickItem *>("controlCenterHeading");
        auto *fullscreen = window->findChild<QQuickItem *>("fullscreenButton");
        QVERIFY(heading && fullscreen);
        QCOMPARE(heading->property("text").toString(),"控制中心");
        QCOMPARE(fullscreen->property("text").toString(),"进入全屏");
        auto *update = window->findChild<QQuickItem *>("remoteHostUpdateButton");
        QVERIFY(update && !update->isVisible());
        auto eligible = descriptor;
        eligible.insert("remoteHostUpdate", QVariantMap{{"eligible", true}});
        QVERIFY(window->setProperty("descriptor", eligible));
        QTRY_VERIFY(update->isVisible());
        QVERIFY(!update->isEnabled()); // Read-only viewer without an update command.
        QVERIFY(window->setProperty("descriptor", descriptor));
        QTRY_VERIFY(!update->isVisible());
        QVERIFY(click(window,"fullscreenButton"));
        QTRY_COMPARE(window->visibility(),QWindow::FullScreen);
        QVERIFY(!quick->isVisible() && !titleBar->isVisible());
        QCOMPARE(quick->parentItem(),titleBar);
        QCOMPARE(fullscreen->property("text").toString(),"退出全屏");
        auto *hint = window->findChild<QQuickItem *>("fullscreenExitHint");
        QVERIFY(hint && hint->isVisible() && !hint->isEnabled());
        QCOMPARE(hint->property("text").toString(), "按 Ctrl+Alt+F 退出全屏");
        QCOMPARE(surface->y(),0.);
        QTRY_COMPARE(surface->size(),QSizeF(window->size()));
        QCOMPARE(drop->position(),surface->position());
        QCOMPARE(drop->size(),surface->size());
        QCOMPARE(window->property("captionHeight").toReal(),0.);
        QTest::mouseMove(window,{window->width()/2,1});
        QTRY_VERIFY(!client->localUiActive() && !window->property("popupActive").toBool());
        QVERIFY(!quick->isVisible());
        QTest::keyClick(window,Qt::Key_F,Qt::ControlModifier | Qt::AltModifier);
        QTRY_COMPARE(window->geometry(),normalGeometry);
        QVERIFY(!hint->isVisible());
        auto custom = client->shortcuts();
        custom["fullscreen"] = "Ctrl+Shift+F11";
        window->setProperty("viewerShortcuts", custom);
        QTRY_COMPARE(client->shortcuts(), custom);
        QTest::keyClick(window, Qt::Key_F11, Qt::ControlModifier | Qt::ShiftModifier);
        QTRY_COMPARE(window->visibility(), QWindow::FullScreen);
        QVERIFY(hint->isVisible());
        QCOMPARE(hint->property("text").toString(), "按 Ctrl+Shift+F11 退出全屏");
        QTest::keyClick(window, Qt::Key_F11, Qt::ControlModifier | Qt::ShiftModifier);
        QTRY_COMPARE(window->geometry(),normalGeometry);
        QVERIFY(click(window,"maximizeButton"));
        QTRY_COMPARE(window->visibility(),QWindow::Maximized);
        QVERIFY(titleBar->isVisible() && quick->isVisible());
        QVERIFY(click(window,"quickSettingsButton"));
        QVERIFY(click(window,"qualityButton"));
        auto *submenu = window->findChild<QObject *>("qualityMenu");
        QVERIFY(submenu && submenu->property("visible").toBool());
        client->toggleFullscreen();
        QTRY_COMPARE(window->visibility(),QWindow::FullScreen);
        QTRY_VERIFY(!window->property("popupActive").toBool() && !submenu->property("visible").toBool());
        client->toggleFullscreen();
        QTRY_COMPARE(window->visibility(),QWindow::Maximized);
        window->showNormal();
        QTRY_COMPARE(window->geometry(),normalGeometry);
        QTRY_COMPARE(surface->height(),window->height()-titleBar->height());
        const QSize canvas = surface->physicalSize();
        // Inject the GUI swap notification for a synthetic, wider-than-canvas frame.
        surface->framePresented({0,0,1,false,canvas.width()*4,canvas.height()*2});
        const auto fit = surface->viewportRect();
        // The protocol spans the first and last pixel indices, inclusive.
        const auto pixel = 1. / window->effectiveDevicePixelRatio();
        QCOMPARE(client->normalized(fit.center() - QPointF(pixel/2,pixel/2)),std::optional<QPointF>(QPointF(.5,.5)));
        QCOMPARE(client->normalized(fit.bottomRight() - QPointF(pixel,pixel)),std::optional<QPointF>(QPointF(1,1)));
        QVERIFY(!client->normalized({fit.center().x(),fit.top()-1}));
        QVERIFY(!h->isVisible() && !v->isVisible());
        QVERIFY(click(window,"quickSettingsButton"));
        QVERIFY(click(window,"viewportModeButton"));
        QVERIFY(QMetaObject::invokeMethod(popup,"close"));
        QVERIFY(surface->actualSize() && h->isVisible() && v->isVisible());
        QCOMPARE(h->property("size").toReal(),.25);
        QCOMPARE(v->property("size").toReal(),.5);
        surface->setZoomFactor(2);
        surface->setScrollPosition(.25,.5);
        QCOMPARE(h->property("position").toReal(),.25);
        QCOMPARE(v->property("position").toReal(),.5);
        QCOMPARE(client->normalized({0,0}),std::optional<QPointF>(QPointF(
            double(canvas.width()) / (surface->frameWidth()-1), double(canvas.height()) / (surface->frameHeight()-1))));
        QVERIFY(!client->normalized({-1,0}));
        QVERIFY(!client->normalized({surface->width()+1,0}));
        auto *hud = window->findChild<QQuickItem *>("statusHud");
        QVERIFY(hud && hud->isVisible());
        QTRY_COMPARE(hud->x() + hud->width(),surface->width() - v->width() - 12);
        QTRY_COMPARE(hud->y() + hud->height(),surface->height() - h->height() - 46);
        const QPoint drag = centerOf(hud);
        const auto localDrag = surface->mapFromScene(drag);
        const double before = surface->panX();
        QTest::mousePress(window,Qt::LeftButton,{},drag);
        QTest::mouseMove(window,drag + QPoint(3,0));
        QCOMPARE(surface->panX(),before);
        QTest::mouseMove(window,drag + QPoint(12,0));
        QCOMPARE(surface->panX(),before - 12*window->effectiveDevicePixelRatio());
        QTest::mouseRelease(window,Qt::LeftButton,{},drag + QPoint(12,0));
        const auto anchor = client->normalized(localDrag).value();
        wheelAt(window, drag);
        QCOMPARE(surface->zoomFactor(),2.3);
        const auto anchored = client->normalized(localDrag).value();
        QVERIFY(std::abs(anchored.x()-anchor.x()) < 1./(surface->frameWidth()*surface->zoomFactor()));
        QVERIFY(std::abs(anchored.y()-anchor.y()) < 1./(surface->frameHeight()*surface->zoomFactor()));
        const auto thumbX = (h->property("position").toReal() + h->property("size").toReal()/2) * h->width();
        const auto thumb = h->mapToScene({thumbX,h->height()/2}).toPoint();
        const auto scrollStart = surface->panX();
        QTest::mouseMove(window,thumb);
        QTest::mousePress(window,Qt::LeftButton,{},thumb);
        QVERIFY(h->property("pressed").toBool() && client->localUiActive());
        QTest::mouseMove(window,thumb + QPoint(20,0));
        QVERIFY(surface->panX() > scrollStart);
        QTest::mouseRelease(window,Qt::LeftButton,{},thumb + QPoint(20,0));
        QVERIFY(click(window,"quickSettingsButton"));
        QVERIFY(click(window,"viewportModeButton"));
        QVERIFY(client->is1To1PixelExact() && !client->manualZoom());
        QVERIFY(click(window,"viewportFitButton"));
        QVERIFY(QMetaObject::invokeMethod(popup,"close"));
        QVERIFY(!surface->actualSize() && !h->isVisible() && !v->isVisible());
        QCOMPARE(surface->viewportRect(),fit);
        wheelAt(window, drag);
        QVERIFY(surface->actualSize());
        QCOMPARE(surface->zoomFactor(),.25*1.15);
        client->closeSession();
    }

    void viewerGeometry() {
        using namespace landremote::render;
        RemoteViewerController::registerTypes();
        QLocalServer server;
        QVERIFY(server.listen("landremote-qt-viewer-" + QUuid::createUuid().toString(QUuid::WithoutBraces)));
        QQmlApplicationEngine engine;
        engine.setInitialProperties({{"descriptor", QVariantMap{{"pipeName", server.fullServerName()},
            {"token", QString(64,'a')}, {"readOnly", false}, {"deviceName", "Viewport"}}}});
        engine.load(QUrl("qrc:/desktop/ui/RemoteViewerWindow.qml"));
        auto *w = qobject_cast<QQuickWindow *>(engine.rootObjects().value(0));
        QVERIFY(w && QMetaObject::invokeMethod(w, "start"));
        auto *client = w->findChild<RemoteViewerController *>();
        auto *surface = w->findChild<ViewerSurface *>();
        auto *menu = w->findChild<QObject *>("quickSettingsMenu");
        auto *edge = w->findChild<QQuickItem *>("edgePanSwitch");
        auto *reset = w->findChild<QQuickItem *>("resetPanButton");
        QVERIFY(client && surface && menu && edge && reset);
        QTRY_VERIFY(server.hasPendingConnections() && w->isExposed());
        ViewerWire wire{server.nextPendingConnection()};
        QTRY_COMPARE(wire.count(viewer::Hello), 1);
        const auto hello = QJsonDocument::fromJson(wire.payloads.value(viewer::Hello)).object();
        QVERIFY(!hello.contains("scaleMode") && !hello.contains("edgePanEnabled"));
        wire.send(viewer::SessionState, sessionState(false));
        QTRY_COMPARE(client->session()["phase"].toString(), "connected");
        const auto dpr = w->effectiveDevicePixelRatio();
        w->resize(qRound(1280 / dpr), qRound(720 / dpr) + 36);
        QTRY_COMPARE(surface->physicalSize(), QSize(1280,720));
        QCOMPARE(surface->y() * dpr, double(qRound(36 * dpr)));
        auto revision = client->geometryRevision();
        surface->framePresented({0,0,1,false,2560,1440});
        QVERIFY(client->geometryRevision() > revision);
        QCOMPARE(client->scaleMode(), "fit");
        QCOMPARE(client->effectiveScale(), .5);
        QVERIFY(!client->pannable() && !client->is1To1PixelExact());
        revision = client->geometryRevision();
        surface->framePresented({0,0,2,false,2560,1440});
        QCOMPARE(client->geometryRevision(), revision);
        auto roundTrip = [&](QPointF physical) {
            const auto mapped = client->normalized(physical / dpr);
            QVERIFY(mapped);
            const auto p = RemoteNormalizedToClientPx(client->viewportLayout(), mapped->x(), mapped->y());
            QCOMPARE(p.clientX, physical.x());
            QCOMPARE(p.clientY, physical.y());
        };
        roundTrip({0,0});
        roundTrip({1279,719});
        QVERIFY(click(w, "quickSettingsButton"));
        QTRY_VERIFY(menu->property("opened").toBool());
        QCOMPARE(menu->property("width").toReal(), 368.);
        QVERIFY(!edge->isVisible() && !reset->isVisible());
        QVERIFY(click(w, "viewportModeButton"));
        QCOMPARE(client->scaleMode(), "actual_1to1");
        QVERIFY(client->geometryRevision() > revision);
        QCOMPARE(client->effectiveScale(), 1.);
        QVERIFY(client->is1To1PixelExact() && client->pannable());
        QVERIFY(!edge->isVisible() && !reset->isVisible());
        QVERIFY(click(w, "viewportButton"));
        auto *viewportMenu = w->findChild<QObject *>("viewportMenu");
        QVERIFY(viewportMenu);
        QTRY_VERIFY(viewportMenu->property("opened").toBool());
        QVERIFY(edge->isVisible() && reset->isVisible());
        QCOMPARE(viewportMenu->property("width").toReal(), 368.);
        QVERIFY(!client->edgePanEnabled());
        QVERIFY(click(w, "edgePanSwitch"));
        QVERIFY(client->edgePanEnabled());
        QVERIFY(!client->edgePanStep({0,0})); // The local menu blocks canvas input.
        saveFixtureImage(w,"viewer-actual.png");
        if (qEnvironmentVariableIntValue("LANDREMOTE_QT_TEST_IMAGES") == 1) {
            QQmlExpression dark(qmlContext(w), w, "Views.Theme.darkMode = true");
            dark.evaluate();
            QVERIFY2(!dark.hasError(), qPrintable(dark.error().toString()));
            QVERIFY(w->property("darkChrome").toBool());
            saveFixtureImage(w,"viewer-actual-dark.png");
        }
        QVERIFY(click(w, "zoomInButton"));
        QVERIFY(client->manualZoom() && !client->is1To1PixelExact());
        QCOMPARE(client->effectiveScale(), 1.15);
        roundTrip({642,363});
        QVERIFY(click(w, "zoomOutButton"));
        QVERIFY(!client->manualZoom() && client->is1To1PixelExact());
        QVERIFY(click(w, "viewportMenuBack"));
        QTRY_VERIFY(menu->property("opened").toBool());
        QVERIFY(QMetaObject::invokeMethod(menu,"close"));
        QTest::mouseMove(w,centerOf(surface));
        QTRY_VERIFY(!client->localUiActive());
        const auto &layout = client->viewportLayout();
        QCOMPARE(layout.sourceRectPx.x, 640.);
        QCOMPARE(layout.sourceRectPx.y, 360.);
        client->panByDelta(517 / dpr, 273 / dpr);
        QCOMPARE(layout.sourceRectPx.x, 123.);
        QCOMPARE(layout.sourceRectPx.y, 87.);
        QCOMPARE(client->normalized({0,0}),std::optional<QPointF>(QPointF(123./2559,87./1439)));
        roundTrip({491.25,373.75});
        roundTrip({1279,719});
        revision = client->geometryRevision();
        QVERIFY(client->edgePanStep({0,0}));
        QVERIFY(client->geometryRevision() > revision);
        for (int i = 0; i < 10; ++i) client->edgePanStep({0,0});
        QCOMPARE(layout.sourceRectPx.x, 0.);
        QCOMPARE(layout.sourceRectPx.y, 0.);
        QVERIFY(!client->edgePanStep({0,0}));
        client->panByDelta(-1e6,-1e6);
        QCOMPARE(layout.sourceRectPx.x, 1280.);
        QCOMPARE(layout.sourceRectPx.y, 720.);
        QCOMPARE(client->normalized(QPointF(1279,719)/dpr),std::optional<QPointF>(QPointF(1,1)));

        const auto url = QUrl::fromLocalFile(QDir::current().filePath("sample.txt"));
        QVERIFY(!client->drop({url}, {0,0}, revision)); // A drag started before the pan.
        QVERIFY(client->drop({url}, {0,0}, client->geometryRevision()));
        QTRY_COMPARE(wire.count(viewer::FileDrop), 1);
        const auto payload = QJsonDocument::fromJson(wire.payloads.value(viewer::FileDrop)).object();
        const QJsonObject expected{{"paths", QJsonArray{url.toLocalFile()}}, {"generation",1}, {"x",1280./2559}, {"y",720./1439}};
        QCOMPARE(payload, expected);
        // Exercise the real QML drag entry, not just a synthetic controller call.
        QMimeData files;
        files.setUrls({url});
        const auto dropPoint = centerOf(surface);
        auto *zone = w->findChild<QQuickItem *>("canvasDropArea");
        QVERIFY(zone && zone->isEnabled());
        auto drag = [&](bool changeGeometry) {
            QDragEnterEvent enter(dropPoint, Qt::CopyAction, &files, Qt::LeftButton, {});
            QCoreApplication::sendEvent(w, &enter);
            QVERIFY(enter.isAccepted());
            QDragMoveEvent move(dropPoint, Qt::CopyAction, &files, Qt::LeftButton, {});
            QCoreApplication::sendEvent(w, &move);
            QVERIFY(move.isAccepted());
            QVERIFY(zone->property("containsDrag").toBool());
            QCOMPARE(zone->property("dragRevision").toULongLong(), client->geometryRevision());
            if (changeGeometry) client->panByDelta(17 / dpr, 31 / dpr);
            QDropEvent drop(dropPoint, Qt::CopyAction, &files, Qt::LeftButton, {});
            QCoreApplication::sendEvent(w, &drop);
            QVERIFY(!zone->property("containsDrag").toBool());
            QCOMPARE(drop.isAccepted(), !changeGeometry);
        };
        drag(true);
        drag(false);
        QTRY_COMPARE(wire.count(viewer::FileDrop), 2);
        const auto actualDrop = QJsonDocument::fromJson(wire.payloads.value(viewer::FileDrop)).object();
        const auto expectedPoint = client->normalized(surface->mapFromScene(dropPoint));
        QVERIFY(expectedPoint);
        QCOMPARE(actualDrop["x"].toDouble(), expectedPoint->x());
        QCOMPARE(actualDrop["y"].toDouble(), expectedPoint->y());
        QVERIFY(click(w, "quickSettingsButton"));
        QVERIFY(click(w, "viewportButton"));
        QVERIFY(click(w, "resetPanButton"));
        QCOMPARE(layout.sourceRectPx.x, 640.);
        QCOMPARE(layout.sourceRectPx.y, 360.);
        QVERIFY(click(w, "viewportMenuBack"));
        QVERIFY(click(w, "viewportFillButton"));
        QCOMPARE(client->scaleMode(), "fill");
        QCOMPARE(client->effectiveScale(), .5);
        QVERIFY(click(w, "viewportButton"));
        QVERIFY(!client->pannable() && !client->is1To1PixelExact() && !edge->isVisible());
        revision = client->geometryRevision();
        w->resize(qRound(960 / dpr), w->height());
        QTRY_COMPARE(surface->physicalSize(), QSize(960,720));
        QVERIFY(client->geometryRevision() > revision);
        QVERIFY(layout.isPannableX && !layout.isPannableY && edge->isVisible());
        QCOMPARE(layout.sourceRectPx.x, 320.);
        client->panByDelta(12.375 / dpr, -100);
        QCOMPARE(layout.sourceRectPx.x, 295.25);
        QCOMPARE(layout.sourceRectPx.y, 0.);
        roundTrip({0,0});
        roundTrip({500,250});
        roundTrip({959,719});
        QCOMPARE(viewportMenu->property("width").toReal(), 368.);
        saveFixtureImage(w,"viewer-fill.png");
        RemoteViewerController restored;
        QCOMPARE(restored.scaleMode(), "fill");
        QVERIFY(restored.edgePanEnabled());
        client->setScaleMode("invalid");
        QCOMPARE(client->scaleMode(), "fill");
        revision = client->geometryRevision();
        surface->framePresented({0,0,3,false,1920,1200});
        QVERIFY(client->geometryRevision() > revision);
        QCOMPARE(layout.sourceRectPx.x, 160.);
        QCOMPARE(layout.effectiveScale, .6);
        QVERIFY(click(w,"edgePanSwitch"));
        if (qEnvironmentVariableIntValue("LANDREMOTE_QT_TEST_IMAGES") == 1) {
            w->resize(w->minimumSize());
            QTRY_COMPARE(surface->width(),400.);
            QCOMPARE(viewportMenu->property("width").toReal(),368.);
            saveFixtureImage(w, "viewer-pan-small.png");
        }
        QVERIFY(click(w,"viewportMenuBack"));
        QVERIFY(click(w,"viewportFitButton"));
        QCOMPARE(client->scaleMode(), "fit");
        QVERIFY(!client->edgePanEnabled());
        client->closeSession();
        QTRY_COMPARE(wire.count(viewer::CloseSession), 1);
        QCOMPARE(wire.count(viewer::SetMediaPrefs), 0);
        QCOMPARE(wire.count(viewer::DisplayApply), 0);
        QCOMPARE(wire.count(viewer::FileDrop), 2);
    }

    void viewerMenu() {
        using namespace viewer;
        RemoteViewerController::registerTypes();
        QLocalServer server;
        const auto name = "landremote-qt-viewer-"+QUuid::createUuid().toString(QUuid::WithoutBraces);
        QVERIFY(server.listen(name));
        const QVariantMap descriptor{{"pipeName",server.fullServerName()},{"readOnly",false},
                                     {"token",QString(64,'a')},{"deviceName","QA"}};
        QQmlApplicationEngine engine;
        engine.setInitialProperties({{"descriptor",descriptor}});
        engine.load(QUrl("qrc:/desktop/ui/RemoteViewerWindow.qml"));
        QVERIFY(!engine.rootObjects().isEmpty());
        auto *window = qobject_cast<QQuickWindow *>(engine.rootObjects().first());
        QVERIFY(window);
        QVERIFY(QMetaObject::invokeMethod(window,"start"));
        auto *client = window->findChild<RemoteViewerController *>("viewerController");
        QVERIFY(client);
        QTRY_VERIFY(server.hasPendingConnections());
        auto *peer = server.nextPendingConnection();
        QByteArray buffer;
        QList<QPair<int,QJsonObject>> messages;
        auto collect = [&] {
            buffer += peer->readAll();
            while (buffer.size() >= 8) {
                quint32 size = qFromLittleEndian<quint32>(buffer.constData());
                if (buffer.size() < size+8) break;
                messages.append({qFromLittleEndian<quint16>(buffer.constData()+4),
                    QJsonDocument::fromJson(buffer.sliced(8,size)).object()});
                buffer.remove(0,size+8);
            }
        };
        connect(peer,&QLocalSocket::readyRead,this,collect);
        collect();
        QTRY_VERIFY(!messages.isEmpty());
        QCOMPARE(messages.first().first,int(Hello));
        QCOMPARE(messages.first().second["token"].toString(),QString(64,'a'));
        auto send = [&](Message type,QJsonObject object) {
            QByteArray data = frame(type,QJsonDocument(object).toJson(QJsonDocument::Compact));
            peer->write(data.left(3)); peer->flush();
            peer->write(data.mid(3)); peer->flush();
        };
        send(SessionState,sessionState(false));
        QJsonObject pref{{"resolutionMode","custom"},{"customWidth",1920},{"customHeight",1080},
                         {"refreshHz",60},{"dpiMode","custom"},{"customDpiPercent",125},{"restoreOnDisconnect",true}};
        QJsonObject state{{"hasBaseline",true},{"currentMode",QJsonObject{{"width",1920},{"height",1080},{"refreshHz",60}}},
                          {"resolutions",QJsonArray{
                              QJsonObject{{"Width",1920},{"Height",1080},{"RefreshRatesHz",QJsonArray{60,120}}},
                              QJsonObject{{"Width",2560},{"Height",1440},{"RefreshRatesHz",QJsonArray{75,144,165}}}}},
                          {"dpi",QJsonObject{{"supported",true},{"currentPercent",125},{"recommendedPercent",125},
                                             {"availablePercents",QJsonArray{100,125,150}}}}};
        send(DisplayState,{{"state",state},{"preference",pref}});
        QTRY_VERIFY(client->display().value("state").toMap()["hasBaseline"].toBool());
        messages.clear();
        auto *menu = window->findChild<QObject *>("displayMenu");
        auto *quick = window->findChild<QObject *>("quickSettingsMenu");
        auto *surface = window->findChild<landremote::render::D3D11SurfaceItem *>();
        auto *hud = window->findChild<QQuickItem *>("statusHud");
        auto *mouse = window->findChild<QQuickItem *>("canvasMouse");
        QVERIFY(menu && quick && surface && hud && mouse);
        QTRY_VERIFY(window->isExposed() && hud->isVisible());
        const QSize size = surface->physicalSize();
        surface->framePresented({0,0,1,false,size.width(),size.height()});
        QTest::mouseMove(window,centerOf(surface));
        QTRY_VERIFY(!client->localUiActive());
        QSignalSpy uiChanges(client,&RemoteViewerController::localUiChanged);
        // Offscreen has no foreground HWND. Verify delivery to the control
        // canvas here, and the resulting wire events in the native replay.
        const auto compactHeight = hud->height();
        for (bool expanded : {false,true}) {
            if (expanded) {
                client->setHudPrefs(true,true,-1,-1);
                QTRY_VERIFY(hud->height() > compactHeight);
            }
            const auto fixedPosition = hud->position();
            for (auto button : {Qt::LeftButton,Qt::RightButton}) {
                const auto point = centerOf(hud);
                QTest::mouseMove(window,point);
                QVERIFY(mouse->property("containsMouse").toBool());
                QTest::mousePress(window,button,{},point);
                QCOMPARE(mouse->property("pressedButtons").toInt(),int(button));
                const auto end = point + QPoint(16,5);
                QTest::mouseMove(window,end);
                QCOMPARE(mouse->property("mouseY").toReal(),surface->mapFromScene(end).y());
                QTest::mouseRelease(window,button,{},end);
                QVERIFY(!mouse->property("pressed").toBool());
                wheelAt(window, end);
            }
            QCOMPARE(hud->position(),fixedPosition);
        }
        client->setHudPrefs(true,false,-1,-1);
        QCOMPARE(uiChanges.count(),0);
        QVERIFY(click(window,"quickSettingsButton"));
        QTRY_VERIFY(quick->property("opened").toBool() && client->localUiActive());
        QCOMPARE(quick->property("width").toReal(),368.);
        auto *content = quick->property("contentItem").value<QQuickItem *>();
        QVERIFY(content);
        for (const auto *name : {"qualityButton","audioButton","displayButton","superScreenButton",
                                 "hudButton","viewportButton","viewportModeButton","disconnectButton","sasButton"}) {
            auto *item = window->findChild<QQuickItem *>(name);
            QVERIFY2(item && item->isVisible() && content->isAncestorOf(item),name);
            QTRY_VERIFY(content->contains(content->mapFromScene(centerOf(item))));
        }
        for (const auto *name : {"hudToggleButton","hudExpandedSwitch","hudOpacitySlider",
                                 "viewportDimensions","edgePanSwitch","viewerDefaultWindowed","viewerInheritViewport"}) {
            auto *item = window->findChild<QQuickItem *>(name);
            QVERIFY2(item && !item->isVisible() && !content->isAncestorOf(item),name);
        }
        auto has = [&](int type) {
            collect();
            return std::any_of(messages.cbegin(),messages.cend(),[type](const auto &m){return m.first == type;});
        };
        QTRY_VERIFY(has(ClearInput));
        auto *toggle = window->findChild<QQuickItem *>("superScreenButton");
        QVERIFY(toggle && !toggle->isEnabled());
        QCOMPARE(int(SuperScreenSet), 23);
        state["superScreenSupported"] = true;
        state["superScreenError"] = "fixture warning";
        pref["superScreenOnConnect"] = true;
        send(DisplayState,{{"state",state},{"preference",pref}});
        QTRY_VERIFY(client->superScreenSupported() && toggle->isEnabled());
        QCOMPARE(client->superScreenError(), QString("fixture warning"));
        QVERIFY(click(window,"superScreenButton"));
        QVERIFY(client->superScreenBusy());
        QTRY_VERIFY(has(23));
        auto receipt = [&] {
            send(DisplayState,{{"preference",pref},{"result",QJsonObject{{"ok",true},{"deferred",true}}}});
        };
        receipt();
        auto enter = messages.last().second;
        auto metrics = QJsonObject::fromVariantMap(client->monitor());
        metrics["enabled"] = true;
        metrics["generation"] = 1;
        QCOMPARE(enter, metrics);
        state.remove("superScreenError");
        const QString enterError = "display topology validation failed";
        send(DisplayState,{{"state",state},{"preference",pref},{"result",QJsonObject{{"ok",false},{"error",enterError},{"superScreenChanged",false}}}});
        QTRY_VERIFY(!client->superScreenBusy());
        QCOMPARE(client->property("superScreenError").toString(), enterError);
        messages.clear();
        client->setSuperScreen(true);
        QVERIFY(client->superScreenBusy());
        QVERIFY(client->property("superScreenError").toString().isEmpty());
        QTRY_VERIFY(has(SuperScreenSet));
        receipt();
        state["superScreenActive"] = true;
        state["superScreenPendingRestore"] = true;
        send(DisplayState,{{"state",state},{"preference",pref}});
        QTRY_VERIFY(client->superScreenActive());
        QVERIFY(client->superScreenBusy()); // A state snapshot alone is not an acknowledgement.
        send(DisplayState,{{"state",state},{"preference",pref},{"result",QJsonObject{{"ok",true},{"superScreenChanged",true}}}});
        QTRY_VERIFY(!client->superScreenBusy());
        QVERIFY(toggle->property("highlighted").toBool());
        saveFixtureImage(window,"viewer-quick-settings.png");
        QVERIFY(click(window,"displayButton"));
        QTRY_VERIFY(!quick->property("visible").toBool() && menu->property("opened").toBool());
        QCOMPARE(menu->property("width").toReal(),368.);
        saveFixtureImage(window,"viewer-display.png");
        auto *resolution = window->findChild<QQuickItem *>("displayResolution");
        auto *rate = window->findChild<QQuickItem *>("displayRefresh");
        auto *dpi = window->findChild<QQuickItem *>("displayDpi");
        auto *applyButton = window->findChild<QQuickItem *>("applyDisplayButton");
        QVERIFY(resolution && rate && dpi && applyButton && !applyButton->isEnabled());
        QCOMPARE(resolution->property("count").toInt(), 2);
        QVERIFY(resolution->property("displayText").toString().contains("1920 × 1080 · 当前"));
        QCOMPARE(rate->property("count").toInt(), 2);
        QCOMPARE(rate->property("currentIndex").toInt(), 0);
        QVERIFY(dpi->property("displayText").toString().contains("125% · 当前 · 推荐"));
        QTest::mouseClick(window,Qt::LeftButton,{},centerOf(resolution));
        auto *picker = resolution->property("popup").value<QObject *>();
        QVERIFY(picker);
        QTRY_VERIFY(picker->property("opened").toBool());
        QVERIFY(client->localUiActive());
        QTest::keyClick(window, Qt::Key_Down);
        QTest::keyClick(window, Qt::Key_Return);
        QTRY_COMPARE(rate->property("count").toInt(), 3);
        QCOMPARE(rate->property("displayText").toString(),"75 Hz");
        QVERIFY(applyButton->isEnabled() && !has(DisplayApply));
        QVERIFY(click(window,"displayMenuBack"));
        QTRY_VERIFY(quick->property("opened").toBool() && !menu->property("visible").toBool());
        QVERIFY(client->localUiActive());
        QVERIFY(click(window,"displayButton"));
        QTRY_VERIFY(menu->property("opened").toBool());
        QVERIFY(client->localUiActive());
        QCOMPARE(rate->property("count").toInt(), 2);
        QVERIFY(!applyButton->isEnabled());
        messages.clear();
        QVERIFY(QMetaObject::invokeMethod(resolution,"activated",Q_ARG(int,1)));
        QCOMPARE(rate->property("count").toInt(), 3);
        QVERIFY(QMetaObject::invokeMethod(rate,"activated",Q_ARG(int,1)));
        QVERIFY(QMetaObject::invokeMethod(dpi,"activated",Q_ARG(int,2)));
        QVERIFY(!has(DisplayApply));
        QVERIFY(click(window,"applyDisplayButton"));
        QTRY_VERIFY(has(DisplayApply));
        QCOMPARE(messages.last().second["savePreference"], QJsonValue(false));
        QCOMPARE(messages.last().second["customWidth"].toInt(), 2560);
        QCOMPARE(messages.last().second["customHeight"].toInt(), 1440);
        QCOMPARE(messages.last().second["refreshHz"].toInt(), 144);
        QCOMPARE(messages.last().second["customDpiPercent"].toInt(), 150);
        receipt();
        auto result = QJsonObject{{"ok",true},{"state",state},{"superScreenActive",true}};
        send(DisplayState,{{"state",state},{"preference",pref},{"result",result}});
        QTRY_VERIFY(client->display().value("result").toMap().value("ok").toBool());
        messages.clear();
        client->setSuperScreen(false);
        QVERIFY(client->superScreenBusy());
        QTRY_VERIFY(has(23));
        receipt();
        metrics["enabled"] = false;
        QCOMPARE(messages.last().second, metrics);
        state.remove("superScreenActive");
        state.remove("superScreenPendingRestore");
        result = {{"ok",true},{"state",state},{"superScreenChanged",true}};
        send(DisplayState,{{"state",state},{"preference",pref},{"result",result}});
        QTRY_VERIFY(!client->superScreenBusy() && !client->superScreenActive());
        messages.clear();
        client->pointer("button",{10,10},1,true);
        QVERIFY(!has(Pointer));
        client->applyDisplay({{"dpiMode","custom"},{"customDpiPercent",150}});
        QTRY_VERIFY(has(DisplayApply));
        auto apply = messages.last().second;
        QCOMPARE(apply["generation"].toInteger(),1);
        QCOMPARE(apply["customWidth"].toInt(),1920);
        QCOMPARE(apply["refreshHz"].toInt(),60);
        QCOMPARE(apply["customDpiPercent"].toInt(),150);
        QVERIFY(apply["savePreference"].toBool() && !apply.contains("restoreOnDisconnect"));
        messages.clear();
        client->applyDisplay({{"resolutionMode","keep"},{"dpiMode","keep"}});
        QTRY_VERIFY(has(DisplayApply));
        QVERIFY(!messages.last().second.contains("refreshHz"));
        QVERIFY(!messages.last().second.contains("customDpiPercent"));
        client->restoreDisplay();
        QTRY_VERIFY(has(DisplayRestore));
        QCOMPARE(messages.last().second.value("resetPreference"),QJsonValue(false));
        QCOMPARE(messages.last().second.value("generation").toInteger(),1);
        QVERIFY(QMetaObject::invokeMethod(menu,"close"));
        messages.clear();
        client->setSuperScreen(true);
        QTRY_VERIFY(has(SuperScreenSet));
        for (int i = 0; i < 4; ++i) receipt(); // two applies, restore, then switch
        // Earlier apply/restore replies, preference echoes and deferred
        // replies must not finish the switch or attribute an error to it.
        for (const auto &ack : QList<QJsonObject>{
                 {{"ok",true}}, {{"ok",false},{"error","ordinary"}}, {},
                 {{"ok",true},{"deferred",true},{"superScreenChanged",false}}}) {
            QJsonObject update{{"state",state},{"preference",pref}};
            if (!ack.isEmpty()) update["result"] = ack;
            const int marker = pref["customWidth"].toInt()+1;
            pref["customWidth"] = marker;
            update["preference"] = pref;
            send(DisplayState,update);
            QTRY_COMPARE(client->display()["preference"].toMap()["customWidth"].toInt(),marker);
            QVERIFY(client->superScreenBusy());
            QVERIFY(client->superScreenError().isEmpty());
        }
        const QString failed = "display reply exceeds 64 KiB";
        send(DisplayState,{{"preference",pref},{"result",QJsonObject{{"ok",false},{"superScreenChanged",false},{"error",failed}}}});
        QTRY_VERIFY(!client->superScreenBusy());
        QCOMPARE(client->superScreenError(),failed);
        QVERIFY(client->superScreenSupported());
        messages.clear();
        client->setSuperScreen(true);
        QTRY_VERIFY(has(SuperScreenSet));
        receipt();
        QVERIFY(QMetaObject::invokeMethod(client,"displayTimedOut"));
        QVERIFY(!client->superScreenBusy() && !client->superScreenError().isEmpty());
        QTRY_VERIFY(has(KeyframeRequest));
        QVERIFY(messages.last().second["refreshDisplay"].toBool());
        client->setSuperScreen(true);
        QVERIFY(client->superScreenBusy());
        // The timed-out result might already be in the Qt event queue.
        pref["customWidth"] = 1901;
        send(DisplayState,{{"state",state},{"preference",pref},{"result",QJsonObject{
            {"ok",false},{"error","expired"},{"superScreenChanged",false}}}});
        QTRY_COMPARE(client->display()["preference"].toMap()["customWidth"].toInt(),1901);
        QVERIFY(client->superScreenBusy() && client->superScreenError().isEmpty());
        receipt();
        send(DisplayState,{{"state",state},{"preference",pref},{"result",QJsonObject{
            {"ok",false},{"error","retry"},{"superScreenChanged",false}}}});
        QTRY_VERIFY(!client->superScreenBusy());
        QCOMPARE(client->superScreenError(),"retry");
        client->setSuperScreen(true);
        QVERIFY(client->superScreenBusy());
        auto reconnecting = sessionState(false);
        reconnecting["phase"] = "reconnecting";
        send(SessionState,reconnecting);
        QTRY_VERIFY(!client->superScreenBusy() && !client->superScreenSupported());
        client->setSuperScreen(true);
        QVERIFY(!client->superScreenBusy());
        send(SessionState,sessionState(false));
        send(DisplayState,{{"state",state},{"preference",pref}});
        QTRY_VERIFY(client->superScreenSupported());
        messages.clear();
        client->setSuperScreen(true);
        QTRY_VERIFY(has(SuperScreenSet));
        QCOMPARE(messages.last().second["generation"].toInteger(),2);
        receipt();
        send(DisplayState,{{"state",state},{"preference",pref},{"result",QJsonObject{{"ok",false},{"error","late ordinary"}}}});
        QTRY_COMPARE(client->display()["result"].toMap()["error"].toString(),"late ordinary");
        QVERIFY(client->superScreenBusy() && client->superScreenError().isEmpty());
        client->closeSession();
        QTRY_VERIFY(has(CloseSession));
        disconnect(peer,nullptr,this,nullptr);
    }

    void viewerAudioOutput_data() {
        QTest::addColumn<bool>("enabled");
        QTest::newRow("legacy") << false;
        QTest::newRow("negotiated") << true;
    }
    void viewerAudioOutput() {
        using namespace viewer;
        QFETCH(bool, enabled);
        RemoteViewerController::registerTypes();
        QLocalServer server;
        QVERIFY(server.listen("landremote-qt-viewer-" + QUuid::createUuid().toString(QUuid::WithoutBraces)));
        QVariantMap descriptor{{"pipeName",server.fullServerName()},{"token",QString(64,'a')},{"readOnly",false}};
        if (enabled) descriptor["audioOutputControls"] = true;
        QQmlApplicationEngine engine;
        engine.setInitialProperties({{"descriptor",descriptor}});
        engine.load(QUrl("qrc:/desktop/ui/RemoteViewerWindow.qml"));
        auto *w = qobject_cast<QQuickWindow *>(engine.rootObjects().value(0));
        QVERIFY(w && QMetaObject::invokeMethod(w,"start"));
        auto *client = w->findChild<RemoteViewerController *>();
        auto *output = w->findChild<QQuickItem *>("viewerAudioOutput");
        QVERIFY(client && output);
        QTRY_VERIFY(server.hasPendingConnections());
        ViewerWire wire{server.nextPendingConnection()};
        QTRY_COMPARE(wire.count(Hello),1);
        const auto hello = QJsonDocument::fromJson(wire.payloads.value(Hello)).object();
        QCOMPARE(hello.value("audioOutputControls"), enabled ? QJsonValue(true) : QJsonValue::Undefined);
        auto session = sessionState(false);
        session["audioAvailable"] = true;
        wire.send(SessionState, session);
        QTRY_COMPARE(client->session()["phase"].toString(),"connected");
        QVERIFY(click(w,"quickSettingsButton"));
        QVERIFY(click(w,"audioButton"));
        QTRY_VERIFY(client->localUiActive());
        QCOMPARE(output->isVisible(), enabled);
        if (!enabled) {
            client->setAudioOutput("headset");
            client->setAudioVolume(35);
            QTRY_COMPARE(wire.count(SetAudioVolume), 1);
            QCOMPARE(wire.count(SetAudioOutput), 0);
            QCOMPARE(wire.count(ListAudioOutputs), 0);
            client->closeSession();
            return;
        }
        QTRY_COMPARE(wire.count(ListAudioOutputs), 1);
        QCOMPARE(wire.payloads.value(ListAudioOutputs), "{}");
        QJsonObject state{{"supported",true},{"override",false},{"overrideDeviceId",""},
            {"effectiveRequestedId",""},{"activeId","one"},{"activeName","扬声器"},{"status","active"},
            {"fallbacks",0},{"error",""},{"requestId",0},{"outputs",QJsonArray{
                QJsonObject{{"id","one"},{"name","扬声器"},{"isDefault",true},{"active",true}},
                QJsonObject{{"id","two"},{"name","耳机"},{"isDefault",false},{"active",true}}}}};
        wire.send(AudioOutputState,state);
        QTRY_COMPARE(output->property("caption").toString(), "当前输出 · 扬声器");
        auto *picker = output->findChild<QQuickItem *>("audioOutputPicker");
        QVERIFY(picker);
        QTRY_VERIFY(picker->width() > 150 && output->width() <= 336);
        const auto keys = wire.count(Key), pointers = wire.count(Pointer);
        QTest::mouseClick(w, Qt::LeftButton, {}, centerOf(picker));
        QTRY_VERIFY(output->property("popupOpen").toBool());
        saveFixtureImage(w, "viewer-output-options.png");
        QTest::keyClick(w, Qt::Key_Escape);
        QTRY_VERIFY(!output->property("popupOpen").toBool());
        QVERIFY(output->isVisible() && client->localUiActive());
        QTest::mouseClick(w, Qt::LeftButton, {}, centerOf(picker));
        QTRY_VERIFY(output->property("popupOpen").toBool());
        QTest::keyClick(w, Qt::Key_End);
        QTest::keyClick(w, Qt::Key_Return);
        QTRY_COMPARE(wire.count(SetAudioOutput), 1);
        auto sent = QJsonDocument::fromJson(wire.payloads.value(SetAudioOutput)).object();
        QCOMPARE(sent.size(), 2);
        QCOMPARE(sent["audioOutputDeviceId"].toString(), "two");
        QCOMPARE(sent["requestId"].toInt(), 1);
        // A stale refresh cannot clear this selection's pending state.
        wire.send(AudioOutputState,state);
        client->applyMediaPrefs({{"audioJitterMode","low"}});
        QTRY_COMPARE(wire.count(SetMediaPrefs), 1);
        QCOMPARE(QJsonDocument::fromJson(wire.payloads.value(SetMediaPrefs)).object().size(), 5);
        QCOMPARE(output->property("status").toString(), "switching");
        QCOMPARE(wire.count(Key), keys);
        QCOMPARE(wire.count(Pointer), pointers);
        state["override"] = true;
        state["overrideDeviceId"] = "two";
        state["effectiveRequestedId"] = "two";
        state["status"] = "fallback";
        state["fallbacks"] = 1;
        state["requestId"] = 1;
        wire.send(AudioOutputState,state);
        QTRY_VERIFY(output->property("caption").toString().contains("已回退默认"));
        saveFixtureImage(w, "viewer-output-fallback.png");
        // A refresh can reorder the live list while the mouse is down.
        QTest::mouseClick(w, Qt::LeftButton, {}, centerOf(picker));
        QTRY_VERIFY(output->property("popupOpen").toBool());
        QQuickItem *row = nullptr;
        QTRY_VERIFY((row = visibleItem(w->contentItem(), [](QQuickItem *item) {
            return item->objectName() == "audioOutputOption2" && item->width() > 0;
        })));
        const auto point = centerOf(row);
        QTest::mousePress(w, Qt::LeftButton, {}, point);
        auto devices = state["outputs"].toArray();
        state["outputs"] = QJsonArray{devices.at(1), devices.at(0)};
        wire.send(AudioOutputState,state);
        QTRY_COMPARE(client->audioOutputState()["outputs"].toList().first().toMap()["id"].toString(), "two");
        QTest::mouseRelease(w, Qt::LeftButton, {}, point);
        QTRY_COMPARE(wire.count(SetAudioOutput), 2);
        QCOMPARE(QJsonDocument::fromJson(wire.payloads.value(SetAudioOutput)).object()["audioOutputDeviceId"].toString(), "one");
        QVERIFY(output->isVisible() && client->localUiActive());
        state["requestId"] = 2;
        state["status"] = "failed";
        state["error"] = "未能保存播放设备，请重试";
        wire.send(AudioOutputState,state);
        QTRY_COMPARE(output->property("status").toString(), "failed");
        QTRY_COMPARE(picker->property("displayText").toString(), "耳机");
        QVERIFY(output->property("caption").toString().contains("扬声器"));
        QVERIFY(QMetaObject::invokeMethod(picker, "activated", Q_ARG(int, 0)));
        QTRY_COMPARE(wire.count(SetAudioOutput), 3);
        QVERIFY(QJsonDocument::fromJson(wire.payloads.value(SetAudioOutput)).object()["audioOutputDeviceId"].isNull());
        auto *badge = output->findChild<QQuickItem *>("audioOutputRouteBadge");
        auto *caption = output->findChild<QQuickItem *>("audioOutputCaption");
        QVERIFY(badge && caption);
        const auto stale = state;
        state["requestId"] = 3;
        state["override"] = false;
        state["overrideDeviceId"] = "";
        state["activeId"] = "";
        state["activeName"] = "";
        state["error"] = "";
        state["fallbacks"] = 0;
        state["status"] = "waiting_pinned";
        state["outputs"] = QJsonArray{devices.first()}; // Only the speakers remain.
        wire.send(AudioOutputState, state);
        QTRY_COMPARE(badge->property("text").toString(), "等待重连");
        QVERIFY(badge->isVisible());
        QCOMPARE(badge->property("tone").toString(), "warning");
        QCOMPARE(output->property("selectedMode").toString(), "inherit");
        QVERIFY(caption->property("text").toString().contains("耳机"));
        saveFixtureImage(w, "viewer-output-waiting.png");
        wire.send(AudioOutputState, stale);
        session["audioMuted"] = true;
        wire.send(SessionState, session); // Fence the stale reply.
        QTRY_VERIFY(client->session()["audioMuted"].toBool());
        QCOMPARE(output->property("status").toString(), "waiting_pinned");
        QCOMPARE(output->property("selectedMode").toString(), "inherit");
        for (const auto &status : {"recovering", "unavailable"}) {
            state["status"] = status;
            wire.send(AudioOutputState, state);
            QTRY_COMPARE(output->property("status").toString(), status);
            QCOMPARE(badge->property("tone").toString(), state["status"] == "recovering" ? "warning" : "danger");
        }
        QVERIFY(QMetaObject::invokeMethod(picker, "activated", Q_ARG(int, 1)));
        QTRY_COMPARE(wire.count(SetAudioOutput), 4);
        sent = QJsonDocument::fromJson(wire.payloads.value(SetAudioOutput)).object();
        QCOMPARE(sent["audioOutputDeviceId"], QJsonValue(""));
        QCOMPARE(sent["requestId"].toInt(), 4);
        state["requestId"] = 4;
        state["override"] = true;
        state["effectiveRequestedId"] = "";
        state["activeId"] = "one";
        state["activeName"] = "<b>扬声器</b>";
        state["status"] = "follow_default";
        wire.send(AudioOutputState, state);
        QTRY_COMPARE(badge->property("text").toString(), "跟随默认");
        QCOMPARE(output->property("selectedMode").toString(), "default");
        QCOMPARE(caption->property("textFormat").toInt(), int(Qt::PlainText));
        QCOMPARE(caption->property("text").toString(), "当前输出 · <b>扬声器</b>");

        // Drag through a nonzero value, then hold at zero past the old deadline.
        auto *volume = w->findChild<QQuickItem *>("audioVolumeSlider");
        auto *timer = w->findChild<QObject *>("audioVolumeTimer");
        QVERIFY(volume && timer && volume->isVisible());
        const auto position = [volume](qreal fraction) {
            return volume->mapToScene({volume->width()*fraction, volume->height()/2}).toPoint();
        };
        QTest::mousePress(w, Qt::LeftButton, {}, position(.75));
        QTest::mouseMove(w, position(.55));
        QVERIFY(timer->property("running").toBool() && volume->property("pendingVolume").toInt() > 0);
        const auto beforeZero = wire.count(SetAudioVolume);
        QTest::mouseMove(w, position(0));
        QVERIFY(volume->property("pressed").toBool());
        QCOMPARE(client->media()["audioVolume"].toInt(), 0);
        QVERIFY(!timer->property("running").toBool());
        QCOMPARE(volume->property("pendingVolume").toInt(), -1);
        QTRY_COMPARE(wire.count(SetAudioVolume), beforeZero + 1);
        QTest::qWait(120);
        QTest::mouseRelease(w, Qt::LeftButton, {}, position(0));
        QCOMPARE(wire.count(SetAudioVolume), beforeZero + 1);
        QCOMPARE(wire.payloads.value(SetAudioVolume), QByteArray(R"({"volume":0})"));
        QVERIFY(click(w, "audioMenuBack"));
        QTRY_VERIFY(!output->isVisible() && client->localUiActive());
        client->closeSession();
    }

    void viewerClipboard_data() {
        QTest::addColumn<QJsonValue>("capability");
        QTest::newRow("legacy") << QJsonValue(QJsonValue::Undefined);
        QTest::newRow("disabled") << QJsonValue(false);
        QTest::newRow("invalid") << QJsonValue("true");
        QTest::newRow("negotiated") << QJsonValue(true);
    }
    void viewerClipboard() {
        using namespace viewer;
        QFETCH(QJsonValue, capability);
        QCOMPARE(QGuiApplication::platformName(), "offscreen");
        RemoteViewerController::registerTypes();
        QLocalServer server;
        QVERIFY(server.listen("landremote-qt-viewer-" + QUuid::createUuid().toString(QUuid::WithoutBraces)));
        QVariantMap descriptor{{"pipeName",server.fullServerName()},{"token",QString(64,'a')},{"readOnly",false}};
        if (!capability.isUndefined()) descriptor.insert("clipboardControls",capability.toVariant());
        QQmlApplicationEngine engine;
        engine.setInitialProperties({{"descriptor",descriptor}});
        engine.load(QUrl("qrc:/desktop/ui/RemoteViewerWindow.qml"));
        auto *w = qobject_cast<QQuickWindow *>(engine.rootObjects().value(0));
        QVERIFY(w && QMetaObject::invokeMethod(w,"start"));
        auto *client = w->findChild<RemoteViewerController *>();
        auto *button = w->findChild<QQuickItem *>("clipboardButton");
        auto *menu = w->findChild<QObject *>("clipboardMenu");
        auto *toggle = w->findChild<QQuickItem *>("clipboardSwitch");
        auto *status = w->findChild<QObject *>("clipboardStatus");
        QVERIFY(client && button && menu && toggle && status);
        QTRY_VERIFY(server.hasPendingConnections());
        ViewerWire wire{server.nextPendingConnection()};
        auto state = [&](bool enabled, bool effective, bool available, const QString &reason) {
            wire.send(ClipboardState, {{"enabled",enabled},{"effective",effective},{"available",available},{"reason",reason}});
        };
        QTRY_COMPARE(wire.count(Hello),1);
        const auto hello = QJsonDocument::fromJson(wire.payloads.value(Hello)).object();
        QCOMPARE(hello.value("clipboardControls"), capability.toBool() ? QJsonValue(true) : QJsonValue::Undefined);
        QCOMPARE(client->clipboardControlsSupported(),capability.toBool());
        QVERIFY(click(w,"quickSettingsButton"));
        QTRY_VERIFY(client->localUiActive());
        QCOMPARE(button->isVisible(),capability.toBool());
        wire.send(SessionState,sessionState(false));
        QTRY_COMPARE(client->session()["phase"].toString(),"connected");
        QVERIFY(!client->clipboardAvailable());
        client->setClipboardSyncEnabled(true); // No grant before the first state.
        if (!capability.toBool()) {
            client->setAudioVolume(37);
            QTRY_COMPARE(wire.count(SetAudioVolume),1);
            QCOMPARE(wire.count(SetClipboardSync),0);
            client->closeSession();
            return;
        }

        state(true,true,true,"");
        QTRY_VERIFY(client->clipboardEffective() && client->clipboardAvailable());
        QVERIFY(client->clipboardEnabled() && toggle->property("checked").toBool());
        QTRY_VERIFY(button->width() > 0 && centerOf(button).y() > 38);
        QTest::mouseMove(w,centerOf(button));
        QTest::mouseClick(w,Qt::LeftButton,{},centerOf(button));
        QTRY_VERIFY(menu->property("opened").toBool() && client->localUiActive());
        QCOMPARE(menu->property("width").toReal(),368.);
        QTRY_VERIFY(wire.count(ClearInput) > 0);
        QSignalSpy inputChanges(client, &RemoteViewerController::localUiChanged);
        QCOMPARE(status->property("text").toString(),"状态：已启用");
        saveFixtureImage(w,"viewer-clipboard.png");
        QTest::mouseMove(w,centerOf(toggle));
        QTest::mouseClick(w,Qt::LeftButton,{},centerOf(toggle));
        QTRY_COMPARE(wire.count(SetClipboardSync),1);
        QCOMPARE(wire.payloads.value(SetClipboardSync),QByteArray(R"({"enabled":false})"));
        QVERIFY(!toggle->isEnabled() && !toggle->property("checked").toBool());
        state(false,false,true,"disabled_local");
        QTRY_COMPARE(client->clipboardStatusText(),"已关闭");
        QVERIFY(toggle->isEnabled() && !client->clipboardEnabled() && !client->clipboardEffective());
        toggle->forceActiveFocus();
        QTest::keyClick(w,Qt::Key_Space);
        QTRY_COMPARE(wire.count(SetClipboardSync),2);
        QCOMPARE(wire.payloads.value(SetClipboardSync),QByteArray(R"({"enabled":true})"));
        state(true,true,true,"");
        QTRY_VERIFY(client->clipboardEnabled() && client->clipboardEffective() && toggle->isEnabled());
        QVERIFY(client->localUiActive());

        // Echoing the previous preference rejects an optimistic edit without closing the viewer.
        client->setClipboardSyncEnabled(false);
        QTRY_COMPARE(wire.count(SetClipboardSync),3);
        state(true,true,true,"");
        QTRY_VERIFY(!client->clipboardError().isEmpty() && toggle->property("checked").toBool());
        QVERIFY(toggle->isEnabled() && client->clipboardEffective());
        client->setClipboardSyncEnabled(false);
        QTRY_COMPARE(wire.count(SetClipboardSync),4);
        state(false,false,true,"disabled_local");
        QTRY_VERIFY(toggle->isEnabled() && !client->clipboardEnabled() && client->clipboardError().isEmpty());
        struct Pause { const char *reason; const char *text; bool available; };
        const Pause pauses[] = {
            {"disabled_remote","对方已关闭",true}, {"host_policy_disabled","本机策略已禁用",false},
            {"secure_desktop","安全桌面已暂停",false}, {"readonly","仅观看模式不可用",false},
            {"reconnecting","重连中",false}, {"unavailable","不可用",false}
        };
        for (auto pause : pauses) {
            state(true,false,pause.available,pause.reason);
            QTRY_COMPARE(client->clipboardReason(),pause.reason);
            QCOMPARE(status->property("text").toString(),QString("状态：") + pause.text);
            QCOMPARE(toggle->isEnabled(),pause.available);
            QVERIFY(!client->clipboardEffective() && toggle->property("checked").toBool());
            if (!pause.available) client->setClipboardSyncEnabled(false);
        }
        state(true,true,true,"");
        QTRY_VERIFY(client->clipboardEffective());
        wire.send(SessionState,sessionState(true));
        QTRY_COMPARE(client->clipboardReason(),"readonly");
        QVERIFY(!toggle->isEnabled() && !client->clipboardEffective());
        auto reconnect = sessionState(false);
        reconnect["phase"] = "reconnecting";
        wire.send(SessionState,reconnect);
        state(true,true,true,""); // A stale grant must not survive reconnection.
        wire.send(SessionState,sessionState(false));
        QTRY_COMPARE(client->clipboardReason(),"unavailable");
        QVERIFY(!toggle->isEnabled() && !client->clipboardEffective());
        state(true,true,true,"");
        QTRY_VERIFY(toggle->isEnabled());
        client->setClipboardSyncEnabled(false);
        QTRY_COMPARE(wire.count(SetClipboardSync),5);
        state(false,false,true,"unknown");
        QTRY_VERIFY(!client->clipboardError().isEmpty());
        QVERIFY(client->clipboardEnabled() && !toggle->isEnabled());
        state(true,true,true,"");
        QTRY_VERIFY(client->clipboardEffective() && toggle->isEnabled());

        // Missing acknowledgements must not strand the switch in its pending state.
        client->setClipboardSyncEnabled(false);
        QTRY_COMPARE(wire.count(SetClipboardSync),6);
        QTRY_VERIFY_WITH_TIMEOUT(!client->clipboardError().isEmpty() && toggle->isEnabled(),7000);
        QVERIFY(client->clipboardEnabled() && toggle->property("checked").toBool());
        QTest::keyClick(w,Qt::Key_A);
        QCOMPARE(inputChanges.count(),0);
        QVERIFY(client->localUiActive());
        QTest::keyClick(w,Qt::Key_Escape);
        QTRY_VERIFY(!menu->property("visible").toBool());
        client->setAudioVolume(42); // Fence the input checks behind a later write.
        QTRY_COMPARE(wire.count(SetAudioVolume),1);
        QCOMPARE(wire.count(Key),0);
        QCOMPARE(wire.count(Pointer),0);
        QCOMPARE(wire.count(SetClipboardSync),6);
        client->closeSession();
    }

    void viewerCursorMode() {
        using namespace viewer;
        RemoteViewerController::registerTypes();
        QLocalServer server;
        QVERIFY(server.listen("landremote-qt-viewer-" + QUuid::createUuid().toString(QUuid::WithoutBraces)));
        QQmlApplicationEngine engine;
        engine.setInitialProperties({{"descriptor",QVariantMap{{"pipeName",server.fullServerName()},
            {"readOnly",false},{"token",QString(64,'a')}}}});
        engine.load(QUrl("qrc:/desktop/ui/RemoteViewerWindow.qml"));
        QVERIFY(!engine.rootObjects().isEmpty());
        auto *window = qobject_cast<QQuickWindow *>(engine.rootObjects().first());
        QVERIFY(window);
        auto *client = window->findChild<RemoteViewerController *>("viewerController");
        auto *menu = window->findChild<QObject *>("displayMenu");
        auto *overlay = window->findChild<QQuickItem *>("localCursorOverlaySwitch");
        auto *mode = window->findChild<QObject *>("cursorModeLabel");
        QVERIFY(client && menu && overlay && mode);
        const auto localMode = QStringLiteral("当前模式：主控端本地（低延迟）");
        const auto embeddedMode = QStringLiteral("当前模式：画面内置（虚拟屏无独立硬件光标）");
        QCOMPARE(client->property("cursorInVideo").toBool(),false);
        QCOMPARE(client->property("localCursorOverlay").toBool(),false);
        QCOMPARE(overlay->property("checked").toBool(),false);
        QCOMPARE(mode->property("text").toString(),localMode);

        QVERIFY(QMetaObject::invokeMethod(window,"start"));
        QTRY_VERIFY(server.hasPendingConnections());
        auto *peer = server.nextPendingConnection();
        auto send = [&](Message type,const QJsonObject &object) {
            peer->write(frame(type,QJsonDocument(object).toJson(QJsonDocument::Compact)));
            peer->flush();
        };
        send(SessionState,sessionState(false));
        QTRY_COMPARE(client->session()["phase"].toString(),"connected");

        const QJsonObject shape{{"visible",false},{"width",0},{"height",0},{"hotX",0},{"hotY",0}};
        auto sendMode = [&](QJsonValue value) {
            auto cursor = shape;
            cursor["inVideo"] = value;
            send(Cursor,cursor);
        };
        sendMode(true);
        QTRY_COMPARE(mode->property("text").toString(),embeddedMode);
        QVERIFY(client->property("cursorInVideo").toBool());

        QVERIFY(QMetaObject::invokeMethod(menu,"open"));
        QTRY_VERIFY(client->localUiActive());
        overlay->forceActiveFocus();
        QTest::keyClick(window,Qt::Key_Space);
        QTRY_VERIFY(client->property("localCursorOverlay").toBool());
        QVERIFY(RemoteViewerController().localCursorOverlay());
        QTest::keyClick(window,Qt::Key_Space);
        QTRY_VERIFY(!client->property("localCursorOverlay").toBool());
        QVERIFY(!RemoteViewerController().localCursorOverlay());
        QVERIFY(QMetaObject::invokeMethod(menu,"close"));

        sendMode(false);
        QTRY_COMPARE(mode->property("text").toString(),localMode);
        QVERIFY(!client->property("cursorInVideo").toBool());
        sendMode(true);
        QTRY_VERIFY(client->cursorInVideo());
        send(Cursor,shape);
        QTRY_VERIFY(!client->cursorInVideo());

        sendMode(true);
        QTRY_VERIFY(client->cursorInVideo());
        send(SessionState,sessionState(true));
        QTRY_VERIFY(client->session()["readOnly"].toBool());
        QVERIFY(!client->cursorInVideo());
        send(SessionState,sessionState(false));
        sendMode(true);
        QTRY_VERIFY(client->cursorInVideo());

        sendMode(QStringLiteral("true"));
        QTRY_COMPARE(client->session()["phase"].toString(),"closed");
        QCOMPARE(mode->property("text").toString(),localMode);
        QVERIFY(!client->cursorInVideo());
    }

    void viewerV2() {
        using namespace viewer;
        RemoteViewerController::registerTypes();
        QLocalServer server;
        const QString name = "landremote-qt-viewer-" + QUuid::createUuid().toString(QUuid::WithoutBraces);
        QVERIFY(server.listen(name));
        QQmlApplicationEngine engine;
        engine.setInitialProperties({{"descriptor", QVariantMap{{"pipeName",QStringLiteral("\\\\.\\pipe\\") + name},
            {"token",QString(64,'a')},{"readOnly",true},{"pipeVersions",QVariantList{1,2}}}}});
        engine.load(QUrl("qrc:/desktop/ui/RemoteViewerWindow.qml"));
        QVERIFY(!engine.rootObjects().isEmpty());
        auto *window = qobject_cast<QQuickWindow *>(engine.rootObjects().first());
        QVERIFY(window && QMetaObject::invokeMethod(window,"start"));
        auto *client = window->findChild<RemoteViewerController *>();
        QVERIFY(client);
        QTRY_VERIFY(server.hasPendingConnections());
        ViewerWire wire{server.nextPendingConnection()};
        QTRY_COMPARE(wire.count(Hello),1);
        const auto hello = QJsonDocument::fromJson(wire.payloads.value(Hello)).object();
        QCOMPARE(hello["version"].toInt(), 2);
        const auto caps = hello["decodeCaps"].toObject()["codecs"].toObject();
        QVERIFY(caps["h264"].toObject()["nv12"].toBool());
        // Synthetic software scene has no hardware decoder to advertise.
        QCOMPARE(caps["hevc"].toObject()["nv12"],QJsonValue(false));
        QCOMPARE(caps["hevc"].toObject()["yuv444"],QJsonValue(false));
        wire.send(SessionState,sessionState(true));
        QJsonObject prefs{{"bitrateMbps",14},{"fpsCap",30},{"encoderMode","auto"},{"audioBitrateKbps",96},
                          {"audioJitterMode","low"},{"videoCodec","auto"},{"chroma444",false}};
        auto media = prefs;
        media["audioVolume"] = 48;
        media["hudVisible"] = true;
        media["hudExpanded"] = true;
        media["hudPosX"] = -1;
        media["hudPosY"] = -1;
        media["notice"] = "";
        media["activeCodec"] = "hevc";
        media["activeChroma"] = "4:4:4";
        media["experimentalFeatures"] = true;
        wire.send(MediaState,media);
        QTRY_COMPARE(client->media(), media.toVariantMap());
        QCOMPARE(client->telemetry()["codec"].toString(), "HEVC 4:4:4");
        QVERIFY(click(window,"quickSettingsButton"));
        QVERIFY(click(window,"qualityButton"));
        auto *toggle = window->findChild<QQuickItem *>("chroma444Switch");
        QTRY_VERIFY(toggle && toggle->isVisible());
        auto *menu = window->findChild<QObject *>("qualityMenu");
        QVERIFY(menu);
        auto *options = menu->property("contentItem").value<QQuickItem *>();
        QVERIFY(options);
        auto *av1 = buttonWithText(options, "AV1");
        QVERIFY(av1 && QMetaObject::invokeMethod(av1, "click"));
        QTRY_COMPARE(wire.count(SetMediaPrefs),1);
        prefs["videoCodec"] = "av1";
        QCOMPARE(QJsonDocument::fromJson(wire.payloads.value(SetMediaPrefs)).object(), prefs);
        QVERIFY(av1->property("highlighted").toBool());
        for (const auto *label : {"自动", "H.264", "HEVC", "AV1"}) {
            auto *button = buttonWithText(av1->parentItem(), label);
            QVERIFY2(button, label);
            auto *text = button->property("contentItem").value<QQuickItem *>();
            QVERIFY(text);
            QTRY_VERIFY(text->width() > 0 && !text->property("truncated").toBool());
        }
        client->applyMediaPrefs({{"videoCodec","hevc"},{"chroma444",true}});
        QTRY_COMPARE(wire.count(SetMediaPrefs),2);
        prefs["videoCodec"] = "hevc";
        prefs["chroma444"] = true;
        QCOMPARE(QJsonDocument::fromJson(wire.payloads.value(SetMediaPrefs)).object(), prefs);
        saveFixtureImage(window, "viewer-quality-v2.png");
        media["experimentalFeatures"] = false;
        media["activeCodec"] = "av1";
        media["activeChroma"] = "4:2:0";
        wire.send(MediaState,media);
        QTRY_VERIFY(!toggle->isVisible());
        auto *capture = window->findChild<QQuickItem *>("hudCapture");
        QVERIFY(capture && capture->isVisible());
        QTRY_COMPARE(capture->property("text").toString(), "— · AV1");
        wire.send(VideoConfig,{{"configId",7},{"epoch","9007199254740999"},{"codec","hevc"},{"profile","main_444"},
            {"level",52},{"tier","high"},{"framing","annexb"},{"codedW",0},{"codedH",0},{"visibleX",0},{"visibleY",0},
            {"visibleW",0},{"visibleH",0},{"chroma","4:4:4"},{"bitDepth",8},{"primaries","bt709"},{"transfer","bt709"},
            {"matrix","bt709"},{"range","limited"},{"maxAU",4194304}});
        QTRY_COMPARE(wire.count(ConfigAck),1);
        QCOMPARE(wire.payloads.value(ConfigAck),encodeConfigAck(7,9007199254740999ULL,false,"decoder_open_failed"));
        QCOMPARE(wire.count(Present2),0);
        QCOMPARE(wire.count(PresentReceipt),0);
    }

    void viewerMediaAndHud_data() {
        QTest::addColumn<bool>("initialVisible");
        QTest::newRow("shown") << true;
        QTest::newRow("hidden-late-pipe") << false;
    }

    void viewerMediaAndHud() {
        using namespace viewer;
        QFETCH(bool, initialVisible);
        RemoteViewerController::registerTypes();
        QLocalServer server;
        const QString name = "landremote-qt-viewer-" + QUuid::createUuid().toString(QUuid::WithoutBraces);
        if (initialVisible) QVERIFY(server.listen(name));
        QQmlApplicationEngine engine;
        engine.setInitialProperties({{"descriptor", QVariantMap{{"pipeName",QStringLiteral("\\\\.\\pipe\\") + name},
            {"token",QString(64,'a')},{"readOnly",true}}}});
        engine.load(QUrl("qrc:/desktop/ui/RemoteViewerWindow.qml"));
        QVERIFY(!engine.rootObjects().isEmpty());
        auto *window = qobject_cast<QQuickWindow *>(engine.rootObjects().first());
        QVERIFY(window && QMetaObject::invokeMethod(window,"start"));
        auto *client = window->findChild<RemoteViewerController *>();
        QVERIFY(client);
        if (!initialVisible) {
            QTest::qWait(100);
            QVERIFY(server.listen(name));
        }
        QTRY_VERIFY(server.hasPendingConnections());
        ViewerWire wire{server.nextPendingConnection()};
        const auto &payloads = wire.payloads;
        auto count = [&](int type) { return wire.count(type); };
        auto send = [&](Message type, const QJsonObject &data) { wire.send(type,data); };
        QTRY_COMPARE(count(Hello),1);
        const auto hello = QJsonDocument::fromJson(payloads.value(Hello)).object();
        QCOMPARE(hello["mediaControls"],QJsonValue(true));
        QCOMPARE(hello["appliedMedia"],QJsonValue(true));
        QCOMPARE(hello["controllerRefreshHz"].toInt(-1), client->monitorRefreshHz());
        auto session = sessionState(true);
        session["audioAvailable"] = true;
        send(SessionState,session);
        QJsonObject prefs{{"bitrateMbps",14},{"fpsCap",30},{"encoderMode","auto"},
                          {"audioBitrateKbps",96},{"audioJitterMode","low"}};
        auto media = prefs;
        media["audioVolume"] = 48;
        media["hudVisible"] = initialVisible;
        media["hudExpanded"] = false;
        media["hudPosX"] = -1;
        media["hudPosY"] = -1;
        media["notice"] = "<b>fixture</b>";
        send(MediaState,media);
        QTRY_COMPARE(client->media(),media.toVariantMap());
        // Inject the post-query result on offscreen QPA, which has no Win32 monitor.
        QVERIFY(QMetaObject::invokeMethod(client, "setMonitorRefreshHz", Q_ARG(int, 165)));
        QVERIFY(QMetaObject::invokeMethod(client, "setMonitorRefreshHz", Q_ARG(int, 165)));
        QTRY_COMPARE(count(MonitorMetrics), 1);
        QCOMPARE(payloads.value(MonitorMetrics), QByteArray(R"({"controllerRefreshHz":165})"));
        QCOMPARE(client->monitorRefreshHz(), 165);
        QVERIFY(QMetaObject::invokeMethod(client, "setMonitorRefreshHz", Q_ARG(int, 0)));
        QTRY_COMPARE(count(MonitorMetrics), 2);
        QCOMPARE(payloads.value(MonitorMetrics), QByteArray(R"({"controllerRefreshHz":0})"));
        QCOMPARE(client->hudVisible(),initialVisible);
        auto *toggle = window->findChild<QQuickItem *>("hudToggleButton");
        QVERIFY(toggle);
        QCOMPARE(toggle->property("checked").toBool(),initialVisible);
        media["hudVisible"] = !initialVisible;
        send(MediaState,media);
        QTRY_COMPARE(client->media(),media.toVariantMap());
        QCOMPARE(client->hudVisible(),initialVisible);
        if (!initialVisible) {
            auto *hud = window->findChild<QQuickItem *>("statusHud");
            QVERIFY(hud && !hud->isVisible());
            client->closeSession();
            return;
        }
        QJsonObject stats{{"fps",59},{"bitrateKbps",13700},{"rttMs",0},{"width",1920},{"height",1080},
                          {"droppedFrames",8},{"pipeDrops",3},{"rttKnown",false},{"sessionSeconds",3661},
                          {"transport","UDP LAN"},{"codec","H.264"},{"upstreamDrops",5},{"audioTargetMs",80},
                          {"audioPlcFrames",2},{"requestedBitrateMbps",14},{"requestedFpsCap",30}};
        send(Telemetry,stats);
        QTRY_COMPARE(client->telemetry()["fps"].toInt(),59);
        QCOMPARE(client->telemetry()["effectiveFpsCap"].toInt(),0);
        QCOMPARE(client->telemetry()["capturePath"].toString(),"unknown");
        stats["requestedFpsCap"] = 120;
        stats["effectiveFpsCap"] = 60;
        stats["maxFpsForRes"] = 60;
        stats["monitorRefreshHz"] = 165;
        stats["capturePath"] = "dxgi-vp";
        stats["h264Level"] = 52;
        send(Telemetry,stats);
        QTRY_COMPARE(client->telemetry(),stats.toVariantMap());
        QCOMPARE(window->property("duration").toString(),"01:01:01");
        auto *hud = window->findChild<QQuickItem *>("statusHud");
        auto *surface = window->findChild<landremote::render::D3D11SurfaceItem *>();
        auto *latency = window->findChild<QQuickItem *>("hudLatency");
        auto *drops = window->findChild<QQuickItem *>("hudDrops");
        QVERIFY(hud && surface && latency && drops);
        QVERIFY(!hud->hasActiveFocus() && !hud->activeFocusOnTab());
        QCOMPARE(hud->parentItem(),surface);
        auto checkHudPlacement = [&] {
            QTRY_COMPARE(hud->x()+hud->width(),surface->width()-12);
            QTRY_COMPARE(hud->y()+hud->height(),surface->height()-46);
            QVERIFY(hud->x() >= 8 && hud->y() >= 8);
        };
        checkHudPlacement();
        auto *cap = hud->findChild<QQuickItem *>("hudFpsCap");
        QVERIFY(cap && !cap->isVisible());
        QVERIFY(hud->isVisible() && !drops->isVisible() && !latency->isVisible());
        QVERIFY(hud->width() > 0 && hud->width() <= 124);
        const auto compactHeight = hud->height();
        auto checkRows = [&](const QStringList &expected) {
            qreal bottom = 0;
            QStringList actual;
            for (const auto *name : {"hudDuration","hudTransport","hudFps","hudBitrate","hudLatency",
                                     "hudResolution","hudCapture","hudFpsCap","hudDrops","hudAudio"}) {
                const auto *row = hud->findChild<QQuickItem *>(name);
                QVERIFY2(row,name);
                if (!row->isVisible()) continue;
                const auto pos = row->mapToItem(hud,QPointF());
                QCOMPARE(pos.x(),9.);
                QVERIFY2(pos.y() >= bottom,name);
                bottom = pos.y() + row->height();
                QVERIFY(bottom <= hud->height());
                actual.append(row->property("text").toString());
                QCOMPARE(row->acceptedMouseButtons(),Qt::NoButton);
                QCOMPARE(row->opacity(),1.);
                QCOMPARE(row->property("color").value<QColor>().alpha(),255);
            }
            QCOMPARE(actual,expected);
        };
        checkRows({"01:01:01","UDP LAN","59 fps","13.7 Mbps"});
        auto *bitrateRow = hud->findChild<QQuickItem *>("hudBitrate");
        QVERIFY(bitrateRow);
        stats["bitrateKbps"] = 600;
        send(Telemetry, stats);
        QTRY_COMPARE(bitrateRow->property("text").toString(), "600 kbps");
        QVERIFY(!bitrateRow->property("truncated").toBool());
        stats["bitrateKbps"] = 13700;
        auto *route = hud->findChild<QQuickItem *>("hudTransport");
        QVERIFY(route);
        const auto normal = route->property("color").value<QColor>();
        for (const auto &label : QStringList{"LAN", "IPv6", "Mesh", "STUN", "TURN"}) {
            stats["transport"] = label;
            send(Telemetry, stats);
            QTRY_COMPARE(route->property("text").toString(), label);
            QCOMPARE(route->property("color").value<QColor>() != normal, label == "TURN");
        }
        saveFixtureImage(window,"viewer-hud-turn.png");
        stats["transport"] = "UDP LAN";
        send(Telemetry, stats);
        QTRY_COMPARE(route->property("text").toString(), "UDP LAN");
        surface->framePresented({0,0,1,false,1920,1080});
        saveFixtureImage(window,"viewer-hud-compact.png");
        auto *quality = window->findChild<QQuickItem *>("qualityButton");
        auto *audio = window->findChild<QQuickItem *>("audioButton");
        auto *display = window->findChild<QQuickItem *>("displayButton");
        auto *qualityMenu = window->findChild<QObject *>("qualityMenu");
        auto *audioMenu = window->findChild<QObject *>("audioMenu");
        QVERIFY(quality && audio && display && qualityMenu && audioMenu);
        QTest::mouseMove(window,{20,100});
        QTRY_VERIFY(!client->localUiActive());
        const auto clearCount = count(ClearInput);
        QVERIFY(click(window,"quickSettingsButton"));
        auto *quickMenu = window->findChild<QObject *>("quickSettingsMenu");
        QVERIFY(quickMenu && quickMenu->property("visible").toBool());
        const qreal beforeX = quickMenu->property("x").toReal();
        QVERIFY(beforeX > 8);
        const auto aligned = [beforeX](QObject *menu) {
            return menu->property("visible").toBool() && qAbs(menu->property("x").toReal() - beforeX) < 0.01;
        };
        QVERIFY(quality->isVisible() && audio->isVisible() && !display->isVisible());
        auto *superScreen = window->findChild<QQuickItem *>("superScreenButton");
        QVERIFY(superScreen && !superScreen->isVisible());
        client->setSuperScreen(true);
        QVERIFY(!client->superScreenBusy());
        QVERIFY(click(window,"qualityButton"));
        QTRY_VERIFY(qualityMenu->property("visible").toBool() && client->localUiActive());
        QCOMPARE(qualityMenu->property("width").toReal(),368.);
        QVERIFY(aligned(qualityMenu));
        QTRY_VERIFY(count(ClearInput) > clearCount);
        auto *options = qualityMenu->property("contentItem").value<QQuickItem *>();
        QVERIFY(options);
        auto pickerInPage = [&](const char *name) {
            return visibleItem(options, [name](QQuickItem *item) { return item->objectName() == name; });
        };
        auto *fps = pickerInPage("fpsPicker");
        QVERIFY(fps && choiceLabels(fps).contains("匹配本机"));
        auto checkRates = [&](int hz, QList<int> expected) {
            QVERIFY(QMetaObject::invokeMethod(client, "setMonitorRefreshHz", Q_ARG(int, hz)));
            const auto labels = choiceLabels(fps);
            QVERIFY(labels.contains(QString("匹配本机 (%1 Hz)").arg(hz)));
            for (int rate : {15, 30, 60, 75, 90, 120, 144, 165, 240})
                QCOMPARE(labels.contains(QString("%1 fps").arg(rate)), expected.contains(rate));
        };
        checkRates(75, {30,60,75});
        checkRates(120, {30,60,90,120});
        checkRates(165, {30,60,90,120,144,165});
        saveFixtureImage(window,"viewer-quality.png");
        int edits = 0;
        auto choose = [&](const QString &label, const char *picker = nullptr) {
            if (picker) {
                QVERIFY2(chooseOption(pickerInPage(picker), label), qPrintable(label));
            } else {
                auto *button = buttonWithText(options,label);
                QVERIFY2(button,qPrintable(label));
                QVERIFY(QMetaObject::invokeMethod(button,"clicked"));
            }
            ++edits;
            QTRY_COMPARE(count(SetMediaPrefs),edits);
            QCOMPARE(QJsonDocument::fromJson(payloads.value(SetMediaPrefs)).object(),prefs);
        };
        prefs["bitrateMbps"] = 30; choose("30 Mbps");
        prefs["fpsCap"] = 60; choose("60 fps", "fpsPicker");
        QCOMPARE(payloads.value(SetMediaPrefs),QByteArray(R"({"bitrateMbps":30,"fpsCap":60,"encoderMode":"auto","audioBitrateKbps":96,"audioJitterMode":"low"})"));
        prefs["bitrateMbps"] = 50; choose("50 Mbps");
        // A preceding command's echo can arrive between two clicks.
        media["notice"] = "";
        media["bitrateMbps"] = 30; media["fpsCap"] = 60;
        send(MediaState,media);
        QTRY_COMPARE(client->media(),media.toVariantMap());
        auto custom = [&](const char *fieldName, const QString &fieldKey, int value) {
            auto *field = visibleItem(options, [fieldName](QQuickItem *item) { return item->objectName() == fieldName; });
            QVERIFY(field);
            field->setProperty("text", fieldKey == "fpsCap" ? "241" : "301");
            QVERIFY(!field->property("acceptableInput").toBool());
            field->setProperty("text", QString::number(value));
            QVERIFY(field->property("acceptableInput").toBool());
            field->forceActiveFocus();
            QTest::keyClick(window, Qt::Key_Return);
            prefs[fieldKey] = value;
            ++edits;
            QTRY_COMPARE(count(SetMediaPrefs), edits);
            QCOMPARE(QJsonDocument::fromJson(payloads.value(SetMediaPrefs)).object(),prefs);
        };
        QVERIFY(chooseOption(fps, "自定义…"));
        custom("customFps", "fpsCap", 239);
        prefs["encoderMode"] = "software"; choose("兼容软编 (H.264)");
        auto *bitrate = buttonWithText(options,"50 Mbps");
        QVERIFY(bitrate && bitrate->property("highlighted").toBool());
        custom("customBitrate", "bitrateMbps", 299);
        auto *slider = visibleItem(options, [](QQuickItem *item) { return item->objectName() == "targetBitrate"; });
        QVERIFY(slider && slider->isVisible());
        const auto position = [&](qreal fraction) {
            return slider->mapToScene({slider->width()*fraction,slider->height()/2}).toPoint();
        };
        QTest::mousePress(window,Qt::LeftButton,{},position(.35));
        QTest::mouseMove(window,position(.72));
        QTest::mouseMove(window,position(.8));
        QCOMPARE(count(SetMediaPrefs),edits);
        QTest::mouseRelease(window,Qt::LeftButton,{},position(.8));
        QTRY_COMPARE(count(SetMediaPrefs),edits+1);
        prefs["bitrateMbps"] = slider->property("value").toInt();
        QCOMPARE(QJsonDocument::fromJson(payloads.value(SetMediaPrefs)).object(),prefs);
        QVERIFY(QMetaObject::invokeMethod(qualityMenu,"close"));
        QVERIFY(click(window,"quickSettingsButton"));
        QVERIFY(click(window,"audioButton"));
        QTRY_VERIFY(!qualityMenu->property("visible").toBool() && audioMenu->property("visible").toBool() && client->localUiActive());
        QCOMPARE(audioMenu->property("width").toReal(),368.);
        QVERIFY(aligned(audioMenu));
        saveFixtureImage(window,"viewer-audio.png");
        auto *volume = window->findChild<QQuickItem *>("audioVolumeSlider");
        QVERIFY(volume && volume->isVisible());
        QTest::mouseClick(window,Qt::LeftButton,{},volume->mapToScene({volume->width()-1,volume->height()/2}).toPoint());
        QTRY_VERIFY(count(SetAudioVolume) > 0);
        QCOMPARE(payloads.value(SetAudioVolume),QByteArray(R"({"volume":100})"));
        QCOMPARE(count(SetAudioMute),0);
        options = audioMenu->property("contentItem").value<QQuickItem *>();
        QVERIFY(options);
        ++edits; // the custom bitrate slider committed on release
        prefs["audioJitterMode"] = "smooth"; choose("流畅抗抖 (100–200ms)");
        prefs["audioBitrateKbps"] = 192; choose("192 kbps", "opusPicker");
        prefs["audioBitrateKbps"] = 510; choose("510 kbps", "opusPicker");
        auto *mute = window->findChild<QQuickItem *>("audioMenuMute");
        QVERIFY(mute && QMetaObject::invokeMethod(mute,"clicked"));
        QTRY_COMPARE(count(SetAudioMute),1);
        QCOMPARE(payloads.value(SetAudioMute),QByteArray(R"({"muted":true})"));
        QCOMPARE(client->media()["audioVolume"].toInt(),100);
        QVERIFY(QMetaObject::invokeMethod(audioMenu,"close"));
        QVERIFY(click(window,"quickSettingsButton"));
        auto *hudMenu = window->findChild<QObject *>("hudMenu");
        QVERIFY(hudMenu && !toggle->isVisible());
        QVERIFY(click(window,"hudButton"));
        QTRY_VERIFY(aligned(hudMenu) && client->localUiActive());
        QVERIFY(click(window,"hudToggleButton"));
        QVERIFY(!client->hudVisible() && !hud->isVisible());
        QVERIFY(aligned(hudMenu));
        media["hudVisible"] = true;
        media["hudPosX"] = 0.1; // Legacy saved positions must not move the fixed overlay.
        media["hudPosY"] = 0.2;
        send(MediaState,media);
        QTRY_COMPARE(client->media(),media.toVariantMap());
        QVERIFY(!client->hudVisible() && !toggle->property("checked").toBool());
        QVERIFY(click(window,"hudToggleButton"));
        QVERIFY(client->hudVisible() && hud->isVisible());
        QVERIFY(aligned(hudMenu));
        checkHudPlacement();
        QCOMPARE(count(SetHudPrefs),0);
        auto *opacity = window->findChild<QQuickItem *>("hudOpacitySlider");
        auto *expand = window->findChild<QQuickItem *>("hudExpandedSwitch");
        QVERIFY(opacity && expand && expand->isVisible() && opacity->isVisible());
        auto checkOpacity = [hud](qreal expected) {
            QCOMPARE(hud->property("hudOpacity").toReal(),expected);
            QCOMPARE(hud->opacity(),1.);
            const auto alpha = hud->property("color").value<QColor>().alphaF();
            QVERIFY(qAbs(alpha - (0.675 + 0.325 * expected)) < .002);
        };
        QCOMPARE(client->hudOpacity(),.75);
        checkOpacity(.75);
        QCOMPARE(opacity->property("value").toInt(),75);
        client->setHudOpacity(-1);
        checkOpacity(.20);
        QCOMPARE(opacity->property("value").toInt(),20);
        client->setHudOpacity(2);
        checkOpacity(1.);
        QCOMPARE(opacity->property("value").toInt(),100);
        QTRY_VERIFY(opacity->width() > 100);
        const auto middle = centerOf(opacity);
        QTest::mousePress(window,Qt::LeftButton,{},middle + QPoint(opacity->width()/2-8,0));
        QTest::mouseMove(window,middle);
        QVERIFY(opacity->property("pressed").toBool());
        QCOMPARE(client->hudOpacity(),.60);
        checkOpacity(.60);
        QTest::mouseRelease(window,Qt::LeftButton,{},middle);
        QCOMPARE(RemoteViewerController().hudOpacity(),.60);
        QCOMPARE(count(SetHudPrefs),0);
        constexpr int cycles = 20;
        for (int i = 0; i < cycles; ++i) {
            for (bool expanded : {true, false}) {
                QVERIFY(click(window, "hudExpandedSwitch"));
                QTRY_COMPARE(drops->isVisible(), expanded);
                checkHudPlacement();
                QVERIFY(aligned(hudMenu));
            }
        }
        QTest::mouseClick(window,Qt::LeftButton,{},centerOf(expand));
        QTRY_VERIFY(drops->isVisible());
        QVERIFY(aligned(hudMenu));
        checkHudPlacement();
        auto *capture = hud->findChild<QQuickItem *>("hudCapture");
        QVERIFY(capture && capture->isVisible());
        QTRY_VERIFY(hud->width() <= 160 && hud->height() > compactHeight && hud->height() > hud->width());
        QVERIFY(cap->isVisible() && cap->property("text").toString().startsWith("上限 60 · "));
        QCOMPARE(capture->property("text").toString(), "dxgi-vp · H.264");
        checkRows({"01:01:01","UDP LAN","59 fps","13.7 Mbps","1920×1080","dxgi-vp · H.264",
                   "上限 60 · 自动","丢帧 5/3","音量 48%"});
        QJsonObject expectedHud{{"visible",true},{"expanded",true},{"posX",-1},{"posY",-1}};
        QTRY_COMPARE(count(SetHudPrefs),2 * cycles + 1);
        QCOMPARE(QJsonDocument::fromJson(payloads.value(SetHudPrefs)).object(),expectedHud);
        QCOMPARE(drops->property("text").toString(),"丢帧 5/3");
        QTRY_VERIFY(drops->implicitWidth() <= drops->parentItem()->width());
        const auto normalWidth = hud->width();
        stats["upstreamDrops"] = 123456789;
        stats["pipeDrops"] = 987654321;
        send(Telemetry,stats);
        QTRY_COMPARE(drops->property("text").toString(),"丢帧 123456789/987654321");
        QTRY_VERIFY(hud->width() > normalWidth && hud->width() <= 264.);
        QVERIFY(drops->implicitWidth() <= drops->width() && !drops->property("truncated").toBool());
        stats["upstreamDrops"] = 5;
        stats["pipeDrops"] = 3;
        send(Telemetry,stats);
        QTRY_COMPARE(hud->width(),normalWidth);
        QVERIFY(click(window,"hudMenuBack"));
        QTRY_VERIFY(aligned(quickMenu));
        if (qEnvironmentVariableIntValue("LANDREMOTE_QT_TEST_IMAGES") == 1) {
            // Stress the lowest backdrop alpha over both extremes of synthetic video.
            QVERIFY(QMetaObject::invokeMethod(quickMenu,"close"));
            const auto dark = window->color();
            const auto savedOpacity = client->hudOpacity();
            client->setHudOpacity(.20);
            saveFixtureImage(window,"viewer-hud-details.png");
            window->setColor(Qt::white);
            saveFixtureImage(window,"viewer-hud-bright.png");
            window->setColor(dark);
            client->setHudOpacity(savedOpacity);
            QVERIFY(click(window,"quickSettingsButton"));
        }
        window->resize(window->minimumSize());
        QTRY_COMPARE(surface->width(),400.);
        checkHudPlacement();
        QVERIFY(quickMenu->property("visible").toBool());
        QTRY_COMPARE(quickMenu->property("x").toReal(),8.);
        QVERIFY(quickMenu->property("y").toReal() >= 38);
        QVERIFY(quickMenu->property("x").toReal()+quickMenu->property("width").toReal() <= window->width()-8);
        QVERIFY(quickMenu->property("y").toReal()+quickMenu->property("height").toReal() <= window->height()-8);
        auto *disconnect = window->findChild<QQuickItem *>("disconnectButton");
        QVERIFY(disconnect && disconnect->isVisible());
        QTRY_VERIFY(window->contentItem()->contains(centerOf(disconnect)));
        saveFixtureImage(window,"viewer-small.png");
        QVERIFY(click(window,"hudButton"));
        QVERIFY(click(window,"hudExpandedSwitch"));
        QVERIFY(!drops->isVisible() && !capture->isVisible());
        expectedHud["expanded"] = false;
        QTRY_COMPARE(count(SetHudPrefs),2 * cycles + 2);
        QVERIFY(click(window,"hudMenuBack"));
        QCOMPARE(quickMenu->property("x").toReal(),8.);
        QVERIFY(click(window, "qualityButton"));
        QTRY_VERIFY(qualityMenu->property("visible").toBool());
        QCOMPARE(qualityMenu->property("x").toReal(),8.);
        QVERIFY(qualityMenu->property("width").toReal() <= window->width() - 16);
        QVERIFY(click(window, "qualityMenuBack"));
        QTRY_VERIFY(quickMenu->property("visible").toBool());
        QCOMPARE(quickMenu->property("x").toReal(),8.);
        QCOMPARE(QJsonDocument::fromJson(payloads.value(SetHudPrefs)).object(),expectedHud);
        QCOMPARE(count(Pointer),0);
        stats["rttKnown"] = true; stats["rttMs"] = 9;
        send(Telemetry,stats);
        QTRY_VERIFY(latency->isVisible() && latency->property("text").toString() == "9 ms");
        session["phase"] = "reconnecting";
        send(SessionState,session);
        send(Telemetry,stats); // A late sample must not revive the previous connection.
        QTRY_COMPARE(client->session()["phase"].toString(),"reconnecting");
        QCOMPARE(client->telemetry()["fps"].toInt(),0);
        QCOMPARE(client->telemetry()["bitrateKbps"].toInt(),0);
        QCOMPARE(client->telemetry()["rttMs"].toInt(),0);
        QVERIFY(!latency->isVisible());
        QCOMPARE(hud->findChild<QQuickItem *>("hudTransport")->property("text").toString(),"重连中");
        QVERIFY(!client->telemetry()["rttKnown"].toBool() && client->telemetry()["transport"].toString().isEmpty());
        QVERIFY(click(window,"hudButton"));
        QVERIFY(click(window,"hudToggleButton"));
        QTRY_VERIFY(!hud->isVisible());
        QVERIFY(!client->hudVisible() && client->media()["hudVisible"].toBool());
        QVERIFY(!client->session()["audioAvailable"].toBool());
        QVERIFY(!mute->isEnabled());
        session["phase"] = "connected";
        session["audioAvailable"] = false;
        session["audioMuted"] = true;
        send(SessionState,session);
        QTRY_VERIFY(client->session()["audioMuted"].toBool());
        QVERIFY(!mute->isEnabled());
        client->setMuted(false);
        // A later outbound message fences the negative check on the pipe writer.
        const auto volumeEdits = count(SetAudioVolume);
        client->setAudioVolume(47);
        QTRY_COMPARE(count(SetAudioVolume),volumeEdits + 1);
        QCOMPARE(count(SetAudioMute),1);
        QCOMPARE(payloads.value(SetAudioVolume),QByteArray(R"({"volume":47})"));
        QCOMPARE(count(SetHudPrefs),2 * cycles + 2);
        media["hudPosX"] = -0.5; // Only -1 and normalized coordinates are valid.
        send(MediaState,media);
        QTRY_COMPARE(client->session()["phase"].toString(),"closed");
        client->closeSession();
    }

    void hostAudioControls() {
        Workbench ui("audio-control");
        auto *w = ui.window;
        auto &b = ui.bridge;
        QVERIFY(w);
        QTRY_VERIFY(b.available() && !b.busy());
        QVERIFY(click(w, "openSettings"));
        QVERIFY(click(w, "mediaTab"));
        auto *tray = ui.shell.findChild<QAction *>("trayHostAudioStop");
        auto *badge = w->findChild<QObject *>("hostAudioStatus");
        auto *warning = w->findChild<QObject *>("hostAudioConsentWarning");
        auto *settings = w->findChild<QObject *>("settingsDialog");
        QVERIFY(tray && badge && warning && settings);
        QTRY_COMPARE(b.hostAudio()["generation"].toString(), "9007199254740993");
        QCOMPARE(badge->property("text").toString(), "正在共享");
        const auto trace = [&] {
            QFile f(ui.fixture.dir.filePath("synthetic.audio.trace"));
            return f.open(QIODevice::ReadOnly) ? f.readAll() : QByteArray{};
        };
        b.applyHostAudio("process", 0);
        QVERIFY(!b.hostAudioPending());
        QVERIFY(click(w, "hostAudioProcess"));
        QVERIFY(ui.visible("hostAudioConsentWarning"));
        QVERIFY(warning->property("text").toString().contains("可能包含其他播放设备上的声音"));
        QVERIFY(click(w, "hostAudioConsentCancel"));
        QVERIFY(!trace().contains("host-audio-apply"));
        QVERIFY(click(w, "hostAudioProcess"));
        QVERIFY(click(w, "hostAudioConsentAccept"));
        QTRY_VERIFY(trace().contains("host-audio-apply"));
        QVERIFY(!settings->property("dirty").toBool());
        QVERIFY(!b.busy() && b.hostAudioPending());
        // Block the ordinary settings lane and the concurrent audio enable.
        b.setAudioVolume(41);
        QTRY_VERIFY(ui.fixture.operations().contains("set-audio-volume"));
        QVERIFY(b.busy() && tray->isEnabled());
        QVERIFY(click(w, "hostAudioEmergencyStop"));
        QCOMPARE(badge->property("text").toString(), "关闭中");
        tray->trigger(); // coalesce only another in-flight stop
        QTRY_COMPARE(badge->property("text").toString(), "已关闭");
        QVERIFY(b.busy() && b.hostAudioPending());
        QTRY_VERIFY(!b.hostAudioPending() && !b.busy());
        QCOMPARE(b.hostAudio()["state"].toString(), "off");
        QCOMPARE(b.hostAudio()["generation"].toString(), "9007199254740995");
        QCOMPARE(trace().count("host-audio-stop"), 1);
        QVERIFY(!ui.fixture.trace().contains("host-audio"));
        tray->trigger();
        QTRY_COMPARE(trace().count("host-audio-stop"), 2);
        QTRY_VERIFY(!b.hostAudioPending());
        ui.shell.exitApp();
        QTRY_COMPARE(ui.stopped.count(), 1);

        Workbench legacy("audio-legacy");
        QTRY_VERIFY(legacy.bridge.available());
        QVERIFY(click(legacy.window, "openSettings"));
        QVERIFY(click(legacy.window, "mediaTab"));
        QTRY_COMPARE(legacy.bridge.hostAudio()["state"].toString(), "unconfirmed");
        QVERIFY(!click(legacy.window, "hostAudioEndpoint"));
        QVERIFY(!click(legacy.window, "hostAudioProcess"));
        QVERIFY(click(legacy.window, "hostAudioEmergencyStop"));
        QTRY_COMPARE(legacy.bridge.hostAudio()["state"].toString(), "unconfirmed");
        legacy.shell.exitApp();
        QTRY_COMPARE(legacy.stopped.count(), 1);

        // Standalone helpers send off/none placeholders without authority
        // to observe a host in a different process.
        Workbench standalone("audio-standalone");
        QTRY_VERIFY(standalone.bridge.available());
        QVERIFY(click(standalone.window, "openSettings"));
        QVERIFY(click(standalone.window, "mediaTab"));
        QTRY_COMPARE(standalone.bridge.hostAudio()["active"].toString(), "none");
        auto *configured = standalone.window->findChild<QObject *>("hostAudioConfigured");
        auto *active = standalone.window->findChild<QObject *>("hostAudioActive");
        QVERIFY(configured && active);
        QCOMPARE(configured->property("text").toString(), "配置 · 未确认");
        QCOMPARE(active->property("text").toString(), "实际采集 · 未确认");
        standalone.shell.exitApp();
        QTRY_COMPARE(standalone.stopped.count(), 1);

        // The B2 control process remains available if the conventional
        // desktop-bridge command is disabled on this managed installation.
        Workbench separate("audio-only");
        QTRY_VERIFY(separate.bridge.message().contains("退出"));
        QVERIFY(!separate.bridge.preferencesAvailable());
        QVERIFY(click(separate.window, "openSettings"));
        QVERIFY(click(separate.window, "mediaTab"));
        QTRY_COMPARE(separate.bridge.hostAudio()["state"].toString(), "off");
        QVERIFY(!click(separate.window, "hostAudioProcess"));
        QVERIFY(click(separate.window, "hostAudioEndpoint"));
        QTRY_COMPARE(separate.bridge.hostAudio()["state"].toString(), "active");
        QVERIFY(click(separate.window, "hostAudioEmergencyStop"));
        separate.shell.exitApp();
        QTRY_COMPARE(separate.stopped.count(), 1);
        QCOMPARE(separate.bridge.hostAudio()["state"].toString(), "off");

        // No open media pane or ordinary refresh to complete these tray stops.
        for (const auto scenario : {"audio-pending", "audio-store-failed"}) {
            Workbench hidden(scenario);
            auto *action = hidden.shell.findChild<QAction *>("trayHostAudioStop");
            QVERIFY(action && action->isEnabled());
            action->trigger();
            QTRY_VERIFY(!hidden.bridge.hostAudioPending());
            if (QByteArray(scenario) == "audio-pending") {
                QTRY_COMPARE(hidden.bridge.hostAudio()["state"].toString(), "off");
                QVERIFY(action->text().contains("已关闭"));
            } else {
                QCOMPARE(hidden.bridge.hostAudio()["state"].toString(), "blocked");
                QVERIFY(action->text().contains("已阻断，保存未确认"));
                QVERIFY(!action->text().contains("已关闭"));
            }
            hidden.shell.exitApp();
            QTRY_COMPARE(hidden.stopped.count(), 1);
        }
    }

    void viewerShortcuts() {
        Workbench ui("media");
        auto *w = ui.window;
        auto &b = ui.bridge;
        QVERIFY(w);
        QTRY_VERIFY(b.available());
        const auto defaults = b.defaultViewerShortcuts();
        QCOMPARE(b.viewerShortcuts(), defaults);
        QVERIFY(click(w, "openSettings"));
        QVERIFY(click(w, "mediaTab"));
        auto *pane = w->findChild<QQuickItem *>("mediaInteractPane");
        auto *apply = w->findChild<QQuickItem *>("settingsSaveButton");
        auto *settings = w->findChild<QObject *>("settingsDialog");
        QVERIFY(pane && apply && settings);
        auto *scroll = pane->property("contentItem").value<QQuickItem *>();
        QVERIFY(scroll);
        QTRY_VERIFY(scroll->property("contentHeight").toReal() > scroll->height());
        scroll->setProperty("contentY", scroll->property("contentHeight").toReal() - scroll->height());
        QTRY_VERIFY(!b.busy());
        saveFixtureImage(w, "shortcuts.png");
        auto *exitHint = w->findChild<QQuickItem *>("fullscreenExitHint");
        QVERIFY(exitHint && !exitHint->isVisible());
        QVERIFY(click(w, "enableShortcut_fullscreen"));
        QVERIFY(exitHint->isVisible() && exitHint->property("text").toString().contains("退出远控全屏"));
        ui.shell.reachable = false;
        emit ui.shell.trayChanged();
        QVERIFY(exitHint->property("text").toString().contains("无法进入全屏"));
        ui.shell.reachable = true;
        emit ui.shell.trayChanged();
        QVERIFY(click(w, "enableShortcut_fullscreen"));
        QVERIFY(!exitHint->isVisible() && !settings->property("dirty").toBool());
        QVERIFY(click(w, "recordShortcut_fullscreen"));
        QTest::keyClick(w, Qt::Key_F);
        QVERIFY(!pane->property("shortcutError").toString().isEmpty());
        QTest::keyClick(w, Qt::Key_Escape);
        QVERIFY(ui.visible("settingsDialog") && !settings->property("dirty").toBool());
        QVERIFY(click(w, "recordShortcut_fullscreen"));
        QTest::keyClick(w, Qt::Key_M, Qt::ControlModifier | Qt::AltModifier);
        QVERIFY(pane->property("shortcutError").toString().contains("其他操作"));
        QVERIFY(!apply->isEnabled());
        QTest::keyClick(w, Qt::Key_F11, Qt::ControlModifier | Qt::ShiftModifier);
        QVERIFY(click(w, "enableShortcut_mute"));
        QCOMPARE(b.viewerShortcuts(), defaults);
        QTRY_VERIFY(apply->isEnabled());
        QVERIFY(click(w, "settingsSaveButton"));
        QTRY_COMPARE(b.viewerShortcuts()["fullscreen"].toString(), "Ctrl+Shift+F11");
        QCOMPARE(b.viewerShortcuts()["mute"].toString(), "disabled");
        QTRY_VERIFY(!settings->property("dirty").toBool());
        QVERIFY(click(w, "resetViewerShortcuts"));
        QTRY_VERIFY(apply->isEnabled());
        QVERIFY(click(w, "settingsSaveButton"));
        QTRY_COMPARE(b.viewerShortcuts(), defaults);
        QTRY_VERIFY(!b.busy());
        QVERIFY(click(w, "enableShortcut_sas"));
        QVERIFY(click(w, "settingsDoneButton"));
        QCOMPARE(b.viewerShortcuts(), defaults);
        ui.shell.exitApp();
        QTRY_COMPARE(ui.stopped.count(), 1);
    }

    void audioOutputPreferences() {
        hostAudioControls(); // part of the existing qt_shell_protocol CTest selection
        Workbench ui("media");
        auto *w = ui.window;
        auto &b = ui.bridge;
        QVERIFY(w);
        QTRY_VERIFY(b.available() && b.audioOutputsSupported());
        QCOMPARE(b.audioOutputs().size(), 2);
        QVERIFY(click(w, "openSettings"));
        auto *settings = w->findChild<QObject *>("settingsDialog");
        auto *output = w->findChild<QObject *>("settingsAudioOutput");
        auto *apply = w->findChild<QQuickItem *>("settingsSaveButton");
        QVERIFY(settings && output && apply);
        QTRY_COMPARE(ui.fixture.operations().count("get-cache-info"), 1);
        QCOMPARE(ui.fixture.operations().count("list-audio-outputs"), 0);
        QVERIFY(!ui.visible("settingsAudioOutput") && !ui.visible("clearCacheButton"));
        QVERIFY(click(w, "settingsMaintenanceToggle"));
        QVERIFY(ui.visible("cacheSizeLabel") && ui.visible("cacheHint"));
        QSignalSpy cleared(&b, &Bridge::cacheActionFinished);
        QVERIFY(click(w, "clearCacheButton"));
        QTRY_COMPARE(cleared.count(), 1);
        QCOMPARE(ui.fixture.operations().count("clear-cache"), 1);
        auto choose = [](QObject *selector, const QVariant &id) {
            return QMetaObject::invokeMethod(selector, "chosen", Q_ARG(QVariant, id));
        };
        QVERIFY(click(w, "settingsDarkMode"));
        QVERIFY(click(w, "mediaTab"));
        QTRY_COMPARE(ui.fixture.operations().count("list-audio-outputs"), 1);
        QTRY_VERIFY(ui.visible("mediaInteractPane") && ui.visible("settingsAudioOutput"));
        QVERIFY(choose(output, "headset"));
        QVERIFY(click(w, "generalTab"));
        QVERIFY(!ui.visible("settingsAudioOutput"));
        QVERIFY(click(w, "mediaTab"));
        QCOMPARE(output->property("selectedDeviceId").toString(), "headset");
        QVERIFY(QMetaObject::invokeMethod(output, "refreshRequested"));
        QTRY_COMPARE(ui.fixture.operations().count("list-audio-outputs"), 2);
        QTRY_VERIFY(!b.busy());
        QCOMPARE(settings->property("draftOutput").toString(), "headset");
        QVERIFY(settings->property("draftDark").toBool());
        QVERIFY(click(w, "settingsDoneButton"));
        QVERIFY(b.audioOutputDeviceId().isEmpty());
        QCOMPARE(b.themeMode(), "light");
        QVERIFY(click(w, "openSettings"));
        QCOMPARE(output->property("selectedMode").toString(), "default");
        QVERIFY(click(w, "mediaTab"));
        QVERIFY(choose(output, "headset"));
        QTRY_VERIFY(apply->isEnabled());
        QVERIFY(click(w, "settingsSaveButton"));
        QTRY_COMPARE(b.audioOutputDeviceId(), "headset");
        QTRY_VERIFY(!apply->isEnabled() && ui.visible("settingsDialog"));
        auto *requested = w->findChild<QQuickItem *>("mediaRequestedOutput");
        auto *active = w->findChild<QQuickItem *>("mediaActiveOutput");
        auto *badge = output->findChild<QQuickItem *>("audioOutputRouteBadge");
        QVERIFY(requested && active && badge && badge->isVisible());
        QCOMPARE(requested->property("text").toString(), "耳机");
        QCOMPARE(active->property("text").toString(), "未播放");
        QCOMPARE(badge->property("text").toString(), "等待重连");
        saveFixtureImage(w, "settings-media-waiting.png");
        QVERIFY(click(w, "generalTab"));
        QVERIFY(!ui.visible("settingsAudioOutput") && !ui.visible("settingsAudioVolume"));
        QVERIFY(click(w, "mediaTab"));
        QTRY_VERIFY(ui.visible("settingsAudioOutput") && ui.visible("settingsAudioVolume"));
        QVERIFY(choose(output, QStringLiteral("")));
        QVERIFY(click(w, "settingsSaveCloseButton"));
        QTRY_VERIFY(!ui.visible("settingsDialog") && b.audioOutputDeviceId().isEmpty());
        w->setProperty("selectedId", "synthetic-id");
        auto *peer = w->findChild<QObject *>("peerAudioOutput");
        QVERIFY(peer);
        for (const QVariant &value : QVariantList{QStringLiteral("headset"), QStringLiteral(""), QVariant::fromValue(nullptr)}) {
            QTRY_VERIFY(!b.busy());
            QVERIFY(click(w, "deviceMediaSettings"));
            QTRY_VERIFY(ui.visible("deviceMediaDialog"));
            QVERIFY(choose(peer, value));
            QCOMPARE(peer->property("selectedMode").toString(),
                value.isNull() ? "inherit" : value.toString().isEmpty() ? "default" : "pinned");
            QVERIFY(click(w, "saveDeviceMedia"));
            QTRY_VERIFY(!b.busy());
            const auto prefs = b.devices().first().toMap()["mediaPrefs"].toMap();
            QCOMPARE(prefs.contains("audioOutputDeviceId"), !value.isNull());
            if (!value.isNull()) QCOMPARE(prefs["audioOutputDeviceId"], value);
        }
        ui.shell.exitApp();
        QTRY_COMPARE(ui.stopped.count(), 1);
    }

    void workbenchMedia() {
        Fixture f("media"); Bridge b; Shell shell(b); QQmlApplicationEngine engine;
        engine.setInitialProperties({{"bridge",QVariant::fromValue(&b)},{"shell",QVariant::fromValue(&shell)}});
        engine.load(QUrl("qrc:/desktop/ui/Main.qml"));
        QVERIFY(!engine.rootObjects().isEmpty());
        auto *window = qobject_cast<QQuickWindow *>(engine.rootObjects().first());
        QVERIFY(window);
        shell.attach(window, false);
        window->show();
        b.open(f.dir.path());
        QTRY_VERIFY(b.available());
        QCOMPARE(b.audioVolume(),37);
        QVERIFY(!b.hudVisible());
        window->setProperty("selectedId","synthetic-id");
        auto *button = window->findChild<QQuickItem *>("deviceMediaSettings");
        auto *dialog = window->findChild<QObject *>("deviceMediaDialog");
        QVERIFY(dialog && button && button->isVisible() && QMetaObject::invokeMethod(button,"clicked"));
        QTRY_VERIFY(dialog->property("visible").toBool());
        auto prefs = b.devices().first().toMap()["mediaPrefs"].toMap();
        QCOMPARE(prefs["audioJitterMode"].toString(),"low");
        QCOMPARE(dialog->property("draft").toMap(),prefs);
        QCOMPARE(prefs["videoCodec"].toString(), "auto");
        QCOMPARE(prefs["chroma444"], QVariant(false));
        QCOMPARE(prefs.value("hdr"), QVariant(false));
        saveFixtureImage(window, "media-prefs.png");
        auto *options = dialog->property("contentItem").value<QQuickItem *>();
        QVERIFY(options);
        auto *codec = buttonWithText(options, "HEVC");
        auto *chroma = options->findChild<QQuickItem *>("chroma444Switch");
        auto *hdr = options->findChild<QQuickItem *>("hdrSwitch");
        QVERIFY(codec && chroma && !chroma->isVisible());
        QVERIFY(hdr && !hdr->isVisible() && !hdr->isEnabled());
        QVERIFY(!b.experimentalFeatures());
        b.setExperimentalFeatures(true);
        QTRY_VERIFY(b.experimentalFeatures() && chroma->isVisible() && hdr->isVisible() && hdr->isEnabled());
        QVERIFY(QMetaObject::invokeMethod(codec, "clicked"));
        QVERIFY(QMetaObject::invokeMethod(chroma, "click"));
        QVERIFY(QMetaObject::invokeMethod(hdr, "click"));
        prefs["videoCodec"] = "hevc";
        prefs["chroma444"] = true;
        prefs["hdr"] = true;
        QCOMPARE(dialog->property("draft").toMap(), prefs);
        auto *automatic = options->findChild<QQuickItem *>("autoBitrate");
        auto *presets = options->findChild<QQuickItem *>("bitratePresets");
        auto *slider = options->findChild<QQuickItem *>("targetBitrate");
        auto *readout = options->findChild<QQuickItem *>("customBitrate");
        auto *fps = options->findChild<QQuickItem *>("fpsPicker");
        QVERIFY(automatic && presets && slider && readout && fps);
        QCOMPARE(slider->property("from").toReal(), 1.);
        QCOMPARE(slider->property("to").toReal(), 300.);
        QVERIFY(!automatic->property("checked").toBool());
        QVERIFY(QMetaObject::invokeMethod(automatic, "click"));
        QCOMPARE(dialog->property("draft").toMap()["bitrateMbps"].toInt(), 0);
        QVERIFY(!slider->isVisible() && !presets->isVisible() && !readout->isVisible());
        QVERIFY(QMetaObject::invokeMethod(automatic, "click"));
        QVERIFY(slider->isVisible() && presets->isVisible() && readout->isVisible());
        QCOMPARE(readout->property("text").toString(), prefs["bitrateMbps"].toString());
        readout->forceActiveFocus();
        QVERIFY(readout->setProperty("text", "123"));
        QTest::keyClick(window, Qt::Key_Return);
        QCOMPARE(dialog->property("draft").toMap()["bitrateMbps"].toInt(), 123);
        QCOMPARE(slider->property("value").toInt(), 123);
        QCOMPARE(b.devices().first().toMap()["mediaPrefs"].toMap()["bitrateMbps"], prefs["bitrateMbps"]);
        QVERIFY(buttonWithText(presets, "15 Mbps") && buttonWithText(presets, "30 Mbps"));
        auto *rate = buttonWithText(presets,"50 Mbps");
        const auto hz = shell.currentScreen()->refreshRate();
        QVERIFY(choiceLabels(fps).contains(QString("匹配本机 (%1 Hz)").arg(hz > 1 ? qRound(hz) : 60)));
        auto *customFps = options->findChild<QQuickItem *>("customFps");
        QVERIFY(customFps && !customFps->isVisible());
        for (const bool cancel : {false, true}) {
            QVERIFY(chooseOption(fps, "自定义…"));
            QTRY_VERIFY(customFps->isVisible() && customFps->hasActiveFocus());
            customFps->setProperty("text", cancel ? "90" : "241");
            if (cancel) QTest::keyClick(window, Qt::Key_Escape);
            else fps->forceActiveFocus();
            QTRY_VERIFY(!customFps->isVisible() && dialog->property("visible").toBool());
            QCOMPARE(fps->property("currentText").toString(), "30 fps");
            QCOMPARE(dialog->property("draft").toMap()["fpsCap"].toInt(), 30);
        }
        QVERIFY(rate && QMetaObject::invokeMethod(rate,"clicked"));
        QCOMPARE(readout->property("text").toString(), "50");
        QVERIFY(QMetaObject::invokeMethod(dialog,"accept"));
        prefs["bitrateMbps"] = 50;
        QTRY_COMPARE(b.devices().first().toMap()["mediaPrefs"].toMap(),prefs);
        QVERIFY(f.trace().split('\n').contains(R"({"v":1,"op":"set-media-prefs","deviceId":"synthetic-id","bitrateMbps":50,"fpsCap":30,"encoderMode":"software","audioBitrateKbps":96,"audioJitterMode":"low","videoCodec":"hevc","chroma444":true,"hdr":true})"));
        QTRY_VERIFY(!b.busy() && !dialog->property("visible").toBool());
        QVERIFY(QMetaObject::invokeMethod(button, "clicked"));
        QTRY_VERIFY(hdr->isVisible() && hdr->property("checked").toBool());
        QCOMPARE(dialog->property("draft").toMap(), prefs);
        QVERIFY(QMetaObject::invokeMethod(hdr, "click"));
        QVERIFY(QMetaObject::invokeMethod(dialog, "accept"));
        prefs["hdr"] = false;
        QTRY_COMPARE(b.devices().first().toMap()["mediaPrefs"].toMap(), prefs);
        QTRY_VERIFY(!b.busy() && !dialog->property("visible").toBool());
        emit shell.settingsRequested();
        auto *settings = window->findChild<QObject *>("settingsDialog");
        auto *volume = window->findChild<QQuickItem *>("settingsAudioVolume");
        auto *hud = window->findChild<QQuickItem *>("settingsHudVisible");
        auto *experimental = window->findChild<QQuickItem *>("settingsExperimentalFeatures");
        QVERIFY(settings && volume && hud && experimental);
        QTRY_VERIFY(settings->property("visible").toBool() && !volume->isVisible());
        QCOMPARE(volume->property("value").toInt(),37);
        QVERIFY(experimental->property("checked").toBool());
        QVERIFY(QMetaObject::invokeMethod(experimental, "click"));
        QVERIFY(b.experimentalFeatures());
        QVERIFY(click(window, "mediaTab"));
        QTRY_VERIFY(!b.busy() && volume->isVisible() && volume->width() > 100);
        QVERIFY(!hud->property("checked").toBool());
        // Wait for the newly opened form to finish positioning its rows before clicking.
        QSignalSpy rendered(window, &QQuickWindow::frameSwapped);
        window->update();
        QVERIFY(rendered.wait());
        QTest::mouseClick(window,Qt::LeftButton,{},volume->mapToScene({1,volume->height()/2}).toPoint());
        QTRY_COMPARE(volume->property("value").toInt(), 0);
        QTest::mouseClick(window,Qt::LeftButton,{},centerOf(hud));
        QCOMPARE(b.audioVolume(),37);
        QVERIFY(!b.hudVisible());
        QVERIFY(click(window, "settingsSaveCloseButton"));
        QTRY_COMPARE(b.audioVolume(),0);
        QTRY_VERIFY(b.hudVisible() && !b.experimentalFeatures());
        QVERIFY(f.trace().split('\n').contains(R"({"v":1,"op":"set-audio-volume","volume":0})"));
        QVERIFY(f.trace().split('\n').contains(R"({"v":1,"op":"set-hud-visible","visible":true})"));
        QSignalSpy done(&b,&Bridge::shutdownComplete);
        b.shutdown(); QTRY_COMPARE(done.count(),1);
    }

    void actions() {
        Fixture f("ok"); Bridge b; QSignalSpy done(&b, &Bridge::shutdownComplete);
        b.open(f.dir.path()); b.open(f.dir.path());
        QTRY_VERIFY(b.available());
        QCOMPARE(b.devices().size(), 1); QCOMPARE(b.host(), "测试主机");
        b.startDevice("missing"); b.revealDevice("synthetic-id"); b.setCloseMode("invalid");
        b.startDevice("synthetic-id"); b.startDevice("synthetic-id"); b.refresh();
        QTRY_VERIFY(!b.busy() && b.devices()[0].toMap()["phase"] == "connected");
        b.startDevice("synthetic-id"); b.revealDevice("synthetic-id"); b.revealDevice("synthetic-id");
        QTRY_VERIFY(!b.busy());
        b.disconnectSession(); QTRY_VERIFY(!b.busy()); QVERIFY(!b.canDisconnect());
        QVERIFY(!b.audioMuted());
        b.setAudioMuted(true); QTRY_VERIFY(b.audioMuted());
        b.setAudioMuted(false); QTRY_VERIFY(!b.audioMuted());
        b.setCloseMode("exit"); QTRY_COMPARE(b.closeMode(), "exit");
        b.refresh(); QTRY_VERIFY(!b.busy());
        b.shutdown(); b.shutdown(); QTRY_COMPARE(done.count(), 1);
        QCOMPARE(f.operations(), QStringList({"snapshot", "start", "reveal", "disconnect", "set-audio-mute", "set-audio-mute", "set-close-mode", "refresh", "quit"}));
        QCOMPARE(f.trace().count("opened"), 1); QVERIFY(f.trace().endsWith("closed\n"));
        QCOMPARE(f.trace().count("\"deviceId\":\"synthetic-id\""), 2); QVERIFY(f.trace().contains("\"mode\":\"exit\""));
    }
    void assistState_data() {
        QTest::addColumn<QByteArray>("scenario");
        QTest::newRow("omitted") << QByteArray("assist-omitted");
        QTest::newRow("controller-unavailable") << QByteArray("assist-offline");
        const auto invalid = [](const char *name, const QString &field, const QJsonValue &value) {
            QTest::newRow(name) << "assist-state" + QJsonDocument(QJsonObject{{field, value}}).toJson(QJsonDocument::Compact);
        };
        for (auto name : {"available", "allowIncoming", "inboundActive", "inboundCanRevoke", "inboundCanDisconnect"})
            invalid(name, name, 1);
        for (auto name : {"reason", "hostError", "outboundError"}) invalid(name, name, QString(257, 'x'));
        invalid("id", "deviceId", "12345678");
        invalid("id-newline", "deviceId", "123456789\n");
        invalid("id-numeric", "deviceId", 123456789);
        invalid("formatted", "formattedDeviceId", QString(17, '0'));
        invalid("code", "code", "ABCD1234");
        invalid("lowercase", "code", "wuq4hacf");
        invalid("code-newline", "code", "WUQ4HACF\n");
        invalid("policy", "refreshPolicy", "daily");
        invalid("host", "hostPhase", "idle");
        invalid("control", "inboundControlPolicy", "on");
        invalid("outbound", "outboundPhase", "active");
        invalid("target", "outboundTargetId", "976 035 642");
        invalid("history-type", "recentIds", "123456789");
        invalid("history-number", "recentIds", QJsonArray{123456789});
        invalid("history-code", "recentIds", QJsonArray{"123456789","WUQ4HACF"});
        QJsonArray recent;
        for (int i = 0; i < 11; ++i) recent.append(QString::number(100000000 + i));
        invalid("history-length", "recentIds", recent);
    }
    void assistState() {
        QFETCH(QByteArray, scenario);
        Fixture f(scenario);
        Bridge b;
        const QVariantMap defaults{
            {"available",false},{"reason",""},{"allowIncoming",false},{"deviceId",""},{"formattedDeviceId",""},
            {"code",""},{"refreshPolicy","after_session"},{"hostPhase","disabled"},{"hostError",""},
            {"inboundActive",false},{"inboundControlPolicy","allowed"},{"inboundCanRevoke",false},
            {"inboundCanDisconnect",false},{"outboundPhase","idle"},{"outboundTargetId",""},
            {"outboundError",""},{"recentIds",QVariantList{}}};
        QCOMPARE(b.assistState(), defaults);
        QSignalSpy changed(&b, &Bridge::assistStateChanged);
        b.open(f.dir.path());
        QTRY_VERIFY(b.available());
        auto expected = defaults;
        expected["available"] = true;
        expected["allowIncoming"] = true;
        expected["deviceId"] = "123456789";
        expected["formattedDeviceId"] = "123 456 789";
        expected["code"] = "QWER2345";
        expected["hostPhase"] = "ready";
        expected["recentIds"] = QVariantList{"677949564","012345678"};
        QCOMPARE(b.assistState(), expected); // Unknown object from the backend is stripped.
        QVERIFY(!changed.isEmpty());
        changed.clear();
        b.refresh();
        QTRY_VERIFY(!b.busy());
        QCOMPARE(b.available(), scenario == "assist-omitted");
        QCOMPARE(b.assistState(), defaults);
        QVERIFY(!changed.isEmpty());
        if (scenario.startsWith("assist-state")) {
            QVERIFY(b.devices().isEmpty());
            QVERIFY(!b.updateEnabled());
        }
        b.shutdown();
        QVERIFY(b.waitForShutdown());
    }
    void assistViewer_data() {
        QTest::addColumn<QJsonObject>("patch");
        QTest::newRow("ephemeral") << QJsonObject{};
        QTest::newRow("paired-flag") << QJsonObject{{"ephemeral",false}};
        QTest::newRow("string-flag") << QJsonObject{{"ephemeral","true"}};
        QTest::newRow("unprefixed") << QJsonObject{{"deviceId","976035642"}};
        QTest::newRow("paired-id") << QJsonObject{{"deviceId","synthetic-id"}};
        QTest::newRow("wrong-length") << QJsonObject{{"deviceId","assist:97603564"}};
        QTest::newRow("trailing-newline") << QJsonObject{{"deviceId","assist:976035642\n"}};
        QTest::newRow("host-update") << QJsonObject{{"hostUpdateControls",true}};
        QTest::newRow("clipboard") << QJsonObject{{"clipboardControls",true}};
        QTest::newRow("pipe") << QJsonObject{{"pipeName","untrusted"}};
        QTest::newRow("token") << QJsonObject{{"token",QString(63,'a')}};
    }
    void assistViewer() {
        QFETCH(QJsonObject, patch);
        Fixture f("assist-viewer" + QJsonDocument(patch).toJson(QJsonDocument::Compact));
        Bridge b;
        QSignalSpy started(&b, &Bridge::viewerSessionStarted);
        b.open(f.dir.path());
        QTRY_VERIFY(b.available());
        b.startAssistConnect("976035642", "WUQ4HACF", true);
        QTRY_VERIFY(!b.busy());
        if (patch.isEmpty()) {
            QCOMPARE(started.size(), 1);
            const auto session = started.first().first().toMap();
            QCOMPARE(session["deviceId"].toString(), "assist:976035642");
            QVERIFY(session["ephemeral"].toBool() && session["readOnly"].toBool());
            QVERIFY(!session["hostUpdateControls"].toBool() && !session["clipboardControls"].toBool());
            QVERIFY(b.hasActiveViewer());
            QCOMPARE(b.devices().size(), 1);
            QCOMPARE(b.devices().first().toMap()["deviceId"].toString(), "synthetic-id");
            QVERIFY(!b.requestRemoteHostUpdate());
            b.stopViewer();
            QTRY_VERIFY(!b.hasActiveViewer());
            QCOMPARE(f.requests("assist-disconnect-outbound").size(), 1);
            QVERIFY(f.requests("stop-viewer").isEmpty());
        } else {
            QVERIFY(started.isEmpty());
            QVERIFY(!b.available() && !b.hasActiveViewer());
        }
        b.shutdown();
        QVERIFY(b.waitForShutdown());
    }
    void assistActions() {
        Fixture f("assist-inbound");
        Bridge b;
        b.open(f.dir.path());
        QTRY_VERIFY(b.available());
        b.setAssistRefreshPolicy("daily");
        b.startAssistConnect("97603564", "WUQ4HACF");
        b.startAssistConnect("976035642", "WUQ1HACF");
        b.setAssistInboundControl("allowed");
        b.removeAssistRecent("WUQ4HACF");
        QVERIFY(!b.busy());
        b.setAssistInboundControl("read-only"); QTRY_VERIFY(!b.busy());
        b.disconnectAssistInbound(); QTRY_VERIFY(!b.busy());
        b.setAssistEnabled(false); QTRY_VERIFY(!b.busy());
        b.setAssistEnabled(true); QTRY_VERIFY(!b.busy());
        b.refreshAssistCode(); QTRY_VERIFY(!b.busy());
        for (auto policy : {"hourly","every_12h","every_24h","off","after_session"}) {
            b.setAssistRefreshPolicy(policy);
            QTRY_VERIFY(!b.busy());
            QCOMPARE(b.assistState()["refreshPolicy"].toString(), policy);
        }
        b.startAssistConnect("976 035 642", "wuq4-ha cf"); QTRY_VERIFY(!b.busy());
        b.disconnectAssistOutbound(); QTRY_VERIFY(!b.busy());
        b.removeAssistRecent("677 949 564"); QTRY_VERIFY(!b.busy());
        b.clearAssistRecent(); QTRY_VERIFY(!b.busy());
        QVERIFY(b.available());
        b.shutdown();
        QVERIFY(b.waitForShutdown());
        const auto check = [&f](const QString &op, QJsonObject fields = {}) {
            fields["v"] = 1;
            fields["op"] = op;
            QCOMPARE(f.requests(op), QList<QJsonObject>{fields});
        };
        check("assist-set-inbound-control", {{"mode","read-only"}});
        check("assist-disconnect-inbound");
        QCOMPARE(f.requests("assist-set-enabled"), (QList<QJsonObject>{
            {{"v",1},{"op","assist-set-enabled"},{"enabled",false}},
            {{"v",1},{"op","assist-set-enabled"},{"enabled",true}}}));
        check("assist-refresh-code");
        const auto policies = f.requests("assist-set-refresh-policy");
        QCOMPARE(policies.size(), 5);
        QCOMPARE(policies.first(), (QJsonObject{{"v",1},{"op","assist-set-refresh-policy"},{"policy","hourly"}}));
        // The synthetic peer checks the exact normalized code and redacts it before tracing.
        check("assist-connect", {{"targetId","976035642"},{"code",""},{"readOnly",false}});
        check("assist-disconnect-outbound");
        check("assist-remove-recent", {{"targetId","677949564"}});
        check("assist-clear-recent");
    }
    void assistWorkspace() {
        // The offscreen QPA clipboard is local to this synthetic test process.
        QCOMPARE(QGuiApplication::platformName(), "offscreen");
        auto *clipboard = QGuiApplication::clipboard();
        QVERIFY(clipboard);
        const auto cleanup = qScopeGuard([&] { clipboard->clear(); });
        const auto invite = QStringLiteral("【LandRemote】请协助我\n设备ID：976 035 642\n设备验证码: wuq4-hacf");
        clipboard->setText(invite);
        Workbench ui("assist");
        auto *w = ui.window;
        QVERIFY(w);
        w->resize(960, 640);
        auto &b = ui.bridge;
        QTRY_VERIFY(b.available() && w->isActive());
        const auto item = [w](const QString &name) {
            return visibleItem(w->contentItem(), [&](QQuickItem *row) { return row->objectName() == name; });
        };
        const auto text = [&](const QString &name) {
            auto *control = item(name);
            return control ? control->property("text").toString() : QString{};
        };
        const auto activate = [&](const QString &name) {
            auto *control = item(name);
            return control && control->isEnabled() && QMetaObject::invokeMethod(control, "click");
        };
        const auto edit = [&](const QString &name, const QString &value) {
            auto *input = item(name);
            return input && input->setProperty("text", value) && QMetaObject::invokeMethod(input, "textEdited");
        };
        const auto refocus = [w] {
            QWindow other;
            other.show();
            other.requestActivate();
            QTRY_VERIFY(!w->isActive());
            w->requestActivate();
            QTRY_VERIFY(w->isActive());
        };
        QVERIFY(!ui.visible("assistancePanel"));
        QVERIFY(click(w, "startAssistance"));
        QTRY_VERIFY(ui.visible("assistClipboardHint"));
        QCOMPARE(text("assistTargetIdInput"), "976 035 642");
        QCOMPARE(text("assistTargetCodeInput"), "WUQ4HACF");
        QCOMPARE(text("assistSelfId"), "123 456 789");
        QCOMPARE(text("assistSelfCode"), "••••••••");
        QVERIFY(item("assistConnectButton") && item("assistConnectButton")->isEnabled());
        QVERIFY(ui.fixture.requests("assist-connect").isEmpty());
        saveFixtureImage(w, "assist.png");
        QVERIFY(edit("assistTargetIdInput", ""));
        QVERIFY(!ui.visible("assistClipboardHint"));
        QVERIFY(edit("assistTargetCodeInput", ""));
        QVERIFY(!item("assistConnectButton")->isEnabled());
        refocus();
        QVERIFY(text("assistTargetIdInput").isEmpty() && text("assistTargetCodeInput").isEmpty());
        QVERIFY(click(w, "myDevices") && click(w, "startAssistance"));
        QVERIFY(!ui.visible("assistClipboardHint"));
        QVERIFY(text("assistTargetIdInput").isEmpty() && text("assistTargetCodeInput").isEmpty());
        // The same parsed values in changed text constitute a new invitation, but only on activation.
        clipboard->setText(invite + "\n");
        QCoreApplication::processEvents();
        QVERIFY(text("assistTargetIdInput").isEmpty());
        refocus();
        QTRY_VERIFY(ui.visible("assistClipboardHint"));
        QVERIFY(click(w, "assistReadOnlyButton"));
        QVERIFY(!ui.visible("assistClipboardHint"));
        QTRY_VERIFY(ui.visible("assistDisconnectButton") && !b.busy());
        QCOMPARE(ui.fixture.requests("assist-connect").size(), 1);
        QVERIFY(ui.fixture.requests("assist-connect").first()["readOnly"].toBool());
        QVERIFY(click(w, "assistDisconnectButton"));
        QTRY_VERIFY(!b.busy() && !ui.visible("assistOutboundStatus"));
        QVERIFY(edit("assistTargetCodeInput", "WUQ1HACF"));
        QVERIFY(!item("assistConnectButton")->isEnabled());
        QVERIFY(edit("assistTargetCodeInput", "wuq4-hacf"));
        QVERIFY(click(w, "assistConnectButton"));
        QTRY_VERIFY(ui.visible("assistDisconnectButton") && !b.busy());
        QCOMPARE(ui.fixture.requests("assist-connect").size(), 2);
        QVERIFY(!ui.fixture.requests("assist-connect").last()["readOnly"].toBool());
        QVERIFY(click(w, "assistDisconnectButton"));
        QTRY_VERIFY(!b.busy());

        QVERIFY(click(w, "assistToggleCodeVisibility"));
        QCOMPARE(text("assistSelfCode"), "QWER2345");
        QVERIFY(click(w, "assistCopyInviteButton"));
        QVERIFY(text("assistCopyInviteButton").contains("已复制"));
        QCOMPARE(clipboard->text(), QStringLiteral("【LandRemote】完整复制本消息，打开 LandRemote「远程协助」即可对我发起远程协助\n"
                                                   "设备ID：123 456 789\n设备验证码：QWER2345"));
        const QVariantMap unmatched{{"matched",false}};
        QCOMPARE(b.inspectAssistClipboard(), unmatched);
        QVERIFY(edit("assistTargetIdInput", "") && edit("assistTargetCodeInput", ""));
        QVERIFY(click(w, "myDevices") && click(w, "startAssistance"));
        QVERIFY(!ui.visible("assistClipboardHint"));
        QVERIFY(text("assistTargetIdInput").isEmpty() && text("assistTargetCodeInput").isEmpty());
        clipboard->setText(QString(invite).replace("976 035 642", "123456789"));
        QCOMPARE(b.inspectAssistClipboard(), unmatched);
        auto *htmlOnly = new QMimeData;
        htmlOnly->setHtml("<p>【LandRemote】</p>\n设备ID：976035642\n设备验证码：WUQ4HACF");
        clipboard->setMimeData(htmlOnly);
        QCOMPARE(b.inspectAssistClipboard(), unmatched);

        QVERIFY(click(w, "assistRefreshMenuButton"));
        QTRY_VERIFY(item("assistRefreshNow") && item("assistPolicy_after_session"));
        QVERIFY(item("assistPolicy_after_session")->property("checked").toBool());
        saveFixtureImage(w, "assist-menu.png");
        QVERIFY(activate("assistRefreshNow"));
        QTRY_VERIFY(!b.busy() && b.assistState()["code"] == "ABCD6789");
        QCOMPARE(ui.fixture.requests("assist-refresh-code").size(), 1);
        QVERIFY(click(w, "assistRefreshMenuButton"));
        QTRY_VERIFY(item("assistPolicy_hourly"));
        QVERIFY(activate("assistPolicy_hourly"));
        QTRY_VERIFY(!b.busy() && b.assistState()["refreshPolicy"] == "hourly");
        QCOMPARE(ui.fixture.requests("assist-set-refresh-policy").size(), 1);
        QVERIFY(activate("assistRecent_677949564"));
        QCOMPARE(text("assistTargetIdInput"), "677 949 564");
        QVERIFY(item("assistTargetCodeInput")->hasActiveFocus());
        QVERIFY(activate("assistRemove_677949564"));
        QTRY_VERIFY(!b.busy() && !item("assistRecent_677949564"));
        QCOMPARE(ui.fixture.requests("assist-remove-recent").size(), 1);
        QCOMPARE(ui.fixture.requests("assist-remove-recent").first()["targetId"].toString(), "677949564");
        QVERIFY(click(w, "assistClearRecentButton"));
        QTRY_VERIFY(!b.busy() && !ui.visible("assistRecentSection"));
        QCOMPARE(ui.fixture.requests("assist-clear-recent").size(), 1);
        QVERIFY(click(w, "assistAllowSwitch"));
        QTRY_VERIFY(!b.busy() && !b.assistState()["allowIncoming"].toBool());
        QVERIFY(!item("assistCopyInviteButton")->isEnabled());
        QVERIFY(!b.copyAssistInvite());
        b.shutdown();
        QTRY_COMPARE(ui.stopped.count(), 1);
    }
    void assistInbound() {
        Workbench ui("assist-inbound");
        auto *w = ui.window;
        QVERIFY(w);
        QTRY_VERIFY(ui.visible("assistInboundStatus"));
        QVERIFY(!ui.bridge.canDisconnect());
        const auto status = [w] {
            return w->findChild<QObject *>("assistInboundStatus")->property("text").toString();
        };
        QCOMPARE(status(), "临时远程协助中 · 允许键鼠");
        QVERIFY(click(w, "startAssistance"));
        QVERIFY(ui.visible("assistRevokeInbound") && ui.visible("assistEndInbound"));
        saveFixtureImage(w, "assist-inbound.png");
        QVERIFY(click(w, "assistRevokeInbound"));
        QTRY_COMPARE(status(), "临时远程协助中 · 仅观看");
        QCOMPARE(ui.fixture.requests("assist-set-inbound-control").size(), 1);
        QVERIFY(click(w, "myDevices"));
        QVERIFY(click(w, "assistEndInbound"));
        QTRY_VERIFY(!ui.visible("assistInboundStatus"));
        QCOMPARE(ui.fixture.requests("assist-disconnect-inbound").size(), 1);
        QVERIFY(ui.fixture.requests("set-control").isEmpty() && ui.fixture.requests("disconnect").isEmpty());
        ui.bridge.shutdown();
        QTRY_COMPARE(ui.stopped.count(), 1);
    }
    void transfers() {
        Fixture f("transfer"); Bridge b; QSignalSpy done(&b, &Bridge::shutdownComplete);
        b.open(f.dir.path()); QTRY_VERIFY(b.available());
        QString id = "synthetic-id";
        QVERIFY(b.devices().first().toMap()["clipboardSync"].toBool());
        b.setClipboardSync(id, false); QTRY_VERIFY(!b.busy());
        QVERIFY(!b.devices().first().toMap()["clipboardSync"].toBool());
        QVERIFY(b.devices().first().toMap()["fileTransfer"].toBool());
        b.setFileTransfer(id, false); QTRY_VERIFY(!b.busy());
        b.startDevice(id); QTRY_VERIFY(!b.busy());
        b.sendFiles(id, {"sample.txt"}, ""); QVERIFY(!b.busy());
        b.setFileTransfer(id, true); QTRY_VERIFY(!b.busy());
        b.sendFiles(id, {"a.txt", "b.txt"}, "D:/Target"); QTRY_VERIFY(!b.busy());
        QCOMPARE(b.transfer()["bytesTransferred"].toInt(), 12);
        QCOMPARE(b.transfer()["currentFile"].toString(), "样本.txt");
        b.cancelTransfer(); QTRY_VERIFY(b.transfer().isEmpty());
        b.shutdown(); QTRY_COMPARE(done.count(), 1);
        QCOMPARE(f.operations().count("send-files"), 1);
        QVERIFY(f.trace().contains("\"destDir\":\"D:/Target\""));
        QVERIFY(f.trace().contains("\"paths\":[\"a.txt\",\"b.txt\"]"));
    }
    void uiMatrix() {
        const auto output = qEnvironmentVariable("LANDREMOTE_UI_MATRIX_DIR");
        if (output.isEmpty()) QSKIP("Set LANDREMOTE_UI_MATRIX_DIR to capture synthetic UI scenes");
        QCOMPARE(QGuiApplication::platformName(), "offscreen");
        QCOMPARE(qgetenv("QT_QUICK_BACKEND"), "software");
        QDir dir(output);
        QVERIFY(dir.mkpath("."));
        qInfo() << "UI:" << QFontInfo(QGuiApplication::font()).family()
                << "Mono:" << QFontInfo(QFont("JetBrains Mono")).family()
                << "SC:" << QFontDatabase::families().filter("Noto Sans").filter("SC");

        auto capture = [&](QQuickWindow *window, const QString &name) {
            QTRY_VERIFY(window->isExposed());
            QTest::qWait(180); // settle layout and 120 ms selection transitions
            const auto image = window->grabWindow();
            QVERIFY(!image.isNull());
            QCOMPARE(image.size(), window->size() * window->effectiveDevicePixelRatio());
            QVERIFY2(image.save(dir.filePath(name + ".png")), qPrintable(name));
        };
        auto theme = [](Workbench &app, bool dark) {
            const QString mode = dark ? "dark" : "light";
            QTRY_VERIFY(!app.bridge.busy());
            if (app.bridge.themeMode() != mode) app.bridge.setThemeMode(mode);
            QTRY_COMPARE(app.bridge.themeMode(), mode);
            QTRY_COMPARE(app.window->property("darkChrome").toBool(), dark);
        };
        auto stop = [](Workbench &app) {
            app.bridge.shutdown();
            QTRY_COMPARE(app.stopped.count(), 1);
        };
        for (const auto &scenario : {QByteArray("workbench"), QByteArray("matrix-four"),
                                     QByteArray("empty"), QByteArray("matrix-inbound")}) {
            Workbench app(scenario);
            auto *w = app.window;
            QVERIFY(w);
            w->resize(960, 640);
            QTRY_VERIFY(app.bridge.preferencesAvailable());
            QTRY_COMPARE(app.bridge.devices().size(), scenario == "empty" ? 0 : scenario == "matrix-four" ? 4 : 1);
            if (scenario != "empty") QVERIFY(w->setProperty("selectedId", "synthetic-id"));
            if (scenario == "matrix-inbound") {
                QTRY_VERIFY(app.visible("inboundStatus"));
                for (const bool dark : {false, true}) {
                    theme(app, dark);
                    const QString mode = dark ? "dark" : "light";
                    capture(w, "workbench-" + mode + "-inbound");
                    w->close();
                    QTRY_VERIFY(app.visible("closeConfirmDialog"));
                    capture(w, "close-" + mode + "-inbound");
                    QVERIFY(click(w, "closeCancelButton"));
                    w->resize(540, 500);
                    capture(w, "workbench-" + mode + "-inbound-narrow");
                    w->resize(960, 640);
                }
            } else {
                const QString suffix = scenario == "empty" ? "empty" : scenario == "matrix-four" ? "4dev" : "1dev";
                capture(w, "workbench-light-" + suffix);
                QVERIFY(click(w, "startAssistance"));
                capture(w, "assistance-light-" + suffix);
                const auto captureAssistSizes = [&](const QString &mode) {
                    if (scenario != "matrix-four") return;
                    w->resize(560, 600);
                    capture(w, "assistance-" + mode + "-narrow");
                    w->resize(1280, 800);
                    capture(w, "assistance-" + mode + "-wide");
                    w->resize(960, 640);
                };
                captureAssistSizes("light");
                theme(app, true);
                capture(w, "assistance-dark-" + suffix);
                captureAssistSizes("dark");
                QVERIFY(click(w, "myDevices"));
                capture(w, "workbench-dark-" + suffix);
            }
            if (scenario == "workbench") {
                w->resize(1280, 800);
                capture(w, "workbench-dark-wide");
                theme(app, false);
                w->resize(540, 500);
                capture(w, "workbench-light-narrow");
                QVERIFY(click(w, "openSettings"));
                QTRY_VERIFY(app.visible("settingsDialog"));
                QTRY_VERIFY(!app.bridge.busy() && app.visible("settingsHostClipboardAllowed"));
                // Start the first frame before waiting for switch and thumb animations.
                QVERIFY(!w->grabWindow().isNull());
                capture(w, "settings-light-narrow");
                auto *selector = w->findChild<QQuickItem *>("settingsPageSelector");
                QVERIFY(chooseOption(selector, "媒体与交互"));
                capture(w, "settings-light-media-narrow");
                auto captureShortcuts = [&](const QString &name) {
                    auto *pane = w->findChild<QQuickItem *>("mediaInteractPane");
                    QVERIFY(pane);
                    auto *scroll = pane->property("contentItem").value<QQuickItem *>();
                    QVERIFY(scroll);
                    auto *shortcuts = w->findChild<QQuickItem *>("settingsShortcutsGroup");
                    QVERIFY(shortcuts);
                    const qreal y = shortcuts->mapToItem(scroll, QPointF()).y();
                    scroll->setProperty("contentY", qMin(y, scroll->property("contentHeight").toReal() - scroll->height()));
                    capture(w, name);
                    scroll->setProperty("contentY", 0);
                };
                captureShortcuts("shortcuts-light-narrow");
                QVERIFY(click(w, "settingsDoneButton"));
                w->resize(960, 640);
                for (const bool dark : {false, true}) {
                    theme(app, dark);
                    const QString mode = dark ? "dark" : "light";
                    const auto prefix = "settings-" + mode + "-";
                    QVERIFY(click(w, "openSettings"));
                    QTRY_VERIFY(app.visible("generalTab"));
                    capture(w, prefix + "general");
                    QVERIFY(click(w, "mediaTab"));
                    QTRY_VERIFY(!app.bridge.busy());
                    capture(w, prefix + "media");
                    captureShortcuts("shortcuts-" + mode);
                    QVERIFY(click(w, "updateTab"));
                    capture(w, prefix + "update");
                    QVERIFY(click(w, "signalTab"));
                    QTRY_VERIFY(!app.bridge.busy() && !app.bridge.signalConfig().isEmpty());
                    capture(w, prefix + "signal");
                    QVERIFY(click(w, "diagTab"));
                    QTRY_VERIFY(!app.bridge.busy() && !app.bridge.diagConfig().isEmpty());
                    capture(w, prefix + "diag");
                    QVERIFY(click(w, "settingsDoneButton"));
                }
                w->resize(960, 900);
                QVERIFY(click(w, "deviceMediaSettings"));
                QTRY_VERIFY(app.visible("deviceMediaDialog"));
                auto *automatic = w->findChild<QQuickItem *>("autoBitrate");
                QVERIFY(automatic && automatic->isVisible());
                for (const bool dark : {true, false}) {
                    theme(app, dark);
                    const QString mode = dark ? "dark" : "light";
                    if (!automatic->property("checked").toBool()) QVERIFY(click(w, "autoBitrate"));
                    capture(w, "media-auto-" + mode);
                    QVERIFY(click(w, "autoBitrate"));
                    QVERIFY(app.visible("targetBitrate"));
                    capture(w, "media-" + mode);
                }
                QTest::keyClick(w, Qt::Key_Escape);
                QTRY_VERIFY(!app.visible("deviceMediaDialog"));
                w->resize(960, 640);
                QVERIFY(click(w, "addDeviceButton"));
                QTRY_VERIFY(app.visible("pairDeviceDialog"));
                capture(w, "pair-light");
                theme(app, true);
                capture(w, "pair-dark");
                QVERIFY(click(w, "pairTransportDirect"));
                QVERIFY(click(w, "pairRoleHost"));
                QVERIFY(click(w, "pairStartButton"));
                QTRY_VERIFY(app.visible("pairCopyCodeButton"));
                capture(w, "pair-dark-waiting");
                theme(app, false);
                capture(w, "pair-light-waiting");
                QTest::keyClick(w, Qt::Key_Escape);
                QTRY_VERIFY(!app.visible("pairDeviceDialog") && !app.bridge.busy());
            }
            stop(app);
        }
        {
            Workbench app("file-manager");
            auto *w = app.window;
            QVERIFY(w);
            w->resize(960, 640);
            QTRY_VERIFY(app.bridge.available());
            QVERIFY(w->setProperty("selectedId", "synthetic-id"));
            app.bridge.startDevice("synthetic-id");
            QTRY_VERIFY(app.visible("openFileManagerBtn"));
            QVERIFY(click(w, "openFileManagerBtn"));
            auto item = [w](const QString &name) {
                return visibleItem(w->contentItem(), [&](QQuickItem *row) { return row->objectName() == name; });
            };
            QTRY_VERIFY(item("remoteFileManagerEntry.remote.txt") && item("localFileManagerEntry.local.txt"));
            QVERIFY(QMetaObject::invokeMethod(item("localFileManagerEntry.local.txt"), "click"));
            QTRY_VERIFY(item("fileManagerUpload")->isEnabled());
            QVERIFY(QMetaObject::invokeMethod(item("fileManagerUpload"), "click"));
            QTRY_VERIFY(item("fileManagerProgress.9007199254740993")
                        && item("fileManagerProgress.9007199254740993")->property("value").toDouble() > 0);
            capture(w, "filemanager-light");
            w->resize(540, 500);
            capture(w, "filemanager-light-narrow");
            theme(app, true);
            QVERIFY(click(w, "fileManagerRemoteTab"));
            capture(w, "filemanager-dark-narrow");
            w->resize(960, 640);
            QTRY_VERIFY(item("remoteFileManagerRoot.computer") && item("remoteFileManagerRoot.computer")->isEnabled());
            QVERIFY(QMetaObject::invokeMethod(item("remoteFileManagerRoot.computer"), "click"));
            QTRY_VERIFY(item("remoteFileManagerEntry.D:"));
            capture(w, "filemanager-dark");
            stop(app);
        }

        // Only the synthetic local viewer pipe and a solid QQuickWindow backdrop.
        RemoteViewerController::registerTypes();
        QLocalServer server;
        QVERIFY(server.listen("landremote-qt-viewer-ui-matrix-" + QUuid::createUuid().toString(QUuid::WithoutBraces)));
        QQmlApplicationEngine engine;
        engine.setInitialProperties({{"descriptor", QVariantMap{{"pipeName",server.fullServerName()},
            {"token",QString(64,'a')},{"readOnly",false},{"deviceName","设计工作站"}}}});
        engine.load(QUrl("qrc:/desktop/ui/RemoteViewerWindow.qml"));
        auto *w = qobject_cast<QQuickWindow *>(engine.rootObjects().value(0));
        QVERIFY(w && QMetaObject::invokeMethod(w, "start"));
        w->resize(960, 640);
        QTRY_VERIFY(server.hasPendingConnections());
        ViewerWire wire{server.nextPendingConnection()};
        QTRY_COMPARE(wire.count(viewer::Hello), 1);
        auto session = sessionState(false);
        session["audioAvailable"] = true;
        wire.send(viewer::SessionState, session);
        const QJsonObject state{
            {"hasBaseline", true},
            {"currentMode", QJsonObject{{"width", 1920}, {"height", 1080}, {"refreshHz", 60}}},
            {"resolutions", QJsonArray{
                QJsonObject{{"Width", 1920}, {"Height", 1080}, {"RefreshRatesHz", QJsonArray{60, 120}}},
                QJsonObject{{"Width", 2560}, {"Height", 1440}, {"RefreshRatesHz", QJsonArray{60, 90, 144}}}}},
            {"dpi", QJsonObject{{"supported", true}, {"currentPercent", 125}, {"recommendedPercent", 125},
                                {"availablePercents", QJsonArray{100, 125, 150}}}}
        };
        const QJsonObject preference{{"resolutionMode", "custom"}, {"customWidth", 1920}, {"customHeight", 1080},
                                     {"refreshHz", 60}, {"dpiMode", "custom"}, {"customDpiPercent", 125},
                                     {"restoreOnDisconnect", true}};
        wire.send(viewer::DisplayState, {{"state", state}, {"preference", preference}});
        wire.send(viewer::MediaState, {{"bitrateMbps",30},{"fpsCap",60},{"encoderMode","auto"},
            {"audioBitrateKbps",128},{"audioJitterMode","balanced"},{"audioVolume",75},
            {"hudVisible",true},{"hudExpanded",true},{"hudPosX",-1},{"hudPosY",-1},{"notice",""}});
        wire.send(viewer::Telemetry, {{"fps",60},{"bitrateKbps",26500},{"rttMs",12},{"rttKnown",true},
            {"width",1920},{"height",1080},{"droppedFrames",12345678},{"pipeDrops",12345678},{"sessionSeconds",3661},
            {"transport","UDP LAN"},{"codec","H.264"},{"capturePath","dxgi-vp"},{"effectiveFpsCap",60}});
        auto *client = w->findChild<RemoteViewerController *>();
        auto *surface = w->findChild<ViewerSurface *>();
        QVERIFY(client && surface);
        QTRY_COMPARE(client->telemetry()["fps"].toInt(), 60);
        surface->framePresented({0,0,1,false,1920,1080});
        auto *hud = w->findChild<QQuickItem *>("statusHud");
        QVERIFY(hud);
        QTRY_VERIFY(hud->isVisible());
        QTRY_VERIFY(client->display()["state"].toMap()["hasBaseline"].toBool());
        // Keep the offscreen pointer off the caption and any local overlay.
        const QPoint canvasPoint(160, 240);
        QTest::mouseMove(w, canvasPoint);
        for (const bool dark : {false, true}) {
            const QString mode = dark ? "dark" : "light";
            QQmlExpression applyTheme(qmlContext(w), w, dark ? "Views.Theme.darkMode = true" : "Views.Theme.darkMode = false");
            applyTheme.evaluate();
            QVERIFY2(!applyTheme.hasError(), qPrintable(applyTheme.error().toString()));
            w->setColor(Qt::white);
            capture(w, "viewer-" + mode + "-hud-bright");
            w->setColor(Qt::darkGray);
            capture(w, "viewer-" + mode + "-hud-dark");
            QVERIFY(click(w, "quickSettingsButton"));
            capture(w, "viewer-" + mode + "-control");
            auto *home = w->findChild<QObject *>("quickSettingsMenu");
            auto *display = w->findChild<QObject *>("displayMenu");
            QVERIFY(home && display);
            QVERIFY(home->property("x").toReal() + home->property("width").toReal() < hud->x());
            QVERIFY(click(w, "displayButton"));
            capture(w, "viewer-" + mode + "-display");
            QCOMPARE(display->property("x").toReal(), home->property("x").toReal());
            auto *picker = w->findChild<QQuickItem *>("displayResolution");
            QVERIFY(picker && picker->isEnabled());
            QTest::mouseClick(w, Qt::LeftButton, {}, centerOf(picker));
            QTRY_VERIFY(picker->property("down").toBool());
            capture(w, "viewer-" + mode + "-resolutions");
            QTest::keyClick(w, Qt::Key_Escape);
            QTRY_VERIFY(!picker->property("down").toBool());
            QVERIFY(click(w, "displayMenuBack") && click(w, "qualityButton"));
            capture(w, "viewer-" + mode + "-quality");
            QTest::mouseClick(w, Qt::LeftButton, {}, canvasPoint);
            QTRY_VERIFY(!w->property("popupActive").toBool());
        }
        client->closeSession();
    }

    void fileManager() {
        Workbench app("file-manager");
        auto *window = app.window;
        QVERIFY(window);
        QTRY_VERIFY(app.bridge.available());
        QVERIFY(window->setProperty("selectedId", "synthetic-id"));
        QVERIFY(!app.visible("openFileManagerBtn"));
        app.bridge.startDevice("synthetic-id");
        QTRY_VERIFY(app.visible("openFileManagerBtn"));
        QVERIFY(app.visible("sendFiles"));
        QVERIFY(click(window, "openFileManagerBtn"));
        QTRY_VERIFY(app.visible("fileManagerDialog"));
        QVERIFY(window->property("otherModal").toBool());
        QCOMPARE(window->property("captionEnd").toInt(), 0);

        const auto item = [window](const QString &name) {
            return visibleItem(window->contentItem(), [&name](QQuickItem *row) { return row->objectName() == name; });
        };
        const auto text = [&item](const QString &name) {
            auto *row = item(name);
            return row ? row->property("text").toString() : QString{};
        };
        const auto enabled = [&item](const QString &name) {
            auto *row = item(name);
            return row && row->isEnabled();
        };
        const auto activate = [&item](const QString &name) {
            auto *row = item(name);
            return row && row->isEnabled() && QMetaObject::invokeMethod(row, "click");
        };
        QTRY_COMPARE(text("fileManagerLocalPath"), "C:/QA");
        QTRY_VERIFY(item("remoteFileManagerEntry.Documents"));
        QCOMPARE(text("fileManagerRemotePath"), "/");
        for (const auto &title : {QStringLiteral("主控端文件"), QStringLiteral("被控端文件")}) {
            QVERIFY(visibleItem(window->contentItem(), [&title](QQuickItem *label) {
                return label->property("text") == title;
            }));
        }
        const auto pathName = [&item](const QString &name) {
            auto *field = item(name);
            return QQmlExpression(qmlContext(field), field, "Accessible.name").evaluate().toString();
        };
        QCOMPARE(pathName("fileManagerLocalPath"), "主控端路径");
        QCOMPARE(pathName("fileManagerRemotePath"), "被控端路径");
        QCOMPARE(text("fileManagerUpload"), "上传到被控端");
        QCOMPARE(text("fileManagerDownload"), "下载到主控端");
        saveFixtureImage(window, "file-manager-light.png");
        auto *folder = item("remoteFileManagerEntry.Documents");
        auto *remoteFile = item("remoteFileManagerEntry.remote.txt");
        QVERIFY(folder && remoteFile);
        QTRY_VERIFY(folder->width() > 0 && remoteFile->y() > folder->y());
        QTest::mouseClick(window, Qt::LeftButton, {}, centerOf(folder));
        QTest::mouseClick(window, Qt::LeftButton, Qt::ControlModifier, centerOf(remoteFile));
        QTRY_VERIFY(text("remoteFileManagerHeading").contains("已选 2 项"));
        QVERIFY(!enabled("fileManagerDelete"));
        QTest::mouseClick(window, Qt::LeftButton, Qt::ControlModifier, centerOf(remoteFile));
        QVERIFY(folder->property("selected").toBool() && !remoteFile->property("selected").toBool());
        QTest::mouseClick(window, Qt::LeftButton, {}, centerOf(remoteFile));
        QVERIFY(!folder->property("selected").toBool() && remoteFile->property("selected").toBool());
        QTest::mouseClick(window, Qt::LeftButton, Qt::ShiftModifier, centerOf(folder));
        QVERIFY(text("remoteFileManagerHeading").contains("已选 2 项"));
        QTest::mouseClick(window, Qt::LeftButton, {}, centerOf(remoteFile));
        QTest::keyClick(window, Qt::Key_A, Qt::ControlModifier);
        QVERIFY(text("remoteFileManagerHeading").contains("已选 2 项"));

        QVERIFY(activate("localFileManagerEntry.local.txt"));
        QTRY_VERIFY(enabled("fileManagerUpload"));
        QVERIFY(activate("remoteFileManagerRoot.computer"));
        QTRY_COMPARE(text("fileManagerRemotePath"), "此电脑");
        QTRY_VERIFY(enabled("remoteFileManagerEntry.D:"));
        QTRY_COMPARE(text("fileManagerUploadStatus"), "请先在被控端打开目标文件夹");
        QVERIFY(activate("remoteFileManagerEntry.D:"));
        for (auto action : {"fileManagerMkdir", "fileManagerRename", "fileManagerDelete", "fileManagerUpload"})
            QVERIFY(!enabled(action));
        QTest::mouseDClick(window, Qt::LeftButton, {}, centerOf(item("remoteFileManagerEntry.D:")));
        QTRY_COMPARE(text("fileManagerRemotePath"), "D:\\");
        QTRY_VERIFY(enabled("remoteFileManagerEntry.Projects"));
        QTest::mouseDClick(window, Qt::LeftButton, {}, centerOf(item("remoteFileManagerEntry.Projects")));
        QTRY_COMPARE(text("fileManagerRemotePath"), "D:\\Projects");
        QTRY_VERIFY(enabled("remoteFileManagerRoot."));
        QVERIFY(activate("remoteFileManagerRoot."));
        QTRY_VERIFY(enabled("remoteFileManagerEntry.remote.txt"));
        QVERIFY(activate("remoteFileManagerEntry.remote.txt"));
        QVERIFY(activate("localFileManagerRoot.computer"));
        QTRY_COMPARE(text("fileManagerLocalPath"), "此电脑");
        QTRY_VERIFY(enabled("localFileManagerEntry.C:"));
        QVERIFY(!enabled("fileManagerDownload"));
        QTRY_COMPARE(text("fileManagerDownloadStatus"), "请先在主控端打开目标文件夹");
        QTest::mouseDClick(window, Qt::LeftButton, {}, centerOf(item("localFileManagerEntry.C:")));
        QTRY_COMPARE(text("fileManagerLocalPath"), "C:\\");
        QTRY_VERIFY(enabled("localFileManagerRoot.C:/QA"));
        QVERIFY(activate("localFileManagerRoot.C:/QA"));
        QTRY_COMPARE(text("fileManagerLocalPath"), "C:/QA");
        QTest::mouseDClick(window, Qt::LeftButton, {}, centerOf(item("remoteFileManagerEntry.Documents")));
        QTRY_COMPARE(text("fileManagerRemotePath"), "/Documents");
        QVERIFY(item("remoteFileManagerEntry.notes.txt"));
        QTRY_VERIFY(enabled("remoteFileManagerUp"));
        QVERIFY(activate("remoteFileManagerUp"));
        QTRY_COMPARE(text("fileManagerRemotePath"), "/");

        auto *choice = item("fileManagerConflictPolicy");
        auto *dialog = window->findChild<QObject *>("fileManagerDialog");
        QVERIFY(choice && dialog);
        QCOMPARE(dialog->property("conflictPolicy").toString(), "rename");
        const auto prompt = [&item, &activate](const QString &button, const QString &name) {
            if (!activate(button)) return false;
            auto *field = item("fileManagerPromptField");
            return field && field->setProperty("text", name) && activate("fileManagerPromptConfirm");
        };

        QTRY_VERIFY(enabled("fileManagerMkdir"));
        QVERIFY(prompt("fileManagerMkdir", "New folder"));
        QTRY_VERIFY(enabled("remoteFileManagerEntry.New folder"));
        QVERIFY(activate("remoteFileManagerEntry.New folder"));
        QVERIFY(prompt("fileManagerRename", "Renamed"));
        QTRY_VERIFY(enabled("remoteFileManagerEntry.Renamed"));
        QVERIFY(activate("remoteFileManagerEntry.Renamed"));
        QVERIFY(activate("fileManagerDelete"));
        QCOMPARE(app.fixture.operations().count("file-manager-delete"), 0);
        QTRY_VERIFY(app.visible("fileManagerDeleteAlert"));
        QVERIFY(!item("fileManagerPromptField"));
        QVERIFY(text("fileManagerDeleteTarget").contains("Renamed"));
        QVERIFY(text("fileManagerDeleteTarget").contains(dialog->property("deviceName").toString()));
        saveFixtureImage(window, "file-manager-delete.png");
        QVERIFY(activate("fileManagerRecursiveDelete"));
        QVERIFY(activate("fileManagerDeleteCancel"));
        QVERIFY(item("remoteFileManagerEntry.Renamed"));
        QVERIFY(activate("fileManagerDelete"));
        QTRY_VERIFY(item("fileManagerRecursiveDelete"));
        QVERIFY(!item("fileManagerRecursiveDelete")->property("checked").toBool());
        QVERIFY(activate("fileManagerDeleteConfirm"));
        QTRY_VERIFY(!item("remoteFileManagerEntry.Renamed"));
        QCOMPARE(app.fixture.requests("file-manager-delete").size(), 1);
        QVERIFY(!app.fixture.requests("file-manager-delete").first()["recursive"].toBool());

        QVERIFY(choice->setProperty("currentIndex", 1));
        QCOMPARE(dialog->property("conflictPolicy").toString(), "overwrite");
        QVERIFY(activate("localFileManagerEntry.local.txt"));
        QTRY_VERIFY(enabled("fileManagerUpload"));
        QVERIFY(activate("fileManagerUpload"));
        const auto uploadProgress = [&] {
            auto *progress = item("fileManagerProgress.9007199254740993");
            return progress ? progress->property("value").toDouble() : 0.0;
        };
        QTRY_VERIFY(uploadProgress() > 0.0);
        QCOMPARE(text("fileManagerTaskState.9007199254740993"), "传输中");
        QVERIFY(activate("fileManagerTaskToggle.9007199254740993"));
        QTRY_COMPARE(text("fileManagerTaskState.9007199254740993"), "已暂停");
        const auto pausedProgress = uploadProgress();
        QVERIFY(pausedProgress > 0.0 && pausedProgress < 1.0);
        const auto remoteLists = app.fixture.operations().count("file-manager-list-remote");
        QVERIFY(activate("fileManagerTaskToggle.9007199254740993"));
        QTRY_COMPARE(text("fileManagerTaskState.9007199254740993"), "已完成");
        QCOMPARE(uploadProgress(), 1.0);
        QTRY_VERIFY(enabled("remoteFileManagerEntry.local.txt"));
        QCOMPARE(app.fixture.operations().count("file-manager-list-remote"), remoteLists + 1);
        // Adding a range preserves the previous, disjoint selection.
        QTRY_VERIFY(item("remoteFileManagerEntry.remote.txt") && item("remoteFileManagerEntry.Documents"));
        QTRY_VERIFY(item("remoteFileManagerEntry.remote.txt")->y() > item("remoteFileManagerEntry.local.txt")->y());
        QTest::mouseClick(window, Qt::LeftButton, {}, centerOf(item("remoteFileManagerEntry.Documents")));
        QTest::mouseClick(window, Qt::LeftButton, Qt::ControlModifier, centerOf(item("remoteFileManagerEntry.remote.txt")));
        QTest::mouseClick(window, Qt::LeftButton, Qt::ControlModifier | Qt::ShiftModifier,
                          centerOf(item("remoteFileManagerEntry.local.txt")));
        QVERIFY(text("remoteFileManagerHeading").contains("已选 3 项"));
        QVERIFY(choice->setProperty("currentIndex", 2));
        QCOMPARE(dialog->property("conflictPolicy").toString(), "skip");
        QVERIFY(activate("remoteFileManagerEntry.remote.txt"));
        QVERIFY(text("remoteFileManagerHeading").contains("已选 1 项"));
        QVERIFY(activate("fileManagerDownload"));
        QTRY_COMPARE(text("fileManagerTaskState.9007199254740994"), "准备中…");
        QCOMPARE(text("fileManagerBytes.9007199254740994"), "0 B / 512.0 KB");
        auto *downloadProgress = item("fileManagerProgress.9007199254740994");
        QVERIFY(downloadProgress);
        QVERIFY(downloadProgress->property("indeterminate").toBool());
        QCOMPARE(downloadProgress->property("value").toDouble(), 0.0);
        QVERIFY(activate("fileManagerTaskCancel.9007199254740994"));
        QTRY_COMPARE(text("fileManagerTaskState.9007199254740994"), "已取消");
        const auto localLists = app.fixture.operations().count("file-manager-list-local");
        QVERIFY(activate("fileManagerDownload"));
        QTRY_COMPARE(text("fileManagerTaskState.9007199254740994"), "传输中");
        QCOMPARE(text("fileManagerBytes.9007199254740994"), "128.0 KB / 512.0 KB");
        QVERIFY(activate("fileManagerTaskToggle.9007199254740994"));
        QTRY_COMPARE(text("fileManagerTaskState.9007199254740994"), "已暂停");
        // Resume while a stale listing is in flight. The second list must
        // run after that operation, and include the newly downloaded file.
        QVERIFY(activate("localFileManagerRefresh"));
        QVERIFY(dialog->property("localPending").toBool());
        QVERIFY(activate("fileManagerTaskToggle.9007199254740994"));
        QTRY_COMPARE(text("fileManagerTaskState.9007199254740994"), "已完成");
        QTRY_VERIFY(enabled("localFileManagerEntry.remote.txt"));
        QCOMPARE(app.fixture.operations().count("file-manager-list-local"), localLists + 2);
        QCOMPARE(app.fixture.operations().count("file-manager-list-remote"), remoteLists + 1);
        window->resize(540, 500);
        app.bridge.setThemeMode("dark");
        QTRY_COMPARE(app.bridge.themeMode(), "dark");
        QTRY_VERIFY(item("fileManagerLocalTab") && item("fileManagerRemoteTab"));
        QCOMPARE(text("fileManagerLocalTab"), "主控端");
        QCOMPARE(text("fileManagerRemoteTab"), "被控端");
        QVERIFY(activate("fileManagerLocalTab"));
        QTRY_VERIFY(item("fileManagerLocalPath") && item("fileManagerLocalPath")->width() > 300);
        QVERIFY(!item("fileManagerRemotePath"));
        QTest::keyClick(window, Qt::Key_A, Qt::ControlModifier);
        QVERIFY(text("localFileManagerHeading").contains("已选 2 项"));
        QCOMPARE(text("fileManagerUploadStatus"), "上传至被控端 · /");
        QVERIFY(activate("fileManagerRemoteTab"));
        QTRY_VERIFY(item("fileManagerRemotePath") && item("fileManagerRemotePath")->width() > 300);
        QVERIFY(!item("fileManagerLocalPath"));
        QVERIFY(text("remoteFileManagerHeading").contains("已选 1 项"));
        QCOMPARE(text("fileManagerDownloadStatus"), "下载至主控端 · C:/QA");
        saveFixtureImage(window, "file-manager-dark-narrow.png");

        // Reopening with two completed transfers must only list each pane once.
        QVERIFY(activate("closeFileManager"));
        QTRY_VERIFY(!window->property("otherModal").toBool());
        QVERIFY(click(window, "openFileManagerBtn"));
        QTRY_VERIFY(enabled("localFileManagerEntry.remote.txt"));
        QVERIFY(activate("fileManagerRemoteTab"));
        QTRY_VERIFY(enabled("remoteFileManagerEntry.local.txt"));
        QCOMPARE(app.fixture.operations().count("file-manager-list-local"), localLists + 3);
        QCOMPARE(app.fixture.operations().count("file-manager-list-remote"), remoteLists + 2);
        QVERIFY(activate("remoteFileManagerEntry.remote.txt"));
        QTRY_VERIFY(enabled("fileManagerDownload"));
        QVERIFY(activate("fileManagerDownload"));
        QTRY_COMPARE(text("fileManagerTaskState.9007199254740994"), "失败");
        const auto taskActions = app.fixture.requests("file-manager-task-action").size();
        QVERIFY(activate("fileManagerClearTasks"));
        QTRY_COMPARE(item("fileManagerQueue")->property("count").toInt(), 1);
        QCOMPARE(app.fixture.requests("file-manager-task-action").size(), taskActions);
        QCOMPARE(text("fileManagerTaskState.9007199254740994"), "失败");
        QCOMPARE(text("fileManagerBytes.9007199254740994"), "128.0 KB / 512.0 KB");
        QVERIFY(!enabled("fileManagerClearTasks"));
        QVERIFY(enabled("fileManagerTaskToggle.9007199254740994"));
        QCOMPARE(text("fileManagerTaskCancel.9007199254740994"), "放弃传输");
        QCOMPARE(text("fileManagerTaskToggle.9007199254740994"), "继续");
        QVERIFY(!item("fileManagerTaskError.9007199254740994"));
        QVERIFY(activate("fileManagerTaskDetails.9007199254740994"));
        auto *error = item("fileManagerTaskError.9007199254740994");
        QVERIFY(error && error->property("selectByMouse").toBool() && error->property("readOnly").toBool());
        QVERIFY(text("fileManagerTaskError.9007199254740994").contains("连接已中断"));
        QCOMPARE(text("fileManagerCopyError.9007199254740994"), "复制错误");
        saveFixtureImage(window, "file-manager-error.png");
        QVERIFY(activate("fileManagerTaskDetails.9007199254740994"));
        QVERIFY(!item("fileManagerTaskError.9007199254740994"));
        QVERIFY(!item("fileManagerCopyError.9007199254740994"));
        QVERIFY(activate("fileManagerTaskCancel.9007199254740994"));
        QTRY_VERIFY(app.visible("fileManagerDiscardAlert"));
        QVERIFY(text("fileManagerDiscardWarning").contains("remote.txt"));
        QVERIFY(text("fileManagerDiscardWarning").contains("断点续传"));
        QTRY_VERIFY(item("fileManagerDiscardCancel") && item("fileManagerDiscardCancel")->hasActiveFocus());
        saveFixtureImage(window, "file-manager-discard.png");
        QTest::keyClick(window, Qt::Key_Escape);
        QTRY_VERIFY(!app.visible("fileManagerDiscardAlert"));
        QVERIFY(app.visible("fileManagerDialog"));
        QCOMPARE(text("fileManagerTaskState.9007199254740994"), "失败");
        QCOMPARE(app.fixture.requests("file-manager-task-action").size(), taskActions);
        // A new snapshot can resolve the failure while the user is deciding.
        // An obsolete confirmation must never cancel the resumed transfer.
        QVERIFY(activate("fileManagerTaskCancel.9007199254740994"));
        QTRY_VERIFY(app.visible("fileManagerDiscardAlert"));
        app.bridge.fileManagerTaskAction("synthetic-id", "9007199254740994", "resume");
        QTRY_COMPARE(text("fileManagerTaskState.9007199254740994"), "已完成");
        QTRY_VERIFY(!app.visible("fileManagerDiscardAlert"));
        QVERIFY(!item("fileManagerDiscardConfirm"));
        QTRY_VERIFY(!dialog->property("localPending").toBool());
        QVERIFY(activate("fileManagerRemoteTab"));
        QTRY_VERIFY(enabled("remoteFileManagerEntry.remote.txt"));
        QVERIFY(activate("remoteFileManagerEntry.remote.txt"));
        QTRY_VERIFY(enabled("fileManagerDownload"));
        QVERIFY(activate("fileManagerDownload"));
        QTRY_COMPARE(text("fileManagerTaskState.9007199254740994"), "失败");
        QVERIFY(activate("fileManagerTaskCancel.9007199254740994"));
        QTRY_VERIFY(enabled("fileManagerDiscardConfirm"));
        QVERIFY(activate("fileManagerDiscardConfirm"));
        QTRY_COMPARE(text("fileManagerTaskState.9007199254740994"), "已取消");
        const auto actions = app.fixture.requests("file-manager-task-action");
        QCOMPARE(actions.size(), taskActions + 2);
        QCOMPARE(actions.at(taskActions)["action"].toString(), "resume");
        QCOMPARE(actions.last()["action"].toString(), "cancel");
        QCOMPARE(actions.last()["transferId"].toInteger(), 9007199254740994LL);
        QVERIFY(activate("fileManagerClearTasks"));
        QTRY_VERIFY(app.bridge.fileManager()["tasks"].toList().isEmpty());
        QTRY_COMPARE(item("fileManagerQueue")->property("count").toInt(), 0);
        app.bridge.refresh(); // The synthetic peer goes offline on refresh.
        QTRY_VERIFY(app.visible("fileManagerOfflineBanner"));
        QVERIFY(app.visible("fileManagerDialog"));
        QVERIFY(!activate("fileManagerMkdir"));
        QVERIFY(!app.visible("openFileManagerBtn"));
        QVERIFY(activate("closeFileManager"));
        QTRY_VERIFY(!window->property("otherModal").toBool());
        app.bridge.shutdown();
        QTRY_COMPARE(app.stopped.count(), 1);

        const auto trace = app.fixture.trace();
        QVERIFY(trace.contains("\"remotePaths\":[\"remote.txt\"]"));
        QVERIFY(trace.contains("\"localPaths\":[\"C:/QA/local.txt\"]"));
        QVERIFY(trace.contains("\"path\":\"New folder\""));
        QVERIFY(trace.contains("\"destination\":\"Renamed\""));
        QVERIFY(trace.contains("\"path\":\"Renamed\",\"recursive\":false"));
        for (const char *policy : {"rename", "overwrite", "skip"})
            QVERIFY(trace.contains(QByteArray("\"conflictPolicy\":\"") + policy + '"'));
        QVERIFY(trace.contains("\"transferId\":9007199254740993"));
        QVERIFY(trace.contains("\"transferId\":9007199254740994"));
    }
    void foregroundDenied() {
        Fixture f("foreground-denied"); Bridge b; QSignalSpy done(&b, &Bridge::shutdownComplete);
        b.open(f.dir.path()); QTRY_VERIFY(b.available());
        b.startDevice("synthetic-id"); QTRY_VERIFY(!b.busy());
        QSignalSpy deviceChanges(&b, &Bridge::devicesChanged);
        b.revealDevice("synthetic-id"); QTRY_COMPARE(b.message(), "see taskbar");
        QVERIFY(b.available()); QCOMPARE(deviceChanges.count(), 0); // the QML selection survives
        QCOMPARE(b.devices().value(0).toMap()["phase"].toString(), "connected");
        b.startDevice("synthetic-id"); b.shutdown(); QTRY_COMPARE(done.count(), 1);
        QCOMPARE(f.operations().count("start"), 1); QCOMPARE(f.operations().count("reveal"), 1);
    }
    void unsupportedPolicy_data() {
        QTest::addColumn<QByteArray>("scenario");
        for (const char *s : {"legacy", "unavailable", "unknown-policy"}) QTest::newRow(s) << QByteArray(s);
    }
    void unsupportedPolicy() {
        QFETCH(QByteArray, scenario);
        Fixture f(scenario); Bridge b; QSignalSpy done(&b, &Bridge::shutdownComplete);
        b.open(f.dir.path()); QTRY_VERIFY(b.available()); QVERIFY(b.canDisconnect());
        QCOMPARE(b.controlPolicy(), "unavailable");
        b.setControlPolicy("read-only"); b.setControlPolicy("allowed");
        b.disconnectSession(); QTRY_VERIFY(!b.canDisconnect());
        b.shutdown(); QTRY_COMPARE(done.count(), 1);
        QCOMPARE(f.operations(), QStringList({"snapshot", "disconnect", "quit"}));
    }
    void staleWhilePolling_data() {
        QTest::addColumn<bool>("revoke");
        QTest::newRow("device-went-offline") << false;
        QTest::newRow("inbound-ended") << true;
    }
    void staleWhilePolling() {
        QFETCH(bool, revoke);
        Fixture f("stale"); Bridge b; QSignalSpy done(&b, &Bridge::shutdownComplete);
        b.open(f.dir.path()); QTRY_VERIFY(b.available());
        QTRY_COMPARE(f.operations().count("snapshot"), 2); // second snapshot is on the wire
        if (revoke) b.setControlPolicy("read-only"); else b.startDevice("synthetic-id");
        QVERIFY(b.busy()); b.startDevice("synthetic-id");
        QTRY_VERIFY(!b.busy()); QCOMPARE(b.devices()[0].toMap()["phase"].toString(), "offline");
        b.shutdown(); QTRY_COMPARE(done.count(), 1);
        QCOMPARE(f.operations(), QStringList({"snapshot", "snapshot", "quit"}));
    }
    void terminalFailures_data() {
        QTest::addColumn<QByteArray>("scenario");
        for (const char *s : {"crash", "bad-json", "bad-type", "duplicate-id", "jumbo", "partial-exit", "extra-line",
                              "bad-theme", "bad-close-configured", "bad-volume", "bad-hud", "bad-host-clipboard", "hang",
                              "bad-policy-managedMode", "bad-policy-approvalPending", "bad-policy-approvalStatus",
                              "bad-policy-recoveryRequired", "bad-policy-upgradeRequired", "bad-policy-serviceStatus",
                              "bad-policy-maintenancePhase", "bad-canAttemptViewer"})
            QTest::newRow(s) << QByteArray(s);
    }
    void terminalFailures() {
        QFETCH(QByteArray, scenario);
        Fixture f(scenario); Bridge b(nullptr, scenario == "hang" ? 500 : 5000, 1000);
        QSignalSpy done(&b, &Bridge::shutdownComplete);
        b.open(f.dir.path());
        if (scenario == "crash") { QTRY_VERIFY(b.available()); b.refresh(); }
        QTRY_VERIFY(b.message() != "正在启动本地服务…" && !b.available());
        QVERIFY(!b.message().contains("PRIVATE")); QVERIFY(!b.canDisconnect()); QVERIFY(b.devices().isEmpty());
        b.refresh(); b.open(f.dir.path()); b.shutdown(); QTRY_COMPARE_WITH_TIMEOUT(done.count(), 1, 6500);
        QCOMPARE(f.trace().count("opened"), 1);
    }
    void managedBlocked_data() {
        QTest::addColumn<QByteArray>("scenario");
        QTest::newRow("recovery-with-ready-controller") << QByteArray("v4-b2-recovery");
        QTest::newRow("newer-layout") << QByteArray("b2-upgrade");
    }
    void managedBlocked() {
        QFETCH(QByteArray, scenario);
        Workbench ui(scenario);
        auto *w = ui.window;
        QVERIFY(w);
        auto &b = ui.bridge;
        const bool recovery = scenario.endsWith("recovery");
        QTRY_VERIFY(b.managedMode());
        QCOMPARE(b.recoveryRequired(), recovery);
        QCOMPARE(b.upgradeRequired(), !recovery);
        QCOMPARE(ui.visible("managedRecoveryBanner"), recovery);
        QCOMPARE(ui.visible("managedUpgradeBanner"), !recovery);
        auto *banner = w->findChild<QQuickItem *>(recovery ? "managedRecoveryBanner" : "managedUpgradeBanner");
        QVERIFY(banner);
        QTRY_VERIFY(visibleItem(banner, [recovery](QQuickItem *item) {
            return item->property("text").toString().contains(recovery ? "常规与权限" : "升级");
        }));
        w->setProperty("selectedId", "synthetic-id");
        for (auto name : {"deviceAction", "readOnlyAction", "managedAttemptViewerButton", "managedReadOnlyButton",
                          "addDeviceButton", "emptyPairButton", "managedPairButton", "managedStartPairButton"}) {
            auto *button = w->findChild<QQuickItem *>(name);
            QVERIFY2(!button || !button->isVisible() || !button->isEnabled(), name);
        }
        // The bridge must also reject programmatic requests from stale controls.
        b.startDevice("synthetic-id");
        b.startDevice("synthetic-id", true);
        b.startPair({{"role", "host"}, {"transport", "signal_server"}});
        b.confirmPair();
        b.shutdown();
        QTRY_COMPARE(ui.stopped.count(), 1);
        for (auto op : {"start", "start-pair", "confirm-pair"}) QVERIFY(!ui.fixture.operations().contains(op));
    }
    void managedApproval() {
        Workbench ui("v4-b2-approval");
        auto *w = ui.window;
        QVERIFY(w);
        auto &b = ui.bridge;
        QTRY_VERIFY(b.managedMode() && b.controllerAvailable());
        QCOMPARE(b.serviceStatus(), "management-ready");
        QCOMPARE(b.maintenancePhase(), "idle");
        QVERIFY(!b.approvalPending() && !ui.visible("managedApprovalBanner"));
        QVERIFY(click(w, "openSettings"));
        QVERIFY(click(w, "requestOperatorButton"));
        QTRY_VERIFY(b.approvalPending() && !b.busy());
        QCOMPARE(b.approvalStatus(), "pending");
        const QJsonObject expected{{"v", 1}, {"op", "request-operator"}};
        QCOMPARE(ui.fixture.requests("request-operator"), QList<QJsonObject>{expected});
        if (ui.visible("settingsDialog")) QVERIFY(click(w, "settingsDoneButton"));
        QTRY_VERIFY(!ui.visible("settingsDialog") && ui.visible("managedApprovalBanner"));
        QTRY_VERIFY(b.canRevokeControl() && b.approvalPending());
        QVERIFY(click(w, "revokeInbound"));
        QTRY_COMPARE(b.controlPolicy(), "read-only");
        QVERIFY(b.approvalPending());
        QVERIFY(click(w, "endInbound"));
        QTRY_VERIFY(ui.visible("confirmDisconnect"));
        QVERIFY(click(w, "confirmDisconnect"));
        QTRY_VERIFY(!b.canDisconnect());
        QCOMPARE(ui.fixture.operations().count("set-control"), 1);
        QCOMPARE(ui.fixture.operations().count("disconnect"), 1);
        b.shutdown();
        QTRY_COMPARE(ui.stopped.count(), 1);
    }
    void managedPair() {
        Workbench ui("v4-b2-pair");
        auto *w = ui.window;
        QVERIFY(w);
        auto &b = ui.bridge;
        QTRY_VERIFY(b.managedMode() && b.pairState()["canPairServer"].toBool());
        QVERIFY(click(w, "openSettings"));
        QVERIFY(!ui.visible("requestOperatorButton"));
        QVERIFY(click(w, "settingsDoneButton"));
        QTRY_VERIFY(!ui.visible("settingsDialog"));
        QVERIFY(click(w, "addDeviceButton"));
        QTRY_VERIFY(ui.visible("managedStartPairButton"));
        QVERIFY(click(w, "managedStartPairButton"));
        QTRY_COMPARE(b.pairState()["phase"].toString(), "approval-pending");
        QCOMPARE(b.pairState()["sas"].toString(), "024681");
        QVERIFY(!b.approvalPending());
        QVERIFY(click(w, "managedConfirmPairButton"));
        QTRY_VERIFY(b.approvalPending() && ui.visible("managedApprovalBanner"));
        const QJsonObject start{{"v", 1}, {"op", "start-pair"}, {"role", "host"}, {"transport", "signal_server"}};
        const QJsonObject confirm{{"v", 1}, {"op", "confirm-pair"}};
        QCOMPARE(ui.fixture.requests("start-pair"), QList<QJsonObject>{start});
        QCOMPARE(ui.fixture.requests("confirm-pair"), QList<QJsonObject>{confirm});
        const QJsonObject snapshot{{"v", 1}, {"op", "snapshot"}, {"updateSchema", 4}};
        QVERIFY(ui.fixture.requests("snapshot").contains(snapshot));
        b.shutdown();
        QTRY_COMPARE(ui.stopped.count(), 1);
    }
    void managedViewer_data() {
        QTest::addColumn<QByteArray>("scenario");
        QTest::newRow("explicit-deny") << QByteArray("v4-b2-denied");
        QTest::newRow("attempt-unknown") << QByteArray("v4-b2-viewer");
        QTest::newRow("standalone-false") << QByteArray("standalone");
        QTest::newRow("standalone-omitted") << QByteArray("ok");
    }
    void managedViewer() {
        QFETCH(QByteArray, scenario);
        Workbench ui(scenario);
        auto *w = ui.window;
        QVERIFY(w);
        auto &b = ui.bridge;
        QTRY_VERIFY(b.controllerAvailable() && !b.devices().isEmpty());
        const bool denied = scenario.endsWith("denied");
        const bool attempt = scenario.endsWith("viewer");
        QCOMPARE(b.managedMode(), denied || attempt);
        w->setProperty("selectedId", "synthetic-id");
        QTRY_VERIFY(ui.visible("deviceAction"));
        if (denied) {
            QTRY_VERIFY(ui.visible("managedViewerHint"));
            QVERIFY(!w->findChild<QQuickItem *>("deviceAction")->isEnabled());
            QVERIFY(!ui.visible("readOnlyAction"));
            b.startDevice("synthetic-id", true);
            b.shutdown();
            QTRY_COMPARE(ui.stopped.count(), 1);
            QVERIFY(!ui.fixture.operations().contains("start"));
            return;
        }
        if (!attempt) {
            QVERIFY(!ui.visible("managedRecoveryBanner") && !ui.visible("managedUpgradeBanner"));
            QVERIFY(!ui.visible("managedApprovalBanner") && !ui.visible("managedViewerHint"));
        }
        QVERIFY(click(w, attempt ? "managedAttemptViewerButton" : "deviceAction"));
        QTRY_COMPARE(ui.fixture.operations().count("start"), 1);
        QTRY_COMPARE(b.devices().value(0).toMap()["phase"].toString(), "connected");
        b.shutdown();
        QTRY_COMPARE(ui.stopped.count(), 1);
    }
    void managedMaintenance() {
        Workbench ui("v4-b2-maintenance");
        auto *w = ui.window;
        QVERIFY(w);
        auto &b = ui.bridge;
        QTRY_VERIFY(b.update()["updateNegotiated"].toBool());
        QVERIFY(click(w, "openSettings"));
        QVERIFY(click(w, "updateTab"));
        b.notifySystemResume();
        QTRY_COMPARE(b.maintenancePhase(), "reboot_required");
        QCOMPARE(b.serviceStatus(), "maintenance");
        QTRY_VERIFY(ui.visible("updateMaintenancePhase") && ui.visible("updateInstallNotice"));
        auto *notice = w->findChild<QQuickItem *>("updateInstallNotice");
        const auto text = notice->property("text").toString();
        QVERIFY(text.contains("重启 Windows"));
        b.notifySystemResume();
        QTRY_COMPARE(b.maintenancePhase(), "maintenance");
        QVERIFY(ui.visible("updateMaintenancePhase") && ui.visible("updateInstallNotice"));
        QCOMPARE(notice->property("text").toString(), text);
        b.shutdown();
        QTRY_COMPARE(ui.stopped.count(), 1);
    }
    void managedSignalNotice() {
        Workbench ui("b2-pair");
        auto *w = ui.window;
        QVERIFY(w);
        w->resize(540, 500);
        QTRY_VERIFY(ui.bridge.preferencesAvailable());
        QVERIFY(click(w, "openSettings"));
        auto *selector = w->findChild<QQuickItem *>("settingsPageSelector");
        QTRY_VERIFY(selector && selector->isVisible());
        QVERIFY(chooseOption(selector, "网络与信令"));
        QTRY_COMPARE(ui.bridge.signalConfig()["scope"].toString(), "service");
        auto *notice = w->findChild<QQuickItem *>("signalNotice");
        auto *scroll = w->findChild<QQuickItem *>("signalScroll");
        auto *import = w->findChild<QQuickItem *>("signalImport");
        QVERIFY(notice && scroll && import && !import->isEnabled());
        auto *flick = scroll->property("contentItem").value<QQuickItem *>();
        QVERIFY(flick);
        QTRY_VERIFY(notice->isVisible() && notice->height() > 0 && scroll->height() > 0
                    && flick->property("contentHeight").toReal() > flick->height() + 50);
        QCOMPARE(notice->property("text"), ui.bridge.signalConfig()["notice"]);
        const auto before = notice->mapRectToScene(notice->boundingRect());
        QVERIFY(before.bottom() <= scroll->mapToScene({0, 0}).y() + 1);
        const auto importY = centerOf(import).y();
        QVERIFY(flick->setProperty("contentY", 50));
        QTRY_VERIFY(centerOf(import).y() < importY);
        QVERIFY(notice->isVisible());
        QCOMPARE(notice->mapRectToScene(notice->boundingRect()), before);
        ui.bridge.shutdown();
        QTRY_COMPARE(ui.stopped.count(), 1);
    }
    void serviceController() {
        Workbench ui("service-controller");
        auto *w = ui.window;
        QVERIFY(w);
        auto &b = ui.bridge;
        QTRY_VERIFY(b.controllerAvailable());
        QCOMPARE(b.bridgeMode(), "service-controller");
        QVERIFY(!b.ownedHostAvailable() && b.hostObservable() && b.hostManageable());
        QVERIFY(b.canDisconnect() && ui.visible("endInbound") && ui.visible("localHostStatus"));
        QCOMPARE(w->findChild<QObject *>("endInbound")->property("text").toString(), "停止共享");
        w->close();
        QTRY_VERIFY(ui.visible("closeConfirmDialog"));
        QVERIFY(w->findChild<QObject *>("closePromptMessage")->property("text").toString().contains("不会停止当前屏幕共享"));
        QCOMPARE(w->findChild<QObject *>("closeExitButton")->property("role").toString(), "secondary");
        QTest::keyClick(w, Qt::Key_Escape);
        QTRY_VERIFY(!ui.visible("closeConfirmDialog") && w->isVisible());
        QVERIFY(!ui.visible("managedView") && ui.visible("deviceList"));
        w->setProperty("selectedId", "synthetic-id");
        QTRY_VERIFY(ui.visible("deviceAction"));
        auto *badge = w->findChild<QObject *>("serviceBadge");
        QVERIFY(badge);
        QCOMPARE(badge->property("text").toString(), "系统服务运行中");
        QCOMPARE(b.devices().size(), 1);
        QVERIFY(click(w, "deviceAction"));
        QTRY_COMPARE(b.devices().first().toMap()["phase"].toString(), "connected");
        QVERIFY(click(w, "openSettings"));
        QVERIFY(click(w, "defaultReadOnly"));
        QVERIFY(click(w, "settingsHostClipboardAllowed"));
        QVERIFY(click(w, "settingsSaveCloseButton"));
        QTRY_VERIFY(!ui.visible("settingsDialog"));
        QCOMPARE(b.controlPolicy(), "read-only");
        QVERIFY(!b.hostClipboardAllowed());
        b.setSuperScreenOnConnect("synthetic-id", true);
        QTRY_VERIFY(b.devices().first().toMap()["superScreenOnConnect"].toBool());
        b.sendFiles("synthetic-id", {"example.txt"}, {});
        QTRY_VERIFY(b.transfer()["active"].toBool());
        b.cancelTransfer();
        QTRY_VERIFY(b.transfer().isEmpty());
        b.disconnectSession();
        QTRY_VERIFY(!b.canDisconnect());
        QCOMPARE(b.devices().first().toMap()["phase"].toString(), "connected");
        ui.shell.exitApp(); QTRY_COMPARE(ui.stopped.count(), 1);
    }
    void residentConflict() {
        Workbench ui("resident");
        QTRY_VERIFY(ui.bridge.preferencesAvailable());
        QVERIFY(!ui.bridge.controllerAvailable() && ui.visible("managedView"));
        auto *title = ui.window->findChild<QObject *>("managedTitle");
        QVERIFY(title);
        QCOMPARE(title->property("text").toString(), "已有其他实例运行");
        ui.shell.exitApp(); QTRY_COMPARE(ui.stopped.count(), 1);
    }
    void serviceUnconfigured() {
        Workbench ui("unconfigured");
        QTRY_VERIFY(ui.bridge.preferencesAvailable() && ui.visible("managedView"));
        auto *title = ui.window->findChild<QObject *>("managedTitle");
        QVERIFY(title);
        QVERIFY(ui.bridge.serviceStartFailed());
        QCOMPARE(title->property("text").toString(), "后台系统服务启动失败");
        auto *subtitle = ui.window->findChild<QObject *>("managedSubtitle");
        auto *settings = ui.window->findChild<QObject *>("managedSettings");
        auto *updates = ui.window->findChild<QObject *>("managedUpdates");
        QVERIFY(subtitle && settings && updates);
        QCOMPARE(subtitle->property("text").toString(), ui.bridge.message());
        QVERIFY(ui.bridge.message().contains("设置 → 网络与信令"));
        QCOMPARE(settings->property("variant").toString(), "primary");
        QCOMPARE(updates->property("variant").toString(), "quiet");
        auto *badge = ui.window->findChild<QObject *>("serviceBadge");
        QVERIFY(badge && badge->property("tone").toString() == "danger");
        saveFixtureImage(ui.window, "service-unconfigured.png");
        QVERIFY(!ui.bridge.controllerAvailable() && !ui.bridge.hostManageable());
        ui.shell.exitApp(); QTRY_COMPARE(ui.stopped.count(), 1);
    }
    void serviceRestart() {
        Workbench ui("restart");
        auto &b = ui.bridge;
        QTRY_VERIFY(b.controllerAvailable());
        b.refresh();
        QTRY_VERIFY(!b.controllerAvailable() && ui.visible("managedView"));
        QVERIFY(b.devices().isEmpty() && !b.hostObservable() && !b.hostManageable());
        b.startDevice("synthetic-id");
        QTRY_VERIFY(b.controllerAvailable() && !ui.visible("managedView"));
        QCOMPARE(b.devices().size(), 1);
        QCOMPARE(ui.fixture.operations().count("start"), 0);
        ui.shell.exitApp(); QTRY_COMPARE(ui.stopped.count(), 1);
    }
    void retrySnapshot() {
        Fixture f("retry"); Bridge b; QSignalSpy done(&b, &Bridge::shutdownComplete);
        b.open(f.dir.path()); QTRY_COMPARE(b.message(), "稍后再试"); QVERIFY(!b.available()); QVERIFY(b.devices().isEmpty());
        QTRY_VERIFY(b.available()); b.shutdown(); QTRY_COMPARE(done.count(), 1);
        QCOMPARE(f.operations(), QStringList({"snapshot", "snapshot", "quit"}));
    }
    void resident() {
        Fixture f("resident"); Bridge b; QSignalSpy done(&b, &Bridge::shutdownComplete);
        b.open(f.dir.path()); QTRY_COMPARE(b.message(), "已有管理者");
        QVERIFY(b.updateEnabled() && !b.ownedHostAvailable() && !b.canDisconnect());
        b.refresh(); b.startDevice("synthetic-id"); b.open(f.dir.path());
        QTRY_COMPARE(f.operations().count("snapshot"), 2);
        QVERIFY(!b.available()); QCOMPARE(f.operations(), QStringList({"snapshot","snapshot"}));
        QCOMPARE(f.trace().count("opened"), 1);
        b.shutdown(); QTRY_COMPARE(done.count(), 1);
        QVERIFY(f.trace().endsWith("closed\n"));
    }
    void sharedPreferences_data() {
        QTest::addColumn<QByteArray>("scenario");
        QTest::newRow("desktop") << QByteArray("dark");
        QTest::newRow("service") << QByteArray("resident");
    }
    void sharedPreferences() {
        QFETCH(QByteArray, scenario);
        Fixture f(scenario); Bridge b; QSignalSpy stopped(&b, &Bridge::shutdownComplete);
        b.open(f.dir.path());
        QTRY_VERIFY(b.preferencesAvailable());
        const bool resident = scenario == "resident";
        QCOMPARE(b.ownedHostAvailable(), !resident);
        QCOMPARE(b.themeMode(), resident ? "light" : "dark");
        QVERIFY(!b.closeModeConfigured());
        b.setThemeMode("system"); b.setCloseMode("other"); QVERIFY(!b.busy());
        b.setThemeMode(resident ? "dark" : "light");
        QTRY_COMPARE(b.themeMode(), resident ? "dark" : "light");
        b.setCloseMode("hide"); QTRY_VERIFY(b.closeModeConfigured() && b.hideOnWindowClose());
        b.setCloseMode("ask"); QTRY_VERIFY(!b.closeModeConfigured() && !b.hideOnWindowClose());
        b.setAudioVolume(22); QTRY_COMPARE(b.audioVolume(), 22);
        b.setHudVisible(false); QTRY_VERIFY(!b.hudVisible());
        b.setCloseMode("exit"); QTRY_VERIFY(b.closeModeConfigured() && b.closeMode() == "exit");
        if (resident) {
            b.setAudioMuted(true); b.setDefaultControlPolicy("allowed"); b.refresh();
            QVERIFY(!b.busy() && !b.available() && !b.ownedHostAvailable() && b.devices().isEmpty());
            QCOMPARE(b.controlPolicy(), "unavailable");
        }
        b.shutdown(); QTRY_COMPARE(stopped.count(), 1);
        QCOMPARE(f.operations().count("set-theme-mode"), 1);
        QCOMPARE(f.operations().count("set-close-mode"), 3);
    }
    void workbenchDesign() {
        QImageReader icon(":/desktop/landremote.ico");
        QCOMPARE(icon.imageCount(), 7);
        int index = 0;
        for (const int size : {16, 24, 32, 48, 64, 128, 256}) {
            QVERIFY(icon.jumpToImage(index++));
            const auto frame = icon.read();
            QCOMPARE(frame.size(), QSize(size, size));
            QCOMPARE(frame.pixelColor(0, 0).alpha(), 0);
        }
        Workbench ui("workbench");
        auto *w = ui.window;
        QVERIFY(w && w->flags().testFlag(Qt::FramelessWindowHint));
        QTRY_VERIFY(ui.bridge.preferencesAvailable());
        QTRY_COMPARE(w->property("selectedId").toString(), "synthetic-id");
        auto *toggle = w->findChild<QQuickItem *>("themeToggleButton");
        QVERIFY(toggle && toggle->isEnabled());
        auto *traySettings = ui.shell.findChild<QAction *>("traySettings");
        QVERIFY(traySettings);
        QMenu *trayMenu = nullptr;
        for (auto *owner : traySettings->associatedObjects())
            if (auto *menu = qobject_cast<QMenu *>(owner)) trayMenu = menu;
        QVERIFY(trayMenu);
        const auto checkTray = [&](bool dark) {
            QCOMPARE(QGuiApplication::platformName(), "offscreen");
            trayMenu->adjustSize();
            trayMenu->setActiveAction(traySettings);
            const auto menuImage = trayMenu->grab().toImage();
            trayMenu->setActiveAction(nullptr);
            auto *header = trayMenu->findChild<QLabel *>("traySharingHeader");
            QVERIFY(header && header->testAttribute(Qt::WA_TransparentForMouseEvents));
            QCOMPARE(header->focusPolicy(), Qt::NoFocus);
            QCOMPARE(header->text(), ui.bridge.inboundStatus());
            QCOMPARE(header->palette().color(QPalette::Disabled, QPalette::WindowText),
                     QColor(dark ? "#9A9FA8" : "#6E6E73"));
            if (qEnvironmentVariableIntValue("LANDREMOTE_QT_TEST_IMAGES") == 1)
                QVERIFY(menuImage.save(dark ? "tray-dark.png" : "tray-light.png"));
            const auto scale = menuImage.devicePixelRatio();
            const auto row = trayMenu->actionGeometry(traySettings);
            const auto y = qRound(row.center().y() * scale);
            QCOMPARE(menuImage.pixelColor(0, y), QColor(dark ? "#2C2F36" : "#E0E2E7"));
            QCOMPARE(menuImage.pixelColor(qRound(3 * scale), y), QColor(dark ? "#1A1B1E" : "#FFFFFF"));
            QCOMPARE(menuImage.pixelColor(qRound((row.left() + 8) * scale), y), QColor(dark ? "#282B31" : "#EBECEF"));
        };
        checkTray(false);
        QCOMPARE(toggle->property("text").toString(), "切换暗色");
        QCOMPARE(w->color(), QColor("#F5F5F7"));
        QCOMPARE(w->property("captionHeight").toReal(), 40.);
        QCOMPARE(centerOf(toggle).y(), 20);
        QVERIFY(!w->findChild<QQuickItem *>("quickSettings"));
        const auto selected = w->property("selectedId");
        auto *gear = w->findChild<QQuickItem *>("openSettings");
        auto *assist = w->findChild<QQuickItem *>("startAssistance");
        QVERIFY(gear && assist);
        QVERIFY(centerOf(gear).y() > centerOf(assist).y());
        QVERIFY(centerOf(gear).x() < 204 && centerOf(gear).y() > w->height() - 100);
        QVERIFY(click(w, "startAssistance"));
        QTRY_VERIFY(ui.visible("assistancePanel") && !ui.visible("deviceAction"));
        QVERIFY(w->findChild<QObject *>("assistanceDescription")->property("text").toString().contains("v0.3.7"));
        QVERIFY(click(w, "openSettings"));
        QTRY_VERIFY(ui.visible("settingsDialog"));
        QVERIFY(click(w, "settingsDoneButton"));
        QTRY_VERIFY(ui.visible("assistancePanel"));
        QVERIFY(click(w, "myDevices"));
        QTRY_VERIFY(!ui.visible("assistancePanel") && ui.visible("deviceAction"));
        QCOMPARE(w->property("selectedId"), selected);
        QVERIFY(!ui.visible("lastConnectionSummary"));
        QVERIFY(!ui.fixture.operations().contains("start"));
        saveFixtureImage(w, "workbench-light.png");
        QVERIFY(click(w, "openSettings"));
        QTRY_VERIFY(ui.visible("settingsDialog"));
        QCOMPARE(settingsPrimaries(w), QStringList{"settingsSaveCloseButton"});
        saveFixtureImage(w, "settings-light.png");
        QVERIFY(click(w, "updateTab"));
        QCOMPARE(settingsPrimaries(w), QStringList{"checkUpdateBtn"});
        QVERIFY(ui.visible("updateSourceToggle") && !ui.visible("updateRepoInput"));
        saveFixtureImage(w, "settings-update-light.png");
        QVERIFY(click(w, "updateSourceToggle"));
        QVERIFY(ui.visible("updateRepoInput") && ui.visible("updateTokenInput"));
        saveFixtureImage(w, "update-source.png");
        QVERIFY(click(w, "settingsDoneButton"));
        QVERIFY(!ui.visible("settingsDialog") && !ui.visible("unsavedChangesDialog"));
        QTRY_VERIFY(w->isExposed());
        auto *overlay = w->findChild<QQuickItem *>("themeRevealOverlay");
        QVERIFY(overlay && !overlay->isVisible());
        auto *animation = overlay->findChild<QVariantAnimation *>();
        QVERIFY(animation);
        QTest::mouseClick(w, Qt::LeftButton, {}, centerOf(toggle));
        QCOMPARE(w->color(), QColor("#121315"));
        QVERIFY(overlay->isVisible());
        QCOMPARE(animation->duration(), 360);
        animation->pause();
        animation->setCurrentTime(180);
        const auto midway = w->grabWindow();
        const auto dpr = midway.devicePixelRatio();
        // At half time the arc from the title-bar toggle covers the upper right,
        // leaving the sidebar and the far bottom of the pane in the old palette.
        QCOMPARE(midway.pixelColor(qRound(990*dpr), qRound(65*dpr)), QColor("#1A1B1E"));
        QCOMPARE(midway.pixelColor(qRound(80*dpr), qRound(600*dpr)), QColor("#F5F5F7"));
        QCOMPARE(midway.pixelColor(qRound(990*dpr), qRound(600*dpr)), QColor("#FFFFFF"));
        saveFixtureImage(w, "theme-reveal.png");
        animation->resume();
        QTRY_VERIFY(!overlay->isVisible());
        QTRY_COMPARE(ui.bridge.themeMode(), "dark");
        QCOMPARE(toggle->property("text").toString(), "切换亮色");
        checkTray(true);
        QTest::mouseMove(w, centerOf(toggle));
        QTest::qWait(260);
        saveFixtureImage(w, "workbench-dark.png");
        QTest::mouseMove(w, {440, 25});
        QVERIFY(click(w, "openSettings"));
        QTRY_VERIFY(ui.visible("settingsDialog"));
        saveFixtureImage(w, "settings-dark.png");
        QVERIFY(click(w, "updateTab"));
        QVERIFY(ui.visible("updateSourceToggle") && !ui.visible("updateTokenInput"));
        saveFixtureImage(w, "settings-update-dark.png");
        QVERIFY(click(w, "settingsDoneButton"));
        w->resize(540, 500);
        QTest::qWait(60);
        saveFixtureImage(w, "workbench-compact.png");
        if (qEnvironmentVariableIntValue("LANDREMOTE_QT_TEST_IMAGES") == 1) {
            QVERIFY(click(w, "openSettings"));
            saveFixtureImage(w, "settings-compact.png");
            QVERIFY(click(w, "settingsDoneButton"));
        }
        QVERIFY(w->setProperty("reducedMotion", true));
        QVERIFY(click(w, "themeToggleButton"));
        QVERIFY(!overlay->isVisible());
        QTRY_COMPARE(ui.bridge.themeMode(), "light");
        if (qEnvironmentVariableIntValue("LANDREMOTE_QT_TEST_IMAGES") == 1) {
            QTRY_VERIFY(!overlay->isVisible());
            // Supplement the single-device bridge fixture only for offscreen layout review.
            auto *workspace = w->findChild<QQuickItem *>("deviceWorkspace");
            QVERIFY(workspace);
            auto rows = ui.bridge.devices();
            auto selected = rows.first().toMap();
            selected["pixelWidth"] = 2560;
            selected["pixelHeight"] = 1440;
            rows[0] = selected;
            rows.append(QVariantMap{{"deviceId","render"},{"name","渲染工作站"},{"phase","waiting"}});
            rows.append(QVariantMap{{"deviceId","mobile"},{"name","便携电脑"},{"phase","offline"}});
            rows.append(QVariantMap{{"deviceId","studio"},{"name","剪辑工作站"},{"phase","ready"}});
            QVERIFY(workspace->setProperty("devices",rows));
            saveFixtureImage(w, "workbench-multi-compact.png");
            w->resize(1280, 760);
            saveFixtureImage(w, "workbench-multi-wide.png");
        }
        ui.shell.exitApp(); QTRY_COMPARE(ui.stopped.count(), 1);
    }
    void trayAndRestore() {
        Workbench ui("workbench"); auto *w = ui.window; QVERIFY(w);
        QTRY_VERIFY(ui.bridge.preferencesAvailable());
        auto *toggle = ui.shell.findChild<QAction *>("trayToggle");
        auto *updates = ui.shell.findChild<QAction *>("trayUpdates");
        auto *settings = ui.shell.findChild<QAction *>("traySettings");
        QVERIFY(toggle && updates && settings);
        QCOMPARE(toggle->text(), "隐藏到托盘");
        w->showMaximized();
        QTRY_COMPARE(w->windowState(), Qt::WindowMaximized);
        w->showMinimized();
        QTRY_COMPARE(toggle->text(), "显示工作台");
        toggle->trigger();
        QTRY_COMPARE(w->windowState(), Qt::WindowMaximized);
        toggle->trigger();
        QVERIFY(!w->isVisible());
        settings->trigger();
        QTRY_VERIFY(w->isVisible() && ui.visible("settingsDialog"));
        QCOMPARE(w->windowState(), Qt::WindowMaximized);
        w->showNormal();
        w->showMinimized();
        ui.shell.present(Shell::PresentationReason::Interactive);
        QTRY_COMPARE(w->windowState(), Qt::WindowNoState);
        updates->trigger();
        QTRY_VERIFY(ui.visible("updateSourceToggle"));
        QVERIFY(!ui.visible("updateRepoInput"));
        QVERIFY(click(w, "updateSourceToggle"));
        QTRY_VERIFY(ui.visible("updateRepoInput"));
        QTRY_COMPARE(ui.bridge.update()["state"].toString(), "available");
        auto *repo = w->findChild<QQuickItem *>("updateRepoInput");
        repo->setProperty("text", "draft/keep");
        settings->trigger();
        QTRY_COMPARE(ui.fixture.operations().count("get-cache-info"), 2);
        updates->trigger();
        QCOMPARE(repo->property("text").toString(), "draft/keep");
        QVERIFY(ui.visible("updateRepoInput"));
        QCOMPARE(ui.fixture.operations().count("check-update"), 1);
        QCOMPARE(ui.fixture.operations().count("set-update-config"), 0);
        QCOMPARE(ui.fixture.operations().count("list-audio-outputs"), 0);
        ui.shell.cleanupTray();
        ui.shell.cleanupTray();
        ui.shell.exitApp();
        QTRY_COMPARE(ui.stopped.count(), 1);
        QCOMPARE(ui.fixture.operations().count("quit"), 1);
        QVERIFY(!w->isVisible());
    }
    void modalPriority() {
        Workbench ui("workbench"); auto *w = ui.window; QVERIFY(w);
        QTRY_VERIFY(ui.bridge.preferencesAvailable());
        QTRY_VERIFY(w->isActive());
        auto *gear = w->findChild<QQuickItem *>("openSettings");
        gear->forceActiveFocus();
        QVERIFY(click(w, "openSettings"));
        w->close();
        QVERIFY(w->isVisible() && !ui.visible("settingsDialog") && !ui.visible("closeConfirmDialog"));
        QTRY_VERIFY(gear->hasActiveFocus());
        QVERIFY(click(w, "openSettings"));
        QVERIFY(click(w, "settingsDarkMode"));
        QTest::keyClick(w, Qt::Key_Escape);
        QTRY_VERIFY(ui.visible("unsavedChangesDialog"));
        ui.shell.present(Shell::PresentationReason::Interactive);
        QVERIFY(ui.visible("unsavedChangesDialog") && !ui.visible("closeConfirmDialog"));
        QTest::keyClick(w, Qt::Key_F4, Qt::AltModifier);
        QTRY_VERIFY(!ui.visible("unsavedChangesDialog") && ui.visible("settingsDialog"));
        w->close();
        QTRY_VERIFY(ui.visible("unsavedChangesDialog"));
        QTest::keyClick(w, Qt::Key_Escape);
        QTRY_VERIFY(!ui.visible("unsavedChangesDialog") && ui.visible("settingsDialog"));
        w->close();
        QVERIFY(click(w, "unsavedDiscardButton"));
        w->close();
        QVERIFY(ui.visible("closeConfirmDialog"));
        QTest::keyClick(w, Qt::Key_Escape);
        QTRY_VERIFY(!ui.visible("closeConfirmDialog") && w->isVisible());
        w->close(); w->close();
        QVERIFY(!ui.visible("closeConfirmDialog") && w->isVisible());
        ui.shell.exitApp(); QTRY_COMPARE(ui.stopped.count(), 1);
    }
    void closeFailure() {
        Workbench ui("denied-setting"); auto *w = ui.window; QVERIFY(w);
        QTRY_VERIFY(ui.bridge.preferencesAvailable());
        w->close();
        QVERIFY(click(w, "closeRememberCheckbox"));
        QVERIFY(click(w, "closeHideButton"));
        w->close(); // must not dismiss while waiting
        QVERIFY(ui.visible("closeConfirmDialog") && w->isVisible());
        QTRY_VERIFY(ui.visible("closeRetryButton"));
        QVERIFY(ui.visible("closeSaveStatus") && !ui.bridge.closeModeConfigured());
        QVERIFY(!ui.visible("closeExitButton") && !ui.visible("closeHideButton"));
        QVERIFY(ui.visible("closeOnceButton") && ui.visible("closeCancelButton"));
        saveFixtureImage(w, "close-save-failure.png");
        QVERIFY(click(w, "closeRetryButton"));
        QVERIFY(!ui.visible("closeOnceButton") && !click(w, "closeRememberCheckbox"));
        QTRY_VERIFY(ui.visible("closeOnceButton"));
        QCOMPARE(ui.fixture.operations().count("set-close-mode"), 2);
        QVERIFY(click(w, "closeOnceButton"));
        QVERIFY(!w->isVisible() && !ui.bridge.closeModeConfigured());
        w->show(); w->close();
        QTRY_VERIFY(ui.visible("closeConfirmDialog"));
        QVERIFY(!w->findChild<QQuickItem *>("closeRememberCheckbox")->property("checked").toBool());
        QVERIFY(!ui.visible("closeSaveStatus"));
        QCOMPARE(ui.fixture.operations().count("set-close-mode"), 2);
        QVERIFY(click(w, "closeRememberCheckbox") && click(w, "closeExitButton"));
        QTRY_VERIFY(ui.visible("closeRetryButton"));
        QVERIFY(click(w, "closeRememberCheckbox"));
        QVERIFY(!ui.visible("closeSaveStatus") && !ui.visible("closeRetryButton") && !ui.visible("closeOnceButton"));
        QVERIFY(click(w, "closeHideButton"));
        QVERIFY(!w->isVisible() && !ui.bridge.closeModeConfigured());
        ui.shell.exitApp(); QTRY_COMPARE(ui.stopped.count(), 1);
        QCOMPARE(ui.fixture.operations().count("set-close-mode"), 3);
    }
    void cancelReveal() {
        Workbench ui("workbench"); auto *w = ui.window; QVERIFY(w);
        QTRY_VERIFY(w->isExposed() && ui.bridge.preferencesAvailable());
        auto *overlay = w->findChild<ThemeRevealOverlay *>("themeRevealOverlay");
        QVERIFY(overlay);
        overlay->captureAndReveal(10, 10);
        QVERIFY(overlay->isVisible());
        w->resize(800, 600);
        QTRY_VERIFY(!overlay->isVisible());
        overlay->captureAndReveal(10, 10);
        QVERIFY(overlay->isVisible());
        QEvent change(QEvent::DevicePixelRatioChange);
        QCoreApplication::sendEvent(w, &change);
        QVERIFY(!overlay->isVisible());
        overlay->captureAndReveal(10, 10);
        QVERIFY(overlay->isVisible());
        w->hide();
        QVERIFY(!overlay->isVisible());
        ui.shell.exitApp(); QTRY_COMPARE(ui.stopped.count(), 1);
    }
    void firstClose_data() {
        QTest::addColumn<QByteArray>("scenario");
        QTest::addColumn<bool>("hide");
        QTest::addColumn<bool>("remember");
        QTest::newRow("hide-once") << QByteArray("workbench") << true << false;
        QTest::newRow("exit-once") << QByteArray("workbench") << false << false;
        QTest::newRow("hide") << QByteArray("workbench") << true << true;
        QTest::newRow("exit") << QByteArray("workbench") << false << true;
        QTest::newRow("service-hide") << QByteArray("managed") << true << true;
        QTest::newRow("exit-during-request") << QByteArray("slow") << false << true;
    }
    void firstClose() {
        QFETCH(QByteArray, scenario); QFETCH(bool, hide); QFETCH(bool, remember);
        Workbench ui(scenario); auto *w = ui.window; QVERIFY(w);
        QTRY_VERIFY(ui.bridge.preferencesAvailable());
        const auto initialMode = ui.bridge.closeMode();
        auto *button = w->findChild<QQuickItem *>("closeButton");
        QVERIFY(button && !ui.bridge.closeModeConfigured());
        QTest::mouseClick(w, Qt::LeftButton, {}, centerOf(button));
        QTRY_VERIFY(ui.visible("closeConfirmDialog"));
        auto *toggle = w->findChild<QQuickItem *>("closeRememberCheckbox");
        QVERIFY(toggle && toggle->isVisible() && !toggle->property("checked").toBool());
        auto *alert = w->findChild<QObject *>("closeConfirmDialog");
        QCOMPARE(alert->property("title").toString(), "关闭主窗口？");
        QCOMPARE(alert->property("dialogRole").toString(), "alert");
        QVERIFY(alert->property("width").toInt() >= 400 && alert->property("width").toInt() <= 420);
        QCOMPARE(toggle->property("text").toString(), "记住我的选择，下次不再询问");
        auto *exit = w->findChild<QQuickItem *>("closeExitButton");
        auto *cancel = w->findChild<QQuickItem *>("closeCancelButton");
        auto *hideButton = w->findChild<QQuickItem *>("closeHideButton");
        QVERIFY(exit && cancel && hideButton);
        QCOMPARE(exit->property("role").toString(), "secondary");
        QCOMPARE(cancel->property("role").toString(), "secondary");
        QCOMPARE(hideButton->property("role").toString(), "primary");
        QTRY_COMPARE(cancel->x() - exit->x() - exit->width(), 8.);
        QCOMPARE(hideButton->x() - cancel->x() - cancel->width(), 8.);
        if (scenario == "workbench" && hide && !remember) saveFixtureImage(w, "close-prompt.png");
        QVERIFY(click(w, "closeRememberCheckbox") && toggle->property("checked").toBool());
        QVERIFY(click(w, "closeCancelButton"));
        QVERIFY(w->isVisible() && !ui.visible("closeConfirmDialog") && !ui.bridge.closeModeConfigured());
        if (scenario == "slow") ui.bridge.refresh();
        w->close(); // same close event as Alt+F4
        QTRY_VERIFY(ui.visible("closeConfirmDialog"));
        QVERIFY(!toggle->property("checked").toBool());
        if (remember) QVERIFY(click(w, "closeRememberCheckbox"));
        if (hide && !remember) {
            w->findChild<QQuickItem *>("closeExitButton")->forceActiveFocus();
            QTest::keyClick(w, Qt::Key_Return);
        } else {
            QVERIFY(click(w, hide ? "closeHideButton" : "closeExitButton"));
        }
        if (remember) {
            QVERIFY(w->isVisible() && ui.visible("closeSaveStatus") && !toggle->isEnabled());
            QVERIFY(!click(w, "closeHideButton") && !click(w, "closeExitButton") && !click(w, "closeCancelButton"));
            QTRY_VERIFY(!w->isVisible());
            QVERIFY(ui.bridge.closeModeConfigured());
            QCOMPARE(ui.bridge.closeMode(), hide ? "hide" : "exit");
            QVERIFY(ui.fixture.trace().contains(hide ? R"("mode":"hide")" : R"("mode":"exit")"));
        } else {
            QVERIFY(!w->isVisible() && !ui.visible("closeConfirmDialog"));
            QVERIFY(!ui.bridge.closeModeConfigured());
            QCOMPARE(ui.bridge.closeMode(), initialMode);
        }
        if (hide) {
            QVERIFY(ui.shell.trayAvailable());
            w->show(); w->close();
            QCOMPARE(w->isVisible(), !remember);
            QCOMPARE(ui.visible("closeConfirmDialog"), !remember);
            if (!remember) QVERIFY(click(w, "closeCancelButton"));
            QCOMPARE(ui.stopped.count(), 0);
            ui.shell.exitApp();
        }
        QTRY_COMPARE(ui.stopped.count(), 1);
        QCOMPARE(ui.fixture.operations().count("set-close-mode"), remember ? 1 : 0);
        QVERIFY(ui.fixture.trace().endsWith("closed\n"));
    }
    void composedWindow_data() {
        QTest::addColumn<bool>("useTray");
        QTest::newRow("workbench") << false;
        QTest::newRow("tray-actions") << true;
    }
    void composedWindow() {
        QFETCH(bool, useTray);
        Fixture f("ok"); Bridge b; Shell shell(b); QQmlApplicationEngine engine;
        QStringList warnings;
        connect(&engine, &QQmlEngine::warnings, this, [&](const QList<QQmlError> &errors) {
            for (const auto &e : errors) warnings << e.toString();
        });
        engine.setInitialProperties({{"bridge", QVariant::fromValue(&b)}, {"shell", QVariant::fromValue(&shell)}});
        engine.load(QUrl("qrc:/desktop/ui/Main.qml"));
        QVERIFY2(!engine.rootObjects().isEmpty(), qPrintable(warnings.join('\n')));
        auto *window = qobject_cast<QQuickWindow *>(engine.rootObjects()[0]); QVERIFY(window);
        shell.attach(window); QVERIFY(!shell.trayAvailable()); window->show(); // offscreen only
        b.open(f.dir.path()); QTRY_VERIFY(b.available());
        auto *details = window->findChild<QObject *>("detailName"); QVERIFY(details);
        QTRY_COMPARE(window->property("selectedId").toString(), "synthetic-id");
        QTRY_COMPARE(details->property("text").toString(), "合成工作站 <QA-01>");
        QCOMPARE(f.operations().count("start"), 0);
        auto *superScreen = window->findChild<QObject *>("superScreenOnConnect");
        QVERIFY(superScreen && !superScreen->property("checked").toBool());
        QVERIFY(QMetaObject::invokeMethod(superScreen, "click"));
        QTRY_VERIFY(b.devices()[0].toMap()["superScreenOnConnect"].toBool());
        QVERIFY(superScreen->property("checked").toBool());
        auto *clipboard = window->findChild<QObject *>("clipboardSync");
        auto *files = window->findChild<QObject *>("fileTransfer");
        auto *send = window->findChild<QObject *>("sendFiles");
        QVERIFY(clipboard && files && send);
        QVERIFY(clipboard->property("checked").toBool() && files->property("checked").toBool());
        QVERIFY(!send->property("visible").toBool());
        saveFixtureImage(window, "synthetic-ready.png");
        auto *button = window->findChild<QObject *>("deviceAction"); QVERIFY(button);
        QVERIFY(QMetaObject::invokeMethod(button, "clicked")); QTRY_VERIFY(!b.busy() && b.devices()[0].toMap()["phase"] == "connected");
        QVERIFY(QMetaObject::invokeMethod(button, "clicked")); QTRY_VERIFY(!b.busy());
        auto *status = window->findChild<QObject *>("inboundStatus");
        auto *revoke = window->findChild<QObject *>("revokeInbound");
        auto *end = window->findChild<QObject *>("endInbound");
        auto *confirm = window->findChild<QObject *>("confirmDisconnect");
        auto *allow = window->findChild<QObject *>("allowFuture");
        auto *trayStatus = shell.findChild<QAction *>("trayInboundStatus");
        auto *trayRevoke = shell.findChild<QAction *>("trayRevoke");
        auto *trayEnd = shell.findChild<QAction *>("trayDisconnect");
        QVERIFY(status && revoke && end && confirm && allow && trayStatus && trayRevoke && trayEnd);
        QCOMPARE(status->property("text").toString(), "本机屏幕共享中");
        QCOMPARE(trayStatus->text(), status->property("text").toString());
        QVERIFY(!trayStatus->isEnabled());
        QVERIFY(trayStatus->inherits("QWidgetAction"));
        QCOMPARE(trayRevoke->text(), "切换为仅观看");
        QCOMPARE(trayEnd->text(), "停止共享");
        QCOMPARE(trayRevoke->text(), revoke->property("text").toString());
        QCOMPARE(trayEnd->text(), end->property("text").toString());
        QVERIFY(revoke->property("visible").toBool() && revoke->property("enabled").toBool());
        QVERIFY(trayRevoke->isEnabled() && trayEnd->isEnabled());
        b.setControlPolicy("invalid");
        if (useTray) trayRevoke->trigger(); else QVERIFY(QMetaObject::invokeMethod(revoke, "clicked"));
        QVERIFY(b.busy()); b.disconnectSession(); // no concurrent action while revoking
        QTRY_COMPARE(b.controlPolicy(), "read-only"); QVERIFY(b.canDisconnect());
        QVERIFY(!trayRevoke->isEnabled() && !revoke->property("enabled").toBool());
        QCOMPARE(trayStatus->text(), "本机屏幕共享中 · 仅观看");
        emit shell.settingsRequested();
        auto *settings = window->findChild<QObject *>("settingsDialog"); QVERIFY(settings); QTRY_VERIFY(settings->property("visible").toBool());
        QTRY_COMPARE(f.operations().count("get-cache-info"), 1);
        QVERIFY(allow->property("enabled").toBool()); QVERIFY(QMetaObject::invokeMethod(allow, "clicked"));
        QCOMPARE(b.controlPolicy(), "read-only");
        QVERIFY(click(window, "mediaTab"));
        QTRY_COMPARE(f.operations().count("list-audio-outputs"), 1);
        auto *audio = window->findChild<QObject *>("toggleAudioMute");
        QVERIFY(audio && audio->property("enabled").toBool());
        QVERIFY(QMetaObject::invokeMethod(audio, "clicked"));
        QVERIFY(!b.audioMuted() && audio->property("selected").toBool());
        QTRY_VERIFY(!b.busy());
        QVERIFY(click(window, "settingsSaveCloseButton"));
        QTRY_VERIFY(!settings->property("visible").toBool());
        QVERIFY(b.audioMuted());
        QTRY_COMPARE(b.controlPolicy(), "allowed"); QVERIFY(b.canDisconnect());
        QCOMPARE(status->property("text").toString(), "本机屏幕共享中"); // not proof of current input control
        if (useTray) trayEnd->trigger();
        else {
            QVERIFY(QMetaObject::invokeMethod(end, "clicked")); QTRY_VERIFY(confirm->property("visible").toBool());
            QVERIFY(b.canDisconnect()); QVERIFY(QMetaObject::invokeMethod(confirm, "clicked"));
        }
        QTRY_VERIFY(!b.canDisconnect()); QVERIFY(!trayEnd->isEnabled() && !end->property("visible").toBool());
        QCOMPARE(trayStatus->text(), "本机屏幕未共享");
        QCOMPARE(b.devices()[0].toMap()["phase"].toString(), "connected"); // unrelated outbound viewer
        QSignalSpy done(&b, &Bridge::shutdownComplete);
        QCOMPARE(b.closeMode(), "hide"); window->close(); QTRY_COMPARE(done.count(), 1); // unavailable tray overrides hide
        QVERIFY(!window->isVisible()); QCOMPARE(f.operations(), QStringList({"snapshot", "set-super-screen-on-connect", "start", "reveal", "set-control", "get-cache-info", "list-audio-outputs", "set-audio-mute", "set-control", "disconnect", "quit"}));
        QCOMPARE(f.trace().count("\"mode\":\"read-only\""), 1); QCOMPARE(f.trace().count("\"mode\":\"allowed\""), 1);
        QVERIFY2(warnings.isEmpty(), qPrintable(warnings.join('\n')));
    }
    void emptyAndHide() {
        Fixture f("empty"); Bridge b; SyntheticTrayShell shell(b); QQmlApplicationEngine engine;
        engine.setInitialProperties({{"bridge", QVariant::fromValue(&b)}, {"shell", QVariant::fromValue(&shell)}});
        engine.load(QUrl("qrc:/desktop/ui/Main.qml")); QVERIFY(!engine.rootObjects().isEmpty());
        auto *window = qobject_cast<QQuickWindow *>(engine.rootObjects()[0]); QVERIFY(window);
        shell.attach(window); window->show(); b.open(f.dir.path()); QTRY_VERIFY(b.available());
        QVERIFY(b.devices().isEmpty()); QVERIFY(!b.canDisconnect());
        auto *action = window->findChild<QObject *>("deviceAction"); QVERIFY(action); QVERIFY(!action->property("visible").toBool());
        saveFixtureImage(window, "synthetic-empty.png");
        QSignalSpy done(&b, &Bridge::shutdownComplete); window->close(); QVERIFY(!window->isVisible());
        QVERIFY(b.available()); QCOMPARE(done.count(), 0);
        // Simulate Explorer loss, detected on a bridge notification before the tray timer.
        bool reachableAtNotification = false;
        connect(&shell, &Shell::trayChanged, this, [&] { reachableAtNotification = window->isVisible(); });
        shell.reachable = false; b.setCloseMode("exit");
        QVERIFY(reachableAtNotification); QVERIFY(window->isVisible());
        QTRY_COMPARE(b.closeMode(), "exit"); window->close();
        QTRY_COMPARE(done.count(), 1); QCOMPARE(f.operations(), QStringList({"snapshot", "set-close-mode", "quit"}));
    }
    void hideAfterRejectedAction() {
        Fixture f("denied-start"); Bridge b; SyntheticTrayShell shell(b); QQuickWindow window;
        shell.attach(&window); window.show();
        QSignalSpy done(&b, &Bridge::shutdownComplete);
        b.open(f.dir.path()); QTRY_VERIFY(b.available()); QCOMPARE(b.closeMode(), "hide");
        b.startDevice("synthetic-id"); QTRY_COMPARE(b.message(), "not ready");
        QVERIFY(b.controllerAvailable() && !b.devices().isEmpty());
        shell.closeWindow(); QVERIFY(!window.isVisible());
        QTRY_VERIFY(b.available() || done.count()); QCOMPARE(done.count(), 0);
        shell.exitApp(); QTRY_COMPARE(done.count(), 1);
        QCOMPARE(f.trace().count("opened"), 1); QVERIFY(f.trace().endsWith("closed\n"));
    }
    void ordinaryClose() {
        Workbench ui("workbench");
        QVERIFY(ui.window);
        QTRY_VERIFY(ui.bridge.preferencesAvailable());
        QVERIFY(!ui.shell.systemShuttingDown());
        QVERIFY(!ui.window->close());
        QVERIFY(ui.window->isVisible() && ui.visible("closeConfirmDialog"));
        QVERIFY(click(ui.window, "closeCancelButton"));
        ui.bridge.setCloseMode("hide");
        QTRY_VERIFY(ui.bridge.hideOnWindowClose());
        QVERIFY(!ui.window->close());
        QVERIFY(!ui.window->isVisible() && !ui.visible("closeConfirmDialog"));
        QVERIFY(ui.bridge.available() && ui.stopped.isEmpty());
        ui.window->show();
        ui.bridge.setCloseMode("exit");
        QTRY_COMPARE(ui.bridge.closeMode(), "exit");
        QVERIFY(click(ui.window, "closeButton"));
        QTRY_COMPARE(ui.stopped.count(), 1);
        QVERIFY(!ui.shell.systemShuttingDown() && !ui.visible("closeConfirmDialog"));
    }
    void systemShutdown_data() {
        QTest::addColumn<QByteArray>("scenario");
        QTest::newRow("ask") << QByteArray("wait-for-eof");
        QTest::newRow("hide") << QByteArray("empty");
        QTest::newRow("viewer") << QByteArray("viewer");
        QTest::newRow("multi-host") << QByteArray("multi-viewer-") + QUuid::createUuid().toByteArray(QUuid::Id128);
    }
    void systemShutdown() {
        QFETCH(QByteArray, scenario);
        const QString a(64, '1'), b(64, '2');
        Workbench ui(scenario);
        QVERIFY(ui.window);
        QTRY_VERIFY(ui.bridge.preferencesAvailable());
        if (scenario == "viewer") {
            ui.bridge.startDevice("synthetic-id", true);
            QTRY_VERIFY(ui.window->property("viewer").value<QQuickWindow *>());
        } else if (scenario.startsWith("multi-viewer-")) {
            // Two different starts can arrive before the first descriptor.
            // A duplicate start for the same peer must not allocate a third.
            ui.bridge.startDevice(a, true);
            ui.bridge.startDevice(b, true);
            ui.bridge.startDevice(a, true);
            QTRY_VERIFY(ui.viewerWindow(a) && ui.viewerWindow(b) && !ui.bridge.busy());
            QCOMPARE(ui.bridge.viewerSessions().size(), 2);
            QCOMPARE(ui.fixture.requests("start").size(), 2);
        }
        QSignalSpy changed(&ui.shell, &Shell::systemShuttingDownChanged);
        QSignalSpy closing(&ui.shell, &Shell::shuttingDown);
        QVERIFY(ui.window->handle());
        ui.shell.exitForSystemShutdown();
        QVERIFY(ui.shell.systemShuttingDown());
        QVERIFY(!ui.window->isVisible() && !ui.window->handle());
        QVERIFY(!ui.visible("closeConfirmDialog"));
        QVERIFY(!ui.window->property("viewer").value<QQuickWindow *>());
        QVERIFY(!ui.viewerWindow(a) && !ui.viewerWindow(b));
        QCOMPARE(ui.stopped.count(), 1); // Must finish before returning, without a QTRY event loop.
        QVERIFY(ui.fixture.trace().endsWith("closed\n"));
        ui.shell.exitForSystemShutdown();
        ui.shell.cleanupTray();
        QCOMPARE(changed.count(), 1);
        QCOMPARE(closing.count(), 1);
        QCOMPARE(ui.fixture.operations().count("quit"), 1);
    }
    void waitForShutdown() {
        Fixture f("wait-for-eof");
        Bridge b;
        QSignalSpy done(&b, &Bridge::shutdownComplete);
        b.open(f.dir.path());
        QTRY_VERIFY(b.available());
        QVERIFY(b.waitForShutdown());
        QVERIFY(b.waitForShutdown());
        QCOMPARE(done.count(), 1);
        QCOMPARE(f.operations(), QStringList({"snapshot", "quit"}));
        QVERIFY(f.trace().endsWith("eof\nclosed\n"));

        Fixture slow("slow");
        Bridge saving;
        saving.open(slow.dir.path());
        QTRY_VERIFY(saving.available());
        saving.refresh();
        saving.setCloseMode("hide");
        QVERIFY(saving.waitForShutdown());
        QVERIFY(saving.waitForShutdown());
        QCOMPARE(slow.operations(), QStringList({"snapshot", "refresh", "set-close-mode"}));
        QVERIFY(slow.trace().endsWith("closed\n"));

        Fixture hung("hang");
        Bridge stuck;
        QSignalSpy reaped(&stuck, &Bridge::shutdownComplete);
        stuck.open(hung.dir.path());
        QTRY_COMPARE(hung.operations().size(), 1);
        QVERIFY(!stuck.waitForShutdown(1));
        QVERIFY(!stuck.waitForShutdown());
        QCOMPARE(reaped.count(), 1); // The child must be gone before WM_ENDSESSION returns.
        QVERIFY(!hung.trace().contains("closed"));
    }
    void stableShutdownVerdict() {
        for (bool waitAfterExit : {true, false}) {
            Fixture f("nonzero-exit");
            Bridge b;
            QSignalSpy done(&b, &Bridge::shutdownComplete);
            bool observedClean = true;
            connect(&b, &Bridge::shutdownComplete, &b, [&] { observedClean = b.waitForShutdown(0); });
            b.open(f.dir.path());
            QTRY_VERIFY(b.available());
            if (waitAfterExit) {
                b.shutdown();
                QTRY_COMPARE(done.count(), 1);
            }
            QVERIFY(!b.waitForShutdown());
            QVERIFY(!observedClean);
            const auto reason = b.message();
            QVERIFY(reason.contains("23"));
            QVERIFY(!b.waitForShutdown());
            QCOMPARE(b.message(), reason);
            QCOMPARE(done.count(), 1);
            QCOMPARE(f.operations(), QStringList({"snapshot", "quit"}));
            QVERIFY(f.trace().endsWith("closed\n"));
        }

        Fixture crash("crash");
        Bridge crashed;
        QSignalSpy exited(&crashed, &Bridge::shutdownComplete);
        crashed.open(crash.dir.path());
        QTRY_VERIFY(crashed.available());
        crashed.refresh();
        QTRY_VERIFY(!crashed.available());
        const auto reason = crashed.message();
        QVERIFY(reason.contains("已退出"));
        QVERIFY(!crashed.waitForShutdown());
        QVERIFY(!crashed.waitForShutdown());
        QCOMPARE(crashed.message(), reason);
        QCOMPARE(exited.count(), 1);

        Bridge missing;
        QSignalSpy failed(&missing, &Bridge::shutdownComplete);
        // Exceed the CreateProcess command line limit without moving the shared fixture.
        missing.open(crash.dir.filePath(QString(32768, 'x')));
        QTRY_VERIFY(missing.message().contains("无法启动"));
        const auto launchError = missing.message();
        QVERIFY(!missing.waitForShutdown());
        QVERIFY(!missing.waitForShutdown());
        QCOMPARE(missing.message(), launchError);
        QCOMPARE(failed.count(), 1);

        Bridge unused;
        QSignalSpy noop(&unused, &Bridge::shutdownComplete);
        QVERIFY(unused.waitForShutdown());
        QVERIFY(unused.waitForShutdown());
        QCOMPARE(noop.count(), 1);
    }
    void restartManager() {
        Fixture f("wait-for-eof");
        Bridge b;
        SyntheticTrayShell shell(b);
        RestartManagerFilter filter(shell);
        qApp->installNativeEventFilter(&filter);
        QQuickWindow hidden;
        shell.attach(&hidden, false);
        const auto hwnd = reinterpret_cast<HWND>(hidden.winId());
        QVERIFY(hwnd && !hidden.isVisible());
        b.open(f.dir.path());
        QTRY_VERIFY(b.available());
        auto verifyVeto = [&] {
            QCOMPARE(SendMessageW(hwnd, WM_QUERYENDSESSION, 0, ENDSESSION_CLOSEAPP), FALSE);
            QCOMPARE(SendMessageW(hwnd, WM_ENDSESSION, TRUE, ENDSESSION_CLOSEAPP), 0);
            QVERIFY(!shell.systemShuttingDown() && b.available());
        };
        QVERIFY(b.canDisconnect());
        verifyVeto();
        b.disconnectSession();
        QTRY_VERIFY(!b.canDisconnect());
        QCOMPARE(SendMessageW(hwnd, WM_QUERYENDSESSION, 0, ENDSESSION_CLOSEAPP), TRUE);
        QSignalSpy started(&b, &Bridge::viewerSessionStarted);
        b.startDevice("synthetic-id");
        QTRY_COMPARE(started.size(), 1);
        QVERIFY(!b.canDisconnect());
        verifyVeto();
        b.stopViewer();
        QTRY_VERIFY(!shell.hasActiveSession());
        QCOMPARE(SendMessageW(hwnd, WM_QUERYENDSESSION, 0, ENDSESSION_CLOSEAPP), TRUE);
        QVERIFY(!shell.systemShuttingDown() && b.available());
        QCOMPARE(SendMessageW(hwnd, WM_ENDSESSION, FALSE, ENDSESSION_CLOSEAPP), 0);
        QVERIFY(!shell.systemShuttingDown() && b.available());
        QCOMPARE(SendMessageW(hwnd, WM_QUERYENDSESSION, 0, ENDSESSION_CLOSEAPP), TRUE);
        QCOMPARE(SendMessageW(hwnd, WM_ENDSESSION, TRUE, ENDSESSION_CLOSEAPP), 0);
        QVERIFY(shell.systemShuttingDown());
        QVERIFY(f.trace().endsWith("eof\nclosed\n"));
    }
    void nativeMarker_data() {
        QTest::addColumn<QByteArray>("scenario");
        for (const char *s : {"ok", "service-controller", "legacy", "crash", "policy-loss", "denied-start", "denied-reveal", "denied-setting"}) QTest::newRow(s) << QByteArray(s);
    }
    void nativeMarker() {
        // A real, never-shown main HWND; no notification icon, Explorer interaction or live backend.
        QCOMPARE(QGuiApplication::platformName(), "windows");
        QFETCH(QByteArray, scenario);
        Fixture f(scenario); Bridge b; SyntheticTrayShell shell(b); QQmlApplicationEngine engine;
        engine.setInitialProperties({{"bridge", QVariant::fromValue(&b)}, {"shell", QVariant::fromValue(&shell)}});
        engine.load(QUrl("qrc:/desktop/ui/Main.qml")); QVERIFY(!engine.rootObjects().isEmpty());
        auto *w = qobject_cast<QQuickWindow *>(engine.rootObjects()[0]); QVERIFY(w);
        shell.attach(w, false); w->create(); QVERIFY(!w->isVisible());
        auto prop = [&] { return GetPropW(reinterpret_cast<HWND>(w->winId()), L"LandRemote.HostControls.v1"); };
        const auto marked = reinterpret_cast<HANDLE>(1);
        QVERIFY(!prop()); QSignalSpy done(&b, &Bridge::shutdownComplete);
        b.open(f.dir.path(), w->winId()); QTRY_VERIFY(b.available());
        QVERIFY(f.trace().contains("host-window:" + QByteArray::number(w->winId()) + '\n'));
        QCOMPARE(prop(), (scenario == "legacy" || scenario == "service-controller") ? nullptr : marked);
        QVERIFY(b.hostClipboardAllowed()); // Also the default for a legacy snapshot.
        if (scenario == "ok") {
            const auto hwnd = reinterpret_cast<HWND>(w->winId());
            constexpr auto styles = WS_THICKFRAME | WS_CAPTION | WS_MAXIMIZEBOX | WS_MINIMIZEBOX;
            QCOMPARE(GetWindowLongW(hwnd, GWL_STYLE) & styles, styles);
            auto hit = [hwnd, w](int x, int y) {
                POINT point{qRound(x * w->devicePixelRatio()), qRound(y * w->devicePixelRatio())};
                ClientToScreen(hwnd, &point);
                return SendMessageW(hwnd, WM_NCHITTEST, 0, MAKELPARAM(point.x, point.y));
            };
            nativeResizeCursors(w);
            QCOMPARE(hit(1, 1), HTTOPLEFT);
            QCOMPARE(hit(w->width() / 2, 2), HTTOP);
            QCOMPARE(hit(2, 100), HTLEFT);
            QCOMPARE(hit(w->width() - 2, w->height() - 2), HTBOTTOMRIGHT);
            QCOMPARE(hit(140, 22), HTCAPTION);
            QCOMPARE(hit(140, 39), HTCAPTION);
            QCOMPARE(hit(140, 40), HTCLIENT);
            QCOMPARE(hit(140, 70), HTCLIENT);
            for (const auto *name : {"refreshDevices", "themeToggleButton", "openSettings", "minimizeButton", "maximizeButton", "closeButton"}) {
                auto *button = w->findChild<QQuickItem *>(name);
                QVERIFY(button);
                const auto pos = centerOf(button);
                QCOMPARE(hit(pos.x(), pos.y()), QByteArray(name) == "maximizeButton" ? HTMAXBUTTON : HTCLIENT);
            }
            shell.reachable = false; b.refresh(); QTRY_VERIFY(!b.busy()); QVERIFY(!prop());
            shell.reachable = true; b.refresh(); QTRY_VERIFY(!b.busy()); QCOMPARE(prop(), marked);
            w->destroy(); w->create(); QCOMPARE(prop(), marked); // not tied to a stale HWND
        } else if (scenario.startsWith("denied-")) {
            if (scenario == "denied-reveal") { b.startDevice("synthetic-id"); QTRY_VERIFY(!b.busy()); }
            bool lostMarker = false;
            auto observe = connect(&b, &Bridge::changed, this, [&] { lostMarker |= prop() != marked; });
            if (scenario == "denied-start") b.startDevice("synthetic-id");
            else if (scenario == "denied-reveal") b.revealDevice("synthetic-id");
            else b.setCloseMode("exit");
            QTRY_VERIFY(!b.busy()); QVERIFY(b.controllerAvailable() && !b.devices().isEmpty()); QVERIFY(b.canRevokeControl());
            QCOMPARE(b.inboundStatus(), "本机屏幕共享中"); QCOMPARE(prop(), marked);
            if (scenario == "denied-setting") {
                b.disconnectSession(); QTRY_VERIFY(!b.canDisconnect());
                QCOMPARE(f.operations().count("disconnect"), 1);
            } else {
                b.setControlPolicy("read-only"); QTRY_COMPARE(b.controlPolicy(), "read-only");
                QVERIFY(b.canDisconnect()); QCOMPARE(f.operations().count("set-control"), 1);
            }
            disconnect(observe); QVERIFY(!lostMarker);
        } else if (scenario == "policy-loss") {
            b.refresh(); QTRY_COMPARE(b.controlPolicy(), "unavailable"); QVERIFY(!prop());
        } else if (scenario == "crash") {
            b.refresh(); QTRY_VERIFY(!b.available()); QVERIFY(!prop());
        }
        shell.exitApp(); QVERIFY(!prop()); QTRY_COMPARE(done.count(), 1);
    }
    void frontEndEof() {
        Fixture f("ok"); QTemporaryDir bin(QDir::current().filePath("shell package XXXXXX"));
        QVERIFY(bin.isValid());
        const auto exe = bin.filePath("landremote-qt.exe");
        QVERIFY(QFile::copy(qEnvironmentVariable("SYNTHETIC_SHELL_UNDER_TEST"), exe));
        QVERIFY(QFile::copy(QCoreApplication::applicationDirPath() + "/landremote.exe", bin.filePath("landremote.exe")));
        QProcess gui; gui.setWorkingDirectory(f.dir.path()); // neither PATH nor cwd supplies the backend
        const QStringList args{"--state-dir", f.dir.path(), "--instance-key", QUuid::createUuid().toString()};
        gui.start(exe, args);
        QVERIFY(gui.waitForStarted());
        QTRY_VERIFY(f.trace().contains("opened"));
        QProcess secondary;
        secondary.start(exe, args);
        QVERIFY(secondary.waitForFinished(6500));
        QCOMPARE(secondary.exitStatus(), QProcess::NormalExit);
        QCOMPARE(secondary.exitCode(), 0);
        QTRY_COMPARE(f.operations().count("snapshot"), 2);
        gui.kill(); QVERIFY(gui.waitForFinished()); // only this newly-created offscreen synthetic shell
        const auto diagnostics = gui.readAllStandardError() + secondary.readAllStandardError();
        QVERIFY(!diagnostics.contains("qrc:/desktop/") && !diagnostics.contains("QQml") && !diagnostics.contains("QML "));
        QTRY_VERIFY(f.trace().endsWith("closed\n"));
        QCOMPARE(f.operations(), QStringList({"snapshot", "snapshot"})); QCOMPARE(f.trace().count("opened"), 1);
    }
    void shutdownInFlight() {
        Fixture f("slow"); Bridge b; QSignalSpy done(&b, &Bridge::shutdownComplete);
        b.open(f.dir.path()); QTRY_VERIFY(b.available()); b.refresh(); b.shutdown(); b.refresh();
        QTRY_COMPARE(done.count(), 1); QCOMPARE(f.operations(), QStringList({"snapshot", "refresh"}));
        QVERIFY(f.trace().endsWith("closed\n")); // EOF, not a concurrent quit
    }
    void stuckChild() {
        QCOMPARE(Bridge::shutdownGraceMs, 30000);
        Fixture recovering("hang"); Bridge host;
        QSignalSpy stopped(&host, &Bridge::shutdownComplete);
        host.open(recovering.dir.path());
        QTRY_COMPARE(recovering.operations().size(), 1);
        host.shutdown();
        // A topology restore can take more than six seconds. The real
        // deadline must leave the child alive throughout that interval.
        QVERIFY(!stopped.wait(6500));
        QVERIFY(stopped.isEmpty());
        QVERIFY(!host.waitForShutdown(1));
        QCOMPARE(stopped.count(), 1);

        Fixture f("hang"); Bridge b(nullptr, 5000, 500); QSignalSpy done(&b, &Bridge::shutdownComplete);
        b.open(f.dir.path()); QTRY_COMPARE(f.operations().size(), 1); b.shutdown();
        QTRY_COMPARE_WITH_TIMEOUT(done.count(), 1, 6500); QVERIFY(!f.trace().contains("closed"));
        QVERIFY(!b.waitForShutdown());
        QCOMPARE(done.count(), 1);
    }
    void diagnosticSettings_data() {
        QTest::addColumn<QByteArray>("scenario");
        QTest::newRow("light") << QByteArray("diag-light");
        QTest::newRow("dark") << QByteArray("diag-dark");
    }
    void diagnosticSettings() {
        QFETCH(QByteArray, scenario);
        Workbench ui(scenario);
        auto *w = ui.window;
        QVERIFY(w);
        auto &b = ui.bridge;
        auto item = [w](const char *name) { return w->findChild<QQuickItem *>(name); };
        QTRY_VERIFY(b.preferencesAvailable());
        QVERIFY(click(w, "openSettings"));
        QVERIFY(click(w, "diagTab"));
        QTRY_VERIFY(!b.busy() && !b.diagConfig().isEmpty());
        QVERIFY(!QJsonDocument::fromVariant(b.diagConfig()).toJson().contains("unexpected-secret"));
        QCOMPARE(settingsPrimaries(w), QStringList{"diagExport"});
        QVERIFY(!item("diagUpload")->isEnabled());
        QVERIFY(!item("settingsSaveButton")->isEnabled());
        QVERIFY(click(w, "diagExport"));
        QTRY_VERIFY(!b.busy() && !b.diagState()["lastExportPath"].toString().isEmpty());
        QCOMPARE(b.diagState()["sizeBytes"].toInt(), 1536);
        b.revealDiagFile("C:/arbitrary.zip");
        QVERIFY(click(w, "diagReveal"));
        QTRY_VERIFY(!b.busy());
        QCOMPARE(ui.fixture.operations().count("reveal-path"), 1);
        auto *url = item("diagUrl");
        auto *token = item("diagToken");
        QVERIFY(url && token && token->property("echoMode").toInt() == 2);
        QVERIFY(url->setProperty("text", "http://remote.invalid"));
        QVERIFY(!item("settingsSaveButton")->isEnabled());
        QVERIFY(click(w, "generalTab"));
        QVERIFY(ui.visible("diagTabError") && ui.visible("settingsValidationBanner"));
        QVERIFY(!item("settingsSaveCloseButton")->isEnabled());
        QVERIFY(click(w, "settingsFixButton"));
        QTRY_VERIFY(url->isVisible() && url->hasActiveFocus());
        QVERIFY(url->setProperty("text", "https://logs.example.com#fragment"));
        QVERIFY(!item("settingsSaveButton")->isEnabled());
        QVERIFY(url->setProperty("text", "http://localhost:8080?channel=desktop"));
        QVERIFY(item("settingsSaveButton")->isEnabled());
        QVERIFY(url->setProperty("text", "https://logs.example.com/upload"));
        QVERIFY(!ui.visible("diagTabError") && !ui.visible("settingsValidationBanner"));
        QVERIFY(token->setProperty("text", "write-only-fixture"));
        QVERIFY(!item("diagUpload")->isEnabled());
        QCOMPARE(settingsPrimaries(w), QStringList{"settingsSaveCloseButton"});
        QVERIFY(click(w, "settingsSaveButton"));
        QTRY_VERIFY(!b.busy() && b.diagConfig()["hasToken"].toBool());
        QVERIFY(ui.visible("settingsDialog") && !item("settingsSaveButton")->isEnabled());
        QVERIFY(token->property("text").toString().isEmpty());
        QCOMPARE(settingsPrimaries(w), QStringList{"diagUpload"});
        QCOMPARE(item("diagUpload")->property("text").toString(), "上传诊断包");
        QVERIFY(item("diagUploadTarget")->property("text").toString().contains("logs.example.com"));
        QVERIFY(!ui.fixture.operations().contains("upload-diag"));
        QVERIFY(click(w, "diagUpload"));
        QTRY_VERIFY(ui.visible("diagUploadConfirmDialog"));
        saveFixtureImage(w, scenario + "-confirm.png");
        QVERIFY(click(w, "diagUploadCancelButton"));
        QVERIFY(!ui.fixture.operations().contains("upload-diag"));
        QVERIFY(click(w, "diagUpload") && click(w, "diagUploadConfirmButton"));
        QTRY_VERIFY(!b.busy() && b.diagState()["busy"].toBool());
        QVERIFY(!item("diagUpload")->isEnabled());
        QTRY_COMPARE(b.diagState()["lastUploadRef"].toString(), "LR-3018");
        QVERIFY(item("diagCopy")->isVisible());
        saveFixtureImage(w, scenario + ".png");
        w->resize(540, 580);
        saveFixtureImage(w, scenario + "-compact.png");
        auto *selector = item("settingsPageSelector");
        QTRY_VERIFY(selector && selector->isVisible() && !ui.visible("diagTab"));
        QCOMPARE(choiceLabels(selector), QStringList({"常规与权限", "媒体与交互", "检查更新", "网络与信令", "诊断日志"}));
        QCOMPARE(selector->property("displayText").toString(), "诊断日志");
        QCOMPARE(selector->property("currentIndex").toInt(), 4);
        QVERIFY(click(w, "diagClear"));
        QVERIFY(click(w, "settingsDoneButton"));
        QVERIFY(click(w, "openSettings"));
        QVERIFY(chooseOption(selector, "诊断日志"));
        QTRY_VERIFY(!b.busy() && b.diagConfig()["hasToken"].toBool());
        QVERIFY(!item("settingsSaveButton")->isEnabled());
        QVERIFY(click(w, "diagClear"));
        QVERIFY(click(w, "settingsSaveCloseButton"));
        QTRY_VERIFY(!ui.visible("settingsDialog") && !b.diagConfig()["hasToken"].toBool());
        QVERIFY(click(w, "openSettings"));
        QVERIFY(chooseOption(selector, "诊断日志"));
        QTRY_VERIFY(!b.busy());
        QVERIFY(click(w, "diagUpload"));
        QVERIFY(!ui.visible("diagUploadConfirmDialog"));
        QTRY_VERIFY(item("diagFeedback")->property("text").toString().contains("401"));
        QCOMPARE(ui.fixture.operations().count("set-diag-config"), 2);
        QVERIFY(url->setProperty("text", "https://second.example.com:8443/upload"));
        QVERIFY(click(w, "settingsSaveButton"));
        QTRY_VERIFY(!b.busy() && item("diagUpload")->isEnabled());
        QVERIFY(item("diagUploadTarget")->property("text").toString().contains("second.example.com:8443"));
        QVERIFY(click(w, "diagUpload"));
        QTRY_VERIFY(ui.visible("diagUploadConfirmDialog"));
        QTest::keyClick(w, Qt::Key_Escape);
        QTRY_VERIFY(!ui.visible("diagUploadConfirmDialog") && ui.visible("settingsDialog"));
        QCOMPARE(ui.fixture.operations().count("upload-diag"), 2);
        QVERIFY(!ui.fixture.trace().contains("write-only-fixture"));
        b.shutdown();
        QTRY_COMPARE(ui.stopped.count(), 1);
    }
    static bool iceFieldsInView(QQuickWindow *window) {
        auto *pane = window->findChild<QQuickItem *>("signalPane");
        if (!pane) return false;
        for (auto name : {"signalIceToggle", "signalStunUrls", "signalTurnUrls", "signalTurnUser", "signalTurnPassword"}) {
            auto *field = window->findChild<QQuickItem *>(name);
            if (!field || !field->isVisible() || field->boundingRect().isEmpty()
                || !pane->boundingRect().contains(field->mapRectToItem(pane, field->boundingRect()))) return false;
        }
        return true;
    }
    void signalICE_data() {
        QTest::addColumn<bool>("dark");
        QTest::newRow("light") << false;
        QTest::newRow("dark-narrow") << true;
    }
    void signalICE() {
        QFETCH(bool, dark);
        Workbench ui(dark ? "dark" : "workbench");
        auto *w = ui.window;
        QVERIFY(w);
        auto &b = ui.bridge;
        QTRY_VERIFY(b.preferencesAvailable());
        auto item = [w](const char *name) { return w->findChild<QQuickItem *>(name); };
        auto edit = [item](const char *name, const QString &value) {
            auto *field = item(name);
            return field && field->isVisible() && field->isEnabled() && field->setProperty("text", value)
                && QMetaObject::invokeMethod(field, "textEdited");
        };
        auto servers = [&] { return b.signalConfig()["profiles"].toList().first().toMap()["ice_servers"].toList(); };
        QVERIFY(click(w, "openSettings"));
        QVERIFY(click(w, "signalTab"));
        QTRY_VERIFY(!b.busy() && item("signalPane")->property("editable").toBool());
        if (dark) w->resize(540, 580);
        QVERIFY(!item("signalTurnPassword")->isVisible());
        QVERIFY(click(w, "signalIceToggle"));
        QTRY_VERIFY(iceFieldsInView(w));
        QVERIFY(edit("signalStunUrls", "stun:one.test, stun:two.test:3478"));
        QVERIFY(edit("signalTurnUrls", "turns:relay.test:443?transport=tcp"));
        QVERIFY(edit("signalTurnUser", "fixture"));
        auto *secret = item("signalTurnPassword");
        QCOMPARE(secret->property("passwordMaskDelay").toInt(), 0);
        QVERIFY(edit("signalTurnPassword", "turn-fixture-secret"));
        QVERIFY(secret->property("displayText").toString() != "turn-fixture-secret");
        QVERIFY(edit("signalTurnUser", "fixture2"));
        QVERIFY(secret->property("text").toString().isEmpty());
        QVERIFY(edit("signalTurnPassword", "turn-fixture-secret"));
        saveFixtureImage(w, dark ? "signal-ice-dark.png" : "signal-ice.png");
        QVERIFY(click(w, "settingsSaveButton"));
        QTRY_VERIFY(!b.busy() && !item("signalPane")->property("dirty").toBool());
        QCOMPARE(servers().size(), 2);
        QCOMPARE(servers()[0].toMap()["urls"].toList().size(), 2);
        QCOMPARE(servers()[1].toMap()["username"].toString(), "fixture2");
        QVERIFY(servers()[1].toMap()["hasCredential"].toBool());
        QVERIFY(secret->property("text").toString().isEmpty());
        QVERIFY(secret->property("placeholderText").toString().contains("已保存"));
        const auto snapshot = QJsonDocument::fromVariant(b.signalConfig()).toJson();
        QVERIFY(!snapshot.contains("turn-fixture-secret") && !snapshot.contains("unexpected-secret"));
        QVERIFY(!ui.fixture.trace().contains("turn-fixture-secret"));
        QVERIFY(click(w, "signalExport"));
        QTRY_VERIFY(!b.busy() && item("signalBundleText")->isVisible());
        const auto text = item("signalBundleText")->property("text").toString();
        QVERIFY(text.contains("turns:relay.test") && !text.contains("hasCredential")
            && !text.contains("unexpected-secret") && !text.contains("turn-fixture-secret"));
        QVERIFY(click(w, "signalBundleClose"));
        QVERIFY(click(w, "signalTurnClear"));
        QVERIFY(click(w, "settingsSaveButton"));
        QTRY_VERIFY(!b.busy() && !item("signalPane")->property("dirty").toBool());
        QCOMPARE(servers().size(), 2);
        QVERIFY(!servers()[1].toMap()["hasCredential"].toBool());
        QVERIFY(edit("signalStunUrls", ""));
        QVERIFY(edit("signalTurnUrls", ""));
        QVERIFY(click(w, "settingsSaveButton"));
        QTRY_VERIFY(!b.busy() && servers().isEmpty());
        ui.shell.exitApp();
        QTRY_COMPARE(ui.stopped.count(), 1);
    }
    void hostGroupWorkspace() {
        for (const auto scenario : {"host-group", "b2-host-group", "group-create"}) {
            Workbench ui(scenario);
            auto *w = ui.window;
            auto &b = ui.bridge;
            QVERIFY(w);
            w->resize(960, 640);
            QTRY_VERIFY(b.available());
            auto activate = [&](const QString &name) {
                auto *item = visibleItem(w->contentItem(), [&](QQuickItem *i) { return i->objectName() == name; });
                return item && item->isEnabled() && QMetaObject::invokeMethod(item, "click");
            };
            QVERIFY(!b.groupState().contains("secretKey"));
            QVERIFY(click(w, "openHostGroup"));
            QTRY_VERIFY(ui.visible("hostGroupWorkspace"));
            if (QByteArray(scenario) == "group-create") {
                QSignalSpy vault(&b, &Bridge::groupVaultCreated);
                QVERIFY(click(w, "createDeviceGroup"));
                QTRY_VERIFY(ui.visible("groupNameInput"));
                auto enter = [&](const char *field, const QString &text) {
                    auto *control = w->findChild<QQuickItem *>(field);
                    return control && control->setProperty("text", text);
                };
                QVERIFY(enter("groupNameInput", "我的设备"));
                QVERIFY(enter("groupPassphraseInput", "test-recovery"));
                QVERIFY(enter("groupPassphraseConfirm", "different"));
                QVERIFY(!click(w, "submitGroupEdit"));
                QVERIFY(enter("groupPassphraseConfirm", "test-recovery"));
                QVERIFY(click(w, "submitGroupEdit"));
                QTRY_COMPARE(vault.count(), 1);
                QCOMPARE(vault.first().at(0).toString(), QString(32, 'f'));
                QVERIFY(vault.first().at(1).toString().contains("encrypted"));
                QTRY_VERIFY(ui.visible("groupBackupDialog"));
                QVERIFY(!b.groupState().contains("secretKey") && !b.groupState().contains("vaultJson"));
                QVERIFY(!ui.fixture.trace().contains("test-recovery"));
                QVERIFY(click(w, "acknowledgeGroupBackup"));
                QTRY_VERIFY(ui.visible("addGroupMember"));
                QVERIFY(click(w, "addGroupMember"));
                QTRY_VERIFY(ui.visible("groupIdentityInput"));
                saveFixtureImage(w, "group-add.png");
            } else {
                QTRY_COMPARE(b.activeInbound().value("name").toString(), "办公室电脑");
                QCOMPARE(w->findChild<QObject *>("inboundStatus")->property("text").toString(),
                         b.managedMode() ? QStringLiteral("办公室电脑 正在观看本机屏幕") : QStringLiteral("正在被 办公室电脑 控制"));
                QVERIFY(ui.visible("activeController"));
                if (b.managedMode()) {
                    QTRY_VERIFY(ui.visible("groupManagedNotice"));
                    QVERIFY(!ui.visible("createDeviceGroup") && !ui.visible("addGroupMember"));
                    QVERIFY(click(w, "blockActiveController"));
                    QTRY_COMPARE(ui.fixture.requests("host-block-controller").size(), 1);
                    QTRY_VERIFY(b.activeInbound().isEmpty());
                } else {
                    QCOMPARE(b.controllers().size(), 2);
                    saveFixtureImage(w, "group-active.png");
                    w->resize(540, 560);
                    saveFixtureImage(w, "group-narrow.png");
                    QVERIFY(activate("revokeInboundOnly0"));
                    QTRY_COMPARE(b.controllers().size(), 1);
                    QCOMPARE(ui.fixture.requests("unpair-device").first().value("direction").toString(), "inbound");
                    QVERIFY(!b.canDisconnect() && b.activeInbound().isEmpty());
                    QCOMPARE(b.devices().size(), 1);
                    QTRY_VERIFY(!b.busy());
                    QVERIFY(activate("toggleControllerBlock0"));
                    QTRY_VERIFY(b.controllers().first().toMap().value("denied").toBool());
                    QCOMPARE(ui.fixture.requests("host-block-controller").size(), 1);
                    QVERIFY(activate("toggleControllerBlock0"));
                    QTRY_VERIFY(!b.controllers().first().toMap().value("denied").toBool());
                    QCOMPARE(ui.fixture.requests("host-unblock-controller").size(), 1);
                    QVERIFY(activate("removeController0"));
                    QTRY_VERIFY(ui.visible("confirmControllerRemoval"));
                    QVERIFY(ui.fixture.requests("group-remove-member").isEmpty());
                    QVERIFY(click(w, "confirmControllerRemovalButton"));
                    QTRY_COMPARE(ui.fixture.requests("group-remove-member").size(), 1);
                    QTRY_VERIFY(!b.busy());
                    b.setThemeMode("dark");
                    QTRY_COMPARE(b.themeMode(), "dark");
                    w->resize(1000, 840);
                    saveFixtureImage(w, "group-dark.png");
                }
            }
            b.shutdown();
            QTRY_COMPARE(ui.stopped.count(), 1);
        }
    }
    void bidirectionalPairing() {
        for (const bool direct : {false, true}) {
            Workbench ui("workbench");
            auto *w = ui.window;
            QVERIFY(w);
            QTRY_VERIFY(ui.bridge.available());
            QVERIFY(click(w, "addDeviceButton"));
            QTRY_VERIFY(ui.visible("pairRoleBoth"));
            QVERIFY(click(w, "pairRoleBoth"));
            if (direct) {
                QVERIFY(click(w, "pairTransportDirect"));
                QVERIFY(click(w, "pairBothGenerate"));
                QVERIFY(ui.visible("pairListenPortField"));
            } else {
                QVERIFY(ui.visible("pairCodeField"));
                QVERIFY(w->findChild<QObject *>("pairCodeField")->setProperty("text", "ABCDEFGHJKLMNPQR"));
            }
            saveFixtureImage(w, direct ? "pair-both-host.png" : "pair-both-controller.png");
            QVERIFY(click(w, "pairStartButton"));
            QTRY_COMPARE(ui.bridge.pairState().value("role").toString(), "both");
            QTRY_VERIFY(ui.visible(direct ? "pairGeneratedCode" : "pairSasText"));
            QVERIFY(!ui.fixture.trace().contains("ABCDEFGHJKLMNPQR"));
            ui.bridge.shutdown();
            QTRY_COMPARE(ui.stopped.count(), 1);
        }
    }
    void pairWizard() {
        {
            Workbench ui("bad-pair");
            QVERIFY(ui.window);
            QTRY_VERIFY(ui.bridge.message().contains("协议不兼容"));
            QVERIFY(ui.bridge.pairState().isEmpty());
        }
        {
            Workbench ui("unconfigured");
            QVERIFY(ui.window);
            QTRY_VERIFY(ui.visible("managedPairButton"));
            QVERIFY(click(ui.window, "managedPairButton"));
            QTRY_VERIFY(ui.visible("pairDirectAddrField"));
            QVERIFY(!ui.window->findChild<QQuickItem *>("pairTransportServer")->isEnabled());
            QVERIFY(ui.visible("pairConfigureSignalButton"));
            saveFixtureImage(ui.window, "pair-managed.png");
            ui.bridge.shutdown();
            QTRY_COMPARE(ui.stopped.count(), 1);
        }
        for (const auto scenario : {"empty", "dark"}) {
            Workbench ui(scenario);
            auto *w = ui.window;
            QVERIFY(w);
            QTRY_VERIFY(ui.bridge.available());
            const bool empty = ui.bridge.devices().isEmpty();
            const QString prefix = empty ? "pair-light-" : "pair-dark-";
            if (!empty) w->resize(540, 500);
            saveFixtureImage(w, prefix + "workspace.png");
            QVERIFY(click(w, empty ? "emptyPairButton" : "addDeviceButton"));
            QTRY_VERIFY(ui.visible("pairDeviceDialog"));
            QCOMPARE(ui.visible("pairDirectAddrField"), empty);
            if (!empty) {
                QVERIFY(click(w, "pairTransportDirect"));
                QVERIFY(click(w, "pairTransportServer"));
                QVERIFY(!ui.visible("pairDirectAddrField"));
                QVERIFY(click(w, "pairTransportDirect"));
            }
            auto *code = w->findChild<QQuickItem *>("pairCodeField");
            auto *addr = w->findChild<QQuickItem *>("pairDirectAddrField");
            QVERIFY(code && addr && code->isVisible() && addr->isVisible());
            QVERIFY(!ui.visible("pairListenPortField"));
            QTRY_VERIFY(code->mapToScene({}).y() < addr->mapToScene({}).y());
            saveFixtureImage(w, prefix + "idle.png");
            QVERIFY(click(w, "pairRoleHost"));
            QVERIFY(ui.visible("pairListenPortField"));
            auto *port = w->findChild<QQuickItem *>("pairListenPortField");
            QVERIFY(port && port->setProperty("text", "65536"));
            QVERIFY(ui.visible("pairPortError") && !click(w, "pairStartButton"));
            port->setProperty("text", "19443");
            QTest::mouseClick(w, Qt::LeftButton, {}, QPoint(5, 80));
            QVERIFY(ui.visible("pairDeviceDialog"));
            QVERIFY(click(w, "pairStartButton"));
            QTRY_VERIFY(ui.visible("pairCopyCodeButton"));
            QTest::mouseClick(w, Qt::LeftButton, {}, QPoint(5, 80));
            QVERIFY(ui.visible("pairDeviceDialog"));
            auto *generated = w->findChild<QQuickItem *>("pairGeneratedCode");
            auto *endpoint = w->findChild<QQuickItem *>("pairEndpointField");
            QVERIFY(generated && generated->isVisible() && endpoint && !endpoint->isVisible());
            QVERIFY(click(w, "pairAddressDisclosure"));
            QTRY_VERIFY(endpoint->isVisible());
            QTRY_VERIFY(generated->mapToScene({}).y() < endpoint->mapToScene({}).y());
            QCOMPARE(generated->property("text").toString(), "ABCD-EFGH-JKLM-NPQR");
            QCOMPARE(endpoint->property("text").toString(), "studio.local:19443");
            saveFixtureImage(w, prefix + "waiting.png");
            QVERIFY(click(w, "pairCancelButton"));
            QTRY_VERIFY(ui.visible("pairRetryButton"));
            QVERIFY(ui.bridge.pairState()["code"].toString().isEmpty());
            QVERIFY(click(w, "pairRetryButton"));
            QTRY_VERIFY(ui.visible("pairRoleController"));
            QCOMPARE(port->property("text").toString(), "19443");
            QTRY_VERIFY(!ui.bridge.busy());
            QVERIFY(click(w, "pairRoleController"));
            code->forceActiveFocus();
            QTest::keyClick(w, Qt::Key_Return);
            QTRY_VERIFY(addr->hasActiveFocus());
            QTest::keyClick(w, Qt::Key_Return);
            QTRY_VERIFY(code->hasActiveFocus());
            code->setProperty("text", "ABCD-EFGH-JKLM-NPQR");
            auto *start = w->findChild<QQuickItem *>("pairStartButton");
            QVERIFY(start);
            QVERIFY(addr->property("text").toString().isEmpty());
            QTRY_VERIFY(start->isEnabled());
            addr->setProperty("text", "not-an-addr");
            QVERIFY(ui.visible("pairAddressError"));
            QVERIFY(!start->isEnabled());
            QTest::keyClick(w, Qt::Key_Return);
            QTRY_VERIFY(addr->hasActiveFocus());
            QTest::keyClick(w, Qt::Key_Return);
            QVERIFY(addr->hasActiveFocus());
            addr->setProperty("text", "[fd00::1]:19443");
            QVERIFY(start->isEnabled());
            if (empty) {
                addr->setProperty("text", "offline.local:19443");
                QVERIFY(click(w, "pairStartButton"));
                QTRY_VERIFY(ui.visible("pairRetryButton"));
                QCOMPARE(w->findChild<QObject *>("pairResultMessage")->property("text").toString(), "无法连接到目标设备。");
                QVERIFY(click(w, "pairRetryButton"));
                QTRY_VERIFY(code->hasActiveFocus() && !ui.bridge.busy());
                QVERIFY(code->property("text").toString().isEmpty());
                QCOMPARE(addr->property("text").toString(), "offline.local:19443");
                code->setProperty("text", "ABCD-EFGH-JKLM-NPQR");
            }
            addr->setProperty("text", "studio.local:19443");
            QVERIFY(start->isEnabled());
            if (empty) QTest::keyClick(w, Qt::Key_Return);
            else QVERIFY(click(w, "pairStartButton"));
            QTRY_VERIFY(ui.visible("pairSasText"));
            QCOMPARE(w->findChild<QObject *>("pairSasText")->property("text").toString(), "024681");
            saveFixtureImage(w, prefix + "paired.png");
            QVERIFY(ui.visible("pairMismatchButton"));
            if (empty) {
                QVERIFY(click(w, "pairDoneButton"));
            } else {
                QVERIFY(click(w, "pairMismatchButton"));
                QTRY_VERIFY(ui.visible("unpairDeviceDialog") && !ui.bridge.busy());
                QVERIFY(click(w, "confirmUnpairButton"));
                QTRY_COMPARE(ui.fixture.requests("unpair-device").size(), 1);
                QCOMPARE(ui.fixture.requests("unpair-device").first()["deviceId"].toString(),
                         QStringLiteral("0123456789ab") + QString(52, 'a'));
            }
            QTRY_VERIFY(!ui.visible("pairDeviceDialog") && !ui.bridge.busy());
            QCOMPARE(ui.bridge.pairState()["phase"].toString(), "idle");
            QVERIFY(ui.fixture.operations().contains("refresh"));
            QVERIFY(click(w, "addDeviceButton"));
            QVERIFY(click(w, "pairRoleHost"));
            QVERIFY(click(w, "pairStartButton"));
            QTRY_VERIFY(ui.visible("pairCancelButton"));
            QTest::keyClick(w, Qt::Key_Escape);
            QTRY_VERIFY(!ui.visible("pairDeviceDialog"));
            QTRY_COMPARE(ui.fixture.operations().count("cancel-pair"), 2);
            ui.bridge.shutdown();
            QTRY_COMPARE(ui.stopped.count(), 1);
        }
    }
    void signalDraft() {
        Workbench ui("workbench");
        auto *w = ui.window;
        QVERIFY(w);
        auto &b = ui.bridge;
        QTRY_VERIFY(b.preferencesAvailable());
        auto item = [w](const char *name) { return w->findChild<QQuickItem *>(name); };
        auto edit = [item](const char *name, const QString &value) {
            auto *field = item(name);
            return field && field->isEnabled() && field->setProperty("text", value)
                && QMetaObject::invokeMethod(field, "textEdited");
        };
        auto *settings = w->findChild<QObject *>("settingsDialog");
        auto *pane = item("signalPane");
        QVERIFY(settings && pane);
        QVERIFY(click(w, "openSettings"));
        QVERIFY(item("generalTab")->property("checked").toBool());
        QVERIFY(QMetaObject::invokeMethod(settings, "openUpdates"));
        QVERIFY(item("updateTab")->property("checked").toBool());
        QVERIFY(click(w, "signalTab"));
        QTRY_VERIFY(!b.busy() && pane->property("editable").toBool());
        QVERIFY(item("signalTab")->property("checked").toBool());
        QTRY_VERIFY(ui.fixture.operations().contains("get-firewall-status"));
        QVERIFY(!ui.visible("firewallStatusBadge") && !ui.visible("signalStunUrls"));
        QVERIFY(!visibleItem(w->contentItem(), [](auto *row) { return row->objectName() == "signalStage_tcp"; }));
        QVERIFY(click(w, "signalIceToggle"));
        QVERIFY(ui.visible("firewallStatusBadge") && ui.visible("firewallSummaryHint"));
        QTRY_VERIFY(!b.firewallBusy());
        QVERIFY(click(w, "refreshFirewallButton"));
        QTRY_COMPARE(ui.fixture.operations().count("get-firewall-status"), 2);
        QTRY_VERIFY(!b.firewallBusy());
        QVERIFY(!pane->property("dirty").toBool());
        QVERIFY(edit("signalStunUrls", "invalid-address"));
        const auto invalidName = item("signalName")->property("text").toString();
        QVERIFY(click(w, "signalNew"));
        QVERIFY(edit("signalUrl", "wss://example.test/ws"));
        QVERIFY(pane->property("validationError").toString().contains(invalidName));
        QVERIFY(click(w, "signalIceToggle"));
        QVERIFY(click(w, "generalTab"));
        QTRY_VERIFY(ui.visible("signalTabError") && ui.visible("settingsValidationBanner"));
        QVERIFY(!item("settingsSaveCloseButton")->isEnabled() && !item("settingsSaveButton")->isEnabled());
        w->resize(540, 580);
        auto *selector = item("settingsPageSelector");
        QTRY_VERIFY(selector && selector->isVisible() && !ui.visible("generalTab"));
        QVERIFY(choiceLabels(selector).contains("网络与信令 · 有误"));
        QVERIFY(click(w, "settingsFixButton"));
        QTRY_VERIFY(item("signalStunUrls")->hasActiveFocus() && item("signalStunUrls")->isVisible());
        QCOMPARE(item("signalName")->property("text").toString(), invalidName);
        QCOMPARE(selector->property("currentIndex").toInt(), 3);
        QVERIFY(edit("signalStunUrls", "stun:relay.test"));
        QTRY_VERIFY(!ui.visible("settingsValidationBanner") && item("settingsSaveButton")->isEnabled());
        QCOMPARE(selector->property("currentIndex").toInt(), 3);
        QVERIFY(click(w, "settingsDoneButton"));
        QCOMPARE(ui.fixture.operations().count("set-signal-config"), 0);
        w->resize(960, 640);
        QVERIFY(click(w, "openSettings"));
        QTRY_VERIFY(ui.visible("signalTab"));
        QVERIFY(click(w, "signalTab"));
        QTRY_VERIFY(!b.busy() && pane->property("editable").toBool());
        if (!ui.visible("signalProxy")) QVERIFY(click(w, "signalIceToggle"));
        QVERIFY(!QJsonDocument::fromVariant(b.signalConfig()).toJson().contains("unexpected-secret"));
        saveFixtureImage(w, "signal-light.png");
        QVERIFY(click(w, "signalNew"));
        QVERIFY(click(w, "signalDirect"));
        QCOMPARE(pane->property("endpoint").toMap()["transport"].toString(), "tcp");
        QCOMPARE(pane->property("endpoint").toMap()["port"].toInt(), 51270);
        QVERIFY(edit("endpointHost", "studio"));
        QVERIFY(click(w, "signalProbeButton"));
        QTRY_VERIFY(b.signalProbe()["running"].toBool());
        QVERIFY(!item("signalToken")->isVisible());
        QVERIFY(!item("signalUrl")->isVisible());
        QVERIFY(click(w, "signalProbeButton"));
        QTRY_VERIFY(b.signalProbe()["cancelled"].toBool());
        QVERIFY(click(w, "signalMesh"));
        QCOMPARE(pane->property("endpoint").toMap()["host"].toString(), "studio");
        QVERIFY(click(w, "signalProbeButton"));
        QTRY_VERIFY(b.signalProbe()["running"].toBool());
        QVERIFY(click(w, "signalProbeButton"));
        QTRY_VERIFY(b.signalProbe()["cancelled"].toBool());
        QVERIFY(click(w, "signalProxy"));
        saveFixtureImage(w, "signal-mesh.png");
        QVERIFY(click(w, "signalDelete"));
        QCOMPARE(item("signalSelector")->property("count").toInt(), 1);
        QVERIFY(click(w, "signalNew"));
        QVERIFY(edit("signalName", "Studio"));
        QVERIFY(edit("signalUrl", "wss://studio.invalid/v1/ws"));
        QVERIFY(click(w, "signalDefault"));
        auto *token = item("signalToken");
        QVERIFY(token && token->property("passwordMaskDelay").toInt() == 0);
        QVERIFY(edit("signalToken", "write-only-fixture"));
        QVERIFY(click(w, "signalProbeButton"));
        QTRY_VERIFY(b.signalProbe()["running"].toBool());
        QVERIFY(click(w, "signalProbeButton"));
        QTRY_VERIFY(b.signalProbe()["cancelled"].toBool());
        QCOMPARE(item("signalName")->property("text").toString(), "Studio");
        QCOMPARE(token->property("text").toString(), "write-only-fixture");
        QVERIFY(item("updatePane")->property("generalDirty").toBool());
        QTest::keyClick(w, Qt::Key_Escape);
        QTRY_VERIFY(ui.visible("unsavedChangesDialog"));
        QVERIFY(click(w, "unsavedCancelButton"));
        QTest::mouseClick(w, Qt::LeftButton, {}, QPoint(3, w->height()/2));
        QTRY_VERIFY(ui.visible("unsavedChangesDialog"));
        QVERIFY(click(w, "unsavedCancelButton"));
        QVERIFY(click(w, "settingsSaveButton"));
        QTRY_VERIFY(!b.busy() && !settings->property("dirty").toBool());
        QVERIFY(ui.visible("settingsDialog") && !item("settingsSaveButton")->isEnabled());
        QVERIFY(token->property("text").toString().isEmpty());
        QCOMPARE(b.signalConfig()["profiles"].toList().size(), 2);
        QVERIFY(b.signalConfig()["defaultProfileId"].toString() != "home");
        QVERIFY(!QJsonDocument::fromVariant(b.signalConfig()).toJson().contains("write-only-fixture"));
        QVERIFY(!ui.fixture.trace().contains("write-only-fixture"));
        QVERIFY(click(w, "signalClear"));
        QVERIFY(click(w, "signalClear"));
        QVERIFY(!settings->property("dirty").toBool());
        QVERIFY(edit("signalToken", "cancel-secret"));
        QVERIFY(click(w, "settingsDoneButton"));
        QVERIFY(token->property("text").toString().isEmpty());
        QVERIFY(click(w, "openSettings"));
        QVERIFY(click(w, "signalTab"));
        QTRY_VERIFY(!b.busy());
        auto preview = [&]() {
            QVERIFY(click(w, "signalImport"));
            auto *text = item("signalBundleText");
            QVERIFY(text);
            text->setProperty("text", "{\"version\":1,\"default_profile_id\":\"imported\",\"profiles\":[{\"id\":\"imported\",\"name\":\"Import\",\"url\":\"wss://import.invalid\",\"mode\":\"signal_server\",\"tls_policy\":\"system_ca\",\"token_required\":true}]}");
            QVERIFY(click(w, "signalBundleAction"));
            QTRY_VERIFY(!b.busy() && item("signalPreviewSummary")->property("text").toString().contains("令牌"));
            saveFixtureImage(w, "signal-preview.png");
            QVERIFY(click(w, "signalBundleAction"));
            QVERIFY(settings->property("dirty").toBool());
            QCOMPARE(b.signalConfig()["profiles"].toList().size(), 2);
        };
        preview();
        QVERIFY(click(w, "settingsDoneButton"));
        QCOMPARE(ui.fixture.operations().count("set-signal-config"), 1);
        QVERIFY(click(w, "openSettings"));
        QVERIFY(click(w, "signalTab"));
        QTRY_VERIFY(!b.busy());
        QCOMPARE(item("signalSelector")->property("count").toInt(), 2);
        preview();
        QVERIFY(click(w, "settingsSaveCloseButton"));
        QTRY_VERIFY(!ui.visible("settingsDialog"));
        QCOMPARE(b.signalConfig()["defaultProfileId"].toString(), "imported");
        QCOMPARE(ui.fixture.operations().count("set-signal-config"), 2);
        QVERIFY(click(w, "openSettings"));
        QVERIFY(click(w, "signalTab"));
        QTRY_VERIFY(!b.busy() && pane->property("editable").toBool());
        QVERIFY(click(w, "signalDirect"));
        QVERIFY(edit("endpointHost", "studio"));
        QVERIFY(click(w, "endpointTLS"));
        QVERIFY(edit("signalListenPort", "8443"));
        QVERIFY(click(w, "settingsSaveButton"));
        QTRY_VERIFY(!b.busy() && pane->property("dirty").toBool());
        const auto warning = item("settingsSaveError")->property("text").toString();
        QVERIFY(warning.contains("direct.crt") && warning.contains("direct.key") && !warning.contains("unexpected-secret"));
        saveFixtureImage(w, "signal-tls-error.png");
        QVERIFY(click(w, "endpointTCP"));
        QVERIFY(click(w, "settingsSaveButton"));
        QTRY_VERIFY(!b.busy() && !pane->property("dirty").toBool());
        auto profile = [&]() { return b.signalConfig()["profiles"].toList().first().toMap(); };
        QCOMPARE(profile()["mode"].toString(), "direct_endpoint");
        QCOMPARE(profile()["listen_port"].toInt(), 8443);
        QVERIFY(!profile().contains("url") && !profile().contains("token_required"));
        QVERIFY(click(w, "signalMesh"));
        if (!ui.visible("signalInterfaces")) QVERIFY(click(w, "signalIceToggle"));
        QVERIFY(edit("signalInterfaces", "wg*, Tailscale*"));
        QVERIFY(click(w, "settingsSaveButton"));
        QTRY_VERIFY(!b.busy() && !pane->property("dirty").toBool());
        QCOMPARE(profile()["mode"].toString(), "virtual_mesh");
        QCOMPARE(profile()["allowed_interfaces"].toList().size(), 2);
        QCOMPARE(profile()["endpoints"].toList().first().toMap()["transport"].toString(), "tcp");
        QVERIFY(click(w, "signalProbeButton"));
        QTRY_VERIFY(b.signalProbe()["ok"].toBool());
        QCOMPARE(b.signalProbe()["stage"].toString(), "tcp");
        w->resize(540, 580);
        saveFixtureImage(w, "signal-mesh-compact.png");
        ui.shell.exitApp(); QTRY_COMPARE(ui.stopped.count(), 1);
    }

private:
    void serviceActions(Workbench &ui, const QByteArray &scenario) {
        auto *w = ui.window;
        auto &b = ui.bridge;
        auto item = [w](const char *name) { return w->findChild<QQuickItem *>(name); };
        auto *settings = w->findChild<QObject *>("settingsDialog");
        auto *pane = item("signalPane");
        auto *importButton = item("signalImport");
        auto *badge = item("serviceStatusBadge");
        auto *hint = item("serviceHint");
        QVERIFY(settings && pane && importButton && badge && hint);
        QSignalSpy finished(&b, &Bridge::serviceActionFinished), restarted(&b, &Bridge::bridgeRestarted);
        QSignalSpy closed(settings, SIGNAL(closed()));
        const bool stopped = scenario.endsWith("-stopped");
        const char *recover = stopped ? "serviceStartButton" : "serviceInstallButton";
        QTRY_VERIFY(ui.visible("serviceWarningLink"));
        if (stopped) {
            auto *feedback = item("feedback");
            auto *tip = w->findChild<QObject *>("feedbackToolTip");
            QVERIFY(feedback && tip);
            QTRY_COMPARE(feedback->property("text").toString(), "主机诊断 · 连接状态");
            QCOMPARE(feedback->property("maximumLineCount").toInt(), 1);
            QCOMPARE(feedback->property("elide").toInt(), int(Qt::ElideRight));
            QCOMPARE(tip->property("text").toString(), "主机诊断\n连接状态");
            QCOMPARE(feedback->parentItem()->height(), 30.);
        }
        QVERIFY(click(w, "serviceWarningLink"));
        QTRY_VERIFY(ui.visible(recover));
        QVERIFY(!item("serviceStopButton") && !item("serviceUninstallButton"));
        QVERIFY(click(w, "signalTab"));
        QTRY_VERIFY(!b.busy() && importButton->isEnabled());
        QVERIFY(click(w, "generalTab"));
        QVERIFY(click(w, "settingsHostClipboardAllowed"));
        QVERIFY(!click(w, recover));
        QVERIFY(hint->property("text").toString().contains("未保存"));
        QVERIFY(click(w, "settingsHostClipboardAllowed"));
        QVERIFY(click(w, recover) && click(w, "serviceCancelButton"));
        QVERIFY(!ui.visible("serviceConfirmDialog") && ui.fixture.requests("manage-service").isEmpty());

        const bool rejected = scenario.endsWith("-busy"), cancelled = scenario.endsWith("-cancelled");
        struct Step { const char *action, *button, *status; };
        const Step steps[] = {{stopped ? "start" : "install", recover, stopped ? "已停止" : "未安装"},
                              {"restart", "serviceRestartButton", "运行中"}};
        int count = 0;
        for (const auto &step : steps) {
            const QString action = step.action;
            QCOMPARE(badge->property("text").toString(), step.status);
            QCOMPARE(ui.visible("serviceInstallButton"), !b.serviceInstalled());
            QCOMPARE(ui.visible("serviceStartButton"), b.serviceInstalled() && !b.serviceRunning());
            QCOMPARE(ui.visible("serviceRestartButton"), b.serviceRunning());
            QCOMPARE(badge->property("tone").toString(), b.serviceRunning() ? "online" : "warning");
            QVERIFY(hint->property("text").toString().contains(b.serviceRunning() ? "开机密码" : "管理员窗口"));
            if (!rejected && !cancelled) saveFixtureImage(w, "service-before-" + action + ".png");
            QVERIFY(click(w, step.button));
            QVERIFY(ui.visible("serviceConfirmDialog") && settings->property("conflictingModal").toBool());
            if (!rejected && !cancelled) saveFixtureImage(w, "service-confirm-" + action + ".png");
            QCOMPARE(ui.fixture.requests("manage-service").size(), count);
            QVERIFY(click(w, "serviceConfirmButton"));
            QVERIFY(b.serviceBusy() && !item(step.button)->isEnabled());
            QVERIFY(QMetaObject::invokeMethod(settings, "done"));
            QVERIFY(ui.visible("settingsDialog"));
            ++count;
            QTRY_COMPARE(finished.count(), count);
            QVERIFY(!b.serviceBusy());
            QCOMPARE(finished.last().at(0).toBool(), !rejected && !cancelled);
            const auto requests = ui.fixture.requests("manage-service");
            QCOMPARE(requests.size(), count);
            QCOMPARE(requests.last()["action"].toString(), action);
            const int recycles = rejected ? 0 : 1;
            QTRY_COMPARE(restarted.count(), recycles);
            QTRY_VERIFY(!b.busy() && b.available() && b.update()["updateNegotiated"].toBool());
            QCOMPARE(ui.fixture.trace().count("opened"), recycles + 1);
            QCOMPARE(ui.fixture.trace().count("closed"), recycles);
            QVERIFY(w->isVisible() && ui.visible("settingsDialog") && closed.isEmpty() && ui.stopped.isEmpty());
            if (cancelled || rejected) {
                QCOMPARE(hint->property("text").toString(), finished.last().at(1).toString());
                QVERIFY(hint->property("text").toString().contains(cancelled ? "取消" : "远控会话"));
                QVERIFY(!b.serviceInstalled() && item(step.button)->isEnabled());
                break;
            }
            // Verify the refresh while General is still open. Visiting Signal would request it again.
            QVERIFY(b.serviceInstalled() && b.serviceRunning() && !ui.visible("serviceWarningLink"));
            QCOMPARE(b.bridgeMode(), "service-controller");
            QTRY_COMPARE(b.signalConfig()["scope"].toString(), "service-managed");
            QTRY_VERIFY(importButton->isEnabled() && b.signalConfig()["editable"].toBool());
            if (action != "restart") {
                w->resize(540, 580);
                auto *selector = item("settingsPageSelector");
                QTRY_VERIFY(selector && selector->isVisible());
                QVERIFY(chooseOption(selector, "网络与信令"));
                QTRY_VERIFY(!b.busy() && !item("signalManageService"));
                QVERIFY(click(w, "signalImport") && click(w, "signalBundleClose"));
                auto *url = item("signalUrl");
                QVERIFY(url && url->setProperty("text", "wss://reloaded.invalid/v1/ws")
                    && QMetaObject::invokeMethod(url, "textEdited"));
                QTRY_VERIFY(item("settingsSaveButton")->isEnabled());
                QVERIFY(click(w, "settingsSaveButton"));
                auto *notice = item("signalNotice");
                QTRY_VERIFY(!b.busy() && notice && notice->isVisible()
                    && notice->property("text").toString().contains("自动重载"));
                QCOMPARE(restarted.count(), 1);
                auto *view = pane->property("contentItem").value<QQuickItem *>();
                QVERIFY(view);
                auto bounds = [pane](QQuickItem *i) { return i->mapRectToItem(pane, i->boundingRect()); };
                QTRY_VERIFY(view->height() > 0 && view->property("contentHeight").toReal() > view->height());
                const auto before = bounds(notice);
                const auto bottom = view->property("contentHeight").toReal() - view->height();
                QVERIFY(view->setProperty("contentY", bottom));
                QCOMPARE(view->property("contentY").toReal(), bottom);
                QVERIFY(bounds(view).contains(bounds(importButton)));
                QCOMPARE(bounds(notice), before);
                QVERIFY(!before.isEmpty() && pane->boundingRect().contains(before) && before.bottom() <= bounds(view).top());
                saveFixtureImage(w, "signal-service-bottom.png");
                QVERIFY(chooseOption(selector, "常规与权限"));
                QTRY_VERIFY(ui.visible("serviceRestartButton"));
            }
        }
        ui.shell.exitApp();
        QTRY_COMPARE(ui.stopped.count(), 1);
    }

private slots:
    void signalHotReload() {
        Workbench ui("v4-signal-hot-reload");
        auto *w = ui.window;
        QVERIFY(w);
        auto &b = ui.bridge;
        QTRY_VERIFY(b.preferencesAvailable());
        QSignalSpy restarted(&b, &Bridge::bridgeRestarted);
        auto *settings = w->findChild<QObject *>("settingsDialog");
        auto *pane = w->findChild<QQuickItem *>("signalPane");
        QVERIFY(settings && pane);
        QVERIFY(click(w, "openSettings"));
        QVERIFY(click(w, "signalTab"));
        QTRY_VERIFY(!b.busy() && pane->property("editable").toBool());
        auto *url = w->findChild<QQuickItem *>("signalUrl");
        QVERIFY(url && url->setProperty("text", "wss://reloaded.invalid/v1/ws")
            && QMetaObject::invokeMethod(url, "textEdited"));
        QVERIFY(click(w, "settingsSaveButton"));
        QTRY_COMPARE(restarted.count(), 1);
        QTRY_VERIFY(!b.busy() && b.available() && b.update()["updateNegotiated"].toBool());
        QCOMPARE(ui.fixture.trace().count("opened"), 2);
        QCOMPARE(ui.fixture.trace().count("closed"), 1);
        QVERIFY(w->isVisible() && ui.visible("settingsDialog"));
        ui.shell.exitApp();
        QTRY_COMPARE(ui.stopped.count(), 1);
    }
    void peerManagement() {
        // 1. The service can pair over WSS and reset its identity independently.
        {
            Workbench ui("service-controller");
            auto *w = ui.window;
            QVERIFY(w);
            auto &b = ui.bridge;
            QTRY_VERIFY(b.controllerAvailable());
            QVERIFY(click(w, "addDeviceButton"));
            QTRY_VERIFY(ui.visible("pairDeviceDialog"));
            QVERIFY(!ui.visible("pairConfigureSignalButton"));
            QVERIFY(!ui.visible("pairDirectAddrField"));
            QVERIFY(w->findChild<QQuickItem *>("pairTransportServer")->isEnabled());
            QVERIFY(click(w, "pairRoleHost"));
            QVERIFY(click(w, "pairStartButton"));
            QTRY_VERIFY(ui.visible("pairCopyCodeButton"));
            QCOMPARE(b.pairState()["transport"].toString(), "signal_server");
            QTest::keyClick(w, Qt::Key_Escape);
            QTRY_VERIFY(!ui.visible("pairDeviceDialog") && !b.busy());
            QVERIFY(click(w, "openSettings"));
            QTRY_VERIFY(ui.visible("settingsDialog"));
            QVERIFY(w->findChild<QQuickItem *>("generalTab")->property("checked").toBool());
            QVERIFY(!ui.visible("resetIdentityButton") && click(w, "settingsMaintenanceToggle"));
            auto *resetBtn = w->findChild<QQuickItem *>("resetIdentityButton");
            QTRY_VERIFY(resetBtn && resetBtn->isEnabled());
            QVERIFY(!w->findChild<QQuickItem *>("peerManageHint")->property("text").toString().contains("停止"));
            saveFixtureImage(w, "settings-peers-service.png");
            QSignalSpy restarted(&b, &Bridge::bridgeRestarted);
            QVERIFY(click(w, "resetIdentityButton") && click(w, "peerConfirmButton"));
            QTRY_COMPARE(restarted.count(), 1);
            QCOMPARE(ui.fixture.operations().count("reset-local-identity"), 1);
            QTRY_VERIFY(b.controllerAvailable() && b.serviceRunning());
            ui.shell.exitApp();
            QTRY_COMPARE(ui.stopped.count(), 1);
        }
        // 2. Resident mode: detail unpair dialog, clear all peers, and reset identity (with recycle).
        {
            Workbench ui("v4-workbench");
            auto *w = ui.window;
            QVERIFY(w);
            auto &b = ui.bridge;
            QTRY_VERIFY(b.controllerAvailable());
            QTRY_COMPARE(b.devices().size(), 1);
            w->setProperty("selectedId", "synthetic-id");
            QTRY_VERIFY(ui.visible("unpairDeviceButton"));
            saveFixtureImage(w, "device-detail-unpair.png");
            QVERIFY(click(w, "unpairDeviceButton"));
            QTRY_VERIFY(ui.visible("unpairDeviceDialog"));
            saveFixtureImage(w, "unpair-confirm-dialog.png");
            QVERIFY(click(w, "confirmUnpairButton"));
            QTRY_VERIFY(b.devices().isEmpty());
            QCOMPARE(ui.fixture.operations().count("unpair-device"), 1);
            saveFixtureImage(w, "empty-state-guidance.png");

            // Clear all peers from Settings.
            QVERIFY(click(w, "openSettings"));
            QVERIFY(!ui.visible("clearAllPeersButton") && click(w, "settingsMaintenanceToggle"));
            QTRY_VERIFY(ui.visible("clearAllPeersButton"));
            saveFixtureImage(w, "settings-peers-light.png");
            QVERIFY(click(w, "clearAllPeersButton"));
            QTRY_VERIFY(ui.visible("peerConfirmDialog"));
            QVERIFY(click(w, "peerConfirmButton"));
            QTRY_VERIFY(!b.busy());
            QCOMPARE(ui.fixture.operations().count("clear-all-peers"), 1);

            // Reset local identity recycles bridge cleanly.
            QSignalSpy restarted(&b, &Bridge::bridgeRestarted);
            auto *resetBtn = w->findChild<QQuickItem *>("resetIdentityButton");
            QVERIFY(resetBtn && resetBtn->isEnabled());
            QVERIFY(click(w, "resetIdentityButton"));
            QTRY_VERIFY(ui.visible("peerConfirmDialog"));
            QVERIFY(click(w, "peerConfirmButton"));
            QTRY_COMPARE(restarted.count(), 1);
            QTRY_VERIFY(!b.busy() && b.available());
            QCOMPARE(ui.fixture.operations().count("reset-local-identity"), 1);
            QVERIFY(w->isVisible() && ui.visible("settingsDialog"));
            ui.shell.exitApp();
            QTRY_COMPARE(ui.stopped.count(), 1);
        }
    }
    void signalDiagnostics_data() {
        QTest::addColumn<QByteArray>("scenario");
        QTest::newRow("dark") << QByteArray("dark");
        QTest::newRow("service") << QByteArray("service-controller");
        QTest::newRow("campus") << QByteArray("campus");
        QTest::newRow("service-stopped") << QByteArray("v4-service-action-stopped");
        QTest::newRow("service-actions") << QByteArray("v4-service-actions");
        QTest::newRow("service-cancelled") << QByteArray("v4-service-action-cancelled");
        QTest::newRow("service-busy") << QByteArray("v4-service-action-busy");
    }
    void signalDiagnostics() {
        QFETCH(QByteArray, scenario);
        Workbench ui(scenario);
        auto *w = ui.window;
        QVERIFY(w);
        auto &b = ui.bridge;
        const bool managed = scenario == "service-controller";
        QTRY_VERIFY(b.preferencesAvailable());
        if (scenario.startsWith("v4-service-action")) return serviceActions(ui, scenario);
        QVERIFY(click(w, "openSettings"));
        QVERIFY(click(w, "signalTab"));
        QTRY_VERIFY(!b.busy() && !b.signalConfig().isEmpty());
        for (auto name : {"signalName","signalNew","signalDelete","signalImport","signalToken"}) {
            auto *field = w->findChild<QQuickItem *>(name);
            QVERIFY(field && field->isEnabled());
        }
        QVERIFY(!w->findChild<QQuickItem *>("settingsSaveButton")->isEnabled());
        w->resize(540, 580);
        saveFixtureImage(w, managed ? "signal-service.png" : "signal-dark.png");
        if (managed) {
            QVERIFY(click(w, "signalIceToggle"));
            QTRY_VERIFY(iceFieldsInView(w));
            for (auto name : {"signalStunUrls", "signalTurnUrls", "signalTurnUser", "signalTurnPassword", "signalTurnClear"}) {
                auto *field = w->findChild<QQuickItem *>(name);
                QVERIFY(field);
                if (field->objectName() == "signalStunUrls" || field->objectName() == "signalTurnUrls")
                    QVERIFY(field->isEnabled());
            }
            saveFixtureImage(w, "signal-ice-service.png");
            QVERIFY(click(w, "signalIceToggle"));
            QVERIFY(!ui.visible("signalStunUrls"));
        }
        QVERIFY(click(w,"signalProbeButton"));
        QTRY_VERIFY(b.signalProbe()["running"].toBool());
        auto label = [w](const QString &name) {
            auto *step = visibleItem(w->contentItem(), [&](QQuickItem *i) { return i->objectName() == name; });
            return step ? step->property("text").toString() : QString();
        };
        QCOMPARE(label("signalStage_tcp"), "检测中");
        QCOMPARE(label("signalLatency_dns"), "8 ms");
        QVERIFY(click(w,"signalProbeButton"));
        QTRY_VERIFY(b.signalProbe()["cancelled"].toBool());
        QVERIFY(!ui.visible("signalCampusHint"));
        QVERIFY(click(w,"signalProbeButton"));
        if (scenario == "campus") {
            QTRY_VERIFY(ui.visible("signalCampusHint"));
            QVERIFY(label("signalCampusHint").contains("公开可用"));
            saveFixtureImage(w, "signal-campus.png");
            ui.shell.exitApp(); QTRY_COMPARE(ui.stopped.count(), 1);
            return;
        }
        QTRY_VERIFY(b.signalProbe()["ok"].toBool());
        QVERIFY(!ui.visible("signalCampusHint"));
        QCOMPARE(label("signalStage_auth"), "通过");
        QCOMPARE(label("signalLatency_auth"), "13 ms");
        QVERIFY(!QJsonDocument::fromVariant(b.signalProbe()).toJson().contains("unexpected-secret"));
        auto *scroll = w->findChild<QQuickItem *>("signalPane");
        QVERIFY(scroll);
        QTRY_VERIFY(scroll->property("contentItem").value<QQuickItem *>()->property("contentY").toReal() > 0);
        saveFixtureImage(w, managed ? "signal-service-report.png" : "signal-dark-report.png");
        QVERIFY(click(w,"signalExport"));
        QTRY_VERIFY(ui.visible("signalBundleDialog"));
        const auto out = w->findChild<QQuickItem *>("signalBundleText")->property("text").toString();
        QVERIFY(out.contains("home.invalid") && !out.contains("unexpected-secret") && !out.contains("token_refs"));
        saveFixtureImage(w, managed ? "signal-export.png" : "signal-export-dark.png");
        QVERIFY(click(w,"signalBundleClose"));
        QVERIFY(click(w,"signalProbeButton"));
        QTRY_VERIFY(b.signalProbe()["running"].toBool());
        QVERIFY(click(w, "settingsDoneButton"));
        QTRY_VERIFY(b.signalProbe()["cancelled"].toBool());
        QVERIFY(!ui.fixture.operations().contains("set-signal-config"));
        ui.shell.exitApp(); QTRY_COMPARE(ui.stopped.count(), 1);
    }

    void settingsDraft_data() {
        QTest::addColumn<QByteArray>("scenario");
        QTest::newRow("normal") << QByteArray("workbench");
        QTest::newRow("resident") << QByteArray("managed");
    }
    void settingsDraft() {
        QFETCH(QByteArray, scenario);
        const bool managed = scenario == "managed";
        Workbench ui(scenario); auto *w = ui.window; QVERIFY(w);
        auto &b = ui.bridge;
        QTRY_VERIFY(b.preferencesAvailable());
        QCOMPARE(ui.visible("managedView"), managed);
        if (managed) {
            QVERIFY(!ui.visible("emptyStateTitle"));
            auto *title = w->findChild<QObject *>("managedTitle");
            QVERIFY(title);
            QCOMPARE(title->property("text").toString(), "正在连接后台系统服务…");
            saveFixtureImage(w, "resident-managed.png");
            QVERIFY(click(w, "managedUpdates"));
            QVERIFY(click(w, "updateSourceToggle"));
            QVERIFY(ui.visible("updateRepoInput"));
            QVERIFY(click(w, "generalTab"));
        } else {
            QVERIFY(click(w, "openSettings"));
        }
        auto *settings = w->findChild<QObject *>("settingsDialog");
        auto *repo = w->findChild<QQuickItem *>("updateRepoInput");
        auto *token = w->findChild<QQuickItem *>("updateTokenInput");
        auto *slider = w->findChild<QQuickItem *>("settingsAudioVolume");
        QVERIFY(settings && repo && token && slider);
        auto *ok = w->findChild<QQuickItem *>("settingsSaveCloseButton");
        auto *cancel = w->findChild<QQuickItem *>("settingsDoneButton");
        auto *apply = w->findChild<QQuickItem *>("settingsSaveButton");
        auto *unsaved = w->findChild<QObject *>("unsavedChangesDialog");
        QVERIFY(ok && cancel && apply && unsaved);
        QCOMPARE(ok->property("text").toString(), "确定");
        QCOMPARE(cancel->property("text").toString(), "取消");
        QCOMPARE(apply->property("text").toString(), "应用");
        QCOMPARE(cancel->property("variant").toString(), "secondary");
        QCOMPARE(apply->property("variant").toString(), "secondary");
        QCOMPARE(settingsPrimaries(w), QStringList{"settingsSaveCloseButton"});
        QVERIFY(cancel->isEnabled() && !apply->isEnabled());
        QVERIFY(!settings->property("dirty").toBool());
        auto *clipboard = w->findChild<QQuickItem *>("settingsHostClipboardAllowed");
        QVERIFY(clipboard && clipboard->property("checked").toBool());
        QCOMPARE(clipboard->property("text").toString(), "允许被控时同步图文剪贴板");
        // Wait for the tab's layout to settle before hitting the trailing switch.
        QSignalSpy rendered(w, &QQuickWindow::frameSwapped);
        w->update();
        QVERIFY(rendered.wait());
        QVERIFY(ok->x() < cancel->x() && cancel->x() < apply->x());
        for (auto *button : {ok, cancel, apply}) QCOMPARE(button->width(), 80);
        QVERIFY(clipboard->isVisible() && clipboard->width() > 36);
        QTest::mouseClick(w,Qt::LeftButton,{},clipboard->mapToScene({clipboard->width()-18,clipboard->height()/2}).toPoint());
        QVERIFY(settings->property("dirty").toBool() && b.hostClipboardAllowed());
        QVERIFY(click(w, "settingsHostClipboardAllowed"));
        QVERIFY(!settings->property("dirty").toBool());
        QVERIFY(click(w, "settingsHostClipboardAllowed"));
        QVERIFY(click(w, "settingsDarkMode"));
        QVERIFY(click(w, "updateTab"));
        if (!managed) QVERIFY(click(w, "updateSourceToggle"));
        QVERIFY(ui.visible("updateRepoInput") && ui.visible("updateTokenInput"));
        repo->setProperty("text", "test/discard");
        token->setProperty("text", "discard-me");
        QVERIFY(settings->property("dirty").toBool());
        QVERIFY(apply->isEnabled());
        QSignalSpy prompts(unsaved, SIGNAL(aboutToShow()));
        QTest::keyClick(w, Qt::Key_Escape);
        QTRY_VERIFY(ui.visible("unsavedChangesDialog"));
        QCOMPARE(unsaved->property("title").toString(), "是否保存对设置的改动？");
        QVERIFY(!ok->isEnabled() && !apply->isEnabled());
        QCOMPARE(settingsPrimaries(w), QStringList{"unsavedSaveButton"});
        auto *save = w->findChild<QQuickItem *>("unsavedSaveButton");
        auto *discard = w->findChild<QQuickItem *>("unsavedDiscardButton");
        auto *back = w->findChild<QQuickItem *>("unsavedCancelButton");
        QVERIFY(save && discard && back);
        QCOMPARE(save->property("text").toString(), "保存并关闭");
        QCOMPARE(discard->property("text").toString(), "放弃改动");
        QCOMPARE(back->property("text").toString(), "取消");
        QCOMPARE(discard->property("variant").toString(), "destructive");
        QCOMPARE(back->property("variant").toString(), "secondary");
        QTRY_VERIFY(discard->x() < back->x() && back->x() < save->x());
        if (!managed) saveFixtureImage(w, "unsaved-changes.png");
        QVERIFY(click(w, "unsavedCancelButton"));
        QTRY_VERIFY(!ui.visible("unsavedChangesDialog"));
        QVERIFY(ui.visible("settingsDialog") && settings->property("dirty").toBool());
        QCOMPARE(token->property("text").toString(), "discard-me");

        // Click empty space inside the dialog, then the scrim at the same height.
        const int left = settings->property("x").toInt();
        const int midY = w->height() / 2;
        QVERIFY(left > 0);
        QTest::mouseClick(w, Qt::LeftButton, {}, QPoint(left + 8, midY));
        QVERIFY(ui.visible("settingsDialog") && !ui.visible("unsavedChangesDialog"));
        QCOMPARE(prompts.count(), 1);
        QTest::mouseClick(w, Qt::LeftButton, {}, QPoint(left / 2, midY));
        QTRY_VERIFY(ui.visible("unsavedChangesDialog"));
        QCOMPARE(prompts.count(), 2);
        QVERIFY(click(w, "unsavedDiscardButton"));
        QVERIFY(!ui.visible("settingsDialog") && !ui.visible("unsavedChangesDialog"));
        QCOMPARE(b.themeMode(), "light");
        QCOMPARE(b.update()["repo"].toString(), "test/desktop");

        prompts.clear();
        QVERIFY(click(w, "openSettings"));
        QVERIFY(click(w, "settingsDarkMode"));
        QVERIFY(settings->property("dirty").toBool());
        QTest::mouseClick(w, Qt::LeftButton, {}, centerOf(cancel));
        QVERIFY(!ui.visible("settingsDialog") && !ui.visible("unsavedChangesDialog"));
        QVERIFY(prompts.isEmpty());
        QVERIFY(click(w, "openSettings"));
        QVERIFY(!settings->property("draftDark").toBool() && !settings->property("dirty").toBool());
        QVERIFY(click(w, "settingsSaveCloseButton"));
        QVERIFY(!ui.visible("settingsDialog") && !ui.visible("unsavedChangesDialog"));
        QVERIFY(prompts.isEmpty());
        for (const auto &operation : ui.fixture.operations())
            QVERIFY(operation == "snapshot" || operation == "list-audio-outputs" || operation == "get-cache-info");

        QVERIFY(click(w, "openSettings"));
        QVERIFY(!settings->property("dirty").toBool());
        QVERIFY(token->property("text").toString().isEmpty());
        QVERIFY(b.hostClipboardAllowed() && clipboard->property("checked").toBool());
        QVERIFY(click(w, "settingsHostClipboardAllowed"));
        QVERIFY(click(w, "settingsDarkMode"));
        QVERIFY(click(w, "exitOnClose"));
        QVERIFY(click(w, "mediaTab"));
        QVERIFY(click(w, "settingsHudVisible"));
        slider->setProperty("value", 42);
        if (!managed) {
            QVERIFY(click(w, "toggleAudioMute"));
            QVERIFY(click(w, "generalTab"));
            QVERIFY(click(w, "defaultReadOnly"));
        }
        QVERIFY(click(w, "updateTab"));
        QVERIFY(click(w, "updateSourceToggle"));
        QVERIFY(ui.visible("updateRepoInput") && ui.visible("updateTokenInput"));
        repo->setProperty("text", "test/saved");
        token->setProperty("text", "synthetic-secret");
        QVERIFY(click(w, "settingsSaveButton"));
        QCOMPARE(apply->property("text").toString(), "正在应用…");
        QCOMPARE(ok->property("text").toString(), "确定");
        QVERIFY(!ok->isEnabled() && !cancel->isEnabled() && !apply->isEnabled());
        QTRY_VERIFY(!settings->property("dirty").toBool() && !settings->property("saving").toBool());
        QVERIFY(ui.visible("settingsDialog") && !apply->isEnabled());
        QCOMPARE(apply->property("text").toString(), "应用");
        QVERIFY(click(w, "settingsDoneButton"));
        QVERIFY(!ui.visible("settingsDialog") && !ui.visible("unsavedChangesDialog"));
        QCOMPARE(b.themeMode(), "dark");
        QCOMPARE(w->color(), QColor("#121315"));
        QCOMPARE(b.closeMode(), "exit");
        QVERIFY(b.closeModeConfigured() && !b.hudVisible());
        QVERIFY(!b.hostClipboardAllowed());
        QCOMPARE(ui.fixture.operations().count("set-host-clipboard-allowed"), 1);
        QCOMPARE(b.audioVolume(), 42);
        QCOMPARE(b.controlPolicy(), managed ? "unavailable" : "read-only");
        QCOMPARE(b.audioMuted(), !managed);
        QCOMPARE(b.update()["repo"].toString(), "test/saved");
        QVERIFY(b.update()["hasToken"].toBool());
        QVERIFY(!ui.fixture.trace().contains("synthetic-secret"));
        QCOMPARE(ui.visible("managedView"), managed);
        if (managed) saveFixtureImage(w, "resident-managed-dark.png");
        QVERIFY(click(w, "openSettings"));
        QVERIFY(!clipboard->property("checked").toBool());
        QVERIFY(click(w, "askOnClose"));
        QTest::keyClick(w, Qt::Key_Escape);
        QTRY_VERIFY(ui.visible("unsavedChangesDialog"));
        QVERIFY(click(w, "unsavedSaveButton"));
        QTRY_VERIFY(!ui.visible("settingsDialog") && !b.closeModeConfigured());
        QVERIFY(click(w, "openSettings"));
        QVERIFY(click(w, "exitOnClose"));
        QVERIFY(settings->property("dirty").toBool());
        QVERIFY(click(w, "settingsSaveCloseButton"));
        QCOMPARE(ok->property("text").toString(), "正在保存…");
        QCOMPARE(apply->property("text").toString(), "应用");
        QTRY_VERIFY(!ui.visible("settingsDialog") && b.closeModeConfigured());
        QCOMPARE(b.closeMode(), "exit");
        QCOMPARE(ui.fixture.operations().count("set-close-mode"), 3);
        QCOMPARE(ui.fixture.operations().count("set-update-config"), 1);
        QCOMPARE(ui.fixture.operations().count("set-theme-mode"), 1);
        ui.shell.exitApp(); QTRY_COMPARE(ui.stopped.count(), 1);
    }
    void hostClipboardFailure_data() {
        QTest::addColumn<QByteArray>("scenario");
        QTest::newRow("normal") << QByteArray("denied-clipboard");
        QTest::newRow("resident") << QByteArray("resident-denied-clipboard");
    }
    void hostClipboardFailure() {
        QFETCH(QByteArray, scenario);
        Workbench ui(scenario);
        auto *w = ui.window;
        QVERIFY(w);
        auto &b = ui.bridge;
        QSignalSpy changed(&b, &Bridge::stateChanged);
        QTRY_VERIFY(b.preferencesAvailable());
        QVERIFY(!b.hostClipboardAllowed());
        QCOMPARE(changed.count(), 1);
        QVERIFY(click(w, "openSettings"));
        auto *settings = w->findChild<QObject *>("settingsDialog");
        auto *toggle = w->findChild<QQuickItem *>("settingsHostClipboardAllowed");
        auto *error = w->findChild<QQuickItem *>("settingsSaveError");
        QVERIFY(settings && error && toggle && !toggle->property("checked").toBool());
        QVERIFY(click(w, "settingsHostClipboardAllowed"));
        QTest::keyClick(w, Qt::Key_Escape);
        QTRY_VERIFY(ui.visible("unsavedChangesDialog"));
        QVERIFY(click(w, "unsavedSaveButton"));
        QTRY_VERIFY(error->property("text").toString().contains("剪贴板"));
        QVERIFY(ui.visible("settingsDialog") && settings->property("dirty").toBool());
        QVERIFY(toggle->property("checked").toBool() && !b.hostClipboardAllowed());
        QVERIFY(!settings->property("saving").toBool() && !b.busy());
        QVERIFY(click(w, "settingsSaveCloseButton"));
        QTRY_VERIFY(!ui.visible("settingsDialog") && b.hostClipboardAllowed());
        QCOMPARE(changed.count(), 2);
        QCOMPARE(ui.fixture.operations().count("set-host-clipboard-allowed"), 2);
        QCOMPARE(b.ownedHostAvailable(), !scenario.startsWith("resident"));
        ui.shell.exitApp(); QTRY_COMPARE(ui.stopped.count(), 1);
    }
    void updateDraft_data() {
        QTest::addColumn<bool>("mirrorDraft");
        QTest::newRow("github") << false;
        QTest::newRow("mirror") << true;
    }
    void updateDraft() {
        QFETCH(bool, mirrorDraft);
        Workbench ui(mirrorDraft ? "managed-mirror" : "managed"); auto *w = ui.window; QVERIFY(w);
        QTRY_VERIFY(ui.bridge.preferencesAvailable());
        QVERIFY(click(w, "managedUpdates"));
        QVERIFY(!ui.visible("updateRepoInput") && !ui.visible("updateTokenInput") && !ui.visible("updateMirrorInput"));
        QVERIFY(click(w, "updateSourceToggle"));
        QVERIFY(ui.visible("updateRepoInput") && ui.visible("updateTokenInput"));
        auto *repo = w->findChild<QObject *>("updateRepoInput");
        auto *token = w->findChild<QObject *>("updateTokenInput");
        auto *pane = w->findChild<QObject *>("updatePane");
        QVERIFY(repo && token && pane && !w->findChild<QObject *>("saveUpdateConfigBtn"));
        if (mirrorDraft) {
            auto &bridge = ui.bridge;
            auto *mirror = w->findChild<QObject *>("updateMirrorInput");
            auto *summary = w->findChild<QObject *>("updateSourceSummary");
            QVERIFY(mirror && summary && bridge.update()["hasToken"].toBool());
            QCOMPARE(bridge.update()["defaultMirrorUrl"].toString(), "https://updates.example.com/latest.json");
            QCOMPARE(summary->property("text").toString(), "GitHub · test/desktop");
            QVERIFY(click(w, "updateMirrorChoice"));
            QVERIFY(ui.visible("updateMirrorInput"));
            QVERIFY(!ui.visible("updateRepoInput") && !ui.visible("updateTokenInput") && !ui.visible("clearUpdateTokenBtn"));
            QCOMPARE(summary->property("text").toString(), "官方镜像 · updates.example.com");
            QVERIFY(pane->property("dirty").toBool());
            QVERIFY(click(w, "updateGitHubChoice"));
            QVERIFY(!pane->property("dirty").toBool());
            QVERIFY(click(w, "updateMirrorChoice"));
            QVERIFY(mirror->setProperty("text", "https://discarded.example/latest.json"));
            QVERIFY(click(w, "settingsDoneButton"));
            QTRY_VERIFY(!ui.visible("settingsDialog") && !pane->property("dirty").toBool());
            QCOMPARE(mirror->property("text").toString(), "https://updates.example.com/latest.json");
            QCOMPARE(bridge.update()["source"].toString(), "github");
            QCOMPARE(ui.fixture.operations().count("set-update-config"), 0);

            QVERIFY(click(w, "managedUpdates"));
            QVERIFY(click(w, "updateSourceToggle"));
            QVERIFY(click(w, "updateMirrorChoice"));
            const QString manifest = "https://mirror.example:8443/channel/stable.json";
            QVERIFY(mirror->setProperty("text", manifest));
            QCOMPARE(summary->property("text").toString(), "自定义镜像 · mirror.example");
            QVERIFY(click(w, "settingsSaveButton"));
            QTRY_COMPARE(bridge.update()["source"].toString(), "mirror");
            QCOMPARE(bridge.update()["mirrorUrl"].toString(), manifest);
            QVERIFY(ui.visible("settingsDialog") && !pane->property("dirty").toBool());
            QVERIFY(bridge.update()["hasToken"].toBool());
            QCOMPARE(ui.fixture.operations().count("check-update"), 0);
            QCOMPARE(settingsPrimaries(w), QStringList{"checkUpdateBtn"});
            saveFixtureImage(w, "update-mirror-light.png");
            if (qEnvironmentVariableIntValue("LANDREMOTE_QT_TEST_IMAGES") == 1) {
                bridge.setThemeMode("dark");
                QTRY_COMPARE(bridge.themeMode(), "dark");
                w->resize(540, 500);
                saveFixtureImage(w, "update-mirror-dark-compact.png");
            }

            const QString nextManifest = "https://mirror.example:8443/channel/another.json";
            QVERIFY(mirror->setProperty("text", nextManifest));
            QVERIFY(pane->property("dirty").toBool());
            QVERIFY(click(w, "checkUpdateBtn"));
            QTRY_COMPARE(bridge.update()["state"].toString(), "available");
            QCOMPARE(bridge.update()["source"].toString(), "mirror");
            QCOMPARE(bridge.update()["mirrorUrl"].toString(), nextManifest);
            QVERIFY(bridge.update()["releaseUrl"].toString().isEmpty());
            QVERIFY(ui.visible("settingsDialog") && !pane->property("dirty").toBool());
            QCOMPARE(ui.fixture.operations().last(3), QStringList({"set-update-config", "check-update", "snapshot"}));
            QVERIFY(click(w, "updateGitHubChoice"));
            QCOMPARE(repo->property("text").toString(), "test/desktop");
            QVERIFY(ui.visible("clearUpdateTokenBtn") && token->property("text").toString().isEmpty());
            QVERIFY(click(w, "settingsSaveCloseButton"));
            QTRY_VERIFY(!ui.visible("settingsDialog"));
            QCOMPARE(bridge.update()["source"].toString(), "github");
            QCOMPARE(bridge.update()["mirrorUrl"].toString(), nextManifest);
            QVERIFY(bridge.update()["hasToken"].toBool());
            ui.shell.exitApp(); QTRY_COMPARE(ui.stopped.count(), 1);
            return;
        }
        repo->setProperty("text", "test/error");
        token->setProperty("text", "fake-private-token");
        QVERIFY(click(w, "updateSourceToggle"));
        QVERIFY(!ui.visible("updateTokenInput"));
        QVERIFY(click(w, "checkUpdateBtn"));
        QTRY_VERIFY(!ui.bridge.busy());
        QVERIFY(pane->property("dirty").toBool() && ui.visible("settingsDialog"));
        QVERIFY(token->property("text").toString().isEmpty());
        QVERIFY(ui.visible("updateRepoInput") && ui.visible("updateTokenInput"));
        QCOMPARE(settingsPrimaries(w), QStringList{"checkUpdateBtn"});
        auto *details = w->findChild<QObject *>("updateDetailsToggle");
        QVERIFY(details && details->property("expanded").toBool());
        saveFixtureImage(w, "update-error.png");
        QVERIFY(!QJsonDocument::fromVariant(ui.bridge.update()).toJson().contains("fake-private-token"));
        QCOMPARE(ui.fixture.operations().count("check-update"), 0);
        repo->setProperty("text", "test/private");
        token->setProperty("text", "fake-private-token");
        QVERIFY(click(w, "checkUpdateBtn"));
        QTRY_COMPARE(ui.bridge.update()["state"].toString(), "available");
        QVERIFY(!pane->property("dirty").toBool() && ui.bridge.update()["hasToken"].toBool());
        QVERIFY(token->property("text").toString().isEmpty());
        QVERIFY(!ui.fixture.trace().contains("fake-private-token"));
        QCOMPARE(ui.fixture.operations().last(3), QStringList({"set-update-config", "check-update", "snapshot"}));
        QVERIFY(click(w, "clearUpdateTokenBtn"));
        QVERIFY(pane->property("clearTokenPending").toBool() && ui.bridge.update()["hasToken"].toBool());
        QVERIFY(click(w, "settingsDoneButton"));
        QVERIFY(!ui.visible("settingsDialog") && !ui.visible("unsavedChangesDialog"));
        QVERIFY(click(w, "managedUpdates"));
        QVERIFY(!pane->property("clearTokenPending").toBool() && ui.bridge.update()["hasToken"].toBool());
        QVERIFY(click(w, "updateSourceToggle"));
        QVERIFY(click(w, "clearUpdateTokenBtn"));
        QVERIFY(click(w, "settingsSaveButton"));
        QTRY_VERIFY(!ui.bridge.update()["hasToken"].toBool() && !pane->property("dirty").toBool());
        QVERIFY(ui.visible("settingsDialog"));
        QCOMPARE(ui.fixture.operations().count("check-update"),1);
        QVERIFY(click(w, "settingsSaveCloseButton"));
        QTRY_VERIFY(!ui.visible("settingsDialog"));
        ui.shell.exitApp(); QTRY_COMPARE(ui.stopped.count(), 1);
    }
    void updateDraftConflict() {
        Workbench ui("v4-stale-draft");
        auto *w = ui.window;
        auto &b = ui.bridge;
        QVERIFY(w);
        QTRY_VERIFY(b.update()["updateNegotiated"].toBool());
        const auto original = b.update()["configRevision"].toString();
        QVERIFY(click(w, "openSettings") && click(w, "updateTab"));
        auto *pane = w->findChild<QObject *>("updatePane");
        auto *mirror = w->findChild<QObject *>("updateMirrorInput");
        auto *error = w->findChild<QObject *>("settingsSaveError");
        QVERIFY(pane && mirror && error);
        QTRY_VERIFY(!b.busy());
        const QString address = "https://custom.example/latest.json";
        QVERIFY(mirror->setProperty("text", address));
        // A poll observes another window's save while the mirror draft is open.
        b.notifySystemResume();
        QTRY_COMPARE(b.update()["repo"].toString(), "other/desktop");
        QVERIFY(b.update()["configRevision"] != original);
        QCOMPARE(pane->property("savedRevision").toString(), original);
        QVERIFY(click(w, "autoCheckSwitch"));
        QTRY_VERIFY(!b.update()["autoCheck"].toBool() && !b.busy());
        QCOMPARE(pane->property("savedRevision").toString(), original);
        QVERIFY(click(w, "settingsSaveButton"));
        QTRY_VERIFY(error->property("text").toString().contains("其他窗口"));
        const auto saves = ui.fixture.requests("set-update-config");
        QCOMPARE(saves.size(), 1);
        QCOMPARE(saves.first()["configRevision"].toString(), original);
        QCOMPARE(saves.first()["mirrorUrl"].toString(), address);
        QVERIFY(!saves.first().contains("source") && !saves.first().contains("repo"));
        QCOMPARE(mirror->property("text").toString(), address);
        QVERIFY(pane->property("dirty").toBool());
        QCOMPARE(b.update()["repo"].toString(), "other/desktop");
        QVERIFY(b.update()["mirrorUrl"].toString().isEmpty());

        // A local toggle on the current draft advances only its revision.
        QVERIFY(click(w, "settingsDoneButton"));
        QTRY_VERIFY(!ui.visible("settingsDialog"));
        QVERIFY(click(w, "openSettings") && click(w, "updateTab"));
        QTRY_VERIFY(!b.busy());
        QVERIFY(mirror->setProperty("text", address));
        QVERIFY(click(w, "autoCheckSwitch"));
        QTRY_VERIFY(b.update()["autoCheck"].toBool() && !b.busy());
        const auto current = b.update()["configRevision"];
        QCOMPARE(pane->property("savedRevision"), current);
        QVERIFY(click(w, "settingsSaveButton"));
        QTRY_VERIFY(!pane->property("dirty").toBool());
        const auto finalSave = ui.fixture.requests("set-update-config").last();
        QCOMPARE(finalSave["configRevision"].toString(), current.toString());
        QVERIFY(!finalSave.contains("repo") && !finalSave.contains("source"));
        QCOMPARE(b.update()["repo"].toString(), "other/desktop");
        QCOMPARE(b.update()["mirrorUrl"].toString(), address);
        ui.shell.exitApp();
        QTRY_COMPARE(ui.stopped.size(), 1);
    }
    void updateDefaults() {
        Bridge b;
        QCOMPARE(b.themeMode(), "light");
        QVERIFY(!b.closeModeConfigured());
        QCOMPARE(b.appVersion(), QStringLiteral(LANDREMOTE_VERSION));
        QCOMPARE(b.appCommit(), QStringLiteral(LANDREMOTE_COMMIT));
        QVERIFY(!b.serviceInstalled());
        QVERIFY(!b.serviceRunning());
        QVERIFY(!b.updateEnabled());
        QCOMPARE(b.update()["state"].toString(), "idle");
        QCOMPARE(b.update()["source"].toString(), "github");
        QVERIFY(b.update()["mirrorUrl"].toString().isEmpty() && b.update()["defaultMirrorUrl"].toString().isEmpty());
        QCOMPARE(b.update()["progress"].toInt(), 0);
        QVERIFY(!b.update()["hasToken"].toBool());
        QCOMPARE(b.update()["downloadMode"].toString(), "");
        QCOMPARE(b.update()["activeWorkers"].toInt(), 0);
        QCOMPARE(b.update()["bytesPerSecond"].toDouble(), 0.);
        QVERIFY(!b.update()["handoffCommitted"].toBool() && !b.updateHandoffCommitted());
        QVERIFY(b.bridgeEpoch().isEmpty());
        for (const auto key : {"updateNegotiated", "automationSupported", "boundInstallSupported",
                               "sourceProbeSupported", "signatureVerified", "securityCritical"})
            QVERIFY(!b.update().value(key).toBool());
        QVERIFY(b.setUpdateAutomation({{"autoCheck", false}}).isEmpty());
        QVERIFY(b.probeUpdateSources(true).isEmpty());
        QVERIFY(!b.openUpdateRelease());

        // Exercise future and legacy snapshots without requiring the optional
        // field in the production bridge's update schema.
        QQmlApplicationEngine engine;
        QQmlComponent component(&engine);
        component.setData(R"(
            import QtQuick
            UpdatePane {
                id: testPane
                required property var snapshot
                width: 480; height: 420
                saving: false; generalDirty: false
                updateController: ({updateBlockReason: ""})
                bridge: QtObject {
                    property var update: testPane.snapshot
                    property string appVersion: "1.2.3"
                    property bool updateEnabled: true
                    property bool preferencesAvailable: true
                    property string maintenancePhase: ""
                    function updateMirrorHost(url) { return "" }
                    signal updateOperationReceipt(var receipt)
                }
            }
        )", QUrl("qrc:/desktop/ui/UpdateFixture.qml"));
        QVERIFY2(component.isReady(), qPrintable(component.errorString()));
        auto snapshot = b.update();
        snapshot["state"] = "ready";
        QScopedPointer<QObject> pane(component.createWithInitialProperties({{"snapshot", snapshot}}));
        QVERIFY2(pane, qPrintable(component.errorString()));
        auto *notice = pane->findChild<QQuickItem *>("updateUacFreeNotice");
        QVERIFY(notice && !notice->isVisible());
        for (const auto &flag : QVariantList{false, QStringLiteral("true"), true, false}) {
            snapshot["uacFreeEligible"] = flag;
            QVERIFY(pane->setProperty("snapshot", snapshot));
            QCOMPARE(notice->isVisible(), flag.metaType().id() == QMetaType::Bool && flag.toBool());
        }
        QCOMPARE(notice->property("text").toString(), "将通过系统服务静默安装，无需管理员确认");
    }
    void updateToolbar() {
        Workbench ui("v4-toolbar");
        auto *w = ui.window;
        auto &b = ui.bridge;
        QVERIFY(w);
        auto *top = w->findChild<QQuickItem *>("topUpdateButton");
        auto *theme = w->findChild<QQuickItem *>("themeToggleButton");
        auto *progress = w->findChild<QQuickItem *>("topUpdateProgress");
        auto *tray = ui.shell.findChild<QAction *>("trayUpdates");
        QVERIFY(top && theme && progress && tray);
        QSignalSpy checks(&ui.shell, &Shell::updatesRequested), installs(&ui.shell, &Shell::installUpdateRequested);
        QTRY_VERIFY(b.update()["updateNegotiated"].toBool());
        const auto snapshots = ui.fixture.requests("snapshot");
        QVERIFY(snapshots.size() >= 2);
        QCOMPARE(snapshots[0].size(), 2);
        QCOMPARE(snapshots[1]["updateSchema"].toInt(), 4);
        QVERIFY(!top->isVisible() && tray->isEnabled());
        QCOMPARE(tray->text(), "检查更新…");
        ui.shell.hideToTray();
        QVERIFY(!w->isVisible());
        tray->trigger();
        QCOMPARE(checks.size(), 1);
        QVERIFY(w->isVisible() && ui.visible("updatePane"));
        QTRY_COMPARE(b.update()["state"].toString(), "checking");
        QVERIFY(!top->isVisible());
        QTRY_COMPARE(b.update()["state"].toString(), "available");
        QVERIFY(b.update()["downloadDeferred"].toBool() && top->isVisible() && top->isEnabled());
        QVERIFY(b.requestUpdateDownload("").isEmpty());
        QVERIFY(ui.visible("topUpdateSecurityIndicator") && ui.visible("updateSecurityBanner"));
        QCOMPARE(w->findChild<QObject *>("updateSecurityBanner")->property("text").toString(),
                 "此版本包含重要安全修复，建议尽快更新。");
        auto *notes = w->findChild<QQuickItem *>("releaseNotes");
        QVERIFY(notes && notes->isVisible());
        QCOMPARE(notes->property("text").toString(), "摘要 <b>纯文本</b>");
        QCOMPARE(notes->property("textFormat").toInt(), int(Qt::PlainText));
        // Intercept HTTPS even if the URL allowlist regresses. Tests must never launch a browser.
        QDesktopServices::setUrlHandler("https", this, "unexpectedReleaseUrl");
        const auto restore = qScopeGuard([] { QDesktopServices::unsetUrlHandler("https"); });
        QVERIFY(!b.openUpdateRelease());
        QVERIFY(click(w, "openReleaseNotesBtn"));
        QVERIFY(ui.visible("updateReleaseLinkError"));
        saveFixtureImage(w, "update-critical-details.png");
        QVERIFY(click(w, "settingsDoneButton"));
        QTRY_VERIFY(!ui.visible("settingsDialog"));
        saveFixtureImage(w, "update-toolbar-light.png");
        b.setThemeMode("dark");
        QTRY_COMPARE(b.themeMode(), "dark");
        w->resize(540, 500);
        QTRY_VERIFY(top->property("compact").toBool());
        QTRY_VERIFY(top->width() > 0 && top->width() <= 56 && top->x() + top->width() < theme->x());
        QVERIFY(top->mapToScene({}).x() > 145);
        saveFixtureImage(w, "update-toolbar-dark-compact.png");
        w->resize(1000, 720);
        QVERIFY(click(w, "topUpdateButton"));
        QVERIFY(!w->property("installAfterDownload").toBool());
        const auto requestId = w->property("intentRequestId").toString();
        QCOMPARE(requestId.size(), 32);
        QTRY_VERIFY(w->property("installAfterDownload").toBool());
        QCOMPARE(w->property("intentBridgeEpoch").toString(), b.bridgeEpoch());
        QCOMPARE(w->property("intentReleaseId"), b.update()["releaseId"]);
        QCOMPARE(w->property("intentDownloadId"), b.update()["downloadId"]);
        QCOMPARE(ui.fixture.requests("download-update").last()["requestId"].toString(), requestId);
        QVERIFY(progress->isVisible());
        QCOMPARE(progress->property("text").toString(), "50%");
        QVERIFY(click(w, "topUpdateButton"));
        QVERIFY(ui.visible("updatePane"));
        QTRY_COMPARE(progress->property("text").toString(), "校验中");
        QVERIFY(click(w, "settingsDoneButton"));
        QTRY_VERIFY(ui.visible("updateConfirmDialog"));
        QVERIFY(w->property("otherModal").toBool() && !w->property("installAfterDownload").toBool());
        QCOMPARE(ui.fixture.operations().count("prepare-update"), 1);
        QVERIFY(QMetaObject::invokeMethod(w, "requestClose"));
        QTRY_VERIFY(!ui.visible("updateConfirmDialog"));
        QVERIFY(!ui.fixture.operations().contains("apply-update"));
        QCOMPARE(tray->text(), "重启以更新 (v1.3.0)");
        QVERIFY(tray->isEnabled() && !progress->isVisible() && top->isEnabled());

        // Neither the tray nor the title bar may apply other drafts implicitly.
        QVERIFY(click(w, "openSettings") && click(w, "settingsHostClipboardAllowed"));
        tray->trigger();
        QCOMPARE(installs.size(), 1);
        QTRY_VERIFY(ui.visible("updatePane") && !b.busy());
        QVERIFY(!ui.fixture.operations().contains("set-host-clipboard-allowed"));
        QCOMPARE(ui.fixture.operations().count("prepare-update"), 1);
        QVERIFY(click(w, "settingsDoneButton"));
        QVERIFY(click(w, "topUpdateButton"));
        QTRY_VERIFY(ui.visible("updateConfirmDialog"));
        QCOMPARE(w->property("installOrigin").toString(), "toolbar");
        QVERIFY(click(w, "updateConfirmCancelButton"));
        ui.shell.hideToTray();
        tray->trigger();
        QCOMPARE(installs.size(), 2);
        QCOMPARE(checks.size(), 1);
        QTRY_VERIFY(w->isVisible() && ui.visible("updateConfirmDialog"));
        QCOMPARE(w->property("installOrigin").toString(), "tray");
        QVERIFY(click(w, "updateConfirmProceedButton"));
        QTRY_COMPARE(b.update()["state"].toString(), "authorizing");
        QVERIFY(top->isVisible() && !top->isEnabled() && !tray->isEnabled());
        QCOMPARE(tray->text(), "正在安装更新…");
        tray->trigger();
        QCOMPARE(installs.size(), 2);
        QCOMPARE(checks.size(), 1);
        QTRY_COMPARE(ui.stopped.size(), 1);
    }
    void updateIntent_data() {
        QTest::addColumn<QByteArray>("scenario");
        for (const auto *name : {"rejected", "preempt", "lost-child", "automatic", "update-recovery",
                                 "changed-download", "update-late", "update-unbound", "unsigned", "recovery-reboot", "unknown", "hidden"})
            QTest::newRow(name) << QByteArray(name);
    }
    void updateIntent() {
        QFETCH(QByteArray, scenario);
        Workbench ui("v4-" + scenario);
        auto *w = ui.window;
        auto &b = ui.bridge;
        QVERIFY(w);
        QTRY_VERIFY(b.update()["updateNegotiated"].toBool());
        QSignalSpy receipts(&b, &Bridge::updateOperationReceipt);
        int prepares = 0;
        if (scenario == "automatic" || scenario == "update-recovery") {
            if (scenario == "automatic") QCOMPARE(b.update()["state"].toString(), "downloading");
            QTRY_COMPARE(b.update()["state"].toString(), "ready");
            QCOMPARE(b.update()["operationOrigin"].toString(), scenario == "automatic" ? "automatic" : "recovery");
        } else if (scenario == "update-late" || scenario == "update-unbound") {
            prepares = 1;
            QSignalSpy prepared(&b, &Bridge::updatePreflightReady);
            QVERIFY(click(w, "openSettings") && click(w, "updateTab"));
            QTRY_VERIFY(!b.busy());
            QVERIFY(click(w, "applyUpdateBtn"));
            QVERIFY(!w->property("preflightRequestId").toString().isEmpty());
            if (scenario == "update-late") {
                QVERIFY(click(w, "generalTab"));
                QVERIFY(w->property("preflightRequestId").toString().isEmpty());
                QVERIFY(click(w, "updateTab"));
                QVERIFY(ui.visible("updatePane") && prepared.isEmpty());
            }
            QTRY_COMPARE(prepared.size(), 1);
            QCOMPARE(prepared.first().first().toMap()["blocked"].toBool(), scenario == "update-unbound");
        } else if (scenario == "hidden") {
            b.setUpdateConfig("test/error", "", false);
            QTRY_COMPARE(b.update()["state"].toString(), "error");
            QVERIFY(!ui.visible("topUpdateButton"));
            b.setUpdateConfig("test/current", "", false);
            QTRY_COMPARE(b.update()["state"].toString(), "idle");
            b.checkUpdate();
            QTRY_COMPARE(b.update()["state"].toString(), "up_to_date");
            QVERIFY(!ui.visible("topUpdateButton"));
        } else if (scenario == "unsigned") {
            QVERIFY(click(w, "openSettings") && click(w, "updateTab"));
            QVERIFY(b.update()["securityCritical"].toBool() && !b.update()["signatureVerified"].toBool());
            QVERIFY(!ui.visible("topUpdateSecurityIndicator") && !ui.visible("updateSecurityBanner"));
            QTRY_VERIFY(!b.busy());
            QVERIFY(b.update()["releaseId"].toString().isEmpty());
            QVERIFY(b.requestUpdatePreflight("").isEmpty() && b.requestUpdateApply("", "", false).isEmpty());
            receipts.clear();
            QCOMPARE(w->findChild<QObject *>("downloadUpdateBtn")->property("text").toString(), "下载更新");
            QVERIFY(click(w, "downloadUpdateBtn"));
            QTRY_COMPARE(receipts.size(), 1);
            const auto receipt = receipts.first().first().toMap();
            QCOMPARE(receipt["operation"].toString(), "download-update");
            QCOMPARE(receipt["status"].toString(), "accepted");
            QCOMPARE(receipt["downloadId"].toString().size(), 32);
            QCOMPARE(receipt["downloadId"], b.update()["downloadId"]);
            QCOMPARE(ui.fixture.requests("download-update").first()["releaseId"], QJsonValue(""));
            QVERIFY(w->property("installOrigin").toString().isEmpty());
            QTRY_COMPARE(b.update()["state"].toString(), "ready");
            QCOMPARE(b.update()["releaseId"].toString().size(), 64);
            QVERIFY(b.requestUpdatePreflight("").isEmpty());
        } else if (scenario == "recovery-reboot") {
            QVERIFY(click(w, "openSettings") && click(w, "updateTab"));
            QCOMPARE(b.update()["installOutcome"].toString(), "recovery_failed");
            QVERIFY(ui.visible("updateInstallNotice"));
            const auto notice = w->findChild<QObject *>("updateInstallNotice")->property("text").toString();
            QVERIFY(notice.contains("服务恢复失败") && notice.contains("重启 Windows"));
        } else if (scenario == "unknown") {
            QCOMPARE(b.update()["state"].toString(), "outcome_unknown");
            QVERIFY(click(w, "openSettings") && click(w, "updateTab"));
            QVERIFY(ui.visible("updateInstallNotice") && ui.visible("recheckInstallBtn"));
            QTRY_VERIFY(!b.busy());
            QVERIFY(click(w, "recheckInstallBtn"));
            QTRY_COMPARE(ui.fixture.operations().count("check-update"), 1);
        } else {
            if (scenario == "preempt") {
                b.startDevice("synthetic-id", true);
                QTRY_VERIFY(w->property("viewer").value<QQuickWindow *>());
            }
            QVERIFY(click(w, "topUpdateButton"));
            const auto requestId = w->property("intentRequestId").toString();
            QVERIFY(!requestId.isEmpty() && !w->property("installAfterDownload").toBool());
            if (scenario == "preempt") b.stopViewer();
            QTRY_VERIFY(!receipts.isEmpty());
            const auto receipt = receipts.first().first().toMap();
            QCOMPARE(receipt["requestId"].toString(), requestId);
            if (scenario == "changed-download") {
                QCOMPARE(receipt["status"].toString(), "accepted");
                QVERIFY(w->property("installAfterDownload").toBool());
                QTRY_COMPARE(b.update()["state"].toString(), "ready");
                QVERIFY(receipt["downloadId"] != b.update()["downloadId"]);
            } else {
                QVERIFY(receipt["status"] == "rejected" || receipt["status"] == "cancelled");
                if (scenario == "preempt") QTRY_VERIFY(ui.fixture.operations().contains("stop-viewer"));
                if (scenario == "lost-child") QTRY_VERIFY(b.bridgeEpoch().isEmpty());
            }
        }
        QCoreApplication::processEvents();
        QVERIFY(!w->property("installAfterDownload").toBool() && w->property("installOrigin").toString().isEmpty());
        QVERIFY(!ui.visible("updateConfirmDialog"));
        QCOMPARE(ui.fixture.operations().count("prepare-update"), prepares);
        QVERIFY(!ui.fixture.operations().contains("apply-update"));
        ui.shell.exitApp();
        QTRY_COMPARE(ui.stopped.size(), 1);
    }
    void updateBackground_data() {
        QTest::addColumn<QByteArray>("scenario");
        QTest::newRow("available") << QByteArray("v4-background");
        QTest::newRow("ready") << QByteArray("v4-update-background");
    }
    void updateBackground() {
        QFETCH(QByteArray, scenario);
        Workbench ui(scenario);
        auto *w = ui.window;
        auto &b = ui.bridge;
        QVERIFY(w);
        QTRY_VERIFY(b.update()["updateNegotiated"].toBool());
        QVERIFY(b.update()["checkingInBackground"].toBool());
        const auto hint = QStringLiteral("正在后台复查更新…");
        auto *top = w->findChild<QQuickItem *>("topUpdateButton");
        auto *tip = w->findChild<QObject *>("topUpdateTip");
        auto *tray = ui.shell.findChild<QAction *>("trayUpdates");
        QVERIFY(top && top->isVisible() && !top->isEnabled() && tip && tray && !tray->isEnabled());
        QCOMPARE(tip->property("text").toString(), hint);
        QVERIFY(click(w, "openSettings") && click(w, "updateTab"));
        QTRY_VERIFY(!b.busy());
        QCOMPARE(w->findChild<QObject *>("updateMessage")->property("text").toString(), hint);
        QVERIFY(!click(w, "checkUpdateBtn") && !click(w, "downloadUpdateBtn") && !click(w, "applyUpdateBtn"));
        b.checkUpdate();
        b.downloadUpdate();
        b.prepareUpdate();
        ui.shell.exitApp();
        QTRY_COMPARE(ui.stopped.size(), 1);
        for (const auto *op : {"check-update", "download-update", "prepare-update", "apply-update"})
            QVERIFY(!ui.fixture.operations().contains(op));
    }
    void updateReleaseRepo_data() {
        QTest::addColumn<QByteArray>("scenario");
        for (const auto *name : {"v4-release-auto", "v4-release-missing", "release-missing"})
            QTest::newRow(name) << QByteArray(name);
    }
    void updateReleaseRepo() {
        QFETCH(QByteArray, scenario);
        Workbench ui(scenario);
        auto &b = ui.bridge;
        QVERIFY(ui.window);
        QTRY_VERIFY(b.preferencesAvailable());
        if (scenario == "v4-release-auto") {
            b.setUpdateConfig("auto", {}, {}, "", false, b.update()["configRevision"].toString());
            QTRY_COMPARE(b.update()["source"].toString(), "auto");
            b.checkUpdate();
            QTRY_COMPARE(b.update()["state"].toString(), "available");
            QCOMPARE(b.update()["releaseRepo"].toString(), "official/desktop");
        }
        QCOMPARE(b.update()["repo"].toString(), "test/desktop");
        openedRelease.clear();
        QDesktopServices::setUrlHandler("https", this, "captureReleaseUrl");
        const auto restore = qScopeGuard([] { QDesktopServices::unsetUrlHandler("https"); });
        const bool expected = scenario != "v4-release-missing";
        QCOMPARE(b.openUpdateRelease(), expected);
        QCOMPARE(openedRelease.toString(), expected ? b.update()["releaseUrl"].toString() : QString{});
        ui.shell.exitApp();
        QTRY_COMPARE(ui.stopped.size(), 1);
    }
    void updateAutomationShutdown() {
        Workbench ui("v4-automation-shutdown");
        auto &b = ui.bridge;
        QTRY_VERIFY(b.update()["updateNegotiated"].toBool());
        QSignalSpy receipts(&b, &Bridge::updateOperationReceipt);
        QVERIFY(!b.setUpdateAutomation({{"autoDownload",false}}).isEmpty());
        QTRY_COMPARE(ui.fixture.requests("set-update-automation").size(), 1);
        // Both replies take three seconds. Quit immediately with two more toggles queued.
        QVERIFY(!b.setUpdateAutomation({{"autoDownload",true}}).isEmpty());
        const auto last = b.setUpdateAutomation({{"autoCheck",false}});
        QVERIFY(!last.isEmpty());
        ui.shell.exitApp();
        QTRY_COMPARE(ui.stopped.size(), 1);
        const auto writes = ui.fixture.requests("set-update-automation");
        QCOMPARE(writes.size(), 2);
        QCOMPARE(writes.last()["autoDownload"], QJsonValue(true));
        QCOMPARE(writes.last()["autoCheck"], QJsonValue(false));
        QVERIFY(writes.first()["configRevision"] != writes.last()["configRevision"]);
        QVERIFY(!receipts.isEmpty());
        const auto receipt = receipts.last().first().toMap();
        QCOMPARE(receipt["requestId"].toString(), last);
        QVERIFY(receipt["persisted"].toBool());
        QCOMPARE(ui.fixture.operations().last(), "quit");
    }
    void updateAutomation() {
        Workbench ui("v4-automation");
        auto *w = ui.window;
        auto &b = ui.bridge;
        auto &f = ui.fixture;
        QVERIFY(w);
        QTRY_VERIFY(b.update()["updateNegotiated"].toBool());
        QSignalSpy receipts(&b, &Bridge::updateOperationReceipt);
        QVERIFY(click(w, "openSettings") && click(w, "settingsHostClipboardAllowed"));
        QVERIFY(click(w, "updateTab"));
        QTRY_COMPARE(receipts.size(), 1);
        QCOMPARE(f.requests("probe-update-sources").size(), 1);
        QCOMPARE(f.requests("probe-update-sources").first()["manual"], QJsonValue(false));
        QCOMPARE(b.update()["source"].toString(), "auto");
        auto item = [w](const char *name) { return w->findChild<QQuickItem *>(name); };
        auto *check = item("autoCheckSwitch"), *download = item("autoDownloadSwitch");
        auto *pane = item("updatePane"), *repo = item("updateRepoInput"), *token = item("updateTokenInput");
        auto *mirror = item("updateMirrorInput"), *mirrorLatency = item("updateMirrorLatency");
        auto *githubLatency = item("updateGitHubLatency");
        QVERIFY(check && download && pane && repo && token && mirror && mirrorLatency && githubLatency);
        QVERIFY(!mirrorLatency->isVisible() && !ui.visible("probeUpdateSourcesBtn"));
        QVERIFY(click(w, "updateDetailsToggle"));
        QVERIFY(mirrorLatency->isVisible() && githubLatency->isVisible());
        QCOMPARE(mirrorLatency->property("text").toString(), "186 ms · 快");
        QCOMPARE(githubLatency->property("text").toString(), "520 ms · 一般");
        QVERIFY(click(w, "probeUpdateSourcesBtn"));
        QTRY_COMPARE(receipts.size(), 2);
        QCOMPARE(f.requests("probe-update-sources").last()["manual"], QJsonValue(true));
        QVERIFY(click(w, "updateDetailsToggle") && !ui.visible("probeUpdateSourcesBtn"));
        QVERIFY(click(w, "updateSourceToggle"));
        QVERIFY(ui.visible("updateAutoChoice") && ui.visible("updateGitHubChoice") && ui.visible("updateMirrorChoice"));
        QVERIFY(!mirror->isVisible() && !repo->isVisible() && !token->isVisible());
        saveFixtureImage(w, "update-source-automatic.png");
        QVERIFY(click(w, "updateGitHubChoice"));
        QVERIFY(repo->setProperty("text", "org/unsaved") && token->setProperty("text", "unsaved-secret"));
        QVERIFY(click(w, "updateMirrorChoice"));
        QVERIFY(mirror->setProperty("text", "https://custom.example/latest.json"));
        QVERIFY(click(w, "updateAutoChoice"));
        QVERIFY(!mirror->isVisible() && !repo->isVisible() && !token->isVisible());
        QVERIFY(click(w, "updateMirrorChoice"));

        // Keep an ordinary save and another audio refresh queued while both switches turn off.
        QVERIFY(check->property("checked").toBool() && download->property("checked").toBool());
        b.listAudioOutputs();
        b.setThemeMode("dark");
        QVERIFY(b.busy());
        QVERIFY(click(w, "autoDownloadSwitch") && click(w, "autoCheckSwitch"));
        b.listAudioOutputs();
        QTRY_COMPARE(b.themeMode(), "dark");
        const auto changes = f.requests("set-update-automation");
        QCOMPARE(changes.size(), 1);
        QCOMPARE(changes.first()["autoCheck"], QJsonValue(false));
        QCOMPARE(changes.first()["autoDownload"], QJsonValue(false));
        QVERIFY(f.operations().indexOf("set-update-automation") < f.operations().indexOf("set-theme-mode"));
        QVERIFY(!b.update()["autoCheck"].toBool() && !b.update()["autoDownload"].toBool());
        QVERIFY(!download->isEnabled() && !download->property("checked").toBool());
        QVERIFY(click(w, "autoCheckSwitch"));
        QTRY_VERIFY(b.update()["autoCheck"].toBool() && download->isEnabled());
        QVERIFY(click(w, "autoDownloadSwitch"));
        QTRY_VERIFY(b.update()["autoDownload"].toBool());
        QVERIFY(click(w, "autoCheckSwitch"));
        QTRY_VERIFY(!b.update()["autoCheck"].toBool());
        QVERIFY(!download->isEnabled() && download->property("checked").toBool());
        QVERIFY(!b.update()["autoDownloadEffective"].toBool());
        QVERIFY(pane->property("dirty").toBool() && pane->property("generalDirty").toBool());
        QCOMPARE(pane->property("source").toString(), "mirror");
        QCOMPARE(repo->property("text").toString(), "org/unsaved");
        QCOMPARE(token->property("text").toString(), "unsaved-secret");
        QCOMPARE(mirror->property("text").toString(), "https://custom.example/latest.json");
        QVERIFY(!f.trace().contains("unsaved-secret"));
        QVERIFY(!f.operations().contains("set-update-config") && !f.operations().contains("set-host-clipboard-allowed"));

        QVERIFY(click(w, "autoCheckSwitch"));
        QTRY_VERIFY(b.update()["autoCheck"].toBool());
        const auto before = f.requests("set-update-automation").size();
        b.listAudioOutputs();
        QVERIFY(click(w, "autoCheckSwitch"));
        ui.shell.exitApp();
        QTRY_COMPARE(ui.stopped.count(), 1);
        const auto saved = f.requests("set-update-automation");
        QCOMPARE(saved.size(), before + 1);
        QCOMPARE(saved.last()["autoCheck"], QJsonValue(false));
        QVERIFY(f.operations().lastIndexOf("set-update-automation") < f.operations().indexOf("quit"));
        const auto id = saved.last()["requestId"].toString();
        QVERIFY(std::any_of(receipts.cbegin(), receipts.cend(), [&id](const QList<QVariant> &args) {
            const auto receipt = args.first().toMap();
            return receipt["requestId"] == id && receipt["persisted"].toBool();
        }));
    }
    void updateResume() {
        Workbench ui("v4-resume");
        QTRY_VERIFY(ui.bridge.update()["updateNegotiated"].toBool());
        RestartManagerFilter filter(ui.shell);
        MSG resume{};
        resume.message = WM_POWERBROADCAST;
        resume.wParam = PBT_APMRESUMEAUTOMATIC;
        qintptr result = 37;
        QVERIFY(!filter.nativeEventFilter("other", &resume, &result));
        for (auto type : {"windows_generic_MSG", "windows_dispatcher_MSG"}) {
            ui.bridge.setThemeMode(type == QByteArray("windows_generic_MSG") ? "dark" : "light");
            const auto before = ui.fixture.requests("snapshot").size();
            QVERIFY(!filter.nativeEventFilter(type, &resume, &result));
            QCOMPARE(result, 37);
            QTRY_VERIFY(ui.fixture.requests("snapshot").size() > before);
            const auto snapshot = ui.fixture.requests("snapshot").last();
            QCOMPARE(snapshot["updateSchema"].toInt(), 4);
            QCOMPARE(snapshot["updateResume"], QJsonValue(true));
        }
        QCOMPARE(ui.fixture.operations().count("set-theme-mode"), 2);
        ui.shell.exitApp();
        QTRY_COMPARE(ui.stopped.size(), 1);
    }
    void updateLegacy() {
        Workbench ui("empty");
        auto *w = ui.window;
        auto &b = ui.bridge;
        QVERIFY(w);
        QTRY_VERIFY(b.preferencesAvailable());
        QVERIFY(!b.update()["updateNegotiated"].toBool());
        QVERIFY(click(w, "openSettings") && click(w, "updateTab") && click(w, "updateSourceToggle"));
        for (const auto name : {"autoCheckSwitch", "autoDownloadSwitch"}) {
            auto *control = w->findChild<QQuickItem *>(name);
            QVERIFY(control && !control->isEnabled());
        }
        QVERIFY(!ui.visible("updateAutoChoice") && !ui.visible("probeUpdateSourcesBtn"));
        QVERIFY(ui.visible("updateGitHubChoice") && ui.visible("updateMirrorChoice"));
        QVERIFY(b.setUpdateAutomation({{"autoCheck", false}}).isEmpty());
        QVERIFY(b.probeUpdateSources(true).isEmpty());
        b.notifySystemResume();
        QTRY_VERIFY(!b.busy());
        QVERIFY(click(w, "checkUpdateBtn"));
        QTRY_COMPARE(b.update()["state"].toString(), "available");
        QVERIFY(click(w, "downloadUpdateBtn"));
        QTRY_COMPARE(b.update()["state"].toString(), "downloading");
        QVERIFY(!w->property("installAfterDownload").toBool());
        QTRY_COMPARE(b.update()["state"].toString(), "ready");
        QVERIFY(!ui.fixture.operations().contains("prepare-update"));
        QVERIFY(click(w, "applyUpdateBtn"));
        QTRY_COMPARE(ui.stopped.size(), 1);
        QCOMPARE(ui.fixture.operations().count("apply-update"), 1);
        const auto trace = ui.fixture.trace();
        for (const auto field : {"updateSchema", "requestId", "releaseId", "downloadId", "preflightId",
                                 "updateResume", "probe-update-sources", "set-update-automation"})
            QVERIFY2(!trace.contains(field), field);
    }
    void updateWorkflow_data() {
        QTest::addColumn<QByteArray>("scenario");
        for (const auto *scenario : {"ok", "viewer", "empty", "resident", "unsaved", "update-invalid",
                                     "update-retry", "update-legacy", "update-committed"})
            QTest::newRow(scenario) << QByteArray(scenario);
    }
    void updateWorkflow() {
        QFETCH(QByteArray, scenario);
        if (scenario == "update-committed") {
            // Without a shell, keep polling after the explicit apply reply.
            // A subsequent committed snapshot must not emit a second launch.
            Fixture f(scenario);
            Bridge b;
            QSignalSpy launches(&b, &Bridge::updateLaunching);
            b.open(f.dir.path());
            QTRY_COMPARE(b.update()["state"].toString(), "ready");
            b.applyUpdate();
            QTRY_COMPARE(launches.size(), 1);
            QVERIFY(b.updateHandoffCommitted() && !b.update()["handoffCommitted"].toBool());
            QTRY_VERIFY_WITH_TIMEOUT(b.update()["handoffCommitted"].toBool(), 1500);
            QCOMPARE(launches.size(), 1);
            QVERIFY(b.waitForShutdown());
            return;
        }
        const bool legacy = scenario == "update-legacy";
        Workbench ui(legacy ? scenario : "v4-" + scenario);
        auto &f = ui.fixture;
        auto &b = ui.bridge;
        auto *window = ui.window;
        QVERIFY(window);
        QSignalSpy launching(&b, &Bridge::updateLaunching);
        QSignalSpy preflight(&b, &Bridge::updatePreflightReady);
        QSignalSpy closing(&ui.shell, &Shell::shuttingDown);
        QTRY_VERIFY(b.preferencesAvailable());
        QTRY_COMPARE(b.update()["updateNegotiated"].toBool(), !legacy);
        QTRY_COMPARE(b.update()["currentVersion"].toString(), "1.2.3");
        QCOMPARE(b.appVersion(), QStringLiteral(LANDREMOTE_VERSION));
        QVERIFY(!window->findChild<QQuickItem *>("versionChip"));
        QCOMPARE(b.appCommit(), "abc1234");
        QCOMPARE(b.serviceInstalled(), scenario == "ok" || scenario == "resident");
        QCOMPARE(b.serviceRunning(), scenario == "resident");
        QCOMPARE(b.available(), scenario != "resident");

        if (scenario == "ok" || scenario == "resident") {
            // An unrelated, failed reply carrying update_launching cannot close the app.
            b.setUpdateConfig("test/error", "secret-token", false);
            QTRY_COMPARE(b.update()["state"].toString(), "error");
            QCOMPARE(launching.count(), 0);
            QCOMPARE(ui.stopped.count(), 0);
            QVERIFY(!f.trace().contains("secret-token"));
            b.setUpdateConfig("test/private", "ghp_secret_value", false);
            QTRY_COMPARE(b.update()["repo"].toString(), "test/private");
            QVERIFY(b.update()["hasToken"].toBool());
            QVERIFY(!b.update().contains("token"));
            QVERIFY(!QJsonDocument::fromVariant(b.update()).toJson().contains("ghp_secret_value"));
            QVERIFY(!f.trace().contains("ghp_secret_value"));
            b.setUpdateConfig("test/private", "", true);
            QTRY_VERIFY(!b.update()["hasToken"].toBool());
        }
        if (!scenario.startsWith("update-")) {
            b.checkUpdate();
            QTRY_COMPARE(b.update()["state"].toString(), "checking");
            QTRY_COMPARE_WITH_TIMEOUT(b.update()["state"].toString(), "available", 1500);
        }
        QCOMPARE(b.update()["latestVersion"].toString(), "1.3.0");
        if (scenario == "viewer") {
            b.setThemeMode("dark");
            QTRY_COMPARE(b.themeMode(), "dark");
            window->resize(window->minimumSize());
        }
        QVERIFY(ui.visible("topUpdateButton"));
        const auto showUpdates = [window] {
            if (!click(window, "openSettings")) return false;
            auto *selector = window->findChild<QQuickItem *>("settingsPageSelector");
            return selector && selector->isVisible() ? chooseOption(selector, "检查更新") : click(window, "updateTab");
        };
        QVERIFY(showUpdates());
        QTRY_VERIFY(ui.visible("settingsDialog") && ui.visible("updatePane"));
        QTRY_VERIFY(!b.busy());
        const auto *version = window->findChild<QQuickItem *>("updateVersion");
        QVERIFY(version && version->isVisible());
        const auto *autoCheck = window->findChild<QQuickItem *>("autoCheckSwitch");
        QVERIFY(autoCheck && autoCheck->isVisible());
        QTRY_VERIFY(version->mapToScene({}).y() < autoCheck->mapToScene({}).y());
        QCOMPARE(version->property("text").toString(),
                 (b.appVersion().startsWith("v") ? "" : "v") + b.appVersion() + " · " + b.appCommit());
        auto *pane = window->findChild<QQuickItem *>("updatePane");
        auto *confirm = window->findChild<QObject *>("updateConfirmDialog");
        QVERIFY(pane && confirm && confirm->property("modal").toBool());
        QSignalSpy opened(confirm, SIGNAL(opened()));
        auto label = [window](const char *name) {
            auto *item = window->findChild<QQuickItem *>(name);
            return item && item->isVisible() ? item->property("text").toString() : QString{};
        };
        if (scenario == "unsaved") {
            QVERIFY(click(window, "generalTab"));
            QVERIFY(click(window, "settingsHostClipboardAllowed"));
            QVERIFY(click(window, "updateTab"));
            QTRY_VERIFY(!b.busy());
        }
        if (!scenario.startsWith("update-")) {
            QCOMPARE(settingsPrimaries(window), QStringList{"downloadUpdateBtn"});
            QCOMPARE(label("updateMessage").contains("下载并校验后将自动重启以更新。"), scenario != "unsaved");
            if (scenario == "ok") saveFixtureImage(window, "synthetic-updates.png");
            QVERIFY(click(window, "downloadUpdateBtn"));
            QVERIFY(!window->property("installAfterDownload").toBool());
            QTRY_COMPARE(b.update()["state"].toString(), "downloading");
            auto *details = window->findChild<QObject *>("updateDetailsToggle");
            QVERIFY(details && details->property("expanded").toBool());
            QCOMPARE(window->property("installAfterDownload").toBool(), scenario != "unsaved");
            QCOMPARE(label("updateSize"), "32.0 MB / 64.0 MB");
            QCOMPARE(label("updateCancelButton"), "取消下载");
            if (scenario == "empty") {
                QCOMPARE(label("updateSpeed"), "820.0 KB/s");
                QVERIFY(!ui.visible("updateWorkers"));
            } else {
                QCOMPARE(label("updateSpeed"), "12.4 MB/s");
                QCOMPARE(label("updateWorkers"), "4 线程");
            }
            if (scenario == "ok") {
                QVERIFY(settingsPrimaries(window).isEmpty());
                saveFixtureImage(window, "update-download.png");
                b.listAudioOutputs();
                b.setThemeMode(b.themeMode());
                QVERIFY(b.busy());
                QVERIFY(click(window, "updateCancelButton"));
                QVERIFY(!window->property("installAfterDownload").toBool());
                QTRY_COMPARE(b.update()["state"].toString(), "available");
                QTRY_VERIFY(!b.busy());
                QCOMPARE(f.operations().count("cancel-update"), 1);
                QVERIFY(f.operations().indexOf("cancel-update") < f.operations().indexOf("set-theme-mode"));
                QVERIFY(!f.operations().contains("prepare-update"));
                QVERIFY(!ui.visible("updateCancelButton") && !ui.visible("updateProgress"));
                QVERIFY(!ui.visible("updateSpeed") && !ui.visible("updateWorkers"));
                QVERIFY(click(window, "downloadUpdateBtn"));
                QVERIFY(!window->property("installAfterDownload").toBool());
                QTRY_VERIFY(window->property("installAfterDownload").toBool());
            }
            QTRY_COMPARE_WITH_TIMEOUT(b.update()["progress"].toInt(), 99, 1500);
            QCOMPARE(label("updateMessage"), "正在校验安装包…");
            QVERIFY(!ui.visible("updateSpeed") && !ui.visible("updateWorkers"));
            QVERIFY(!f.operations().contains("prepare-update"));
            if (scenario == "viewer") {
                QVERIFY(click(window, "settingsDoneButton"));
                QTRY_VERIFY(!ui.visible("settingsDialog"));
                QVERIFY(!window->property("installAfterDownload").toBool());
            }
            // With no session the ready state can pass between two event loop iterations.
            QTRY_COMPARE_WITH_TIMEOUT(b.update()["progress"].toInt(), 100, 1500);
        }
        if (scenario != "empty") QCOMPARE(b.update()["state"].toString(), "ready");
        QCOMPARE(b.update()["progress"].toInt(), 100);
        if (scenario == "unsaved") {
            QTRY_VERIFY(!window->property("installAfterDownload").toBool());
            QCOMPARE(label("updateMessage"), "安装前请先应用或放弃其他设置的改动。");
            QCOMPARE(label("applyUpdateBtn"), "重启以更新");
            QCOMPARE(label("settingsSaveButton"), "应用");
            QCOMPARE(settingsPrimaries(window), QStringList{"settingsSaveCloseButton"});
            QVERIFY(click(window, "settingsSaveButton"));
            QTRY_COMPARE(settingsPrimaries(window), QStringList{"applyUpdateBtn"});
            QVERIFY(ui.visible("settingsDialog") && !pane->property("generalDirty").toBool());
            QCOMPARE(f.operations().count("set-host-clipboard-allowed"), 1);
            QVERIFY(!b.busy() && !f.operations().contains("prepare-update"));
            QVERIFY(!f.operations().contains("apply-update"));
            ui.shell.exitApp();
            QTRY_COMPARE(ui.stopped.count(), 1);
            return;
        }
        if (scenario == "viewer") {
            QVERIFY(!b.busy() && !f.operations().contains("prepare-update"));
            QVERIFY(showUpdates());
            QTRY_VERIFY(ui.visible("updatePane") && !b.busy());
            saveFixtureImage(window, "update-ready-dark.png");
            b.startDevice("synthetic-id", true);
            QTRY_VERIFY(window->property("viewer").value<QQuickWindow *>());
        }
        if (scenario == "viewer" || scenario.startsWith("update-")) {
            QVERIFY(!window->property("installAfterDownload").toBool());
            QVERIFY(!b.busy() && !f.operations().contains("prepare-update"));
            QVERIFY(!f.operations().contains("apply-update"));
            QCOMPARE(settingsPrimaries(window), QStringList{"applyUpdateBtn"});
            if (scenario == "update-retry") {
                // Leaving settings before a safe preflight reply must still prevent installation.
                QVERIFY(click(window, "applyUpdateBtn"));
                QVERIFY(!window->property("preflightRequestId").toString().isEmpty());
                QVERIFY(click(window, "settingsDoneButton"));
                QTRY_COMPARE(preflight.size(), 1);
                QVERIFY(!ui.visible("settingsDialog") && !b.busy() && !f.operations().contains("apply-update"));
                QVERIFY(showUpdates());
                QTRY_VERIFY(ui.visible("updatePane") && !b.busy());
                preflight.clear();
            }
            QVERIFY(click(window, "applyUpdateBtn"));
        }
        QTRY_COMPARE(preflight.size(), 1);
        const auto decision = preflight.first().first().toMap();
        if (legacy) QCOMPARE(decision.size(), 10);
        if (!legacy && !decision["blocked"].toBool()) {
            QCOMPARE(decision.size(), 14);
            QCOMPARE(decision["requestId"].toString(), f.requests("prepare-update").last()["requestId"].toString());
            QCOMPARE(decision["releaseId"].toString(), b.update()["releaseId"].toString());
            QCOMPARE(decision["preflightId"].toString().size(), 32);
            QVERIFY(!decision["expiresAt"].toString().isEmpty());
        }
        QVERIFY(!decision.contains("token"));
        QVERIFY(!window->property("installAfterDownload").toBool());
        QCOMPARE(f.operations().count("prepare-update"), scenario == "update-retry" ? 2 : 1);
        if (scenario == "resident" || scenario == "update-invalid") {
            QVERIFY(decision["blocked"].toBool());
            QCOMPARE(settingsPrimaries(window), QStringList{"applyUpdateBtn"});
            QVERIFY(!label("updateMessage").isEmpty());
            QCOMPARE(label("updateMessage"), decision["blockReason"].toString());
            if (scenario == "resident")
                QCOMPARE(label("updateMessage"), "其他用户的远程会话正在使用本机，请稍后重试。");
            QCOMPARE(opened.size(), 0);
            QVERIFY(!b.busy() && !f.operations().contains("apply-update"));
            QCOMPARE(launching.count(), 0);
            ui.shell.exitApp();
            QTRY_COMPARE(ui.stopped.count(), 1);
            return;
        }
        const bool active = scenario == "ok" || scenario == "viewer";
        QVERIFY(!decision["blocked"].toBool());
        QCOMPARE(decision["needsConfirmation"].toBool(), active);
        if (active) {
            QTRY_VERIFY(ui.visible("updateConfirmDialog"));
            QCOMPARE(settingsPrimaries(window), QStringList{"updateConfirmProceedButton"});
            QCOMPARE(confirm->property("title").toString(), "安装更新并断开远程连接？");
            QCOMPARE(label("updateSessionSummary"), scenario == "viewer" ? "正在控制远程设备" : "本机屏幕正在共享");
            QCOMPARE(decision["outboundActive"].toBool(), scenario == "viewer");
            QCOMPARE(decision["superScreenActive"].toBool(), scenario == "viewer");
            saveFixtureImage(window, scenario == "viewer" ? "update-confirm-dark.png" : "update-confirm-light.png");
            QVERIFY(click(window, "updateConfirmCancelButton"));
            QTRY_VERIFY(!ui.visible("updateConfirmDialog"));
            QVERIFY(!b.busy() && !f.operations().contains("apply-update"));
            QVERIFY(ui.shell.hasActiveSession());
            QCOMPARE(f.operations().count("prepare-update"), 1);
            QCOMPARE(label("applyUpdateBtn"), "重启以更新");
            QCOMPARE(settingsPrimaries(window), QStringList{"applyUpdateBtn"});
            QVERIFY(click(window, "applyUpdateBtn"));
            QTRY_COMPARE(preflight.size(), 2);
            QTRY_VERIFY(ui.visible("updateConfirmDialog"));
            QVERIFY(click(window, "updateConfirmProceedButton"));
        }
        if (scenario == "update-retry") {
            for (const auto *reason : {"已取消管理员授权", "无法断开远程会话"}) {
                QTRY_COMPARE(b.update()["state"].toString(), "authorizing");
                QTRY_COMPARE(b.update()["state"].toString(), "ready");
                QCOMPARE(label("updateMessage"), reason);
                QCOMPARE(settingsPrimaries(window), QStringList{"applyUpdateBtn"});
                QCOMPARE(launching.size(), 0);
                QVERIFY(click(window, "applyUpdateBtn"));
            }
            QTRY_COMPARE(preflight.size(), 3);
        }
        if (scenario != "update-legacy") {
            RestartManagerFilter filter(ui.shell);
            MSG query{};
            query.message = WM_QUERYENDSESSION;
            query.lParam = ENDSESSION_CLOSEAPP;
            qintptr result = 0;
            const QList<QPair<QString, QString>> stages{
                {"authorizing", "等待授权"}, {"draining", "正在断开会话"}, {"launching", "正在重启以更新"}};
            for (const auto &[phase, status] : stages) {
                QTRY_COMPARE_WITH_TIMEOUT(b.update()["state"].toString(), phase, 1500);
                QCOMPARE(label("updateState"), status);
                QVERIFY(label("updateMessage").contains(status));
                for (auto name : {"checkUpdateBtn","applyUpdateBtn","downloadUpdateBtn","updateCancelButton",
                                  "autoCheckSwitch","autoDownloadSwitch","settingsSaveCloseButton","settingsSaveButton"}) {
                    auto *button = window->findChild<QQuickItem *>(name);
                    QVERIFY2(button && !button->isEnabled(),name);
                }
                QVERIFY(!b.updateHandoffCommitted() && !b.update()["handoffCommitted"].toBool());
                QVERIFY(window->isVisible() && b.updateEnabled());
                QCOMPARE(launching.size(), 0);
                QCOMPARE(closing.size(), 0);
                QVERIFY(filter.nativeEventFilter("windows_generic_MSG", &query, &result));
                QCOMPARE(result, active ? FALSE : TRUE);
                if (scenario == "viewer") QVERIFY(window->property("viewer").value<QQuickWindow *>());
            }
            QTRY_VERIFY_WITH_TIMEOUT(b.update()["handoffCommitted"].toBool(), 1500);
            QVERIFY(filter.nativeEventFilter("windows_generic_MSG", &query, &result));
            QCOMPARE(result, TRUE);
        }
        QTRY_COMPARE(launching.count(), 1);
        QTRY_COMPARE(ui.stopped.count(), 1);
        QCOMPARE(closing.size(), 1);
        QCOMPARE(opened.size(), active ? 2 : 0);
        QVERIFY(b.updateHandoffCommitted() && !ui.shell.hasActiveSession());
        QVERIFY(!window->isVisible() && !window->handle());
        QVERIFY(!window->property("viewer").value<QQuickWindow *>());
        QVERIFY(!f.operations().contains("stop-viewer"));
        QCOMPARE(f.operations().count("apply-update"), scenario == "update-retry" ? 3 : 1);
        const auto apply = f.requests("apply-update").last();
        QCOMPARE(apply["allowDisconnect"], QJsonValue(active));
        QCOMPARE(apply["clientPid"].toInteger(), QCoreApplication::applicationPid());
        QCOMPARE(apply.size(), legacy ? 4 : 7);
        if (!legacy) {
            const auto lastPermit = preflight.last().first().toMap();
            QCOMPARE(apply["releaseId"].toString(), lastPermit["releaseId"].toString());
            QCOMPARE(apply["preflightId"].toString(), lastPermit["preflightId"].toString());
        }
        QCOMPARE(f.operations().last(), "quit");
        QVERIFY(f.trace().endsWith("closed\n"));
    }
    Q_INVOKABLE void unexpectedReleaseUrl(const QUrl &) { QFAIL("Invalid release link reached the URL handler"); }
    void qmlViews() {
        Fixture f("ok"); Bridge b; Shell shell(b); QQmlApplicationEngine engine;
        for (const auto *name : {"KleinCheckbox", "KleinFocusRing", "KleinDialogActions", "KleinDisclosure", "KleinComboBox"}) {
            QQmlComponent component(&engine, QUrl(QStringLiteral("qrc:/desktop/components/%1.qml").arg(name)));
            QVERIFY2(component.isReady(), qPrintable(component.errorString()));
        }
        QStringList warnings;
        connect(&engine, &QQmlEngine::warnings, this, [&](const QList<QQmlError> &errors) {
            for (const auto &e : errors) warnings << e.toString();
        });
        engine.setInitialProperties({{"bridge", QVariant::fromValue(&b)}, {"shell", QVariant::fromValue(&shell)}});
        engine.load(QUrl("qrc:/desktop/ui/Main.qml"));
        QVERIFY2(!engine.rootObjects().isEmpty(), qPrintable(warnings.join('\n')));
        auto *window = qobject_cast<QQuickWindow *>(engine.rootObjects()[0]); QVERIFY(window);
        shell.attach(window, false); window->show();
        QVERIFY(!window->findChild<QObject *>("updateBadge"));
        QCOMPARE(window->findChildren<QObject *>("updateConfirmDialog").size(), 1);
        auto *top = window->findChild<QQuickItem *>("topUpdateButton");
        QVERIFY(top && !top->isVisible());
        window->resize(540, 500);
        QTest::qWait(50);
        window->resize(1000, 720);
        QTest::qWait(50);
        QVERIFY2(warnings.isEmpty(), qPrintable(warnings.join('\n')));

        RemoteViewerController::registerTypes();
        QQmlApplicationEngine viewerEngine;
        connect(&viewerEngine, &QQmlEngine::warnings, this, [&](const QList<QQmlError> &errors) {
            for (const auto &e : errors) warnings << e.toString();
        });
        viewerEngine.setInitialProperties({{"descriptor", QVariantMap{{"pipeName", QStringLiteral("\\\\.\\pipe\\landremote-qml-views-test")},
            {"token", QString(64, 'a')}, {"readOnly", false}, {"deviceName", "QA"}}}});
        viewerEngine.load(QUrl("qrc:/desktop/ui/RemoteViewerWindow.qml"));
        QVERIFY2(!viewerEngine.rootObjects().isEmpty(), qPrintable(warnings.join('\n')));
        QVERIFY2(warnings.isEmpty(), qPrintable(warnings.join('\n')));
    }
};

int main(int argc, char **argv) {
    qputenv("LANDREMOTE_INSTANCE_KEY", QUuid::createUuid().toByteArray());
    const bool nativeTest = argc >= 2 && (QByteArray(argv[1]) == "nativeMarker" || QByteArray(argv[1]) == "replayWindow"
        || (QByteArray(argv[1]) == "fullscreenWithoutPresentation" && onReplayDesktop()));
    if (qgetenv("QT_QPA_PLATFORM") != (nativeTest ? "windows" : "offscreen")) return 2;
    QApplication app(argc, argv);
    loadBundledFonts(); app.setQuitOnLastWindowClosed(false);
    QTemporaryDir settings(QDir::current().filePath("viewer settings XXXXXX"));
    if (!settings.isValid()) return 2;
    QSettings::setPath(QSettings::IniFormat,QSettings::UserScope,settings.path());
    QSettings::setPath(QSettings::IniFormat,QSettings::SystemScope,settings.path());
    ShellTest tests; return QTest::qExec(&tests, argc, argv);
}
#include "shell_test.moc"
