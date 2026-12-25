#pragma once
#include <QJsonObject>
#include <QJsonArray>
#include <QStringList>
#include <QJsonDocument>

namespace media {
inline constexpr int kMinFpsCap = 15, kMaxFpsCap = 240, kMaxUserBitrateMbps = 300;
inline QJsonObject defaults()
{
    return {{"bitrateMbps",0},{"fpsCap",0},{"encoderMode","auto"},
            {"audioBitrateKbps",128},{"audioJitterMode","balanced"}};
}

inline bool validPrefs(const QJsonObject &o)
{
    const int bitrate = o["bitrateMbps"].toInt(-1);
    const int fps = o["fpsCap"].toInt(-1);
    const int audio = o["audioBitrateKbps"].toInt(-1);
    const auto jitter = o["audioJitterMode"];
    return bitrate >= 0 && bitrate <= kMaxUserBitrateMbps
        && (fps == 0 || (fps >= kMinFpsCap && fps <= kMaxFpsCap))
        && (o["encoderMode"] == "auto" || o["encoderMode"] == "software")
        && (audio == 0 || audio == 64 || audio == 96 || audio == 128 || audio == 192 || audio == 256 || audio == 320 || audio == 510)
        && (jitter == "low" || jitter == "balanced" || jitter == "smooth");
}

inline bool validOutputId(QJsonValue value)
{
    if (!value.isString()) return false;
    const auto id = value.toString();
    return id.isValidUtf16() && !id.contains(QChar::Null) && id.toUtf8().size() <= 512;
}

inline bool validVideoPrefs(const QJsonObject &o)
{
    const auto codec = o["videoCodec"];
    return (codec == "auto" || codec == "h264" || codec == "hevc" || codec == "av1")
        && o["chroma444"].isBool();
}

inline bool mergeVideoPrefs(QJsonObject &prefs, const QJsonObject &source)
{
    prefs["videoCodec"] = source.contains("videoCodec") ? source.value("videoCodec") : QJsonValue("auto");
    prefs["chroma444"] = source.contains("chroma444") ? source.value("chroma444") : QJsonValue(false);
    return validVideoPrefs(prefs);
}

inline bool validDesktopPrefs(const QJsonObject &o)
{
    const auto id = o.value("audioOutputDeviceId");
    return validPrefs(o) && (id.isUndefined() ? o.size() == 5
        : o.size() == 6 && (id.isNull() || validOutputId(id)));
}

inline bool validOutputs(QJsonValue value)
{
    if (!value.isArray()) return false;
    for (const auto &entry : value.toArray()) {
        const auto d = entry.toObject();
        if (d.size() != 4 || !validOutputId(d["id"]) || d["id"].toString().isEmpty()
            || !d["name"].isString() || !d["isDefault"].isBool() || !d["active"].isBool()) return false;
    }
    return true;
}

inline bool validRoute(const QJsonObject &o)
{
    return validOutputId(o["activeId"]) && o["activeName"].isString()
        && o["fallbacks"].toInteger(-1) >= 0 && o["error"].isString()
        && QStringList{"unsupported","idle","switching","active","fallback","no-output","failed"}
            .contains(o["status"].toString());
}

// QJsonObject sorts its keys. Emit the new commands in their documented wire order,
// retaining Qt's JSON escaping and shortest round-trippable number formatting.
inline QByteArray commandBytes(const QJsonObject &command)
{
    QByteArray bytes("{");
    for (auto key : {"v","op","deviceId","bitrateMbps","fpsCap","encoderMode","audioBitrateKbps",
                     "audioJitterMode","videoCodec","chroma444","audioOutputDeviceId","volume","visible","expanded","posX","posY"}) {
        const auto value = command.value(key);
        if (value.isUndefined()) continue;
        if (bytes.size() > 1) bytes += ',';
        const auto field = QJsonDocument(QJsonObject{{key,value}}).toJson(QJsonDocument::Compact);
        bytes.append(field.constData() + 1, field.size() - 2);
    }
    return bytes + '}';
}

inline bool validPosition(QJsonValue value)
{
    const double pos = value.toDouble(-2);
    return pos == -1 || (pos >= 0 && pos <= 1);
}
}
