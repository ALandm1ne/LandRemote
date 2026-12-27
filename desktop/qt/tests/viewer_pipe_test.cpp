#include "viewer_pipe_client.h"
#include "remote_viewer_controller.h"
#include "media_prefs.h"
#include <QLocalServer>
#include <QLocalSocket>
#include <QtTest>
#include <QtEndian>
#include <limits>

using namespace viewer;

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

QTEST_GUILESS_MAIN(ViewerPipeTest)
#include "viewer_pipe_test.moc"
