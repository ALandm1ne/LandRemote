#include "viewer_pipe_client.h"
#include "bridge.h"
#include "remote_viewer_controller.h"
#include "viewer_shortcuts.h"
#include "media_prefs.h"
#include <QLocalServer>
#include <QLocalSocket>
#include <QtTest>
#include <QtEndian>
#include <limits>
#include <iostream>

using namespace viewer;

static QJsonObject viewportCases()
{
    QFile file(VIEWPORT_PIPE_GOLDEN);
    if (!file.open(QIODevice::ReadOnly)) return {};
    const auto doc = QJsonDocument::fromJson(file.readAll()).object();
    if (doc["protocolVersion"] != 2 || doc["messageIds"].toObject() !=
        QJsonObject{{"viewportState",ViewportState},{"setViewportPrefs",SetViewportPrefs}}) return {};
    return doc["cases"].toObject();
}

static QJsonObject viewportExample(const char *key)
{
    return QJsonDocument::fromJson(viewportCases()[key].toObject()["json"].toString().toUtf8()).object();
}

class ViewerPipeTest : public QObject {
    Q_OBJECT
    QJsonObject fixture;
    static QByteArray wire(const QJsonObject &entry) {
        return QByteArray::fromBase64(entry["wireBase64"].toString().toLatin1(), QByteArray::AbortOnBase64DecodingErrors);
    }
private slots:
    void initTestCase()
    {
        QFile file(PIPE_GOLDEN);
        QVERIFY2(file.open(QIODevice::ReadOnly), qPrintable(file.fileName()));
        fixture = QJsonDocument::fromJson(file.readAll()).object();
        QCOMPARE(fixture["protocolVersion"].toInt(), 2);
        const QJsonObject ids{{"hello",Hello},{"videoConfig",VideoConfig},{"videoAU2",VideoAU2},
                              {"configAck",ConfigAck},{"present2",Present2},{"pathStats",PathStats}};
        QCOMPARE(fixture["messageIds"].toObject(), ids);
    }

    void valid_data()
    {
        QTest::addColumn<QJsonObject>("entry");
        const auto cases = fixture["cases"].toObject();
        QCOMPARE(cases.size(), 6);
        for (auto i = cases.begin(); i != cases.end(); ++i)
            QTest::newRow(qPrintable(i.key())) << i.value().toObject();
    }

    void valid()
    {
        QFETCH(QJsonObject, entry);
        const auto bytes = wire(entry);
        const auto type = Message(entry["type"].toInt());
        const bool outbound = type == ConfigAck || type == Present2;
        const auto direction = outbound ? Direction::ToGo : Direction::FromGo;
        const auto decoded = parseFrame(bytes, 2, direction);
        QVERIFY(decoded);
        QCOMPARE(decoded->type, type);
        QVERIFY(!parseFrame(bytes, 1, direction));
        QVERIFY(!parseFrame(bytes, 2, outbound ? Direction::FromGo : Direction::ToGo));
        QVERIFY(!parseFrame(bytes.chopped(1), 2, direction));
        QVERIFY(!parseFrame(bytes + 'x', 2, direction));
        const auto expected = entry["expected"].toObject();
        if (type == VideoAU2) {
            const auto &au = decoded->video;
            const QJsonObject actual{
                {"seq",QString::number(au.meta.seq)},{"captureNs",QString::number(au.meta.captureNs)},
                {"receivedNs",QString::number(au.meta.receivedNs)},{"flags",int(au.meta.tagged) + 2*au.idr},
                {"codec",au.codec},{"configId",qint64(au.configId)},{"epoch",QString::number(au.epoch)},
                {"prefixBytes",bytes.size()-8-au.bytes.size()},{"rtpTimestamp90k",qint64(au.rtpTimestamp90k)},
                {"auBytes",au.bytes.size()},{"auHex",QString::fromLatin1(au.bytes.toHex())}};
            QCOMPARE(actual, expected);
            QCOMPARE(au.meta.epoch, au.epoch);
            QCOMPARE(au.meta.configId, au.configId);
            QCOMPARE(au.bytes.size(), 105);
            return;
        }
        const auto &o = decoded->object;
        QCOMPARE(o, expected);
        QCOMPARE(bytes.mid(8), entry["json"].toString().toUtf8());
        const auto epoch = o["epoch"].toString().toULongLong();
        QCOMPARE(epoch, 9007199254740999ULL);
        const auto id = quint32(o["configId"].toInteger());
        if (type == ConfigAck) {
            QCOMPARE(frame(type, encodeConfigAck(id, epoch, o["ok"].toBool(), o["reason"].toString())), bytes);
        } else if (type == Present2) {
            landremote::render::FrameMeta m{o["captureNs"].toString().toLongLong(), o["receivedNs"].toString().toLongLong(),
                o["seq"].toString().toULongLong(), o["tagged"].toBool(), o["width"].toInt(), o["height"].toInt(), id, epoch};
            QCOMPARE(m.seq, 9007199254740995ULL);
            QCOMPARE(frame(type, encodePresent2(m, o["shown"].toBool(), o["active"].toBool())), bytes);
        } else if (type == VideoConfig) {
            const auto cfg = parseVideoConfig(o);
            QVERIFY(cfg && cfg->supported() && cfg->matches(id, epoch));
            QCOMPARE(cfg->codecId(), int(LR_VIDEO_CODEC_HEVC));
            QCOMPARE(cfg->chromaId(), int(LR_CHROMA_444));
            QCOMPARE(cfg->maxAU, 4194304u);
            QCOMPARE(cfg->level, 52);
            QCOMPARE(cfg->tier, "high");
            QCOMPARE(cfg->primaries, "bt709");
            QCOMPARE(cfg->transfer, "bt709");
            QCOMPARE(cfg->matrix, "bt709");
            QCOMPARE(cfg->range, "limited");
            for (QJsonValue bad : QJsonArray{7,"-1"," 1","01","+1","18446744073709551616"}) {
                auto invalid = o;
                invalid["epoch"] = bad;
                QVERIFY(!parseVideoConfig(invalid));
            }
        } else {
            QCOMPARE(type, PathStats);
            QVERIFY(o["lossPct"].isNull());
        }
    }

