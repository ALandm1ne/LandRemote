#include "viewer_pipe_client.h"
#include "bridge.h"
#include "media_prefs.h"
#include "remote_viewer_controller.h"
#include <QDeadlineTimer>
#include <QJsonDocument>
#include <QJsonArray>
#include <QSet>
#include <QtEndian>
#include <algorithm>
#include <chrono>
#include <limits>
#include <cstring>
#include <utility>

bool media::validAudioRoute(const QJsonObject &route)
{
    const auto name = route["activeName"].toString();
    if (!name.isValidUtf16() || name.toUtf8().size() > 128) return false;
    // Retain the v0.2.0/1 vocabulary for already-running viewers.
    if (validRoute(route)) return true;
    return validOutputId(route["activeId"]) && route["activeName"].isString()
        && route["fallbacks"].toInteger(-1) >= 0 && route["error"].isString()
        && QStringList{"playing","waiting_pinned","recovering","unavailable","follow_default"}
            .contains(route["status"].toString());
}

namespace viewer {

// QJsonDocument retains only the last value of duplicate object keys. Inspect
// the original UTF-8 first, including escaped aliases and nested rectangles.
// Syntax and value types are checked by QJsonDocument and the schemas below.
bool uniqueJsonKeys(QByteArrayView data, bool viewportPayload)
{
    QList<QSet<QByteArray>> objects;
    qsizetype viewportDepth = viewportPayload ? 1 : 0;
    for (qsizetype i = 0; i < data.size(); ++i) {
        const char ch = data[i];
        if (ch == '{') {
            if (objects.size() >= 64) return false;
            objects.append(QSet<QByteArray>{});
        } else if (ch == '}') {
            if (objects.isEmpty()) return false;
            if (objects.size() == viewportDepth) viewportDepth = 0;
            objects.removeLast();
        } else if (ch == '"') {
            const auto start = ++i;
            bool escaped = false;
            for (; i < data.size() && data[i] != '"'; ++i) {
                if (data[i] == '\\') { escaped = true; ++i; }
            }
            if (i >= data.size() || (viewportDepth && escaped)) return false;
            auto end = i + 1;
            while (end < data.size() && QByteArrayView(" \t\r\n").contains(data[end])) ++end;
            if (end == data.size() || data[end] != ':') continue;
            if (objects.isEmpty()) return false;
            QByteArray key(data.data() + start, i - start);
            if (escaped) {
                const auto array = QJsonDocument::fromJson("[\"" + key + "\"]").array();
                if (array.size() != 1 || !array[0].isString()) return false;
                key = array[0].toString().toUtf8();
            }
            if (objects.last().contains(key)) return false;
            // A JSONL reply may also carry the state inside a descriptor.
            // Its revision and physical coordinates obey the same wire rules.
            if (!viewportDepth && key == "viewportState") viewportDepth = objects.size() + 1;
            objects.last().insert(std::move(key));
        } else if (viewportDepth && ch >= '0' && ch <= '9') {
            const auto next = i + 1;
            if (next < data.size() && QByteArrayView(".Ee").contains(data[next])) return false;
        }
    }
    return objects.isEmpty();
}

namespace {
constexpr quint32 maxAU = viewerPipeLimit(VideoAU2, false) - 48;
bool transfer(HANDLE pipe, HANDLE stop, HANDLE event, char *data, DWORD size, bool writing, HANDLE server)
{
    while (size && WaitForSingleObject(stop, 0) == WAIT_TIMEOUT) {
        if (server && WaitForSingleObject(server, 0) != WAIT_TIMEOUT) return false;
        OVERLAPPED io{};
        ResetEvent(event);
        io.hEvent = event;
        DWORD n = 0;
        BOOL ok = writing ? WriteFile(pipe, data, size, &n, &io) : ReadFile(pipe, data, size, &n, &io);
        if (!ok) {
            if (GetLastError() != ERROR_IO_PENDING) return false;
            HANDLE events[] = {stop, server, event};
            if (!server) events[1] = event;
            const DWORD count = server ? 3 : 2;
            if (WaitForMultipleObjects(count, events, FALSE, INFINITE) != WAIT_OBJECT_0 + count - 1) {
                CancelIoEx(pipe, &io);
                GetOverlappedResult(pipe, &io, &n, TRUE);
                return false;
            }
            if (!GetOverlappedResult(pipe, &io, &n, FALSE)) return false;
        }
        if (!n) return false;
        size -= n;
        data += n;
    }
    return size == 0 && (!server || WaitForSingleObject(server, 0) == WAIT_TIMEOUT);
}

bool validHeader(Message type, quint32 size, int version, Direction direction, bool present3,
                 bool viewportControls, bool gamingInput)
{
    // The base registry ends at 63. Only the authenticated v2 extension can
    // use the three Topic 22 IDs, never the adjacent reserved IDs.
    if (type >= GamingModeRequest && type <= GamingInputState) {
        const bool inbound = type == GamingInputState;
        return gamingInput && version == 2 && inbound == (direction == Direction::FromGo)
            && size > 2 && size <= (inbound ? 2048u : 1024u);
    }
    if ((version != 1 && version != 2) || !viewerPipeSizeOK(type, direction == Direction::ToGo, size))
        return false;
    if (type == Video || type == PresentReceipt) return version == 1;
    if (type < VideoConfig) return true;
    if (version != 2) return false;
    if (type == Present3) return present3;
    if (type == Present2) return !present3;
    if (type == ViewportState || type == SetViewportPrefs) return viewportControls;
    return type <= PathStats;
}
struct Field { const char *key; QJsonValue::Type type; bool optional = false; };
using J = QJsonValue;

bool fields(const QJsonObject &object, std::initializer_list<Field> schema)
{
    qsizetype matched = 0;
    for (auto field : schema) {
        const auto value = object.value(QLatin1String(field.key));
        if (value.isUndefined() && field.optional) continue;
        if (value.type() != field.type) return false;
        ++matched;
    }
    return matched == object.size();
}

bool validState(const QJsonObject &state)
{
    if (!fields(state,{{"currentMode",J::Object},{"resolutions",J::Array,true},{"dpi",J::Object},
                       {"hasBaseline",J::Bool,true},{"pendingUnlock",J::Bool,true},
                       {"superScreenSupported",J::Bool,true},{"superScreenActive",J::Bool,true},
                       {"superScreenPendingRestore",J::Bool,true},{"superScreenError",J::String,true}})) return false;
    if (!fields(state["currentMode"].toObject(),{{"width",J::Double},{"height",J::Double},{"refreshHz",J::Double}}))
        return false;
    auto dpi = state["dpi"].toObject();
    if (!fields(dpi,{{"supported",J::Bool},{"currentPercent",J::Double},{"recommendedPercent",J::Double},
                     {"availablePercents",J::Array,true},{"error",J::String,true}})) return false;
    for (const auto &pct : dpi["availablePercents"].toArray())
        if (!pct.isDouble() || pct.toInt(-1) < 0) return false;
    for (const auto &r : state["resolutions"].toArray()) {
        auto resolution = r.toObject();
        if (!fields(resolution,{{"Width",J::Double},{"Height",J::Double},{"RefreshRatesHz",J::Array}})) return false;
        for (const auto &hz : resolution["RefreshRatesHz"].toArray())
            if (!hz.isDouble() || hz.toInt(-1) < 0) return false;
    }
    return true;
}

bool uint32Field(QJsonValue v)
{
    const auto n = v.toInteger(-1);
    return n >= 0 && n <= std::numeric_limits<quint32>::max();
}

// Match Go's canonical decimal strings, including the signed ns endpoints.
bool decimal(QJsonValue v, bool signedValue = false)
{
    const auto s = v.toString();
    bool ok = false;
    const QString canonical = signedValue ? QString::number(s.toLongLong(&ok, 10))
                                          : QString::number(s.toULongLong(&ok, 10));
    return ok && canonical == s;
}

bool validIdentity(const QJsonObject &o)
{
    return uint32Field(o["configId"]) && o["configId"].toInteger() > 0
        && decimal(o["epoch"]) && o["epoch"] != "0";
}

bool viewportFields(const QJsonObject &o, bool partial, bool peer)
{
    if (!fields(o, {{"scaleMode", J::String, partial}, {"defaultWindowed", J::Bool, partial},
                    {"edgePanEnabled", J::Bool, partial}, {"rememberWindowBounds", J::Bool, partial},
                    {"savedWindowRect", J::Object, true}})) return false;
    if (o.contains("scaleMode") && o["scaleMode"] != "fit" &&
        o["scaleMode"] != "actual_1to1" && o["scaleMode"] != "fill") return false;
    if (!o.contains("savedWindowRect")) return true;
    if (!peer && o["rememberWindowBounds"] == false) return false;
    const auto r = o["savedWindowRect"].toObject();
    if (r.size() != 4) return false;
    for (const auto key : {"x", "y", "width", "height"}) {
        const auto n = r[key].toInteger(std::numeric_limits<qint64>::min());
        if (n < std::numeric_limits<qint32>::min() || n > std::numeric_limits<qint32>::max()) return false;
    }
    // A peer can mask inherited bounds. Never apply that marker as a rectangle.
    return (r["width"].toInt() > 0 && r["height"].toInt() > 0) ||
           (peer && r["x"] == 0 && r["y"] == 0 && r["width"] == 0 && r["height"] == 0);
}

bool validMessage(Message type, const QJsonObject &o, int version)
{
    if (type >= GamingModeRequest && type <= GamingInputState && o["generation"].toInteger(-1) <= 0) return false;
    switch (type) {
    case GamingModeRequest:
        return o.size() == 3 && o["type"] == "relative_mouse_mode" && o["enabled"].isBool();
    case GamingInputBatch: {
        const auto inRange = [&](const char *key, int low, int high) {
            const auto n = o[key].toInteger(std::numeric_limits<qint64>::min());
            return n >= low && n <= high;
        };
        if (o["type"] == "relative_mouse_delta") {
            if (o.size() != 5 + o.contains("wheelX") + o.contains("wheelY") ||
                !inRange("buttons", 0, 31) || !inRange("dx", -32767, 32767) || !inRange("dy", -32767, 32767))
                return false;
            for (const auto key : {"wheelX", "wheelY"})
                if (o.contains(key) && !inRange(key, -1200, 1200)) return false;
            return true;
        }
        if (o["type"] != "gamepad_state" || o.size() != 10 || !o["connected"].isBool() ||
            !inRange("buttons", 0, 65535) || !inRange("lt", 0, 255) || !inRange("rt", 0, 255)) return false;
        const auto buttons = o["buttons"].toInt();
        if ((buttons & 0x0c00) || (buttons & 3) == 3 || (buttons & 12) == 12) return false;
        for (const auto key : {"lx","ly","rx","ry"})
            if (!inRange(key, -32768, 32767)) return false;
        if (!o["connected"].toBool())
            for (const auto key : {"buttons","lt","rt","lx","ly","rx","ry"})
                if (o[key] != 0) return false;
        return true;
    }
    case GamingInputState: {
        if (o["type"] == "game_capabilities")
            return o.size() == 6 && o["relativeMouseSupported"].isBool() && o["relativeMouseActive"].isBool()
                && (!o["relativeMouseActive"].toBool() || o["relativeMouseSupported"].toBool())
                && o["gamepadAvailable"].isBool() && o["gamepadReason"].isString()
                && o["gamepadReason"].toString().toUtf8().size() <= 128;
        if (o["type"] != "gamepad_rumble" || o.size() != 5) return false;
        const int low = o["low"].toInt(-1), high = o["high"].toInt(-1), ms = o["durationMs"].toInt(-1);
        return low >= 0 && low <= 16383 && high >= 0 && high <= 16383 &&
               ((low || high) ? ms >= 1 && ms <= 150 : ms == 0);
    }
    case ViewportState:
        return validViewportState(o);
    case SetViewportPrefs:
        return o.size() == 3 && o["scope"] == "peer" && decimal(o["expectedRevision"])
            && o["expectedRevision"] != "0" && validViewportPatch(o["patch"].toObject(), true);
    case VideoConfig:
        return parseVideoConfig(o).has_value();
    case ConfigAck:
        return o.size() == 4 && validIdentity(o) && o["ok"].isBool()
            && o["reason"].isString() && o["reason"].toString().toUtf8().size() <= 128;
    case Present3:
        if (o.size() != 18 || o["auSeq"] != o["seq"] || (!o["shown"].toBool() && o["active"].toBool())
            || o["width"].toInt() <= 0 || o["width"].toInt() > 16384
            || o["height"].toInt() <= 0 || o["height"].toInt() > 16384) return false;
        for (auto key : {"presentId","sourceRevision","displayRevision","geometryRevision",
                         "windowGeneration","visibilityEpoch","focusGeneration","auSeq"})
            if (!decimal(o[key]) || o[key] == "0") return false;
        [[fallthrough]];
    case Present2:
        return (type == Present3 || o.size() == 10) && validIdentity(o) && o["shown"].isBool() && o["active"].isBool()
            && o["tagged"].isBool() && uint32Field(o["width"]) && uint32Field(o["height"])
            && decimal(o["seq"]) && decimal(o["captureNs"], true) && decimal(o["receivedNs"], true);
    case PathStats:
        if (o.size() != 11 || !decimal(o["epoch"]) || o["epoch"] == "0" || !o["route"].isString()
            || !o["family"].isString() || !o["relayProtocol"].isString() || !o["rttKnown"].isBool()
            || !o["videoKbps"].isDouble()) return false;
        for (auto key : {"rttMs","rxKbps","txKbps","lossPct","jitterMs"})
            if (!o[key].isNull() && !o[key].isDouble()) return false;
        return o["rttKnown"].toBool() == o["rttMs"].isDouble();
    case Cursor:
        return fields(o,{{"visible",J::Bool},{"width",J::Double},{"height",J::Double},{"hotX",J::Double},
                         {"hotY",J::Double},{"system",J::Double,true},{"rgba",J::String,true},
                         {"reset",J::Bool,true},{"inVideo",J::Bool,true}});
    case SessionState:
        return fields(o,{{"phase",J::String},{"readOnly",J::Bool},{"controlAuthorized",J::Bool},
                         {"audioAvailable",J::Bool},{"audioMuted",J::Bool},{"peerId",J::String},{"peerName",J::String},
                         {"reason",J::String},{"hostWidth",J::Double},{"hostHeight",J::Double}})
            && QStringList{"connecting","connected","reconnecting","closed"}.contains(o["phase"].toString());
    case DisplayState: {
        if (!fields(o,{{"state",J::Object,true},{"preference",J::Object},{"result",J::Object,true}})) return false;
        auto pref = o["preference"].toObject();
        if (!fields(pref,{{"resolutionMode",J::String},{"dpiMode",J::String},{"customWidth",J::Double,true},
                          {"customHeight",J::Double,true},{"refreshHz",J::Double,true},{"customDpiPercent",J::Double,true},
                          {"dpiByResolution",J::Object,true},{"restoreOnDisconnect",J::Bool,true},{"superScreenOnConnect",J::Bool,true}})) return false;
        if (o.contains("state") && !validState(o["state"].toObject())) return false;
        if (!o.contains("result")) return true;
        auto r = o["result"].toObject();
        return fields(r,{{"ok",J::Bool},{"deferred",J::Bool,true},{"degradedReason",J::String,true},{"error",J::String,true},
                         {"superScreenChanged",J::Bool,true},{"superScreenActive",J::Bool,true},
                         {"resolutionChanged",J::Bool,true},{"refreshChanged",J::Bool,true},{"dpiChanged",J::Bool,true},{"state",J::Object,true}})
            && (!r.contains("state") || validState(r["state"].toObject()));
    }
    case Telemetry:
        return fields(o,{{"fps",J::Double},{"bitrateKbps",J::Double},{"rttMs",J::Double},{"width",J::Double},
                         {"height",J::Double},{"droppedFrames",J::Double},{"pipeDrops",J::Double},
                         {"rttKnown",J::Bool,true},{"sessionSeconds",J::Double,true},{"transport",J::String,true},
                         {"codec",J::String,true},{"upstreamDrops",J::Double,true},{"audioTargetMs",J::Double,true},
                         {"audioPlcFrames",J::Double,true},{"requestedBitrateMbps",J::Double,true},
                         {"requestedFpsCap",J::Double,true},{"effectiveFpsCap",J::Double,true},
                         {"maxFpsForRes",J::Double,true},{"h264Level",J::Double,true},
                         {"monitorRefreshHz",J::Double,true},{"capturePath",J::String,true}});
    case AudioOutputState: {
        if (o.size() != 11 || !media::validAudioRoute(o) || !o["supported"].isBool() || !o["override"].isBool()
            || !media::validOutputId(o["overrideDeviceId"]) || !media::validOutputId(o["effectiveRequestedId"])
            || o["requestId"].toInteger(-1) < 0 || !media::validOutputs(o["outputs"])) return false;
        for (const auto &entry : o["outputs"].toArray()) {
            const auto name = entry.toObject()["name"].toString();
            if (!name.isValidUtf16() || name.toUtf8().size() > 128) return false;
        }
        return true;
    }
    case MediaState:
        return o.size() == (version == 2 ? 16 : 11) && media::validPrefs(o)
            && (version == 1 || (media::validVideoPrefs(o) && o["experimentalFeatures"].isBool()
                && o["activeCodec"].isString() && o["activeChroma"].isString()))
            && o["audioVolume"].toInt(-1) >= 0 && o["audioVolume"].toInt() <= 100
            && o["hudVisible"].isBool() && o["hudExpanded"].isBool()
            && media::validPosition(o["hudPosX"]) && media::validPosition(o["hudPosY"]) && o["notice"].isString();
    case ClipboardState:
        return fields(o,{{"enabled",J::Bool},{"effective",J::Bool},{"available",J::Bool},{"reason",J::String}})
            && QStringList{"","disabled_local","disabled_remote","secure_desktop","readonly",
                           "reconnecting","unavailable","host_policy_disabled"}.contains(o["reason"].toString());
    case ControlCommand:
        return fields(o,{{"action",J::String}}) && (o["action"] == "reveal" || o["action"] == "close");
    default: return false;
    }
}

}

bool validViewportState(const QJsonObject &state)
{
    return fields(state, {{"result", J::String}, {"revision", J::String}, {"global", J::Object},
                          {"override", J::Object}, {"effective", J::Object}})
        && QStringList{"ok","conflict","read_only","invalid","io_error"}.contains(state["result"].toString())
        && decimal(state["revision"]) && state["revision"] != "0"
        && viewportFields(state["global"].toObject(), false, false)
        && viewportFields(state["override"].toObject(), true, true)
        && viewportFields(state["effective"].toObject(), false, false);
}

bool validViewportPatch(const QJsonObject &patch, bool peer)
{
    auto values = patch;
    const auto resets = values.take("resetFields");
    if (!resets.isUndefined() && !resets.isArray()) return false;
    QSet<QString> seen;
    for (const auto &value : resets.toArray()) {
        const auto name = value.toString();
        if (!QStringList{"scaleMode","defaultWindowed","edgePanEnabled","rememberWindowBounds","savedWindowRect"}.contains(name)
            || seen.contains(name) || values.contains(name)) return false;
        seen.insert(name);
    }
    if (values.value("rememberWindowBounds") == false && (seen.contains("savedWindowRect") ||
        values.value("savedWindowRect").toObject()["width"].toInt() > 0)) return false;
    return (!values.isEmpty() || !seen.isEmpty()) && viewportFields(values, true, peer);
}

std::optional<landremote::decoder::VideoStreamConfig> parseVideoConfig(const QJsonObject &o)
{
    if (o.size() != 20 || !validIdentity(o)) return {};
    for (auto key : {"codec","profile","tier","framing","chroma","primaries","transfer","matrix","range"})
        if (!o[key].isString()) return {};
    for (auto key : {"codedW","codedH","visibleX","visibleY","visibleW","visibleH","maxAU"})
        if (!uint32Field(o[key])) return {};
    landremote::decoder::VideoStreamConfig cfg;
    cfg.configId = quint32(o["configId"].toInteger());
    cfg.epoch = o["epoch"].toString().toULongLong();
    cfg.codec = o["codec"].toString();
    cfg.profile = o["profile"].toString();
    cfg.level = o["level"].toInt(-1);
    cfg.tier = o["tier"].toString();
    cfg.framing = o["framing"].toString();
    cfg.codedW = quint32(o["codedW"].toInteger());
    cfg.codedH = quint32(o["codedH"].toInteger());
    cfg.visibleX = quint32(o["visibleX"].toInteger());
    cfg.visibleY = quint32(o["visibleY"].toInteger());
    cfg.visibleW = quint32(o["visibleW"].toInteger());
    cfg.visibleH = quint32(o["visibleH"].toInteger());
    cfg.chroma = o["chroma"].toString();
    cfg.bitDepth = o["bitDepth"].toInt();
    cfg.primaries = o["primaries"].toString();
    cfg.transfer = o["transfer"].toString();
    cfg.matrix = o["matrix"].toString();
    cfg.range = o["range"].toString();
    cfg.maxAU = quint32(o["maxAU"].toInteger());
    if (cfg.level < 0 || cfg.bitDepth <= 0 || !cfg.maxAU || cfg.maxAU > maxAU
        || cfg.visibleX > cfg.codedW || cfg.visibleW > cfg.codedW - cfg.visibleX
        || cfg.visibleY > cfg.codedH || cfg.visibleH > cfg.codedH - cfg.visibleY) return {};
    return cfg;
}

std::optional<ParsedFrame> parseFrame(QByteArray wire, int version, Direction direction, bool present3,
                                      bool viewportControls, bool gamingInput)
{
    if (wire.size() < 8 || wire[6] || wire[7]) return {};
    const auto *header = wire.constData();
    const auto type = Message(qFromLittleEndian<quint16>(header + 4));
    const auto size = qFromLittleEndian<quint32>(header);
    if (wire.size()-8 != size || !validHeader(type, size, version, direction, present3, viewportControls, gamingInput)) return {};
    ParsedFrame result{type};
    const char *p = header + 8;
    if (type != Video && type != VideoAU2) {
        const auto payload = QByteArray::fromRawData(p, size);
        // Present3 is a flat object of booleans, integers and canonical
        // decimal strings. Reject duplicates before QJsonObject merges them.
        if (type == Present3 && (payload.count(':') != 18 || payload.contains('\\'))) return {};
        if ((type == ViewportState || type == SetViewportPrefs || type >= GamingModeRequest)
            && !uniqueJsonKeys(payload, true)) return {};
        const auto doc = QJsonDocument::fromJson(payload);
        if (!doc.isObject() || !validMessage(type, doc.object(), version)) return {};
        result.object = doc.object();
        return result;
    }
    const auto flags = quint8(p[24]);
    if (flags & ~3) return {};
    auto &au = result.video;
    au.meta = {qFromLittleEndian<qint64>(p), qFromLittleEndian<qint64>(p+8),
               qFromLittleEndian<quint64>(p+16), bool(flags & 1)};
    au.idr = flags & 2;
    if (type == VideoAU2) {
        au.codec = quint8(p[25]);
        au.configId = au.meta.configId = qFromLittleEndian<quint32>(p+28);
        au.epoch = au.meta.epoch = qFromLittleEndian<quint64>(p+32);
        au.rtpTimestamp90k = qFromLittleEndian<quint32>(p+40);
        if (!au.meta.seq || !au.configId || !au.epoch || au.codec < 1 || au.codec > 3
            || qFromLittleEndian<quint16>(p+26) != 48 || qFromLittleEndian<quint32>(p+44) != size-48) return {};
    } else if (QByteArrayView(p+25,7) != QByteArray(7,0)) return {};
    wire.remove(0, 8 + (type == VideoAU2 ? 48 : 32));
    au.bytes = std::move(wire);
    return result;
}

QByteArray encodeConfigAck(quint32 id, quint64 epoch, bool ok, const QString &reason)
{
    const auto tail = QJsonDocument(QJsonObject{{"reason",reason}}).toJson(QJsonDocument::Compact);
    return QByteArray("{\"configId\":") + QByteArray::number(id) + ",\"epoch\":\"" + QByteArray::number(epoch)
        + "\",\"ok\":" + (ok ? "true," : "false,") + tail.mid(1);
}

QByteArray encodePresent2(const landremote::render::FrameMeta &m, bool shown, bool active)
{
    return QByteArray("{\"shown\":") + (shown ? "true" : "false") + ",\"active\":" + (active ? "true" : "false")
        + ",\"tagged\":" + (m.tagged ? "true" : "false") + ",\"width\":" + QByteArray::number(m.width)
        + ",\"height\":" + QByteArray::number(m.height) + ",\"seq\":\"" + QByteArray::number(m.seq)
        + "\",\"captureNs\":\"" + QByteArray::number(m.captureNs) + "\",\"receivedNs\":\"" + QByteArray::number(m.receivedNs)
        + "\",\"epoch\":\"" + QByteArray::number(m.epoch) + "\",\"configId\":" + QByteArray::number(m.configId) + '}';
}

QByteArray encodePresent3(const landremote::render::FrameMeta &m, bool shown, bool active,
                          const PresentationIdentity &id)
{
    auto o = QJsonDocument::fromJson(encodePresent2(m, shown, active)).object();
    o["presentId"] = QString::number(id.presentId);
    o["sourceRevision"] = QString::number(id.sourceRevision);
    o["displayRevision"] = QString::number(id.displayRevision);
    o["geometryRevision"] = QString::number(id.geometryRevision);
    o["windowGeneration"] = QString::number(id.windowGeneration);
    o["visibilityEpoch"] = QString::number(id.visibilityEpoch);
    o["focusGeneration"] = QString::number(id.focusGeneration);
    o["auSeq"] = QString::number(id.auSeq);
    if (!validMessage(Present3, o, 2)) return {};
    return QJsonDocument(o).toJson(QJsonDocument::Compact);
}

QByteArray frame(Message type, const QByteArray &payload)
{
    QByteArray bytes(8, 0);
    qToLittleEndian<quint32>(payload.size(), bytes.data());
    qToLittleEndian<quint16>(type, bytes.data()+4);
    return bytes + payload;
}

QByteArray receipt(const landremote::render::FrameMeta &m, bool shown, bool active)
{
    return QByteArray("{\"captureNs\":") + QByteArray::number(m.captureNs)
        + ",\"receivedNs\":" + QByteArray::number(m.receivedNs) + ",\"seq\":" + QByteArray::number(m.seq)
        + ",\"width\":" + QByteArray::number(m.width) + ",\"height\":" + QByteArray::number(m.height)
        + ",\"tagged\":" + (m.tagged ? "true" : "false") + ",\"shown\":" + (shown ? "true" : "false")
        + ",\"active\":" + (active ? "true}" : "false}");
}

ViewerPipeClient::ViewerPipeClient(VideoHandler video, MessageHandler message, std::function<void()> disconnected)
    : video_(std::move(video)), message_(std::move(message)), disconnected_(std::move(disconnected)),
      stop_(CreateEventW(nullptr, TRUE, FALSE, nullptr)) {}

ViewerPipeClient::~ViewerPipeClient()
{
    { std::lock_guard lock(mutex_); SetEvent(stop_); }
    wake_.notify_all();
    if (reader_.joinable()) reader_.join();
    CloseHandle(stop_);
}

void offerPipeCapabilities(QJsonObject &hello, const QJsonValue &descriptorCapabilities, bool identityVerified)
{
    hello.remove("capabilities");
    if (!identityVerified || hello["version"].toInt() != 2) return;
    QJsonObject intersection;
    const auto offered = descriptorCapabilities.toObject();
    // Legacy decoder nv12 support proves neither source geometry nor native sampling.
    for (const auto name : {"present3", "viewportControls", "gamingInputV1"})
        if (offered[name].toBool()) intersection[name] = true;
    if (!intersection.isEmpty()) hello["capabilities"] = intersection;
}

void ViewerPipeClient::bindDescriptor(const QVariantMap &descriptor)
{
    const auto caps = QJsonValue::fromVariant(descriptor.value("capabilities"));
    capabilities_ = caps.toObject();
    enhanced_ = descriptor.contains("serverPid") || descriptor.contains("viewportState")
        || (descriptor.contains("capabilities") && (!caps.isObject() || !capabilities_.isEmpty()));
    if (!enhanced_ || !caps.isObject()) return;
    for (const auto &value : std::as_const(capabilities_))
        if (!value.isBool()) return;
    if (capabilities_.value("viewportControls").toBool() != descriptor.contains("viewportState")) return;
    if (descriptor.contains("viewportState") &&
        !validViewportState(QJsonValue::fromVariant(descriptor.value("viewportState")).toObject())) return;
    const auto bridge = qobject_cast<Bridge *>(descriptor.value("_viewerBridge").value<QObject *>());
    if (bridge) server_ = bridge->viewerServer(descriptor);
    // Older descriptors have a frozen capability list. Only the pinned
    // bridge may advertise g1 via its pipe name. run() still verifies the
    // connected server PID before including the opt-in in Hello.
    if (!server_ || descriptor.value("ephemeral").toBool() || descriptor.value("readOnly").toBool()) {
        capabilities_.remove("gamingInputV1");
    } else if (descriptor.value("pipeName").toString().startsWith(QStringLiteral("\\\\.\\pipe\\landremote-qt-viewer-g1-"))) {
        capabilities_["gamingInputV1"] = true;
    }
}

void ViewerPipeClient::start(QString path, QJsonObject hello, Microsoft::WRL::ComPtr<ID3D11Device> device)
{
    version_ = hello.value("version").toInt(1);
    enhanced_ = enhanced_ || hello.contains("capabilities");
    present3_ = version_ == 2 && server_ && capabilities_.value("present3").toBool();
    viewportControls_ = version_ == 2 && server_ && capabilities_.value("viewportControls").toBool();
    gamingInput_ = version_ == 2 && server_ && capabilities_.value("gamingInputV1").toBool();
    audioOutputControls_ = hello.value("audioOutputControls").toBool();
    clipboardControls_ = hello.value("clipboardControls").toBool();
    reader_ = std::thread([this, path, hello, device]() mutable {
        if (version_ == 2)
            hello["decodeCaps"] = QJsonObject{{"codecs", probeQuickDecodeCaps(device.Get())}};
        run(path, std::move(hello));
    });
}

bool ViewerPipeClient::send(Message type, const QJsonObject &object)
{
    if (type == GamingModeRequest || type == GamingInputBatch) {
        if (!gamingInput_ || !validMessage(type, object, version_)) return false;
        using Game = WriteQueue::GameInput;
        auto input = Game::Mouse;
        if (type == GamingModeRequest && !object["enabled"].toBool()) input = Game::ReleaseMouse;
        if (object["type"] == "gamepad_state") input = object["connected"].toBool() ? Game::Pad : Game::ReleasePad;
        return enqueue(type, frame(type, QJsonDocument(object).toJson(QJsonDocument::Compact)), false, input);
    }
    if (type == SetViewportPrefs) {
        if (!viewportControls_ || !validMessage(type, object, version_)) return false;
        const auto data = QJsonDocument(object).toJson(QJsonDocument::Compact);
        return enqueue(type, frame(type, data));
    }
    if (!((type >= Key && type <= SetHudPrefs) || type == SuperScreenSet || type == MonitorMetrics
          || type == SetClipboardSync || type == SetAudioOutput || type == ListAudioOutputs)) return false;
    if (type == SetMediaPrefs && (!media::validPrefs(object) || (object.size() != 5
        && !(version_ == 2 && object.size() == 7 && media::validVideoPrefs(object))))) return false;
    if (type == SetAudioMute && !fields(object, {{"muted",J::Bool}})) return false;
    if (type == SetAudioVolume) {
        const int volume = object["volume"].toInt(-1);
        if (object.size() != 1 || volume < 0 || volume > 100) return false;
    }
    if (type == ListAudioOutputs && (!audioOutputControls_ || !object.isEmpty())) return false;
    if (type == SetAudioOutput) {
        const auto id = object.value("audioOutputDeviceId");
        if (!audioOutputControls_ || object.size() != 2 || object["requestId"].toInteger(-1) <= 0
            || !(id.isNull() || media::validOutputId(id))) return false;
    }
    if (type == SetClipboardSync && (!clipboardControls_ || !fields(object,{{"enabled",J::Bool}}))) return false;
    const auto data = type >= SetMediaPrefs && type <= SetHudPrefs
        ? media::commandBytes(object) : QJsonDocument(object).toJson(QJsonDocument::Compact);
    return data.size() <= viewerPipeLimit(type, true)
        && enqueue(type, frame(type, data), type == Pointer && object["kind"] == "move");
}

bool ViewerPipeClient::sendConfigAck(quint32 id, quint64 epoch, bool ok, const QString &reason)
{
    return version_ == 2 && id && epoch && reason.toUtf8().size() <= 128
        && enqueue(ConfigAck, frame(ConfigAck, encodeConfigAck(id, epoch, ok, reason)));
}

void ViewerPipeClient::sendReceipt(const landremote::render::FrameMeta &meta, bool shown, bool active,
                                   const PresentationIdentity &identity)
{
    if (present3_) {
        const auto payload = encodePresent3(meta, shown, active, identity);
        if (payload.isEmpty()) {
            SetEvent(stop_);
            wake_.notify_all();
        } else {
            enqueue(Present3, frame(Present3, payload));
        }
        return;
    }
    if (version_ == 2) {
        if (meta.configId && meta.epoch) enqueue(Present2, frame(Present2, encodePresent2(meta, shown, active)));
        return;
    }
    enqueue(PresentReceipt, frame(PresentReceipt, receipt(meta, shown, active)));
}

bool WriteQueue::enqueue(Write write)
{
    // Relative counts are additive, never replace them like absolute moves.
    // On release, discard unsent samples before they can recreate held state.
    if (write.type == ClearInput || write.game == GameInput::ReleaseMouse || write.game == GameInput::ReleasePad) {
        ready_.erase(std::remove_if(ready_.begin(), ready_.end(), [&](const Write &pending) {
            return (pending.game == GameInput::Mouse && write.game != GameInput::ReleasePad)
                || (pending.game == GameInput::Pad && write.game != GameInput::ReleaseMouse);
        }), ready_.end());
    }
    if (write.pointerMove) {
        move_ = std::move(write);
        return true;
    }
    // Presentation receipts also update the bridge's input grant and geometry.
    const bool flush = move_.has_value();
    if (ready_.size() + flush + 1 > 512) return false;
    if (flush) {
        ready_.push_back(std::move(*move_));
        move_.reset();
    }
    ready_.push_back(std::move(write));
    return true;
}

std::optional<WriteQueue::Clock::time_point> WriteQueue::deadline() const
{
    if (move_) return nextMove_;
    return std::nullopt;
}

std::optional<WriteQueue::Write> WriteQueue::take(Clock::time_point now)
{
    std::optional<Write> result;
    if (!ready_.empty()) {
        result = std::move(ready_.front());
        ready_.pop_front();
    } else if (move_ && now >= nextMove_) {
        result = std::move(move_);
        move_.reset();
    }
    if (result && result->pointerMove) nextMove_ = now + std::chrono::milliseconds(6);
    return result;
}

quint64 ViewerPipeClient::enqueue(Message type, QByteArray bytes, bool pointerMove, WriteQueue::GameInput game)
{
    std::lock_guard lock(mutex_);
    if (closed_ || closing_ || WaitForSingleObject(stop_, 0) != WAIT_TIMEOUT) return 0;
    if (bytes.size() < 8 || !validHeader(type, quint32(bytes.size()-8), version_, Direction::ToGo,
                                         present3_, viewportControls_, gamingInput_)
        || (type > PathStats && !authenticated_)) return 0;
    if (type == SetViewportPrefs && (viewportPending_ || viewportState_.isEmpty())) return 0;
    const bool replacingMove = pointerMove && outbound_.deadline().has_value();
    if (!outbound_.enqueue({type, std::move(bytes), ++queued_, pointerMove, game})) {
        if (type == SetClipboardSync || type == SetAudioOutput || type == ListAudioOutputs || type == SetViewportPrefs) return 0;
        // A stalled peer cannot safely retain the current pressed-key state.
        SetEvent(stop_);
        wake_.notify_all();
        return 0;
    }
    if (type == SetViewportPrefs) viewportPending_ = true;
    closing_ = type == CloseSession;
    if (!replacingMove) wake_.notify_all();
    return queued_;
}

void ViewerPipeClient::sendClearInput()
{
    auto ticket = enqueue(ClearInput,frame(ClearInput,"{}"));
    std::unique_lock lock(mutex_);
    if (!authenticated_ || !ticket) return;
    if (!wake_.wait_for(lock,std::chrono::milliseconds(100),[&] { return written_ >= ticket || closed_; })) {
        // Losing the pipe revokes the lease even when the peer stops draining it.
        SetEvent(stop_);
        wake_.notify_all();
    }
}

QJsonObject ViewerPipeClient::waitForViewportState()
{
    std::unique_lock lock(mutex_);
    wake_.wait_for(lock, std::chrono::milliseconds(250), [&] { return closed_ || !viewportPending_; });
    return viewportPending_ || closed_ ? QJsonObject{} : viewportState_;
}

void ViewerPipeClient::closeSession()
{
    if (viewportControls_) waitForViewportState();
    send(CloseSession);
    std::unique_lock lock(mutex_);
    wake_.wait_for(lock, std::chrono::milliseconds(250), [&] { return closed_ || closeWritten_; });
}

void ViewerPipeClient::writeLoop(HANDLE pipe)
{
    HANDLE event = CreateEventW(nullptr, TRUE, FALSE, nullptr);
    while (event) {
        std::unique_lock lock(mutex_);
        if (WaitForSingleObject(stop_, 0) != WAIT_TIMEOUT) break;
        auto write = outbound_.take(WriteQueue::Clock::now());
        if (!write) {
            if (auto deadline = outbound_.deadline()) wake_.wait_until(lock, *deadline);
            else wake_.wait(lock);
            continue;
        }
        lock.unlock();
        if (!transfer(pipe, stop_, event, write->bytes.data(), DWORD(write->bytes.size()), true, server_.get())) break;
        lock.lock();
        written_ = write->ticket;
        if (write->type == ClearInput || write->type == CloseSession) wake_.notify_all();
        if (write->type == CloseSession) { closeWritten_ = true; break; }
    }
    SetEvent(stop_);
    if (event) CloseHandle(event);
}

void ViewerPipeClient::run(const QString &path, QJsonObject hello)
{
    HANDLE pipe = INVALID_HANDLE_VALUE;
    if (path.startsWith(QStringLiteral("\\\\.\\pipe\\landremote-qt-viewer-"))
        && !path.mid(10).contains('\\')) {
        const auto name = reinterpret_cast<LPCWSTR>(path.utf16());
        const QDeadlineTimer deadline(1500, Qt::PreciseTimer);
        while (WaitForSingleObject(stop_, 0) == WAIT_TIMEOUT && !deadline.hasExpired()) {
            pipe = CreateFileW(name, GENERIC_READ|GENERIC_WRITE, 0, nullptr, OPEN_EXISTING,
                               FILE_FLAG_OVERLAPPED | SECURITY_SQOS_PRESENT | SECURITY_IDENTIFICATION, nullptr);
            if (pipe != INVALID_HANDLE_VALUE) break;
            const DWORD err = GetLastError();
            const auto remaining = deadline.remainingTime();
            if (remaining <= 0) break;
            if (err == ERROR_PIPE_BUSY) {
                if (WaitForSingleObject(stop_, 0) != WAIT_TIMEOUT) break;
                WaitNamedPipeW(name, DWORD(qMin<qint64>(remaining, 50)));
            } else if (err == ERROR_FILE_NOT_FOUND) {
                if (WaitForSingleObject(stop_, DWORD(qMin<qint64>(remaining, 25))) != WAIT_TIMEOUT) break;
            } else {
                break;
            }
        }
    }
    HANDLE event = CreateEventW(nullptr, TRUE, FALSE, nullptr);
    ULONG pid = 0;
    const bool verified = pipe != INVALID_HANDLE_VALUE && version_ == 2 && server_
        && GetNamedPipeServerProcessId(pipe, &pid) && pid && pid == GetProcessId(server_.get())
        && WaitForSingleObject(server_.get(), 0) == WAIT_TIMEOUT;
    offerPipeCapabilities(hello, capabilities_, verified);
    auto first = frame(Hello, QJsonDocument(hello).toJson(QJsonDocument::Compact));
    if ((!enhanced_ || verified) && pipe != INVALID_HANDLE_VALUE && event && stop_ && first.size() > 8
        && first.size() - 8 <= viewerPipeLimit(Hello, true) &&
        transfer(pipe, stop_, event, first.data(), DWORD(first.size()), true, server_.get())) {
        std::thread writer;
        bool authenticated = false;
        char header[8];
        while (transfer(pipe, stop_, event, header, sizeof(header), false, server_.get())) {
            auto type = Message(qFromLittleEndian<quint16>(header+4));
            quint32 size = qFromLittleEndian<quint32>(header);
            if (header[6] || header[7] || !validHeader(type,size,version_,Direction::FromGo,present3_,viewportControls_,gamingInput_)
                || (!authenticated && type != SessionState)) break;
            QByteArray wire(size+8, Qt::Uninitialized);
            std::memcpy(wire.data(), header, 8);
            if (!transfer(pipe, stop_, event, wire.data()+8, size, false, server_.get())) break;
            if (type == AudioOutputState && !audioOutputControls_) continue;
            if (type == ClipboardState && !clipboardControls_) continue;
            auto parsed = parseFrame(std::move(wire), version_, Direction::FromGo, present3_, viewportControls_, gamingInput_);
            if (parsed && (type == Video || type == VideoAU2)) {
                video_(std::move(parsed->video));
            } else {
                if (!parsed) {
                    // A bounded but invalid preference reply revokes only clipboard state.
                    if (type != ClipboardState) break;
                    message_(ClipboardState, {});
                    continue;
                }
                if (type == SessionState) {
                    if (!authenticated) {
                        authenticated = true;
                        { std::lock_guard lock(mutex_); authenticated_ = true; }
                        writer = std::thread(&ViewerPipeClient::writeLoop,this,pipe);
                    }
                }
                if (type == ViewportState) {
                    std::lock_guard lock(mutex_);
                    // A Bridge global edit is a push, not the acknowledgement
                    // of an outstanding peer edit. The latter will conflict.
                    if (parsed->object["result"] != "ok" || parsed->object["global"] == viewportState_.value("global"))
                        viewportPending_ = false;
                    viewportState_ = parsed->object;
                    wake_.notify_all();
                }
                message_(type, parsed->object);
            }
        }
        { std::lock_guard lock(mutex_); SetEvent(stop_); }
        wake_.notify_all();
        if (writer.joinable()) writer.join();
    }
    if (event) CloseHandle(event);
    if (pipe != INVALID_HANDLE_VALUE) CloseHandle(pipe);
    { std::lock_guard lock(mutex_); closed_ = true; }
    wake_.notify_all();
    disconnected_();
}
}