    void invalid_data()
    {
        QTest::addColumn<QByteArray>("bytes");
        const auto cases = fixture["invalidFrames"].toArray();
        QCOMPARE(cases.size(), 11);
        for (const auto &v : cases) {
            const auto entry = v.toObject();
            QTest::newRow(qPrintable(entry["name"].toString())) << wire(entry);
        }
    }

    void invalid()
    {
        QFETCH(QByteArray, bytes);
        QVERIFY(bytes.size() > 8);
        const auto type = Message(qFromLittleEndian<quint16>(bytes.constData()+4));
        QVERIFY(type == VideoAU2 || type == Present2);
        QVERIFY(!parseFrame(bytes, 2, type == Present2 ? Direction::ToGo : Direction::FromGo));
    }

    void registry()
    {
        // Signed limits: outbound from Qt positive, inbound negative.
        constexpr int k = 1024, au = 4096*k;
        constexpr int limits[] = {
            0,64*k,64*k,64*k,64*k,64*k,64*k,64*k,
            64*k,64*k,64*k,64*k,64*k,64*k,64*k,64*k,
            -au-32,-128*k,-64*k,-64*k,-64*k,-64*k,-64*k,64*k,
            64*k,64*k,-64*k,64*k,-64*k,64*k,-64*k,-au-48,
            64*k,64*k,-64*k,k,2*k,k,-2*k,k,
            4*k,-8*k,0,0,-64*k,-k,k,0,
            0,0,-8*k,4*k,512,-k,-k,-k,
            512,64*k,-2*k,0,k,0,0,0
        };
        static_assert(std::size(limits) == viewerPipeRules.size());
        for (quint16 id = 0; id < std::size(limits); ++id) {
            const bool fromQt = limits[id] > 0;
            const quint32 expected = qAbs(limits[id]);
            QCOMPARE(viewerPipeLimit(id, fromQt), expected);
            QCOMPARE(viewerPipeLimit(id, !fromQt), 0u);
            QVERIFY(!viewerPipeSizeOK(id, fromQt, expected + 1));
            QVERIFY(!viewerPipeSizeOK(id, fromQt, 0));
            QCOMPARE(viewerPipeSizeOK(id, fromQt, expected), expected != 0);
        }
        for (auto id : {64,255,257,65535}) QVERIFY(!viewerPipeSizeOK(id, true, 20));
    }

    void negotiatedPresentation()
    {
        const QJsonObject caps{{"present3",true},{"unknown",true}};
        QJsonObject hello{{"version",1}};
        offerPipeCapabilities(hello, caps, true);
        QVERIFY(!hello.contains("capabilities"));
        hello["version"] = 2;
        offerPipeCapabilities(hello, caps);
        QVERIFY(!hello.contains("capabilities"));
        offerPipeCapabilities(hello, QJsonObject{}, true);
        QVERIFY(!hello.contains("capabilities"));
        offerPipeCapabilities(hello, caps, true);
        QCOMPARE(hello.value("capabilities").toObject(), QJsonObject({{"present3",true}}));
        landremote::render::FrameMeta m{0,1741754513579891234LL,9007199254740995ULL,true,
                                       1920,1080,7,9007199254740999ULL};
        PresentationIdentity id{9007199254741001ULL,2,3,4,5,6,7,m.seq};
        const auto payload = encodePresent3(m, true, true, id);
        const auto bytes = frame(Present3, payload);
        QVERIFY(!parseFrame(bytes, 1, Direction::ToGo, true));
        QVERIFY(!parseFrame(bytes, 2, Direction::FromGo, true));
        QVERIFY(!parseFrame(bytes, 2, Direction::ToGo));
        const auto parsed = parseFrame(bytes, 2, Direction::ToGo, true);
        QVERIFY(parsed);
        QCOMPARE(parsed->object.size(), 18);
        QCOMPARE(parsed->object["presentId"].toString(), QString::number(id.presentId));
        QCOMPARE(parsed->object["auSeq"].toString(), QString::number(m.seq));
        QVERIFY(!parseFrame(frame(Present2, encodePresent2(m,true,true)), 2, Direction::ToGo, true));
        for (auto bad : {"0","-1","01","1e1","18446744073709551616"}) {
            auto changed = parsed->object;
            changed["geometryRevision"] = bad;
            QVERIFY(!parseFrame(frame(Present3, QJsonDocument(changed).toJson()), 2, Direction::ToGo, true));
        }
        auto duplicate = payload;
        duplicate.insert(1, R"("windowGeneration":"5",)");
        QVERIFY(!parseFrame(frame(Present3, duplicate), 2, Direction::ToGo, true));
        ++id.auSeq;
        QVERIFY(encodePresent3(m, true, true, id).isEmpty());
    }

    void viewportFrames()
    {
        const auto cases = viewportCases();
        QCOMPARE(cases.size(), 2);
        for (const auto &value : cases) {
            const auto entry = value.toObject();
            const auto type = Message(entry["type"].toInt());
            const auto direction = type == ViewportState ? Direction::FromGo : Direction::ToGo;
            const auto bytes = QByteArray::fromHex(entry["frameHex"].toString().toLatin1());
            const auto json = entry["json"].toString().toUtf8();
            QCOMPARE(frame(type, json), bytes);
            const auto parsed = parseFrame(bytes, 2, direction, false, true);
            QVERIFY(parsed);
            QCOMPARE(parsed->object, QJsonDocument::fromJson(json).object());
            QVERIFY(!parseFrame(bytes, 1, direction, false, true));
            QVERIFY(!parseFrame(bytes, 2, direction, true));
            QVERIFY(!parseFrame(bytes, 2, direction == Direction::FromGo ? Direction::ToGo : Direction::FromGo,
                                false, true));
            auto bad = [&](const QByteArray &before, const QByteArray &after) {
                auto replaced = json;
                replaced.replace(before, after);
                QVERIFY(replaced != json);
                QVERIFY(!parseFrame(frame(type, replaced), 2, direction, false, true));
            };
            bad("9007199254740999", "01");
            bad("9007199254740999", "1e3");
            bad("9007199254740999", "18446744073709551616");
            bad("9007199254740999", R"(\u0031)");
            bad(R"("edgePanEnabled":false)", R"("edgePanEnabled":0)");
            bad(R"("edgePanEnabled":false)", R"("edgePanEnabled":true,"edgePanEnabled":false)");
            if (type == SetViewportPrefs) {
                bad("peer", "global");
                bad(R"("scope":)", R"("peerId":"other","scope":)");
                bad("savedWindowRect", "scaleMode");
                bad("savedWindowRect", "edgePanEnabled");
            } else {
                bad("actual_1to1", "strict");
                bad("1440", "0");
                bad("1440", "1.0");
                bad("-1810", "-2147483649");
            }
        }
        QVERIFY(!uniqueJsonKeys(R"({"a":{"x":1,"\u0078":2}})"));
        QVERIFY(uniqueJsonKeys(R"({"a":{"x":1},"b":{"x":"a:b"}})"));
        QVERIFY(!uniqueJsonKeys(R"({"viewerSession":{"viewportState":{"revision":"\u0031"}}})"));
        QVERIFY(uniqueJsonKeys(R"({"viewerSession":{"viewportState":{"revision":"1"}},"other":2.5})"));
        const QJsonObject clear{{"savedWindowRect",QJsonObject{{"x",0},{"y",0},{"width",0},{"height",0}}}};
        QVERIFY(validViewportPatch(clear, true));
        QVERIFY(!validViewportPatch(clear, false));
        QVERIFY(!validViewportPatch({{"resetFields",QJsonArray{"unknown"}}}, true));
        QVERIFY(!validViewportPatch({{"rememberWindowBounds",false},{"resetFields",QJsonArray{"savedWindowRect"}}}, true));
        QVERIFY(validViewportPatch({{"rememberWindowBounds",false}}, false));
        QJsonObject hello{{"version",2},{"decodeCaps",QJsonObject{{"nv12",true}}}};
        const QJsonObject caps{{"viewportControls",true},{"frameGeometryV1",true},
                               {"renderResizeV1",true},{"mappedFileDropV1",true}};
        offerPipeCapabilities(hello, caps);
        QVERIFY(!hello.contains("capabilities"));
        offerPipeCapabilities(hello, caps, true);
        QCOMPARE(hello["capabilities"].toObject(), QJsonObject({{"viewportControls",true}}));
    }

    void gameFrames()
    {
        QJsonObject hello{{"version",2}};
        const QJsonObject offer{{"gamingInputV1",true}};
        offerPipeCapabilities(hello, offer);
        QVERIFY(!hello.contains("capabilities"));
        offerPipeCapabilities(hello, offer, true);
        QCOMPARE(hello["capabilities"].toObject(), offer);
        ViewerPipeClient legacy({}, {}, {});
        const QJsonObject mode{{"type","relative_mouse_mode"},{"generation",1},{"enabled",true}};
        QVERIFY(!legacy.send(GamingModeRequest, mode));
        auto valid = [](Message kind, const QJsonObject &state) {
            const auto direction = kind == GamingInputState ? Direction::FromGo : Direction::ToGo;
            const auto payload = QJsonDocument(state).toJson(QJsonDocument::Compact);
            const auto bytes = frame(kind,payload);
            auto parsed = parseFrame(bytes,2,direction,false,false,true);
            QVERIFY(parsed);
            QCOMPARE(parsed->object,state);
            QVERIFY(!parseFrame(bytes,2,direction,true,true));
            QVERIFY(!parseFrame(bytes,1,direction,false,false,true));
            QVERIFY(!parseFrame(bytes,2,direction == Direction::FromGo ? Direction::ToGo : Direction::FromGo,false,false,true));
            const int limit = kind == GamingInputState ? 2048 : 1024;
            QVERIFY(parseFrame(frame(kind,payload.leftJustified(limit)),2,direction,false,false,true));
            QVERIFY(!parseFrame(frame(kind,payload.leftJustified(limit+1)),2,direction,false,false,true));
            for (auto extra : {R"("generation":1,)",R"("extra":0,)"})
                QVERIFY(!parseFrame(frame(kind,"{" + QByteArray(extra) + payload.mid(1)),2,direction,false,false,true));
        };
        auto invalid = [](Message kind, QJsonObject state, const char *field, QJsonValue value) {
            state[field] = value;
            auto bytes = frame(kind,QJsonDocument(state).toJson(QJsonDocument::Compact));
            const auto direction = kind == GamingInputState ? Direction::FromGo : Direction::ToGo;
            QVERIFY2(!parseFrame(bytes,2,direction,false,false,true),bytes.constData()+8);
        };
        valid(GamingModeRequest,mode);
        invalid(GamingModeRequest,mode,"enabled",1);
        invalid(GamingModeRequest,mode,"generation",0);
        for (auto kind : {73,74,75})
            QVERIFY(!parseFrame(frame(Message(kind),QJsonDocument(mode).toJson()),2,Direction::ToGo,false,false,true));
        const QJsonObject delta{{"type","relative_mouse_delta"},{"generation",1},{"dx",-512},{"dy",37},
                                {"buttons",31},{"wheelX",-120},{"wheelY",120}};
        valid(GamingInputBatch,delta);
        invalid(GamingInputBatch,delta,"buttons",32);
        invalid(GamingInputBatch,delta,"dx",-1.25);
        invalid(GamingInputBatch,delta,"dx",-32768);
        invalid(GamingInputBatch,delta,"wheelX",1201);
        invalid(GamingInputBatch,delta,"dy",QJsonValue::Undefined);
        const QJsonObject pad{{"type","gamepad_state"},{"generation",1},{"connected",true},{"buttons",0xf3f9},
                              {"lt",255},{"rt",0},{"lx",-32768},{"ly",32767},{"rx",1234},{"ry",-42}};
        valid(GamingInputBatch,pad);
        invalid(GamingInputBatch,pad,"connected",false);
        for (int mask : {3,12,0x400,0x800,65536}) invalid(GamingInputBatch,pad,"buttons",mask);
        invalid(GamingInputBatch,pad,"lt",256);
        invalid(GamingInputBatch,pad,"rx",-32769);
        invalid(GamingInputBatch,pad,"ry",32768);
        const QJsonObject caps{{"type","game_capabilities"},{"generation",1},{"relativeMouseSupported",true},
                               {"relativeMouseActive",false},{"gamepadAvailable",false},{"gamepadReason","vigembus_not_installed"}};
        valid(GamingInputState,caps);
        invalid(GamingInputState,caps,"relativeMouseActive",1);
        invalid(GamingInputState,caps,"gamepadReason",QString(129,'x'));
        QJsonObject rumble{{"type","gamepad_rumble"},{"generation",1},{"low",16383},{"high",0},{"durationMs",150}};
        valid(GamingInputState,rumble);
        invalid(GamingInputState,rumble,"durationMs",0);
        invalid(GamingInputState,rumble,"durationMs",151);
        invalid(GamingInputState,rumble,"high",16384);
        invalid(GamingInputState,rumble,"low",0);
        rumble["low"] = 0;
        rumble["durationMs"] = 0;
        valid(GamingInputState,rumble);
    }

    void gameReleaseQueue()
    {
        using Game = WriteQueue::GameInput;
        WriteQueue queue;
        const auto now = WriteQueue::Clock::now();
        QVERIFY(queue.enqueue({GamingInputBatch, "first",1,false,Game::Mouse}));
        QVERIFY(queue.enqueue({GamingInputBatch, "second",2,false,Game::Mouse}));
        QCOMPARE(queue.take(now)->bytes, "first");
        QCOMPARE(queue.take(now)->bytes, "second");
        QVERIFY(queue.enqueue({GamingInputBatch, "count",3,false,Game::Mouse}));
        QVERIFY(queue.enqueue({GamingInputBatch, "state",4,false,Game::Pad}));
        QVERIFY(queue.enqueue({GamingModeRequest,"unlock",5,false,Game::ReleaseMouse}));
        QCOMPARE(queue.take(now)->bytes, "state");
        QCOMPARE(queue.take(now)->bytes, "unlock");
        QVERIFY(queue.enqueue({GamingInputBatch, "stale",6,false,Game::Pad}));
        QVERIFY(queue.enqueue({GamingInputBatch, "stale",7,false,Game::Mouse}));
        QVERIFY(queue.enqueue({ClearInput,"clear",8,false}));
        QCOMPARE(queue.take(now)->bytes, "clear");
        QVERIFY(!queue.take(now));
    }

    void gameEscape()
    {
        const auto chord = Qt::ControlModifier | Qt::AltModifier;
        QVERIFY(relativeMouseShortcut(virtualKey(Qt::Key_G),modifiers(chord)));
        QVERIFY(emergencyReleaseShortcut(virtualKey(Qt::Key_Escape),modifiers(chord | Qt::ShiftModifier)));
        QVERIFY(recordChord(Qt::Key_G,chord).isEmpty());
        auto shortcuts = defaultShortcuts();
        shortcuts["mute"] = "Ctrl+Alt+G";
        ShortcutMap map;
        QVERIFY(!parseShortcuts(shortcuts,map));
        GameShortcuts keys;
        keys.handle(VK_LCONTROL,true,0,false);
        keys.handle(VK_LMENU,true,0,false);
        QCOMPARE(keys.handle('G',true,LLKHF_INJECTED,true), GameAction::None);
        QCOMPARE(keys.handle('G',true,0,false), GameAction::Toggle);
        QCOMPARE(keys.handle('G',true,0,true), GameAction::Consume);
        QCOMPARE(keys.handle('G',false,0,true), GameAction::Consume);
        QCOMPARE(keys.handle('G',true,0,true), GameAction::Toggle);
        QCOMPARE(keys.handle(VK_TAB,true,0,true), GameAction::System);
        keys.handle(VK_RSHIFT,true,0,true);
        QCOMPARE(keys.handle(VK_ESCAPE,true,0,true), GameAction::Release);
        QCOMPARE(keys.handle(VK_ESCAPE,false,0,false), GameAction::Consume);
        GameShortcuts altGr;
        altGr.handle(VK_LCONTROL,true,0,true);
        altGr.handle(VK_RMENU,true,0,true);
        QCOMPARE(altGr.handle('G',true,0,true), GameAction::None);
        QCOMPARE(altGr.handle(VK_LWIN,true,0,true), GameAction::System);
    }

    void gameRevocation()
    {
        RemoteViewerController c;
        c.requestedReadOnly_ = false;
        QJsonObject session{{"phase","connected"},{"controlAuthorized",true},{"readOnly",false}};
        c.handle(SessionState,session);
        QJsonObject caps{{"type","game_capabilities"},{"generation",1},{"relativeMouseSupported",true},
                         {"relativeMouseActive",false},{"gamepadAvailable",false},{"gamepadReason","vigembus_not_installed"}};
        c.handle(GamingInputState,caps);
        QVERIFY(c.relativeMouseSupported() && !c.gamepadAvailable());
        QCOMPARE(c.gamepadReason(),"vigembus_not_installed");
        c.setGamepadEnabled(true);
        QVERIFY(!c.gamepadEnabled());
        caps["relativeMouseActive"] = true;
        c.handle(GamingInputState,caps); // Host cannot initiate a lock.
        QVERIFY(!c.relativeMouseActive());
        c.mouseMode_ = RemoteViewerController::MouseMode::WaitingHost;
        c.mouseTimeout_.start();
        c.toggleRelativeMouse(); // Cancel even before acknowledgement.
        QVERIFY(!c.mouseTimeout_.isActive());
        c.handle(GamingInputState,caps);
        QVERIFY(!c.relativeMouseActive());
        c.mouseMode_ = RemoteViewerController::MouseMode::WaitingHost;
        c.mouseRequestedAt_ = 500;
        c.mouseTimeout_.start();
        c.handle(GamingInputState,caps,499);
        QVERIFY(c.mouseTimeout_.isActive() && !c.relativeMouseActive());
        caps["relativeMouseActive"] = false;
        c.handle(GamingInputState,caps,510); // Denied by the current host.
        QVERIFY(!c.mouseTimeout_.isActive() && !c.relativeMouseActive());
        c.mouseMode_ = RemoteViewerController::MouseMode::Locked;
        c.gamepadEnabled_ = true;
        c.padPoll_.start(4);
        c.localGamepadCount_ = 1;
        session["readOnly"] = true;
        c.handle(SessionState,session);
        QVERIFY(!c.relativeMouseSupported() && !c.relativeMouseActive());
        QVERIFY(!c.gamepadEnabled() && !c.padPoll_.isActive() && !c.localGamepadCount());
        c.handle(GamingInputState,caps);
        QVERIFY(!c.relativeMouseSupported());
        c.handle(SessionState,{{"phase","reconnecting"}});
        session["readOnly"] = false;
        c.handle(SessionState,session);
        c.handle(GamingInputState,caps);
        QVERIFY(!c.relativeMouseSupported()); // Stale generation.
        caps["generation"] = 2;
        c.handle(GamingInputState,caps);
        QVERIFY(c.relativeMouseSupported() && !c.relativeMouseActive());
        c.closeSession();
        QVERIFY(!c.relativeMouseSupported() && !c.gamepadEnabled());
    }

    void untrustedServerGetsNoHello()
    {
        QLocalServer server;
        QVERIFY(server.listen("landremote-qt-viewer-" + QUuid::createUuid().toString(QUuid::WithoutBraces)));
        QSemaphore disconnected;
        ViewerPipeClient client([](auto){}, [](Message,auto){}, [&]{ disconnected.release(); });
        // Even the *correct* pipe PID without the pinned Bridge cannot get a token.
        client.bindDescriptor({{"serverPid",QCoreApplication::applicationPid()},
                               {"capabilities",QVariantMap{{"viewportControls",true}}},
                               {"viewportState",viewportExample("viewportState").toVariantMap()}});
        client.start(server.fullServerName(), {{"version",2},{"token",QString(64,'a')}});
        QTRY_VERIFY_WITH_TIMEOUT(server.hasPendingConnections(), 10000);
        auto *peer = server.nextPendingConnection();
        QTRY_VERIFY(disconnected.available());
        QCOMPARE(peer->bytesAvailable(), 0);
        QVERIFY(!client.send(SetViewportPrefs, viewportExample("setViewportPrefs")));
    }

    void verifiedBridge()
    {
        // Exercise the production QProcess and image-name checks without a
        // test bypass or installing either executable.
        QTemporaryDir directory;
        QVERIFY(directory.isValid());
        for (const auto role : {"landremote-qt.exe", "landremote.exe"})
            QVERIFY(QFile::copy(QCoreApplication::applicationFilePath(), directory.filePath(role)));
        QProcess client;
        client.start(directory.filePath("landremote-qt.exe"), {"--viewport-fixture"});
        QVERIFY(client.waitForFinished(20000));
        QCOMPARE(client.exitStatus(), QProcess::NormalExit);
        const auto output = client.readAllStandardError() + QByteArray::number(client.exitCode());
        QVERIFY2(client.exitCode() == 0, output.constData());
    }

    void reorderedFrame()
    {
        QLocalServer server;
        QVERIFY(server.listen("landremote-qt-viewer-" + QUuid::createUuid().toString(QUuid::WithoutBraces)));
        QSemaphore disconnected, delivered;
        ViewerPipeClient client([&](auto){ delivered.release(); }, [&](Message, auto){ delivered.release(); },
                                [&]{ disconnected.release(); });
        client.start(server.fullServerName(), {{"version",2}});
        QTRY_VERIFY_WITH_TIMEOUT(server.hasPendingConnections(), 10000);
        auto *peer = server.nextPendingConnection();
        QTRY_VERIFY(peer->bytesAvailable() >= 8);
        const auto length = qFromLittleEndian<quint32>(peer->read(8).constData());
        QTRY_COMPARE(peer->bytesAvailable(), length);
        peer->readAll();
        // The first reply must be SessionState. Do not read the advertised
        // body after seeing a valid configuration header out of order.
        const auto config = wire(fixture["cases"].toObject()["videoConfig_hevc_444"].toObject());
        peer->write(config.left(8));
        peer->flush();
        QTRY_VERIFY(disconnected.available());
        QCOMPARE(delivered.available(), 0);
    }

    void audioOutputState()
    {
        QCOMPARE(int(SetAudioMute), 7);
        QCOMPARE(int(SetAudioVolume), 14);
        QCOMPARE(int(SetAudioOutput), 27);
        QCOMPARE(int(AudioOutputState), 28);
        QCOMPARE(int(ListAudioOutputs), 29);

        RemoteViewerController controller;
        controller.audioOutputControls_ = true;
        constexpr auto last = std::numeric_limits<qint64>::max();
        controller.outputRequest_ = last;
        QJsonObject state{{"supported",true},{"override",true},{"overrideDeviceId","headset"},
            {"effectiveRequestedId","headset"},{"activeId",""},{"activeName",""},{"status","waiting_pinned"},
            {"fallbacks",0},{"error",""},{"requestId",last},{"outputs",QJsonArray{}}};
        auto decode = [&state] {
            return parseFrame(frame(AudioOutputState, QJsonDocument(state).toJson(QJsonDocument::Compact)), 2);
        };
        auto reply = decode();
        QVERIFY(reply);
        QCOMPARE(reply->object["requestId"].toInteger(), last);
        controller.handle(reply->type, reply->object);
        const auto pinned = controller.audioOutputState();
        QCOMPARE(pinned["requestId"].toString(), "9223372036854775807");
        QCOMPARE(pinned["status"].toString(), "waiting_pinned");
        // Adjacent request IDs above the precision of JavaScript numbers must
        // stay distinct, including a late enumeration after the current reply.
        state["requestId"] = last - 1;
        state["overrideDeviceId"] = "";
        state["effectiveRequestedId"] = "";
        state["status"] = "follow_default";
        reply = decode();
        QVERIFY(reply);
        controller.handle(reply->type, reply->object);
        QCOMPARE(controller.audioOutputState(), pinned);
        state["requestId"] = last;
        state["overrideDeviceId"] = "headset";
        state["effectiveRequestedId"] = "headset";
        for (const auto status : {"unavailable","recovering","playing"}) {
            state["status"] = status;
            if (state["status"] == "playing") {
                state["activeId"] = "headset";
                state["activeName"] = "耳机";
            }
            reply = decode();
            QVERIFY(reply);
            controller.handle(reply->type, reply->object);
            QCOMPARE(controller.audioOutputState()["status"].toString(), status);
        }
        QCOMPARE(controller.audioOutputState()["activeId"].toString(), "headset");
        state["activeName"] = QString(43, QChar(0x8033)); // 129 UTF-8 bytes
        QVERIFY(!decode());
        state["activeName"] = "";
        state["requestId"] = -1;
        QVERIFY(!decode());
    }

    void duplexPipe()
    {
        QLocalServer server;
        QVERIFY(server.listen("landremote-qt-viewer-" + QUuid::createUuid().toString(QUuid::WithoutBraces)));
        const auto cases = fixture["cases"].toObject();
        const auto config = wire(cases["videoConfig_hevc_444"].toObject());
        const auto video = wire(cases["videoAU2_hevc_keyframe"].toObject());
        const auto stats = wire(cases["pathStats_lan"].toObject());
        QSemaphore configured, received;
        landremote::render::FrameMeta meta;
        QList<Message> order;
        ViewerPipeClient client([&](auto au) { meta = au.meta; order.append(VideoAU2); },
            [&](Message type, auto) {
                order.append(type);
                if (type == VideoConfig) configured.release();
                if (type == PathStats) received.release();
            }, [] {});
        Microsoft::WRL::ComPtr<ID3D11Device> device;
        // The probe is conservative on a machine without a hardware device.
        D3D11CreateDevice(nullptr, D3D_DRIVER_TYPE_HARDWARE, nullptr, D3D11_CREATE_DEVICE_BGRA_SUPPORT,
                          nullptr, 0, D3D11_SDK_VERSION, &device, nullptr, nullptr);
        client.start(server.fullServerName(), {{"version",2},{"audioOutputControls",true}}, device);
        QTRY_VERIFY_WITH_TIMEOUT(server.hasPendingConnections(), 10000);
        auto *peer = server.nextPendingConnection();
        QTRY_VERIFY(peer->bytesAvailable() >= 8);
        const auto header = peer->read(8);
        QCOMPARE(qFromLittleEndian<quint16>(header.constData()+4), quint16(Hello));
        const auto length = qFromLittleEndian<quint32>(header.constData());
        QTRY_COMPARE(peer->bytesAvailable(), length);
        const auto hello = QJsonDocument::fromJson(peer->read(length)).object();
        const auto caps = hello["decodeCaps"].toObject()["codecs"].toObject();
        qInfo() << "Quick device decode capabilities" << caps;
        QVERIFY(caps["h264"].toObject()["nv12"].toBool());
        QVERIFY(caps["hevc"].toObject()["nv12"].isBool());
        QVERIFY(caps["hevc"].toObject()["yuv444"].isBool());
        peer->write(frame(SessionState, R"({"phase":"connected","readOnly":true,"controlAuthorized":false,"audioAvailable":false,"audioMuted":false,"peerId":"","peerName":"","reason":"","hostWidth":0,"hostHeight":0})") + config.left(5));
        peer->flush();
        peer->write(config.mid(5));
        peer->flush();
        QTRY_VERIFY(configured.available());
        QVERIFY(client.sendConfigAck(7, 9007199254740999ULL, true, {}));
        const auto ack = wire(cases["configAck_ok"].toObject());
        QTRY_COMPARE(peer->bytesAvailable(), ack.size());
        QCOMPARE(peer->readAll(), ack);
        peer->write(video + stats);
        peer->flush();
        QTRY_VERIFY(received.available());
        received.acquire();
        QCOMPARE(order, QList<Message>({SessionState,VideoConfig,VideoAU2,PathStats}));
        meta.width = meta.height = 64;
        client.sendReceipt(meta, true, true);
        const auto receipt = wire(cases["present2_lossless_64bit"].toObject());
        QTRY_COMPARE(peer->bytesAvailable(), receipt.size());
        QCOMPARE(peer->readAll(), receipt);

        QVERIFY(!client.send(SetAudioMute, {{"muted",1}}));
        QVERIFY(!client.send(SetAudioVolume, {{"volume",101}}));
        QVERIFY(!client.send(ListAudioOutputs, {{"requestId",1}}));
        QVERIFY(!client.send(SetAudioOutput, {{"requestId",1}}));
        QVERIFY(!client.send(SetAudioOutput, {{"audioOutputDeviceId",QString(513,'a')},{"requestId",1}}));
        for (const QJsonValue &bad : QJsonArray{0,-1,0.5,"1",QJsonValue::Null})
            QVERIFY(!client.send(SetAudioOutput, {{"audioOutputDeviceId",""},{"requestId",bad}}));
        // Commands can be queued before the first enumeration completes.
        constexpr auto last = std::numeric_limits<qint64>::max();
        QVERIFY(client.send(ListAudioOutputs, {}));
        QVERIFY(client.send(SetAudioOutput, {{"audioOutputDeviceId",QJsonValue::Null},{"requestId",last-2}}));
        QVERIFY(client.send(SetAudioOutput, {{"audioOutputDeviceId",""},{"requestId",last-1}}));
        QVERIFY(client.send(SetAudioOutput, {{"audioOutputDeviceId","headset"},{"requestId",last}}));
        const auto commands = frame(ListAudioOutputs, "{}")
            + frame(SetAudioOutput, R"({"audioOutputDeviceId":null,"requestId":9223372036854775805})")
            + frame(SetAudioOutput, R"({"audioOutputDeviceId":"","requestId":9223372036854775806})")
            + frame(SetAudioOutput, R"({"audioOutputDeviceId":"headset","requestId":9223372036854775807})");
        QTRY_COMPARE(peer->bytesAvailable(), commands.size());
        QCOMPARE(peer->readAll(), commands);
    }

    void mediaKeys()
    {
        auto prefs = media::defaults();
        QVERIFY(media::mergeVideoPrefs(prefs, {{"videoCodec","hevc"},{"chroma444",true}}));
        QVERIFY(!media::validDesktopPrefs(prefs));
        QCOMPARE(QJsonDocument::fromJson(media::commandBytes(prefs)).object(), prefs);
        ViewerPipeClient legacy({}, {}, {});
        QVERIFY(!legacy.send(SetMediaPrefs, prefs));
        QVERIFY(!legacy.send(VideoConfig));
        QVERIFY(!legacy.sendConfigAck(7, 1, true, {}));
    }
};

namespace {
// The same test binary runs as each adjacent role, once per connection.
int fixtureServer()
{
    const auto legacy = QJsonDocument::fromJson(qgetenv("LANDREMOTE_LEGACY_VIEWPORT")).object();
    if (legacy.size() != 3 || legacy["scaleMode"] != "fill" || legacy["edgePanEnabled"] != false ||
        legacy["savedWindowRect"].toObject()["x"] != -1600) return 10;
    QLocalServer server;
    if (!server.listen("landremote-qt-viewer-g1-" + QUuid::createUuid().toString(QUuid::WithoutBraces))) return 11;
    std::string line;
    if (!std::getline(std::cin, line)) return 12;
    auto state = viewportExample("viewportState");
    const QJsonObject session{{"sessionId","fixture-session"},{"deviceId","fixture-device"},
        {"pipeName",server.fullServerName()},{"token",QString(64,'a')},{"pipeVersions",QJsonArray{2}},
        {"serverPid",QCoreApplication::applicationPid()},{"viewportState",state},{"readOnly",false},
        {"capabilities",QJsonObject{{"viewportControls",true},{"frameGeometryV1",true},
                                     {"renderResizeV1",true},{"mappedFileDropV1",true}}}};
    const QJsonObject row{{"deviceId","fixture-device"},{"name","Fixture"},{"phase","connected"}};
    auto global = state;
    global["override"] = QJsonObject{};
    global["effective"] = state.value("global");
    auto reply = [](const QJsonObject &o) {
        std::cout << QJsonDocument(o).toJson(QJsonDocument::Compact).toStdString() << std::endl;
    };
    reply({{"v",1},{"ok",true},{"code","ok"},{"mode","resident"},{"controllerAvailable",true},
           {"message",""},{"host",""},{"canDisconnect",false},{"closeMode","exit"},{"devices",QJsonArray{row}},
           {"viewerSession",session},{"viewportState",global}});
    if (!server.waitForNewConnection(5000)) return 13;
    auto peer = server.nextPendingConnection();
    auto read = [&](Message type) -> QJsonObject {
        auto wait = [&](qint64 length) {
            while (peer->bytesAvailable() < length)
                if (!peer->waitForReadyRead(3000)) return false;
            return true;
        };
        if (!wait(8)) return {};
        const auto header = peer->read(8);
        const auto n = qFromLittleEndian<quint32>(header.constData());
        if (qFromLittleEndian<quint16>(header.constData()+4) != type) return {};
        if (type == GamingModeRequest || type == GamingInputBatch) {
            if (n > 1024 || !wait(n)) return {};
            const auto parsed = parseFrame(header + peer->read(n),2,Direction::ToGo,false,false,true);
            return parsed ? parsed->object : QJsonObject{};
        }
        if (!viewerPipeSizeOK(type, true, n) || !wait(n)) return {};
        return QJsonDocument::fromJson(peer->read(n)).object();
    };
    const auto hello = read(Hello);
    if (hello["token"] != QString(64,'a') ||
        hello["capabilities"].toObject() != QJsonObject{{"viewportControls",true},{"gamingInputV1",true}}) return 14;
    const auto ack = frame(SessionState, R"({"phase":"connected","readOnly":false,"controlAuthorized":true,"audioAvailable":false,"audioMuted":false,"peerId":"","peerName":"","reason":"","hostWidth":0,"hostHeight":0})");
    peer->write(ack + frame(GamingInputState, R"({"type":"game_capabilities","generation":1,"relativeMouseSupported":true,"relativeMouseActive":false,"gamepadAvailable":true,"gamepadReason":""})"));
    peer->flush();
    if (read(GamingModeRequest)["enabled"] != true) return 19;
    peer->write(frame(GamingInputState, R"({"type":"game_capabilities","generation":1,"relativeMouseSupported":true,"relativeMouseActive":true,"gamepadAvailable":true,"gamepadReason":""})"));
    peer->flush();
    if (read(GamingInputBatch)["dx"] != -10 || read(GamingInputBatch)["connected"] != true) return 20;
    peer->write(frame(GamingInputState, R"({"type":"gamepad_rumble","generation":1,"low":100,"high":200,"durationMs":80})"));
    peer->flush();
    if (read(GamingInputBatch)["connected"] != false || read(GamingModeRequest)["enabled"] != false) return 26;
    peer->write(frame(ViewportState, QJsonDocument(state).toJson(QJsonDocument::Compact)));
    peer->flush();
    if (read(SetViewportPrefs) != viewportExample("setViewportPrefs")) return 15;
    state["result"] = "conflict";
    peer->write(frame(ViewportState, QJsonDocument(state).toJson(QJsonDocument::Compact)));
    peer->flush();
    if (!std::getline(std::cin, line)) return 16;
    const auto edit = QJsonDocument::fromJson(QByteArray::fromStdString(line)).object();
    if (edit.size() != 4 || edit["op"] != "viewport.update" || edit["expectedRevision"] != global["revision"] ||
        edit["patch"].toObject() != legacy) return 17;
    reply({{"v",1},{"ok",true},{"code","ok"},{"viewportState",global}});
    if (!std::getline(std::cin, line)) return 18;
    return 0;
}

int fixtureClient()
{
    QSettings::setPath(QSettings::IniFormat, QSettings::UserScope, QCoreApplication::applicationDirPath());
    auto settings = RemoteViewerWin::viewerSettings();
    settings.setValue("viewer/scaleMode", "fill");
    settings.setValue("viewer/edgePanEnabled", 0);
    settings.setValue("viewer/windowBoundsPx", QRect(-1600, 50, 1200, 800));
    settings.setValue("viewer/localCursorOverlay", true);
    settings.sync();
    Bridge bridge;
    QEventLoop loop;
    ViewerPipeClient client([](auto){}, [&](Message kind, const QJsonObject &state) {
        if (kind == GamingInputState) {
            QJsonObject pad{{"type","gamepad_state"},{"generation",1},{"connected",true},{"buttons",0},
                            {"lt",0},{"rt",0},{"lx",0},{"ly",0},{"rx",0},{"ry",0}};
            if (state["type"] == "game_capabilities" && state["relativeMouseActive"] == true) {
                client.send(GamingInputBatch, {{"type","relative_mouse_delta"},{"generation",1},{"dx",-10},{"dy",15},{"buttons",0}});
                client.send(GamingInputBatch,pad);
            } else if (state["type"] == "game_capabilities" && state["relativeMouseSupported"] == true) {
                client.send(GamingModeRequest, {{"type","relative_mouse_mode"},{"generation",1},{"enabled",true}});
            } else if (state["type"] == "gamepad_rumble" && state["high"] == 200) {
                pad["connected"] = false;
                client.send(GamingInputBatch,pad);
                client.send(GamingModeRequest, {{"type","relative_mouse_mode"},{"generation",1},{"enabled",false}});
            }
            return;
        }
        if (kind != ViewportState) return;
        QMetaObject::invokeMethod(&bridge, [&,state] {
            if (state["result"] == "ok") {
                if (!client.send(SetViewportPrefs, viewportExample("setViewportPrefs"))) loop.exit(21);
            } else if (state["result"] == "conflict") {
                bridge.setViewportPrefs(bridge.viewportState()["revision"].toString(), bridge.legacyViewport());
            }
        }, Qt::QueuedConnection);
    }, [&]{ QMetaObject::invokeMethod(&bridge, [&]{ loop.exit(22); }, Qt::QueuedConnection); });
    QObject::connect(&bridge, &Bridge::viewerSessionStarted, [&](QVariantMap session) {
        client.bindDescriptor(session);
        client.start(session["pipeName"].toString(), {{"version",2},{"token",session["token"].toString()}});
    });
    QObject::connect(&bridge, &Bridge::preferenceFinished, [&](const QString &op, bool ok) {
        loop.exit(op == "viewport.update" && ok ? 0 : 23);
    });
    bridge.open(QCoreApplication::applicationDirPath());
    QTimer::singleShot(10000, &loop, [&]{ loop.exit(24); });
    const auto code = loop.exec();
    client.closeSession();
    const bool clean = bridge.waitForShutdown(2000);
    if (code || !clean) qWarning() << bridge.message() << code;
    return code ? code : clean && QFileInfo::exists(settings.fileName()) ? 0 : 25;
}
}

int main(int argc, char **argv)
{
    QCoreApplication app(argc, argv);
    if (app.arguments().value(1) == "desktop-bridge") return fixtureServer();
    if (app.arguments().value(1) == "--viewport-fixture") return fixtureClient();
    ViewerPipeTest test;
    return QTest::qExec(&test, argc, argv);
}
#include "viewer_pipe_test.moc"
