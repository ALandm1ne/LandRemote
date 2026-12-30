#include "bridge.h"
#include "assist_invite.h"
#include "viewer_shortcuts.h"
#include "media_prefs.h"
#include "remote_viewer_controller.h"
#include <QClipboard>
#include <QCoreApplication>
#include <QDateTime>
#include <QDeadlineTimer>
#include <QDesktopServices>
#include <QDir>
#include <QFileDialog>
#include <QSaveFile>
#include <QFileInfo>
#include <QGuiApplication>
#include <algorithm>
#include <QJsonArray>
#include <QJsonDocument>
#include <QMimeData>
#include <QProcessEnvironment>
#include <QRegularExpression>
#include <QSet>
#include <QUrl>
#include <QUuid>
#include <utility>
#include <windows.h>
#include <wtsapi32.h>

namespace {
constexpr qsizetype maxLine = 1024 * 1024;

QByteArray processUser(HANDLE process)
{
    HANDLE token = nullptr;
    if (!OpenProcessToken(process, TOKEN_QUERY, &token)) return {};
    alignas(TOKEN_USER) BYTE storage[sizeof(TOKEN_USER) + SECURITY_MAX_SID_SIZE];
    DWORD size = 0;
    const auto ok = GetTokenInformation(token, TokenUser, storage, sizeof(storage), &size);
    CloseHandle(token);
    if (!ok) return {};
    auto sid = reinterpret_cast<TOKEN_USER *>(storage)->User.Sid;
    return QByteArray(static_cast<const char *>(sid), GetLengthSid(sid));
}

// Capture while QProcess still owns its original process handle. Retain a
// separate reference for the asynchronous pipe reader, even during shutdown.
std::shared_ptr<void> pinBridgeProcess(const QProcess &child)
{
    if (QFileInfo(QCoreApplication::applicationFilePath()).fileName().compare("landremote-qt.exe", Qt::CaseInsensitive) != 0 ||
        child.arguments().value(0) != "desktop-bridge" || child.processId() <= 0) return {};
    const auto pid = DWORD(child.processId());
    const std::shared_ptr<void> process(OpenProcess(SYNCHRONIZE | PROCESS_QUERY_LIMITED_INFORMATION, FALSE, pid),
                                        [](HANDLE h) { if (h) CloseHandle(h); });
    DWORD local = 0, remote = 0;
    if (!process || GetProcessId(process.get()) != pid ||
        !ProcessIdToSessionId(GetCurrentProcessId(), &local) || !local ||
        !ProcessIdToSessionId(pid, &remote) || remote != local) return {};
    LPWSTR state = nullptr;
    DWORD bytes = 0;
    if (!WTSQuerySessionInformationW(WTS_CURRENT_SERVER_HANDLE, local, WTSConnectState, &state, &bytes)) return {};
    const bool interactive = bytes == sizeof(WTS_CONNECTSTATE_CLASS)
        && *reinterpret_cast<WTS_CONNECTSTATE_CLASS *>(state) == WTSActive;
    WTSFreeMemory(state);
    if (!interactive) return {};
    const auto user = processUser(GetCurrentProcess());
    if (user.isEmpty() || processUser(process.get()) != user) return {};
    QString image(32768, Qt::Uninitialized);
    DWORD length = DWORD(image.size());
    if (!QueryFullProcessImageNameW(process.get(), 0, reinterpret_cast<wchar_t *>(image.data()), &length))
        return {};
    image.truncate(length);
    const auto directory = QDir(QCoreApplication::applicationDirPath()).canonicalPath();
    if (directory.isEmpty() || QFileInfo(image).canonicalFilePath().compare(
            QDir(directory).filePath("landremote.exe"), Qt::CaseInsensitive) != 0 ||
        WaitForSingleObject(process.get(), 0) != WAIT_TIMEOUT) return {};
    return process;
}

QJsonObject request(const QString &op) { return {{"v", 1}, {"op", op}}; }
bool validHostAudio(const QJsonObject &audio) {
    for (auto key : {"capable", "canElevate", "processAvailable", "saved", "applied", "revoked"})
        if (!audio[key].isBool()) return false;
    for (auto key : {"generation", "workerInstance", "configured", "active", "state", "reason"})
        if (!audio[key].isString()) return false;
    const auto generation = audio["generation"].toString();
    if (QString::number(generation.toULongLong()) != generation) return false;
    const auto mode = audio["configured"].toString(), active = audio["active"].toString();
    const auto state = audio["state"].toString();
    if (mode != "endpoint" && mode != "process" && mode != "off") return false;
    if (active != "endpoint" && active != "process" && active != "none") return false;
    if (state == "off" && (mode != "off" || active != "none" || !audio["saved"].toBool()
            || !audio["applied"].toBool() || !audio["revoked"].toBool())) return false;
    if (state == "active" && (active == "none" || active != mode || !audio["applied"].toBool())) return false;
    static const QRegularExpression instance("^[0-9a-f]{32}\\z");
    if (audio["capable"].toBool()) {
        if (!instance.match(audio["workerInstance"].toString()).hasMatch()) return false;
    } else if (state != "unconfirmed" && state != "blocked" && state != "closing") return false;
    return state == "off" || state == "closing" || state == "blocked" || state == "ready"
        || state == "active" || state == "unconfirmed";
}
bool diagCommand(const QString &op) {
    return op == "get-diag-config" || op == "set-diag-config" || op == "export-diag"
        || op == "upload-diag" || op == "reveal-path";
}
bool signalCommand(const QString &op) {
    return op == "get-signal-config" || op == "set-signal-config" || op == "preview-signal-import"
        || op == "export-signal-config" || op == "probe-signal" || op == "cancel-signal-probe"
        || op == "signal-probe-status";
}

bool isFileManagerRequest(const QString &op) {
    return op.startsWith(QStringLiteral("file-manager-"));
}

bool pairCommand(const QString &op) {
    return op == "start-pair" || op == "cancel-pair" || op == "reset-pair" || op == "confirm-pair";
}

bool isAssistCommand(const QString &op) {
    return op == "assist-set-enabled" || op == "assist-refresh-code" || op == "assist-set-refresh-policy"
        || op == "assist-connect" || op == "assist-disconnect-outbound" || op == "assist-set-inbound-control"
        || op == "assist-disconnect-inbound" || op == "assist-remove-recent" || op == "assist-clear-recent";
}

bool peerManageCommand(const QString &op) {
    return op == "unpair-device" || op == "clear-all-peers" || op == "reset-local-identity";
}

bool controllerCommand(const QString &op) {
    return op == "host-block-controller" || op == "host-unblock-controller";
}

bool groupCommand(const QString &op) {
    return op.startsWith("group-") || controllerCommand(op);
}

bool validPolicy(const QJsonObject &reply) {
    for (const auto key : {"managedMode", "approvalPending", "recoveryRequired", "upgradeRequired"})
        if (reply.contains(key) && !reply[key].isBool()) return false;
    for (const auto key : {"approvalStatus", "serviceStatus", "maintenancePhase"})
        if (reply.contains(key) && (!reply[key].isString() || reply[key].toString().size() > 128)) return false;
    for (const auto &row : reply["devices"].toArray()) {
        const auto item = row.toObject();
        if (item.contains("canAttemptViewer") && !item["canAttemptViewer"].isBool()) return false;
    }
    return true;
}

bool validPairState(const QJsonObject &s, bool managed) {
    if (s.size() != 15 || !s["directEndpoints"].isArray()) return false;
    for (const auto key : {"active", "canPairServer", "canPairDirect", "serviceManaged"})
        if (!s[key].isBool()) return false;
    for (const auto key : {"phase", "role", "transport", "code", "sas", "peerId", "peerName", "error", "notice"})
        if (!s[key].isString() || s[key].toString().size() > 256) return false;
    const auto phase = s["phase"].toString();
    const auto role = s["role"].toString();
    const auto transport = s["transport"].toString();
    const bool confirming = managed && phase == "approval-pending";
    const bool active = phase == "waiting" || phase == "connecting" || confirming
        || (managed && (phase == "committing" || phase == "cancelling"));
    const bool paired = phase == "paired";
    if (!active && !paired && phase != "idle" && phase != "failed" && phase != "cancelled"
        && !(managed && phase == "committed")) return false;
    if (phase == "idle" ? !role.isEmpty() || !transport.isEmpty()
        : (role != "controller" && role != "host" && role != "both") || (transport != "direct" && transport != "signal_server")) return false;
    const int secs = s["expiresInSec"].toInt(-1);
    if (managed && phase != "idle" && (role != "host" || transport != "signal_server" || paired)) return false;
    if (active != s["active"].toBool() || secs < 0 || secs > (active ? 120 : 0)
        || ((phase == "failed") != !s["error"].toString().isEmpty() && !(managed && phase == "connecting"))) return false;
    static const QRegularExpression code("^[A-HJ-NP-Z2-9]{4}(-[A-HJ-NP-Z2-9]{4}){3}\\z");
    static const QRegularExpression sas("^[0-9]{6}\\z"), id("^[a-f0-9]{12}\\z");
    if (phase == "waiting" ? (role != "host" && role != "both") || !code.match(s["code"].toString()).hasMatch()
                            : !s["code"].toString().isEmpty()) return false;
    static const QRegularExpression managedId("^[a-f0-9]{64}\\z");
    if (paired || confirming) {
        const auto &peerPattern = confirming ? managedId : id;
        if (!sas.match(s["sas"].toString()).hasMatch() || !peerPattern.match(s["peerId"].toString()).hasMatch()) return false;
    } else if (!s["sas"].toString().isEmpty() || !s["peerId"].toString().isEmpty() || !s["peerName"].toString().isEmpty()) return false;
    const auto endpoints = s["directEndpoints"].toArray();
    if (endpoints.size() > 16 || (!endpoints.isEmpty() && (phase != "waiting" || transport != "direct"))) return false;
    for (const auto &ep : endpoints) {
        const auto value = ep.toString();
        const QUrl url("tcp://" + value, QUrl::StrictMode);
        if (value.size() > 260 || !url.isValid() || url.host().isEmpty() || url.port() <= 0
            || !url.userInfo().isEmpty() || !url.path().isEmpty() || url.hasQuery() || url.hasFragment()) return false;
    }
    return true;
}

QJsonObject fileManagerRequest(const QString &op, const QString &deviceId = {}) {
    auto req = request(QStringLiteral("file-manager-") + op);
    if (!deviceId.isEmpty()) req.insert("deviceId", deviceId);
    return req;
}

bool isFileManagerDirectoryRequest(const QString &op) {
    return op == "file-manager-list-local" || op == "file-manager-list-remote"
        || op == "file-manager-mkdir" || op == "file-manager-rename" || op == "file-manager-delete";
}

bool validFileManagerReply(const QJsonObject &reply) {
    if (reply.contains("fileManager")) {
        const auto status = reply.value("fileManager").toObject();
        if (!status["available"].isBool() || !status["tasks"].isArray()
            || (status.contains("deviceId") && !status["deviceId"].isString())) return false;
    }
    if (reply.contains("fileManagerDir")) {
        const auto listing = reply.value("fileManagerDir").toObject();
        const auto side = listing["side"];
        if ((side != "local" && side != "remote") || !listing["path"].isString()
            || !listing["entries"].isArray()) return false;
    }
    if (reply.contains("fileManagerResult")) {
        const auto result = reply.value("fileManagerResult").toObject();
        if (!isFileManagerDirectoryRequest(result["op"].toString())
            || !result["ok"].isBool() || (result.contains("message") && !result["message"].isString())) return false;
    }
    return true;
}

bool firewallCommand(const QString &op) {
    return op == "get-firewall-status" || op == "repair-firewall";
}

bool maintenanceCommand(const QString &op) {
    return firewallCommand(op) || op == "get-cache-info" || op == "clear-cache";
}

bool backgroundRequest(const QString &op) {
    return op == "get-cache-info" || op == "snapshot" || op == "list-audio-outputs" || op == "signal-probe-status"
        || op == "set-focused-viewer";
}

// Rebuild every nested object. Never forward a QVariant subtree from an
// untrusted reply, including the JSON string returned for clipboard export.
QJsonObject scalars(const QJsonObject &src, std::initializer_list<const char *> keys) {
    QJsonObject result;
    for (auto key : keys) {
        const auto v = src.value(key);
        if (v.isString() || v.isBool() || v.isDouble()) result.insert(key, v);
    }
    return result;
}
QJsonArray stringsOnly(const QJsonValue &values) {
    QJsonArray result;
    for (const auto &value : values.toArray()) if (value.isString()) result.append(value);
    return result;
}
QJsonArray publicProfiles(const QJsonObject &src, bool portable) {
    QJsonArray result;
    for (const auto &entry : src["profiles"].toArray()) {
        const auto p = entry.toObject();
        auto row = scalars(p, {"id","name","mode","url","tls_policy","cert_pin_sha256","token_required","allow_proxy_tun","listen_port"});
        if (!portable) {
            row["hasToken"] = p["hasToken"].toBool();
            row["legacy"] = p["legacy"].toBool();
        }
        for (auto key : {"allowed_interfaces", "allowed_cidrs"})
            if (p.contains(key)) row[key] = stringsOnly(p[key]);
        QJsonArray endpoints;
        for (const auto &ep : p["endpoints"].toArray())
            endpoints.append(scalars(ep.toObject(), {"host","port","transport","external_hint"}));
        if (!endpoints.isEmpty()) row["endpoints"] = endpoints;
        QJsonArray servers;
        for (const auto &entry : p["ice_servers"].toArray()) {
            const auto server = entry.toObject();
            auto item = scalars(server, {"username", "credential_required"});
            item["urls"] = stringsOnly(server["urls"]);
            if (!portable) item["hasCredential"] = server["hasCredential"].toBool();
            servers.append(item);
        }
        if (!servers.isEmpty()) row["ice_servers"] = servers;
        result.append(row);
    }
    return result;
}
QJsonObject publicPolicies(const QJsonObject &src) {
    QJsonObject result;
    for (auto it = src.begin(); it != src.end(); ++it) {
        const auto id = it.key().toLatin1();
        if (id.size() != 64 || QByteArray::fromHex(id).toHex() != id) continue;
        const auto policy = it.value().toObject();
        auto item = scalars(policy, {"bound_profile_id", "allow_fallback"});
        if (policy.contains("paths")) item["paths"] = stringsOnly(policy["paths"]);
        result.insert(it.key(), item);
    }
    return result;
}
QVariantMap publicConfig(const QJsonObject &src) {
    auto config = scalars(src, {"revision","scope","editable","source","defaultProfileId","effectiveProfileId",
                                "effectiveUrl","restartRequired","notice"});
    config["profiles"] = publicProfiles(src, false);
    config["peerPolicies"] = publicPolicies(src["peerPolicies"].toObject());
    config["missingTokenProfileIds"] = stringsOnly(src["missingTokenProfileIds"]);
    return config.toVariantMap();
}
QString publicExport(const QString &text) {
    const auto src = QJsonDocument::fromJson(text.toUtf8()).object();
    if (src["version"] != 1 || !src["profiles"].isArray()) return {};
    auto bundle = scalars(src, {"version","default_profile_id"});
    bundle["profiles"] = publicProfiles(src, true);
    if (src.contains("peer_policies")) bundle["peer_policies"] = publicPolicies(src["peer_policies"].toObject());
    return QString::fromUtf8(QJsonDocument(bundle).toJson());
}
bool isUpdateRequest(const QString &op) {
    return op == "set-update-config" || op == "check-update" || op == "download-update"
        || op == "cancel-update" || op == "prepare-update" || op == "apply-update"
        || op == "set-update-automation" || op == "probe-update-sources";
}
bool installRequest(const QString &op) {
    return op == "download-update" || op == "prepare-update" || op == "apply-update";
}
QString newUpdateId() { return QUuid::createUuid().toString(QUuid::Id128); }
bool hexId(const QString &id, int size = 32) {
    return id.size() == size && std::all_of(id.cbegin(), id.cend(), [](QChar ch) {
        return (ch >= '0' && ch <= '9') || (ch >= 'a' && ch <= 'f');
    });
}
bool validRevision(const QString &revision) {
    return !revision.isEmpty() && revision.size() <= 128 &&
        std::all_of(revision.cbegin(), revision.cend(), [](QChar c) {
            return c >= '!' && c <= '~' && c != '/' && c != '\\';
        });
}
bool oneOf(const QJsonValue &value, std::initializer_list<const char *> names) {
    return value.isString() && std::any_of(names.begin(), names.end(),
        [&value](const char *name) { return value == name; });
}

bool validAssistRefreshPolicy(const QJsonValue &value) {
    return oneOf(value, {"after_session", "hourly", "every_12h", "every_24h", "off"});
}

bool validAssistState(const QJsonObject &obj) {
    static const QRegularExpression id("^[0-9]{9}\\z"), code("^[A-HJ-NP-Z2-9]{8}\\z");
    for (const auto key : {"available", "allowIncoming", "inboundActive", "inboundCanRevoke", "inboundCanDisconnect"})
        if (!obj[key].isBool()) return false;
    for (const auto key : {"reason", "hostError", "outboundError"})
        if (!obj[key].isString() || obj[key].toString().size() > 256) return false;
    for (const auto key : {"deviceId", "outboundTargetId"})
        if (!obj[key].isString() || (obj[key] != "" && !id.match(obj[key].toString()).hasMatch())) return false;
    if (!obj["formattedDeviceId"].isString() || obj["formattedDeviceId"].toString().size() > 16
        || !obj["code"].isString() || (obj["code"] != "" && !code.match(obj["code"].toString()).hasMatch())
        || !validAssistRefreshPolicy(obj["refreshPolicy"])
        || !oneOf(obj["hostPhase"], {"disabled", "publishing", "ready", "connecting", "active", "error"})
        || !oneOf(obj["inboundControlPolicy"], {"allowed", "read-only"})
        || !oneOf(obj["outboundPhase"], {"idle", "connecting", "connected", "failed"})
        || !obj["recentIds"].isArray() || obj["recentIds"].toArray().size() > 10) return false;
    for (const auto &value : obj["recentIds"].toArray())
        if (!value.isString() || !id.match(value.toString()).hasMatch()) return false;
    return true;
}

QVariantMap assistSnapshot(const QJsonObject &obj = {}) {
    return {{"available", obj["available"].toBool()}, {"reason", obj["reason"].toString()},
            {"allowIncoming", obj["allowIncoming"].toBool()}, {"deviceId", obj["deviceId"].toString()},
            {"formattedDeviceId", obj["formattedDeviceId"].toString()}, {"code", obj["code"].toString()},
            {"refreshPolicy", obj["refreshPolicy"].toString("after_session")},
            {"hostPhase", obj["hostPhase"].toString("disabled")}, {"hostError", obj["hostError"].toString()},
            {"inboundActive", obj["inboundActive"].toBool()},
            {"inboundControlPolicy", obj["inboundControlPolicy"].toString("allowed")},
            {"inboundCanRevoke", obj["inboundCanRevoke"].toBool()},
            {"inboundCanDisconnect", obj["inboundCanDisconnect"].toBool()},
            {"outboundPhase", obj["outboundPhase"].toString("idle")},
            {"outboundTargetId", obj["outboundTargetId"].toString()}, {"outboundError", obj["outboundError"].toString()},
            {"recentIds", stringsOnly(obj["recentIds"]).toVariantList()}};
}

QVariantMap assistViewerDescriptor(const QJsonObject &descriptor) {
    auto session = scalars(descriptor, {"sessionId", "deviceId", "deviceName", "state", "readOnly", "ephemeral",
        "pipeName", "token", "serverPid", "audioOutputControls", "clipboardControls", "hostUpdateControls"});
    if (descriptor.contains("pipeVersions")) {
        QJsonArray versions;
        for (const auto &v : descriptor["pipeVersions"].toArray())
            if (v == 1 || v == 2) versions.append(v);
        session["pipeVersions"] = versions;
    }
    // Never turn a malformed enhanced descriptor into an unverified legacy pipe.
    if (descriptor.contains("serverPid") && !descriptor["serverPid"].isDouble()) return {};
    if (descriptor.contains("capabilities")) {
        if (!descriptor["capabilities"].isObject()) return {};
        const auto caps = descriptor["capabilities"].toObject();
        for (const auto &value : caps)
            if (!value.isBool()) return {};
        session["capabilities"] = caps;
    }
    if (descriptor.contains("viewportState")) {
        const auto state = descriptor["viewportState"].toObject();
        if (!viewer::validViewportState(state)) return {};
        session["viewportState"] = state;
    }
    return session.toVariantMap();
}

bool isSharedPreference(const QString &op) {
    return op == "set-viewer-shortcuts" || op == "viewport.update" || op == "set-audio-output" || op == "set-theme-mode" || op == "set-close-mode" || op == "set-audio-volume"
        || op == "set-experimental-features" || op == "set-hud-visible" || op == "set-host-clipboard-allowed";
}
bool isPreference(const QString &op) {
    return op == "set-diag-config" || op == "set-signal-config" || isSharedPreference(op) || op == "set-control" || op == "set-audio-mute" || op == "set-update-config";
}
bool mergeDesktopPrefs(QJsonObject &prefs, const QJsonObject &source)
{
    if (!media::validDesktopPrefs(prefs) || !media::mergeVideoPrefs(prefs, source)) return false;
    // Older bridges omit HDR and reject commands that include it.
    if (source.contains("hdr")) {
        if (!source["hdr"].isBool()) return false;
        prefs["hdr"] = source["hdr"];
    }
    return true;
}

bool validPreferences(const QJsonObject &reply) {
    if (reply.contains("audioOutputState")) {
        const auto state = reply["audioOutputState"].toObject();
        if (state.size() != 6 || !media::validOutputId(state["requestedId"]) || !media::validAudioRoute(state))
            return false;
    }
    if ((reply.contains("audioOutputDeviceId") && !media::validOutputId(reply["audioOutputDeviceId"]))
        || (reply.contains("audioOutputs") && !media::validOutputs(reply["audioOutputs"]))
        || (reply.contains("audioOutputsSupported") && !reply["audioOutputsSupported"].isBool())
        || (reply.contains("audioOutputError") && !reply["audioOutputError"].isString())) return false;
    const int volume = reply["audioVolume"].toInt(-1);
    return (!reply.contains("audioVolume") || (volume >= 0 && volume <= 100))
        && (!reply.contains("experimentalFeatures") || reply["experimentalFeatures"].isBool())
        && (!reply.contains("hudVisible") || reply["hudVisible"].isBool())
        && (!reply.contains("hostClipboardAllowed") || reply["hostClipboardAllowed"].isBool())
        && (!reply.contains("themeMode") || reply["themeMode"] == "light" || reply["themeMode"] == "dark")
        && (!reply.contains("closeMode") || reply["closeMode"] == "hide" || reply["closeMode"] == "exit")
        && (!reply.contains("closeModeConfigured") || reply["closeModeConfigured"].isBool());
}

QVariantMap updateProbe(const QJsonObject &probe, bool v4) {
    if (!v4) return {{"state", "unknown"}, {"latencyMs", -1}, {"quality", "unknown"}, {"checkedAt", QString{}}};
    const auto latency = probe["latencyMs"].toInt(-2);
    const auto state = probe["state"];
    const auto quality = probe["quality"];
    if (latency < -1 || latency > 5000 || !probe["checkedAt"].isString()
        || !oneOf(state, {"unknown", "probing", "ok", "failed", "unsupported"})
        || (state == "ok" ? latency < 0 || !oneOf(quality, {"fast", "normal", "slow"})
                          : latency != -1 || !oneOf(quality, {"unknown", "unavailable"}))) return {};
    const auto checked = probe["checkedAt"].toString();
    if (!checked.isEmpty() && !QDateTime::fromString(checked, Qt::ISODate).isValid()) return {};
    return scalars(probe, {"state", "latencyMs", "quality", "checkedAt"}).toVariantMap();
}

// Only publish the documented fields to QML. In particular a token must never
// become part of a snapshot, even if an incompatible peer sends one.
QVariantMap updateSnapshot(const QJsonObject &info, const QString &version, const QString &secret = {}) {
    const auto mode = info["downloadMode"].toString();
    QVariantMap result{{"state", info["state"].toString("idle")},
                       {"currentVersion", info["currentVersion"].toString(version)},
                       {"source", info["source"] == "mirror" ? QStringLiteral("mirror") : QStringLiteral("github")},
                       {"hasToken", info["hasToken"].toBool()},
                       {"assetSize", info["assetSize"].toInteger()},
                       {"downloadedBytes", info["downloadedBytes"].toInteger()},
                       {"downloadMode", mode == "parallel" || mode == "single" ? mode : QString{}},
                       {"activeWorkers", std::max(0, info["activeWorkers"].toInt())},
                       {"bytesPerSecond", std::max(0., info["bytesPerSecond"].toDouble())},
                       {"handoffCommitted", info["handoffCommitted"].toBool()},
                       {"progress", std::clamp(info["progress"].toInt(), 0, 100)}};
    for (const auto *key : {"repo", "mirrorUrl", "defaultMirrorUrl", "latestVersion", "releaseName", "releaseNotes", "releaseUrl",
                            "assetName", "message", "checkedAt"})
        result.insert(key, info[key].toString());
    // Only a legacy peer may identify the release using the configured repository.
    result["releaseRepo"] = !info.contains("releaseRepo") && !info["updateNegotiated"].toBool()
        ? info["repo"].toString() : info["releaseRepo"].toString();
    const bool v4 = info["updateSchema"] == 4;
    result["uacFreeEligible"] = v4 && info["state"] == "ready" && info["signatureVerified"].toBool()
        && info["uacFreeEligible"].toBool();
    result["uacFreeReason"] = info["uacFreeReason"].toString().left(160);
    result["updateSchema"] = v4 ? 4 : 0;
    for (const auto *key : {"updateNegotiated", "automationSupported", "boundInstallSupported", "sourceProbeSupported",
                            "cacheSupported", "configValid", "autoCheck", "autoDownload", "autoCheckEffective",
                            "autoDownloadEffective", "automationPending", "automationPersisted", "signatureVerified",
                            "securityCritical", "downloadDeferred", "checkingInBackground", "revalidating"}) {
        if (v4 && !info[key].isBool()) return {};
        result[key] = v4 && info[key].toBool();
    }
    for (const auto *key : {"configRevision", "resolvedSource", "downloadSource", "operationOrigin", "releaseId",
                            "downloadId", "summary", "notes", "installOutcome", "installNotice"}) {
        if (v4 && !info[key].isString()) return {};
        result[key] = v4 ? info[key].toString() : QString{};
    }
    for (const auto *key : {"mirrorProbe", "githubProbe"}) {
        const auto probe = updateProbe(info[key].toObject(), v4);
        if (probe.isEmpty()) return {};
        result[key] = probe;
    }
    if (v4) {
        const auto revision = info["configRevision"].toString();
        if (!oneOf(info["state"], {"idle", "checking", "up_to_date", "available", "downloading", "ready",
                                   "authorizing", "draining", "launching", "applying", "outcome_unknown", "error"})
            || !oneOf(info["source"], {"auto", "mirror", "github"})
            || !oneOf(info["resolvedSource"], {"", "mirror", "github"})
            || !oneOf(info["downloadSource"], {"", "mirror", "github"})
            || !oneOf(info["operationOrigin"], {"", "manual", "automatic", "recovery"})
            || !oneOf(info["installOutcome"], {"", "installed", "setup_failed", "recovery_failed", "reboot_required", "unknown"})
            || (!revision.isEmpty() && !validRevision(revision))
            || (info["releaseId"] != "" && !hexId(info["releaseId"].toString(), 64))
            || (info["downloadId"] != "" && !hexId(info["downloadId"].toString()))) return {};
        result["source"] = info["source"].toString();
    }
    // Custom sources can defer fetching checksums until an explicit download.
    // This exception never authorizes a preflight or an automatic install.
    result["manualDownloadOnly"] = v4 && info["updateNegotiated"].toBool() && info["state"] == "available"
        && info["source"] != "auto" && !info["autoCheckEffective"].toBool()
        && !info["signatureVerified"].toBool() && info["releaseId"] == "";
    // An incompatible backend could echo the submitted value in an error
    // message even when the token field itself is excluded by the allowlist.
    for (const auto &value : {secret, info["token"].toString(), info["pat"].toString()}) {
        if (value.isEmpty()) continue;
        for (auto &field : result) {
            if (field.metaType().id() == QMetaType::QString && field.toString().contains(value))
                field = QString();
        }
    }
    return result;
}

QVariantMap localReceipt(const QJsonObject &req, const QString &status, const QString &reason = {}) {
    auto receipt = scalars(req, {"requestId", "releaseId", "downloadId", "preflightId"}).toVariantMap();
    receipt.insert("operation", req["op"].toString());
    receipt.insert("status", status);
    receipt.insert("reason", reason);
    receipt.insert("applied", status == "applied");
    receipt.insert("persisted", false);
    return receipt;
}

QVariantMap updateReceipt(const QJsonObject &reply, const QJsonObject &req, bool v4) {
    const auto op = req["op"].toString();
    const auto ok = reply["ok"].toBool();
    if (!v4) {
        const bool accepted = op == "download-update" || op == "apply-update";
        return localReceipt(req, !ok ? "rejected" : accepted ? "accepted" : "applied");
    }

    const auto r = reply["updateReceipt"].toObject();
    const bool rejected = oneOf(r["status"], {"rejected", "failed", "cancelled"});
    if (r["requestId"] != req["requestId"] || r["operation"] != op || !r["reason"].isString()
        || !r["applied"].isBool() || !r["persisted"].isBool()
        || (!rejected && (!ok || !oneOf(r["status"], {"accepted", "applied", "completed", "pending"})))) return {};
    for (const auto *key : {"releaseId", "downloadId", "preflightId"}) {
        if (r.contains(key) && (!hexId(r[key].toString(), qstrcmp(key, "releaseId") == 0 ? 64 : 32)
            || (req.contains(key) && r[key] != req[key]))) return {};
    }
    if (!rejected && ((installRequest(op) && r["releaseId"].toString() != req["releaseId"].toString())
        || (op == "download-update" && (r["status"] != "accepted" || !r.contains("downloadId")
            || r["downloadId"] != reply["update"].toObject()["downloadId"]))
        || (op == "cancel-update" && r["downloadId"] != req["downloadId"])
        || (op == "apply-update" && r["preflightId"] != req["preflightId"]))) return {};
    auto result = scalars(r, {"requestId", "operation", "status", "releaseId", "downloadId", "preflightId",
                              "applied", "persisted", "reason"}).toVariantMap();
    if (op == "set-update-automation" && oneOf(r["status"], {"applied", "pending"})
        && r["persisted"].toBool() && r["applied"].toBool()
        && validRevision(r["previousConfigRevision"].toString()) && validRevision(r["configRevision"].toString())) {
        result["previousConfigRevision"] = r["previousConfigRevision"].toString();
        result["configRevision"] = r["configRevision"].toString();
    }
    return result;
}

QVariantMap updatePreflight(const QJsonObject &reply, const QVariantMap &receipt, bool v4) {
    const auto info = reply["updatePreflight"].toObject();
    QVariantMap result;
    bool valid = reply["ok"].toBool() && receipt.value("status") == "applied" && receipt.value("applied").toBool();
    for (const auto *key : {"needsConfirmation", "inboundActive", "outboundActive", "superScreenActive",
                            "canDisconnectInbound", "canStopOutbound", "serviceManaged", "blocked"}) {
        valid &= info[key].isBool();
        result.insert(key, info[key].toBool());
    }
    for (const auto *key : {"blockReason", "sessionSummary"}) {
        valid &= !info.contains(key) || info[key].isString();
        result.insert(key, info[key].toString());
    }
    if (v4) {
        for (const auto *key : {"requestId", "releaseId", "preflightId"}) {
            valid &= info[key].isString() && info[key].toString() == receipt.value(key).toString();
            result.insert(key, info[key].toString());
        }
        const auto expiry = info["expiresAt"].toString();
        valid &= hexId(info["preflightId"].toString())
            && QDateTime::fromString(expiry, Qt::ISODate) > QDateTime::currentDateTimeUtc();
        result.insert("expiresAt", expiry);
    }
    // A missing or malformed decision must never be treated as permission to install.
    if (!valid || info["blocked"].toBool()) {
        result["blocked"] = true;
        if (v4) result["preflightId"] = QString{};
        if (result["blockReason"].toString().isEmpty()) result["blockReason"] = receipt.value("reason");
        if (result["blockReason"].toString().isEmpty())
            result["blockReason"] = Bridge::tr("无法确认当前远程会话状态，请重试。");
    }
    return result;
}

bool commitsUpdate(const QJsonObject &reply, const QString &op) {
    const auto info = reply["update"].toObject();
    if (info["state"] == "authorizing" || info["state"] == "draining") return false;
    return info["handoffCommitted"].toBool() || (op == "apply-update" && reply["ok"].toBool()
        && (reply["action"] == "update_launching" || reply["handoffCommitted"].toBool()));
}
}

Bridge::Bridge(QObject *parent, int requestTimeoutMs, int shutdownTimeoutMs)
    : QObject(parent), updateInfo(updateSnapshot({}, version)), assistInfo(assistSnapshot()), timeout(requestTimeoutMs)
{
    shortcuts_ = viewer::defaultShortcuts();
    RemoteViewerController::registerTypes();
    poll.setInterval(2000);
    audioFollowUp.setInterval(600);
    connect(&audioFollowUp, &QTimer::timeout, this, [this] {
        if (--audioPollsRemaining <= 0) audioFollowUp.stop();
        queryHostAudio();
    });
    probePoll.setInterval(150);
    connect(&probePoll, &QTimer::timeout, this, [this] {
        if (!failed && !stopping && pending.isEmpty()) writeRequest(request("signal-probe-status"));
    });
    deadline.setSingleShot(true);
    reap.setSingleShot(true);
    reap.setTimerType(Qt::PreciseTimer);
    reap.setInterval(shutdownTimeoutMs);
    connect(&poll, &QTimer::timeout, this, [this] {
        if (!failed && !stopping && pending.isEmpty()) writeRequest(request("snapshot"));
    });
    connect(&deadline, &QTimer::timeout, this, [this] { fail(tr("本地服务响应超时。请退出并重新打开工作台。")); });
    connect(&reap, &QTimer::timeout, this, &Bridge::forceStop);
    connect(&child, &QProcess::started, this, [this] {
        childProcess_ = pinBridgeProcess(child);
        childStarted = true;
        if (!stopping && !failed) {
            writeRequest(request("snapshot"));
            emit changed(); // Update commands can queue behind the first snapshot.
        }
    });
    connect(&child, &QProcess::readyReadStandardOutput, this, &Bridge::readReply);
    connect(&child, &QProcess::errorOccurred, this, [this](QProcess::ProcessError e) {
        if (e == QProcess::FailedToStart) {
            failedToStart = true;
            if (stopping) finishShutdown();
            else if (!failed && recycle != Recycle::Closing) fail(tr("无法启动同目录的 landremote.exe。请检查安装文件。"));
        } else if (!stopping && !failed && recycle != Recycle::Closing && e != QProcess::Crashed) {
            fail(tr("与本地服务的通信中断。"));
        }
    });
    connect(&child, &QProcess::finished, this, &Bridge::ended);
}

void Bridge::open(const QString &stateDir, quintptr hostWindow)
{
    if (startRequested || stopping) return;
    startRequested = true;
    epoch = newUpdateId();
    const QString program = QDir(QCoreApplication::applicationDirPath()).absoluteFilePath("landremote.exe");
    auto env = QProcessEnvironment::systemEnvironment();
    env.remove("LANDREMOTE_HOST_WINDOW"); // only our actual management window may be offered
    workbenchHwnd_ = hostWindow;
    // Older bridge binaries ignore this restricted DTO. A new one stages it
    // until the first save under the state directory's writer lease.
    env.insert("LANDREMOTE_LEGACY_VIEWPORT", QString::fromUtf8(
        QJsonDocument(QJsonObject::fromVariantMap(legacyViewport())).toJson(QJsonDocument::Compact)));
    if (hostWindow) env.insert("LANDREMOTE_HOST_WINDOW", QString::number(hostWindow));
    child.setProcessEnvironment(env);
    QStringList args{"desktop-bridge"};
    if (!stateDir.isEmpty()) args << "--state-dir" << QDir(stateDir).absolutePath();
    child.setStandardErrorFile(QProcess::nullDevice());
    child.setCreateProcessArgumentsModifier([](QProcess::CreateProcessArguments *args) {
        args->flags |= CREATE_NO_WINDOW;
    });
    deadline.start(std::min(timeout, 8000));
    child.start(program, args, QIODevice::ReadWrite);
}

std::shared_ptr<void> Bridge::viewerServer(const QVariantMap &descriptor) const
{
    const auto pid = QJsonValue::fromVariant(descriptor.value("serverPid")).toInteger(-1);
    const auto it = viewers.constFind(descriptor.value("sessionId").toString());
    if (!childProcess_ || child.state() != QProcess::Running || child.processId() != pid ||
        GetProcessId(childProcess_.get()) != pid || WaitForSingleObject(childProcess_.get(), 0) != WAIT_TIMEOUT ||
        it == viewers.cend() || it->device != descriptor.value("deviceId").toString() ||
        it->pipe != descriptor.value("pipeName").toString()) return {};
    return childProcess_;
}

QVariantMap Bridge::legacyViewport() const
{
    auto settings = RemoteViewerWin::viewerSettings();
    settings.setFallbacksEnabled(false);
    QVariantMap patch;
    const auto mode = settings.value("viewer/scaleMode").toString();
    if (mode == "fit" || mode == "actual_1to1" || mode == "fill") patch["scaleMode"] = mode;
    const auto pan = settings.value("viewer/edgePanEnabled").toString();
    if (pan == "0" || pan == "1" || pan == "false" || pan == "true")
        patch["edgePanEnabled"] = pan == "1" || pan == "true";
    const auto bounds = settings.value("viewer/windowBoundsPx").toRect();
    if (bounds.isValid())
        patch["savedWindowRect"] = QVariantMap{{"x", bounds.x()}, {"y", bounds.y()},
            {"width", bounds.width()}, {"height", bounds.height()}};
    return patch;
}

void Bridge::setViewportPrefs(const QString &expectedRevision, const QVariantMap &patch)
{
    auto req = request("viewport.update");
    req["expectedRevision"] = expectedRevision;
    req["patch"] = QJsonObject::fromVariantMap(patch);
    action(req);
}

bool Bridge::busy() const {
    const bool backgroundProbe = pending == "probe-update-sources" && !activeUpdate.value("manual").toBool();
    return recycle != Recycle::None || !queued.isEmpty() || !viewerStarts.isEmpty() || !viewerStops.isEmpty()
        || !automationSlot.isEmpty() || !cancelSlot.isEmpty() || checkPending
        || probeSlot.value("manual").toBool() || (!pending.isEmpty() && !backgroundRequest(pending) && !backgroundProbe);
}
bool Bridge::refreshing() const { return pending == "refresh" || queued.value("op").toString() == "refresh"; }
QString Bridge::inboundStatus() const {
    if (!hostObservable()) return tr("本机共享状态未知");
    if (!canDisconnect()) return tr("本机屏幕未共享");
    return policy == "read-only" ? tr("本机屏幕共享中 · 仅观看") : tr("本机屏幕共享中");
}
void Bridge::setControlPolicy(const QString &value) {
    auto req = request("set-control"); req.insert("mode", value);
    action(req, value == "read-only"); // Drop a stale session revoke if sharing ends during a poll.
}
void Bridge::setDefaultControlPolicy(const QString &value) {
    auto req = request("set-control"); req.insert("mode", value); action(req);
}
void Bridge::setUpdateConfig(const QString &repo, const QString &token, bool clearToken) {
    setUpdateConfig({}, {}, repo, token, clearToken);
}
void Bridge::setUpdateConfig(const QVariant &source, const QVariant &mirrorUrl,
                             const QString &repo, const QString &token, bool clearToken) {
    // Legacy imperative callers have no draft. Capture their revision at submission.
    setUpdateConfig(source, mirrorUrl, repo, token, clearToken, updateInfo.value("configRevision").toString());
}
void Bridge::setUpdateConfig(const QVariant &source, const QVariant &mirrorUrl,
                             const QVariant &repo, const QString &token, bool clearToken,
                             const QString &configRevision) {
    auto req = request("set-update-config");
    // An unchanged draft field keeps its stored value, including an automatic default.
    if (!source.isNull()) req["source"] = source.toString();
    if (!mirrorUrl.isNull()) req["mirrorUrl"] = mirrorUrl.toString();
    if (!repo.isNull()) req["repo"] = repo.toString();
    if (negotiated()) req["configRevision"] = configRevision;
    req["token"] = token;
    req["clearToken"] = clearToken;
    if (submitUpdate(req).isEmpty()) emit preferenceFinished("set-update-config", false);
}
QString Bridge::updateMirrorHost(const QString &url) const {
    const QUrl parsed(url, QUrl::StrictMode);
    if (!parsed.isValid() || parsed.scheme() != "https" || parsed.authority().contains('@')) return {};
    return parsed.host();
}
QVariantMap Bridge::diagState() const {
    auto state = diagResult;
    const auto op = diagUploading ? QStringLiteral("upload-diag")
                                  : queued.isEmpty() ? pending : queued.value("op").toString();
    state["busy"] = diagCommand(op);
    state["action"] = diagCommand(op) ? op : QString{};
    return state;
}

void Bridge::getDiagConfig() {
    if (busy()) { getDiagPending = true; return; }
    action(request("get-diag-config"));
}
void Bridge::setDiagConfig(const QString &url, const QString &token, bool clearToken) {
    auto req = request("set-diag-config");
    req["uploadUrl"] = url;
    req["token"] = token;
    req["clearToken"] = clearToken;
    action(std::move(req));
}
void Bridge::exportDiagnostics() { action(request("export-diag")); }
void Bridge::uploadDiagnostics() {
    const auto url = diagInfo.value("uploadUrl").toString();
    if (url.isEmpty() || diagUploading) return;
    auto req = request("upload-diag");
    req["uploadUrl"] = url;
    req["background"] = true;
    action(std::move(req));
}
void Bridge::revealDiagFile(const QString &path) {
    if (path.isEmpty() || path != diagResult.value("lastExportPath").toString()) return;
    auto req = request("reveal-path");
    req["path"] = path;
    action(std::move(req));
}
void Bridge::copyDiagReference() {
    const auto ref = diagResult.value("lastUploadRef").toString();
    if (!ref.isEmpty()) QGuiApplication::clipboard()->setText(ref);
}

// Metadata replies have no live desktop snapshot. Only expose public fields.
bool Bridge::applyDiag(const QJsonObject &reply) {
    diagResult["error"] = QString{};
    if (!reply["ok"].toBool()) {
        if (pending == "get-diag-config") diagInfo.clear();
        diagResult["error"] = reply["message"].toString(tr("诊断操作失败，请重试。"));
        return true;
    }
    if (pending == "get-diag-config" || pending == "set-diag-config") {
        const auto cfg = reply["diagConfig"].toObject();
        if (!cfg["uploadUrl"].isString() || !cfg["hasToken"].isBool() || !cfg["defaultExportDir"].isString()) return false;
        diagInfo = {{"uploadUrl", cfg["uploadUrl"].toString()}, {"hasToken", cfg["hasToken"].toBool()},
                    {"defaultExportDir", cfg["defaultExportDir"].toString()}};
    } else if (pending == "export-diag") {
        const auto data = reply["diagExport"].toObject();
        const auto size = data["sizeBytes"].toInteger(-1);
        if (size <= 0 || size > 5 * 1024 * 1024 || data["path"].toString().isEmpty()) return false;
        diagResult["sizeBytes"] = size;
        diagResult["lastExportPath"] = data["path"].toString();
        diagResult["message"] = tr("诊断包已导出");
    } else if (pending == "upload-diag") {
        diagResult["lastUploadRef"] = QString{};
        diagResult["message"] = QString{};
        diagUploading = reply["diagPending"].toBool();
        if (!diagUploading) return finishDiagUpload(reply);
        updatePollInterval();
    }
    return true;
}

bool Bridge::finishDiagUpload(const QJsonObject &reply) {
    diagUploading = false;
    const auto error = reply["diagUploadError"].toString();
    diagResult["error"] = error;
    if (!error.isEmpty()) return true;
    const auto data = reply["diagUpload"].toObject();
    const auto size = data["sizeBytes"].toInteger(-1);
    const int status = data["statusCode"].toInt();
    if (size <= 0 || size > 5 * 1024 * 1024 || status < 200 || status >= 300) return false;
    const auto ref = data["reference"].toString();
    const auto preview = data["bodyPreview"].toString();
    diagResult["sizeBytes"] = size;
    diagResult["lastUploadRef"] = ref;
    diagResult["message"] = ref.isEmpty() && !preview.isEmpty() ? tr("上传成功 · %1").arg(preview) : tr("上传成功");
    return true;
}

void Bridge::manageService(const QString &actionName) {
    if (actionName != "install" && actionName != "start" && actionName != "restart") return;
    if (busy() || flushing || !updateEnabled() || diagUploading) {
        emit serviceActionFinished(false, tr("工作台正忙，请稍后重试。"));
        return;
    }
    auto req = request("manage-service");
    req["action"] = actionName;
    action(std::move(req));
}

bool Bridge::firewallBusy() const {
    return firewallPending || firewallCommand(pending) || firewallCommand(queued.value("op").toString());
}

void Bridge::getCacheInfo() {
    if (pending == "get-cache-info") return;
    cachePending = !pending.isEmpty() || busy();
    if (!cachePending) action(request("get-cache-info"));
}

void Bridge::clearCache() {
    if (!updateEnabled() || busy() || flushing) {
        emit cacheActionFinished(false, tr("工作台正忙，请稍后重试。"));
        return;
    }
    action(request("clear-cache"));
}

void Bridge::getFirewallStatus() {
    if (firewallCommand(pending)) return;
    firewallPending = !pending.isEmpty() || busy();
    if (firewallPending) emit changed();
    else action(request("get-firewall-status"));
}

void Bridge::repairFirewall() {
    if (!updateEnabled() || busy() || firewallBusy() || flushing) {
        emit firewallActionFinished(false, tr("工作台正忙，请稍后重试。"));
        return;
    }
    action(request("repair-firewall"));
}

void Bridge::getSignalConfig() {
    if (busy()) { getSignalPending = true; return; }
    getSignalPending = false;
    action(request("get-signal-config"));
}
void Bridge::setSignalConfig(const QVariantMap &payload) {
    auto req = QJsonObject::fromVariantMap(payload);
    req["v"] = 1;
    req["op"] = "set-signal-config";
    action(std::move(req));
}
void Bridge::probeSignal(const QVariantMap &payload) {
    auto req = QJsonObject::fromVariantMap(payload);
    req["v"] = 1;
    req["op"] = "probe-signal";
    action(std::move(req));
}
void Bridge::cancelSignalProbe() {
    if (busy()) { cancelProbePending = true; return; }
    action(request("cancel-signal-probe"));
}
void Bridge::previewSignalImport(const QString &text) {
    if (text.toUtf8().size() > 48 * 1024) {
        emit signalImportPreviewed(false, {}, tr("配置包不能超过 48 KiB。"));
        return;
    }
    auto req = request("preview-signal-import");
    req["jsonText"] = text;
    action(std::move(req));
}
void Bridge::exportSignalConfig() { action(request("export-signal-config")); }

void Bridge::signalFailure(const QString &op, const QString &error) {
    if (op == "preview-signal-import") emit signalImportPreviewed(false, {}, error);
    else if (op == "export-signal-config") emit signalConfigExported(false, {}, error);
    else emit signalOperationFailed(error);
}

void Bridge::applySignal(const QJsonObject &reply) {
    const auto probe = reply["signal"].toObject()["probe"].toObject();
    if (!probe.isEmpty()) {
        const auto next = scalars(probe, {"probeId","running","cancelled","profileId","ok","stage","code",
            "dns_ms","tcp_ms","tls_ms","ws_ms","upgrade_ms","auth_ms","observed_pin","expected_pin",
            "http_status","authenticated"}).toVariantMap();
        if (next != probeInfo) {
            probeInfo = next;
            if (next.value("running").toBool()) probePoll.start();
            else probePoll.stop();
            emit changed();
        }
    }
    if (pending == "snapshot" && !signalInfo.isEmpty()) {
        const auto summary = reply["signal"].toObject();
        if (summary["scope"] == "service-managed" && summary["restartRequired"].isBool()
            && !summary["restartRequired"].toBool() && signalInfo.value("restartRequired").toBool()
            && summary["revision"].toString() == signalInfo.value("revision").toString()) {
            signalInfo["restartRequired"] = false;
            signalInfo["notice"] = tr("信令配置已保存，后台服务已自动重载。");
            emit changed();
        }
        if ((summary["scope"].isString() && summary["scope"].toString() != signalInfo.value("scope").toString())
            || (summary["editable"].isBool() && summary["editable"].toBool() != signalInfo.value("editable").toBool()))
            getSignalPending = true;
    }
    if (!signalCommand(pending)) return;
    if (!reply["ok"].toBool()) {
        // Never pass through arbitrary backend error text containing user input.
        if (pending == "get-signal-config") { signalInfo.clear(); emit changed(); }
        if (pending == "signal-probe-status") probePoll.stop();
        signalFailure(pending, pending == "preview-signal-import" ? tr("配置包无效，请检查格式并移除凭据。")
            : pending == "get-signal-config" ? tr("无法读取信令配置，请检查配置文件。")
            : pending == "set-signal-config" && reply["code"] == "direct-tls"
                ? tr("直连 tcp-tls 本机监听需要状态目录中存在有效的 direct.crt 和 direct.key。普通局域网直连请将传输协议切换为 tcp 后再保存。")
            : pending == "set-signal-config" && reply["code"] == "builtin-destination"
                ? tr("内置默认信令的地址和证书随版本更新。请为自定义地址输入新令牌，或新增自建信令配置。")
            : tr("操作失败，请检查配置或重新打开设置。"));
        return;
    }
    if (pending == "get-signal-config" || pending == "set-signal-config") {
        signalInfo = publicConfig(reply["signalConfig"].toObject());
        signalInfo["probe"] = probeInfo;
        emit changed();
    } else if (pending == "preview-signal-import") {
        const auto preview = reply["signalPreview"].toObject();
        if (!preview["profiles"].isArray()) signalFailure(pending, tr("无法预览配置包。"));
        else emit signalImportPreviewed(true, publicConfig(preview), {});
    } else if (pending == "export-signal-config") {
        const auto text = publicExport(reply["signalExport"].toString());
        if (text.isEmpty()) signalFailure(pending, tr("无法导出配置。"));
        else emit signalConfigExported(true, text, {});
    }
}

bool Bridge::openUpdateRelease() {
    static const QRegularExpression repoPattern(R"(^[A-Za-z0-9._-]{1,100}/[A-Za-z0-9._-]{1,100}\z)");
    static const QRegularExpression tagPattern(
        R"(^v?(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)\.(?:0|[1-9][0-9]*)(?:-[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*)?(?:\+[A-Za-z0-9-]+(?:\.[A-Za-z0-9-]+)*)?\z)");
    const auto repo = updateInfo.value("releaseRepo").toString();
    const auto tag = updateInfo.value("latestVersion").toString();
    const auto url = updateInfo.value("releaseUrl").toString();
    // Compare the original bytes before QUrl can normalize aliases or encoded separators.
    if (!updateEnabled() || !repoPattern.match(repo).hasMatch() || repo.contains("..")
        || repo.startsWith("./") || repo.endsWith("/.") || tag.size() > 128 || !tagPattern.match(tag).hasMatch()
        || url != "https://github.com/" + repo + "/releases/tag/" + tag) return false;
    return QDesktopServices::openUrl(QUrl(url, QUrl::StrictMode));
}

void Bridge::notifySystemResume() {
    if (failed || stopping || flushing) return;
    resumePending = true;
    if (negotiated()) QTimer::singleShot(0, this, &Bridge::dispatchNext);
}

void Bridge::checkUpdate() {
    if (!updateEnabled() || flushing || pending == "check-update" || checkPending
        || updateInfo.value("checkingInBackground").toBool()) return;
    checkPending = true;
    dispatchNext();
    if (checkPending) emit changed();
}
void Bridge::downloadUpdate() { requestUpdateDownload(updateInfo.value("releaseId").toString()); }
void Bridge::cancelUpdate() { requestUpdateCancel(updateInfo.value("downloadId").toString()); }
void Bridge::prepareUpdate() { requestUpdatePreflight(updateInfo.value("releaseId").toString()); }
void Bridge::applyUpdate(bool allowDisconnect) { requestUpdateApply({}, {}, allowDisconnect); }

QString Bridge::setUpdateAutomation(const QVariantMap &change) {
    if (change.isEmpty()) return {};
    auto req = request("set-update-automation");
    for (auto it = change.cbegin(); it != change.cend(); ++it) {
        if ((it.key() != "autoCheck" && it.key() != "autoDownload") || it.value().metaType().id() != QMetaType::Bool)
            return {};
        req[it.key()] = it.value().toBool();
    }
    return submitUpdate(req);
}
QString Bridge::probeUpdateSources(bool manual) {
    auto req = request("probe-update-sources");
    req["manual"] = manual;
    return submitUpdate(req);
}
QString Bridge::requestUpdateDownload(const QString &releaseId) {
    auto req = request("download-update");
    if (negotiated()) req["releaseId"] = releaseId;
    return submitUpdate(req);
}
QString Bridge::requestUpdateCancel(const QString &downloadId) {
    auto req = request("cancel-update");
    if (negotiated()) req["downloadId"] = downloadId;
    return submitUpdate(req);
}
QString Bridge::requestUpdatePreflight(const QString &releaseId) {
    auto req = request("prepare-update");
    if (negotiated()) req["releaseId"] = releaseId;
    return submitUpdate(req);
}
QString Bridge::requestUpdateApply(const QString &releaseId, const QString &preflightId, bool allowDisconnect) {
    auto req = request("apply-update");
    if (negotiated()) {
        req["releaseId"] = releaseId;
        req["preflightId"] = preflightId;
    }
    req["allowDisconnect"] = allowDisconnect;
    req["clientPid"] = QCoreApplication::applicationPid();
    return submitUpdate(req);
}

bool Bridge::validUpdateRequest(const QJsonObject &req) const {
    if (!updateEnabled()) return false;
    const auto op = req["op"].toString();
    if (managedMode() && installRequest(op) && (!negotiated() || !controllerAvailable()
        || recoveryRequired() || upgradeRequired() || serviceStatus() == "maintenance")) return false;
    if (op == "set-update-automation") return negotiated() && updateInfo.value("automationSupported").toBool()
        && validRevision(updateInfo.value("configRevision").toString());
    if (op == "probe-update-sources") return negotiated() && updateInfo.value("sourceProbeSupported").toBool();
    if (op == "set-update-config")
        return (!negotiated() || validRevision(req["configRevision"].toString()))
            && (!req.contains("source") || oneOf(req["source"], {"mirror", "github"}) || (negotiated() && req["source"] == "auto"));
    if (!negotiated()) return !schemaOffered;
    if (op == "cancel-update") return hexId(req["downloadId"].toString())
        && req["downloadId"].toString() == updateInfo.value("downloadId").toString();
    if (updateInfo.value("checkingInBackground").toBool()) return false;
    if (op == "download-update" && req["releaseId"] == "") return updateInfo.value("manualDownloadOnly").toBool();
    return updateInfo.value("boundInstallSupported").toBool()
        && hexId(req["releaseId"].toString(), 64) && req["releaseId"].toString() == updateInfo.value("releaseId").toString()
        && (op != "apply-update" || (!permitId.isEmpty() && req["preflightId"] == permitId
            && QDateTime::currentMSecsSinceEpoch() < permitExpiryMs));
}

void Bridge::rejectUpdate(const QJsonObject &req, const QString &status) {
    if (req.contains("requestId")) emit updateOperationReceipt(localReceipt(req, status,
        status == "cancelled" ? tr("更新操作已取消。") : tr("更新请求无效或已过期，请重试。")));
}

QString Bridge::submitUpdate(QJsonObject req) {
    const auto id = newUpdateId();
    req.insert("requestId", id);
    const auto op = req.value("op").toString();
    if (flushing || !validUpdateRequest(req) || (installRequest(op) && (!viewerStops.isEmpty() || pending == "stop-viewer"))) {
        rejectUpdate(req, "rejected");
        return {};
    }
    QJsonObject superseded;
    if (op == "set-update-automation") {
        for (const auto *key : {"autoCheck", "autoDownload"})
            if (automationSlot.contains(key) && !req.contains(key)) req[key] = automationSlot.value(key);
        superseded = std::exchange(automationSlot, req);
    } else if (op == "cancel-update") {
        superseded = std::exchange(cancelSlot, req);
    } else if (op == "probe-update-sources") {
        if (!req["manual"].toBool() && !probeSlot.isEmpty()) return {};
        superseded = std::exchange(probeSlot, req);
    } else if (queued.isEmpty()) {
        queued = req;
        queuedRequiresInbound = false;
    } else {
        rejectUpdate(req, "rejected");
        return {};
    }
    rejectUpdate(superseded, "cancelled");
    if (op == "set-update-automation" || (op == "probe-update-sources" && !req["manual"].toBool())) {
        // Coalesce all changes in this event turn. Shutdown drains the slot synchronously.
        QTimer::singleShot(0, this, &Bridge::dispatchNext);
        if (op == "set-update-automation") emit changed();
    } else {
        dispatchNext();
        if (!pending.isEmpty() && activeUpdate.value("requestId") != id) emit changed();
    }
    return failed || stopping ? QString{} : id;
}
void Bridge::refresh() { action(request("refresh")); }
void Bridge::requestOperator() { action(request("request-operator")); }
void Bridge::confirmPair() { action(request("confirm-pair")); }
void Bridge::startPair(const QVariantMap &params) {
    auto req = QJsonObject::fromVariantMap(params);
    req["v"] = 1;
    req["op"] = "start-pair";
    action(req);
}
void Bridge::cancelPair() {
    if (busy()) { cancelPairPending = true; return; }
    action(request("cancel-pair"));
}
void Bridge::resetPair() { action(request("reset-pair")); }
void Bridge::unpairDevice(const QString &deviceId) {
    unpairDeviceDirection(deviceId, {});
}
void Bridge::unpairDeviceDirection(const QString &deviceId, const QString &direction) {
    auto req = request("unpair-device");
    req["deviceId"] = deviceId;
    if (!direction.isEmpty()) req["direction"] = direction;
    action(std::move(req));
}

void Bridge::setHostAccess(const QJsonObject &reply)
{
    // Project only public snapshot fields. Recovery material is delivered to
    // the requesting dialog once and is never stored in a QML property here.
    QVariantList controllers;
    for (const auto &row : reply["controllers"].toArray()) {
        const auto item = row.toObject();
        if (item["deviceId"].toString().isEmpty() || !oneOf(item["source"], {"pairwise", "group"})) continue;
        controllers.append(scalars(item, {"deviceId", "name", "source", "role", "canHost",
                                         "canController", "active", "denied", "pairedAt"}).toVariantMap());
    }
    auto inbound = scalars(reply["activeInbound"].toObject(),
                           {"deviceId", "name", "source", "controlPolicy", "connectedAt"}).toVariantMap();
    const auto state = reply["group"].toObject();
    auto group = scalars(state, {"initialized", "managedBlocked", "groupId", "groupName", "rosterRevision",
                                 "adminRevision", "isAdmin", "hasConflict", "syncedCount", "pendingCount",
                                 "hasVault", "localDeviceId", "localPublicKey"}).toVariantMap();
    QVariantList members;
    for (const auto &member : state["members"].toArray())
        members.append(scalars(member.toObject(), {"deviceId", "name", "canHost", "canController",
                                                   "isAdmin", "isLocal", "syncStatus"}).toVariantMap());
    if (!group.isEmpty()) group["members"] = members;
    if (controllers == controllerRows && inbound == inboundInfo && group == groupInfo) return;
    controllerRows = std::move(controllers);
    inboundInfo = std::move(inbound);
    groupInfo = std::move(group);
    emit hostAccessChanged();
}

void Bridge::blockController(const QString &deviceId) {
    action({{"v", 1}, {"op", "host-block-controller"}, {"deviceId", deviceId}});
}
void Bridge::unblockController(const QString &deviceId) {
    action({{"v", 1}, {"op", "host-unblock-controller"}, {"deviceId", deviceId}});
}
void Bridge::createGroup(const QString &name, const QString &passphrase) {
    action({{"v", 1}, {"op", "group-create"}, {"name", name}, {"passphrase", passphrase}});
}
void Bridge::joinGroup(const QString &groupId) {
    action({{"v", 1}, {"op", "group-join"}, {"groupId", groupId}});
}
void Bridge::addGroupMember(const QString &deviceId, const QString &publicKey, const QString &name,
                            bool canHost, bool canController) {
    QJsonObject req{{"v", 1}, {"op", "group-add-member"}, {"name", name},
                    {"canHost", canHost}, {"canController", canController}};
    if (!deviceId.isEmpty()) req["deviceId"] = deviceId;
    if (!publicKey.isEmpty()) req["publicKey"] = publicKey;
    action(std::move(req));
}
void Bridge::changeGroupMember(const QString &deviceId, const QString &name, bool canHost, bool canController) {
    action({{"v", 1}, {"op", "group-change-member"}, {"deviceId", deviceId}, {"name", name},
            {"canHost", canHost}, {"canController", canController}});
}
void Bridge::removeGroupMember(const QString &deviceId) {
    action({{"v", 1}, {"op", "group-remove-member"}, {"deviceId", deviceId}});
}
void Bridge::changeGroupPassphrase(const QString &oldPassphrase, const QString &secretKey, const QString &newPassphrase) {
    action({{"v", 1}, {"op", "group-change-passphrase"}, {"oldPassphrase", oldPassphrase},
            {"secretKey", secretKey}, {"newPassphrase", newPassphrase}});
}
void Bridge::revokeGroupAdmin(const QString &targetDeviceId, const QString &passphrase, const QString &secretKey) {
    action({{"v", 1}, {"op", "group-revoke-admin"}, {"targetDeviceId", targetDeviceId},
            {"passphrase", passphrase}, {"secretKey", secretKey}});
}
void Bridge::syncGroupNow() { action(request("group-sync-now")); }
void Bridge::exportGroupVault() { action(request("group-export-vault")); }
bool Bridge::saveGroupVault(const QString &vaultJson) {
    if (!QJsonDocument::fromJson(vaultJson.toUtf8()).isObject()) return false;
    QFileDialog dialog(nullptr, tr("导出加密恢复包"));
    dialog.setAcceptMode(QFileDialog::AcceptSave);
    dialog.setNameFilter(tr("JSON 文件 (*.json)"));
    dialog.setDefaultSuffix("json");
    dialog.selectFile("LandRemote-vault.json");
    if (dialogOwner) {
        dialog.winId();
        dialog.windowHandle()->setTransientParent(dialogOwner);
    }
    if (dialog.exec() != QDialog::Accepted || dialog.selectedFiles().isEmpty()) return false;
    QSaveFile file(dialog.selectedFiles().first());
    const auto bytes = vaultJson.toUtf8();
    return file.open(QIODevice::WriteOnly) && file.write(bytes) == bytes.size() && file.commit();
}
void Bridge::clearAllPeers() { action(request("clear-all-peers")); }
void Bridge::resetLocalIdentity() { action(request("reset-local-identity")); }

void Bridge::setAssistState(const QJsonObject &state) {
    auto next = assistSnapshot(state);
    if (assistInfo == next) return;
    assistInfo = std::move(next);
    emit assistStateChanged();
}

void Bridge::setAssistEnabled(bool enabled) {
    auto req = request("assist-set-enabled");
    req["enabled"] = enabled;
    action(req);
}
void Bridge::refreshAssistCode() { action(request("assist-refresh-code")); }
void Bridge::setAssistRefreshPolicy(const QString &policy) {
    if (!validAssistRefreshPolicy(policy)) return;
    auto req = request("assist-set-refresh-policy");
    req["policy"] = policy;
    action(req);
}
void Bridge::startAssistConnect(const QString &targetId, const QString &code, bool readOnly) {
    const auto id = AssistInvite::normalizeId(targetId);
    const auto normalized = AssistInvite::normalizeCode(code);
    if (id.isEmpty() || normalized.isEmpty()) return;
    auto req = request("assist-connect");
    req["targetId"] = id;
    req["code"] = normalized;
    req["readOnly"] = readOnly;
    action(std::move(req));
}
void Bridge::disconnectAssistOutbound() {
    if (viewers.value(primaryViewer).ephemeral) stopViewer();
    else action(request("assist-disconnect-outbound"));
}
void Bridge::setAssistInboundControl(const QString &mode) {
    if (mode != "read-only") return;
    auto req = request("assist-set-inbound-control");
    req["mode"] = mode;
    action(req);
}
void Bridge::disconnectAssistInbound() { action(request("assist-disconnect-inbound")); }
void Bridge::removeAssistRecent(const QString &targetId) {
    const auto id = AssistInvite::normalizeId(targetId);
    if (id.isEmpty()) return;
    auto req = request("assist-remove-recent");
    req["targetId"] = id;
    action(req);
}
void Bridge::clearAssistRecent() { action(request("assist-clear-recent")); }

bool Bridge::copyAssistInvite() {
    const auto id = assistInfo.value("deviceId").toString();
    const auto code = assistInfo.value("code").toString();
    const auto text = AssistInvite::formatInvite(id, code);
    auto *clipboard = QGuiApplication::clipboard();
    if (text.isEmpty() || !clipboard) return false;
    clipboard->setText(text);
    lastSelfCopiedInvite_ = text;
    lastSelfCopiedId_ = id;
    lastSelfCopiedCode_ = code;
    lastAppliedInvite_.clear();
    return true;
}

QVariantMap Bridge::inspectAssistClipboard() { return readAssistClipboard(false); }
QVariantMap Bridge::takeNewAssistInvite() { return readAssistClipboard(true); }
QVariantMap Bridge::readAssistClipboard(bool newOnly) {
    const auto *clipboard = QGuiApplication::clipboard();
    const auto *mime = clipboard ? clipboard->mimeData() : nullptr;
    const auto text = mime && mime->hasText() ? mime->text() : QString{};
    // Remember only an applied invitation. A manual edit must survive focus
    // changes, even if the user explicitly cleared both fields.
    if (text != lastAppliedInvite_) lastAppliedInvite_.clear();
    else if (newOnly) return {{"matched", false}};
    const auto parsed = AssistInvite::parseInvite(text);
    const auto ownId = assistInfo.value("deviceId").toString();
    if (!parsed.matched || text == lastSelfCopiedInvite_ || (!ownId.isEmpty() && parsed.deviceId == ownId))
        return {{"matched", false}};
    if (newOnly) lastAppliedInvite_ = text;
    return {{"matched", true}, {"deviceId", parsed.deviceId},
            {"formattedDeviceId", parsed.formattedDeviceId}, {"code", parsed.code}};
}

void Bridge::disconnectSession() { action(request("disconnect")); }
void Bridge::startDevice(const QString &id, bool readOnly) {
    auto req = request("start");
    req.insert("deviceId", id);
    if (readOnly) req.insert("readOnly", true);
    // Consecutive clicks on different rows can arrive before the first
    // descriptor. Keep JSONL serial and revalidate each start on dispatch.
    if (supportsViewerSet && !managedMode() && (pending == "start" || queued.value("op") == "start" || !viewerStarts.isEmpty())) {
        if (flushing || !allowed(req) || pendingDevice == id || queued.value("deviceId") == id || viewerStarts.size() >= 4) return;
        for (const auto &start : std::as_const(viewerStarts))
            if (start["deviceId"] == id) return;
        viewerStarts.enqueue(req);
        emit changed();
        return;
    }
    action(req);
}
void Bridge::readViewerUpdate(ViewerEntry &entry, const QJsonObject &descriptor)
{
    const auto raw = descriptor["remoteHostUpdate"].toObject();
    const auto serial = descriptor["updateGeneration"].toString();
    const auto generation = serial.toLongLong();
    const auto offer = descriptor["updateOfferId"].toString();
    QVariantMap status;
    QString nextOffer;
    if (!entry.ephemeral && descriptor["hostUpdateControls"] == true
        && oneOf(raw["state"], {"", "available", "requesting", "updating", "reconnecting", "failed"})
        && raw["eligible"].isBool() && raw["securityCritical"].isBool()
        && raw["hostVersion"].isString() && raw["targetVersion"].isString() && raw["message"].isString()) {
        const bool eligible = raw["eligible"].toBool() && raw["state"] == "available"
            && descriptor["readOnly"] == false && descriptor["state"] == "connected"
            && generation > 0 && QString::number(generation) == serial && hexId(offer)
            && !raw["targetVersion"].toString().isEmpty();
        if (eligible) nextOffer = offer;
        status = {{"eligible", eligible}, {"hostVersion", raw["hostVersion"].toString().left(128)},
                  {"targetVersion", raw["targetVersion"].toString().left(128)},
                  {"securityCritical", raw["securityCritical"].toBool()},
                  {"state", raw["state"].toString()}, {"message", raw["message"].toString().left(256)}};
    }
    entry.offer = nextOffer;
    entry.generation = generation;
    entry.update = status;
}

bool Bridge::requestRemoteHostUpdate()
{
    return requestViewerUpdate(primaryViewer, viewers.value(primaryViewer).generation);
}

bool Bridge::requestViewerUpdate(const QString &session, qint64 generation)
{
    const auto it = viewers.constFind(session);
    if (it == viewers.cend() || generation != it->generation || busy() || flushing) return false;
    auto req = request("request_host_update");
    req["sessionId"] = session;
    req["generation"] = QString::number(generation);
    req["offerId"] = it->offer;
    req["targetVersion"] = it->update.value("targetVersion").toString();
    if (!allowed(req)) return false;
    action(req);
    return true;
}

bool Bridge::hasActiveViewer() const {
    return !viewers.isEmpty() || !viewerStarts.isEmpty() || !viewerStops.isEmpty()
        || pending == "start" || pending == "assist-connect" || pending == "stop-viewer"
        || pending == "assist-disconnect-outbound" || queued.value("op") == "start" || queued.value("op") == "assist-connect";
}

QString Bridge::sessionForDevice(const QString &device) const {
    for (auto it = viewers.cbegin(); it != viewers.cend(); ++it)
        if (it->device == device) return it.key();
    return {};
}

void Bridge::enqueueStop(const QString &session) {
    if (!controllerAvailable() || session.isEmpty() || viewerStops.contains(session)
        || (pending == "stop-viewer" && pendingSession == session)) return;
    viewerStops.enqueue(session);
    if (viewerFocus == session) viewerFocus.reset();
    if (installRequest(pending)) rejectUpdate(std::exchange(activeUpdate, {}), "cancelled");
    if (installRequest(queued.value("op").toString())) rejectUpdate(std::exchange(queued, {}), "cancelled");
}

void Bridge::stopViewer() {
    viewerStarts.clear();
    if (queued.value("op") == "start") queued = {};
    for (const auto &session : viewers.keys()) enqueueStop(session);
    dispatchNext();
}

void Bridge::stopViewerFor(const QString &deviceId) {
    enqueueStop(sessionForDevice(deviceId));
    dispatchNext();
}

void Bridge::setFocusedViewer(const QString &deviceId) {
    if (!supportsViewerSet || managedMode() || !controllerAvailable() || flushing || viewers.isEmpty()
        || viewers.value(primaryViewer).ephemeral) return;
    const auto session = sessionForDevice(deviceId);
    if ((!deviceId.isEmpty() && session.isEmpty()) || viewerStops.contains(session)) return;
    // Empty means no viewer owns the foreground. Keep only the latest intent
    // while a snapshot, setting or another focus change is in flight.
    viewerFocus = session;
    dispatchNext();
}

void Bridge::revealDevice(const QString &id) {
    auto req = request("reveal");
    req.insert("deviceId", id);
    if (supportsViewerSet) req.insert("sessionId", sessionForDevice(id));
    action(req);
}
void Bridge::setAudioMuted(bool value) {
    auto req = request("set-audio-mute");
    req.insert("mode", value ? "muted" : "unmuted");
    action(req);
}

void Bridge::queryHostAudio()
{
    // An outstanding admin prompt superseded by stop must not delay its ACK.
    if (!stopping && !audioReading && !audioStopControl
        && (!audioApplySequence || audioApplySequence != audioSequence)) requestHostAudio("query");
}

bool Bridge::hostAudioWritable() const
{
    // A managed installation may reject the conventional desktop bridge.
    // Only maintenance/shutdown and the authenticated audio status gate consent.
    const auto phase = updateInfo.value("state").toString();
    return !stopping && !flushing && !handoffCommitted && phase != "authorizing"
        && phase != "draining" && phase != "launching" && phase != "applying";
}

void Bridge::applyHostAudio(const QString &mode, int consent)
{
    const bool process = mode == "process";
    if (!hostAudioWritable() || hostAudioPending() || !hostAudioInfo.value("capable").toBool()
        || !hostAudioInfo.value("canElevate").toBool() || hostAudioInfo.value("state") == "closing"
        || (process ? !hostAudioInfo.value("processAvailable").toBool() || consent != 1
                    : mode != "endpoint" || consent != 0)) return;
    requestHostAudio(mode, consent);
}

void Bridge::stopHostAudio()
{
    if (!audioStopControl) requestHostAudio("off");
}

void Bridge::requestHostAudio(const QString &intent, int consent)
{
    const bool query = intent == "query", emergency = intent == "off";
    const bool apply = !query && !emergency;
    const auto op = query ? "host-audio-status" : emergency ? "host-audio-stop" : "host-audio-apply";
    const auto id = QUuid::createUuid().toString(QUuid::Id128);
    const auto worker = hostAudioInfo.value("workerInstance").toString();
    const auto generation = hostAudioInfo.value("generation").toString();
    const auto seq = ++audioSequence;
    auto req = request(op);
    req["requestID"] = id;
    req["intent"] = intent;
    req["expectedGeneration"] = apply ? generation : QStringLiteral("0");
    req["crossDeviceConsentVersion"] = consent;
    if (apply) req["workerInstance"] = worker;

    // One bounded process per operation. In particular, stop does not touch
    // child, pending, the settings queue, or an outstanding status request.
    auto *control = new QProcess(this);
    control->setStandardErrorFile(QProcess::nullDevice());
    control->setCreateProcessArgumentsModifier([](QProcess::CreateProcessArguments *args) {
        args->flags |= CREATE_NO_WINDOW;
    });
    constexpr qsizetype replyLimit = 4096;
    connect(control, &QProcess::readyReadStandardOutput, control, [control] {
        if (control->bytesAvailable() > replyLimit) control->kill();
    });
    const auto finish = [=](bool success) {
        control->deleteLater();
        if (query) audioReading = false;
        else if (emergency) audioStopControl.clear();
        else audioApplySequence = 0;
        if (seq != audioSequence) {
            // An earlier enable or read may complete after a stop, even if
            // the old worker is still alive and the generation is unchanged.
            if (!query) emit hostAudioChanged();
            return;
        }
        const auto line = success ? control->read(replyLimit + 1) : QByteArray{};
        const auto reply = QJsonDocument::fromJson(line).object();
        const auto audio = reply["hostAudio"].toObject();
        const bool sameWorker = audio["workerInstance"] == worker;
        const bool older = sameWorker && audio["generation"].toString().toULongLong() < generation.toULongLong();
        if (!success || line.size() > replyLimit || !line.endsWith('\n') || line.count('\n') != 1
            || reply["v"] != 1 || reply["requestID"] != id || !reply["ok"].isBool()
            || !reply["code"].isString() || !validHostAudio(audio) || (apply && !sameWorker)
            || (!reply["ok"].toBool() && audio["state"] == "off")) {
            hostAudioInfo = {{"capable", false}, {"state", "unconfirmed"}, {"workerInstance", worker},
                {"generation", generation}, {"reason", emergency ? tr("无法确认主机是否已停止声音共享。")
                    : tr("无法确认共享状态，请检查本机服务和版本。")}};
        } else if (!older) {
            hostAudioInfo = audio.toVariantMap();
        }
        // The tray is usable even with the settings pane closed. Bound its
        // follow-up work, then leave routine refreshes to the visible pane.
        const bool awaitingAck = audio["capable"].toBool()
            && (reply["code"] == "pending" || (apply && !audio["applied"].toBool()));
        if (!query && !stopping && (older || audio["state"] == "closing" || awaitingAck)) {
            audioPollsRemaining = 10;
            audioFollowUp.start();
        } else if (query && (audio["state"] == "off" || audio["state"] == "active"
                           || (audio["state"] == "ready" && audio["applied"].toBool()))) {
            audioFollowUp.stop();
        }
        emit hostAudioChanged();
        if (emergency && stopping) finishShutdown();
    };
    connect(control, &QProcess::errorOccurred, this, [finish](QProcess::ProcessError error) {
        if (error == QProcess::FailedToStart) finish(false);
    });
    connect(control, &QProcess::finished, this, [finish](int code, QProcess::ExitStatus status) {
        finish(code == 0 && status == QProcess::NormalExit);
    });
    connect(control, &QProcess::started, control, [control, req] {
        const auto line = QJsonDocument(req).toJson(QJsonDocument::Compact) + '\n';
        if (control->write(line) != line.size()) control->kill();
        control->closeWriteChannel();
    });
    // Only expansion may wait for the user to approve a Windows UAC prompt.
    const int budget = query ? 1000 : emergency ? 2500 : 60000;
    QTimer::singleShot(budget, control, [control] {
        if (control->state() != QProcess::NotRunning) control->kill();
    });
    if (query) audioReading = true;
    else if (emergency) {
        audioStopControl = control;
        hostAudioInfo["state"] = "closing";
        hostAudioInfo["reason"] = QString{};
    } else {
        audioApplySequence = seq;
        hostAudioInfo["reason"] = tr("请在本机完成共享确认。");
    }
    if (!query) {
        audioFollowUp.stop();
        emit hostAudioChanged();
    }
    control->start(QDir(QCoreApplication::applicationDirPath()).absoluteFilePath("landremote.exe"),
                   {"host-audio-control"}, QIODevice::ReadWrite);
}

void Bridge::setMediaPrefs(QString deviceId, QVariantMap prefs)
{
    const auto values = QJsonObject::fromVariantMap(prefs);
    auto req = values;
    req.remove("videoCodec");
    req.remove("chroma444");
    req.remove("hdr");
    if (!mergeDesktopPrefs(req, values)) return;
    req["v"] = 1;
    req["op"] = "set-media-prefs";
    req["deviceId"] = deviceId;
    action(req);
}

void Bridge::listAudioOutputs()
{
    // Refresh must not take the one queued action slot from Apply or Check for updates.
    if (!pending.isEmpty()) {
        outputRefreshPending_ = true;
        return;
    }
    action(request("list-audio-outputs"));
}

void Bridge::setAudioOutput(const QString &deviceId)
{
    if (!media::validOutputId(deviceId)) {
        emit preferenceFinished("set-audio-output", false);
        return;
    }
    auto req = request("set-audio-output");
    req["audioOutputDeviceId"] = deviceId;
    action(req);
}

void Bridge::setAudioVolume(int volume)
{
    auto req = request("set-audio-volume");
    req["volume"] = std::clamp(volume, 0, 100);
    action(req);
}

void Bridge::setExperimentalFeatures(bool enabled)
{
    auto req = request("set-experimental-features");
    req["enabled"] = enabled;
    action(req);
}

void Bridge::setHudVisible(bool visible)
{
    auto req = request("set-hud-visible");
    req["visible"] = visible;
    action(req);
}

void Bridge::setSuperScreenOnConnect(const QString &peerId, bool enabled) {
    auto req = request("set-super-screen-on-connect");
    req["peer"] = peerId;
    req["enabled"] = enabled;
    action(req);
}
void Bridge::setClipboardSync(const QString &id, bool enabled) {
    auto req = request("set-clipboard-sync");
    req.insert("deviceId", id); req.insert("mode", enabled ? "on" : "off"); action(req);
}
void Bridge::setFileTransfer(const QString &id, bool enabled) {
    auto req = request("set-file-transfer");
    req.insert("deviceId", id); req.insert("mode", enabled ? "on" : "off"); action(req);
}
QStringList Bridge::pickFiles() {
    QFileDialog dialog(nullptr, tr("发送文件…"));
    dialog.setFileMode(QFileDialog::ExistingFiles);
    if (dialogOwner) {
        dialog.winId();
        dialog.windowHandle()->setTransientParent(dialogOwner);
        dialog.setWindowModality(Qt::WindowModal);
    }
    return dialog.exec() == QDialog::Accepted ? dialog.selectedFiles() : QStringList{};
}
void Bridge::sendFiles(const QString &id, const QStringList &paths, const QString &destDir) {
    if (paths.isEmpty()) return;
    if (paths.size() > 256) { statusText = tr("每次最多发送 256 个文件。"); emit changed(); return; }
    auto req = request("send-files");
    req.insert("deviceId", id); req.insert("paths", QJsonArray::fromStringList(paths));
    if (!destDir.isEmpty()) req.insert("destDir", destDir);
    if (QJsonDocument(req).toJson(QJsonDocument::Compact).size() >= 65536) {
        statusText = tr("所选文件路径过长，请分批发送。"); emit changed(); return;
    }
    if (supportsViewerSet) req.insert("sessionId", sessionForDevice(id));
    action(req);
}
void Bridge::cancelTransfer() {
    auto req = request("cancel-transfer");
    if (supportsViewerSet) {
        const auto device = transferInfo.value("deviceId").toString();
        req.insert("deviceId", device);
        req.insert("sessionId", sessionForDevice(device));
    }
    action(req);
}

void Bridge::listLocalDir(const QString &path) {
    auto req = fileManagerRequest("list-local");
    req.insert("path", path);
    fileManagerAction(std::move(req));
}

void Bridge::listRemoteDir(const QString &deviceId, const QString &path) {
    auto req = fileManagerRequest("list-remote", deviceId);
    req.insert("path", path);
    fileManagerAction(std::move(req));
}

void Bridge::remoteMkdir(const QString &deviceId, const QString &path) {
    auto req = fileManagerRequest("mkdir", deviceId);
    req.insert("path", path);
    fileManagerAction(std::move(req));
}

void Bridge::remoteRename(const QString &deviceId, const QString &path, const QString &destination,
                          const QString &conflictPolicy) {
    auto req = fileManagerRequest("rename", deviceId);
    req.insert("path", path);
    req.insert("destination", destination);
    req.insert("conflictPolicy", conflictPolicy);
    fileManagerAction(std::move(req));
}

void Bridge::remoteDelete(const QString &deviceId, const QString &path, bool recursive) {
    auto req = fileManagerRequest("delete", deviceId);
    req.insert("path", path);
    req.insert("recursive", recursive);
    fileManagerAction(std::move(req));
}

void Bridge::uploadFilesV2(const QString &deviceId, const QStringList &localPaths, const QString &remoteDir,
                           const QString &conflictPolicy) {
    auto req = fileManagerRequest("upload", deviceId);
    req.insert("localPaths", QJsonArray::fromStringList(localPaths));
    req.insert("remoteDir", remoteDir);
    req.insert("conflictPolicy", conflictPolicy);
    fileManagerAction(std::move(req));
}

void Bridge::downloadFilesV2(const QString &deviceId, const QStringList &remotePaths, const QString &localDir,
                             const QString &conflictPolicy) {
    auto req = fileManagerRequest("download", deviceId);
    req.insert("remotePaths", QJsonArray::fromStringList(remotePaths));
    req.insert("localDir", localDir);
    req.insert("conflictPolicy", conflictPolicy);
    fileManagerAction(std::move(req));
}

void Bridge::fileManagerTaskAction(const QString &deviceId, const QString &transferId, const QString &action) {
    bool validId = false;
    const auto id = transferId.toULongLong(&validId);
    auto req = fileManagerRequest("task-action", deviceId);
    if (!validId || id == 0 || QString::number(id) != transferId) {
        emit fileManagerOpFinished(req["op"].toString(), false, tr("传输任务编号无效。"));
        return;
    }
    req.insert("transferId", transferId);
    req.insert("action", action);
    fileManagerAction(std::move(req));
}

void Bridge::clearFileManagerTasks(const QString &deviceId) {
    fileManagerAction(fileManagerRequest("clear-tasks", deviceId));
}

bool Bridge::selectFileManager(const QString &deviceId) {
    if (fileManagerOpen || deviceId.isEmpty()) return false;
    if (!supportsViewerSet)
        return fileManagerInfo.value("available").toBool() && fileManagerInfo.value("deviceId") == deviceId;
    const auto session = sessionForDevice(deviceId);
    if (session.isEmpty()) return false;
    for (const auto &row : std::as_const(rows)) {
        const auto device = row.toMap();
        if (device.value("deviceId") != deviceId || !device.value("canFileManager").toBool()) continue;
        fileManagerSession = session;
        if (fileManagerInfo.value("deviceId") != deviceId || !fileManagerInfo.value("available").toBool()) {
            fileManagerInfo = {{"deviceId", deviceId}, {"available", true}, {"tasks", QVariantList{}}};
            emit changed();
        }
        return true;
    }
    return false;
}

void Bridge::setFileManagerOpen(bool open) {
    if (fileManagerOpen == open) return;
    fileManagerOpen = open;
    if (!open) fileManagerSession.clear();
    updatePollInterval();
}

void Bridge::fileManagerAction(QJsonObject req) {
    const auto op = req["op"].toString();
    if (supportsViewerSet && req.contains("deviceId"))
        req.insert("sessionId", sessionForDevice(req.value("deviceId").toString()));
    if (!allowed(req)) {
        emit fileManagerOpFinished(op, false, tr("文件管理当前不可用。"));
        return;
    }
    if (fileManagerQueue.size() >= 8 || QJsonDocument(req).toJson(QJsonDocument::Compact).size() + 1 >= 65536) {
        emit fileManagerOpFinished(op, false, tr("无法加入请求，请稍后重试或分批选择文件。"));
        return;
    }
    fileManagerQueue.enqueue(std::move(req));
    flushFileManagerQueue();
}

void Bridge::flushFileManagerQueue() {
    while (!failed && !stopping && pending.isEmpty() && !fileManagerQueue.isEmpty()) {
        auto req = fileManagerQueue.dequeue();
        if (allowed(req)) writeRequest(std::move(req));
        else emit fileManagerOpFinished(req["op"].toString(), false, tr("文件管理当前不可用。"));
    }
}

void Bridge::publishFileManagerResult(const QJsonObject &reply, const QString &finished) {
    const auto result = reply["fileManagerResult"].toObject();
    const auto op = result.isEmpty() ? finished : result["op"].toString();
    if (!isFileManagerRequest(op) || (result.isEmpty() && reply["code"] == "file-manager-pending")) return;
    const auto device = result["deviceId"].toString();
    if (!fileManagerSession.isEmpty() && !device.isEmpty() && sessionForDevice(device) != fileManagerSession) return;
    const auto status = result.isEmpty() ? reply : result;
    const bool ok = status["ok"].toBool();
    if (ok && reply.contains("fileManagerDir"))
        emit fileManagerDirReady(reply["fileManagerDir"].toObject().toVariantMap());
    auto message = status["message"].toString();
    if (!ok && message.isEmpty()) message = tr("文件管理操作未完成。");
    emit fileManagerOpFinished(op, ok, message);
}

void Bridge::setCloseMode(const QString &value) {
    auto req = request("set-close-mode"); req.insert("mode", value); action(req);
}
QVariantMap Bridge::defaultViewerShortcuts() const { return viewer::defaultShortcuts(); }

QString Bridge::recordViewerChord(int key, int modifiers) const {
    return viewer::recordChord(key, Qt::KeyboardModifiers::fromInt(modifiers));
}

void Bridge::setViewerShortcuts(const QVariantMap &values) {
    auto req = request("set-viewer-shortcuts");
    req.insert("viewerShortcuts", QJsonObject::fromVariantMap(values));
    action(req);
}

void Bridge::setThemeMode(const QString &value) {
    auto req = request("set-theme-mode"); req.insert("mode", value); action(req);
}
void Bridge::setHostClipboardAllowed(bool enabled) {
    auto req = request("set-host-clipboard-allowed");
    req.insert("enabled", enabled);
    action(req);
}

bool Bridge::allowed(const QJsonObject &req) const
{
    const QString op = req.value("op").toString();
    const bool blocked = recoveryRequired() || upgradeRequired() || serviceStatus() == "maintenance";
    if (isAssistCommand(op)) return controllerAvailable() && !blocked;
    if (op == "request_host_update") {
        const auto session = req["sessionId"].toString();
        const auto it = viewers.constFind(session);
        return controllerAvailable() && !blocked && it != viewers.cend() && !viewerStops.contains(session)
            && it->update.value("eligible").toBool() && !it->offer.isEmpty()
            && req["offerId"] == it->offer && req["generation"] == QString::number(it->generation)
            && req["targetVersion"] == it->update.value("targetVersion").toString();
    }
    if (op == "request-operator")
        return managedMode() && controllerAvailable() && !blocked && !approvalPending() && !pairInfo.value("canPairServer").toBool();
    if (op == "confirm-pair")
        return managedMode() && controllerAvailable() && !blocked && !approvalPending() && pairInfo.value("phase") == "approval-pending";
    if (op == "start-pair") {
        if (blocked) return false;
        if (managedMode()) return controllerAvailable() && pairInfo.value("canPairServer").toBool()
            && pairInfo.value("phase") == "idle" && !approvalPending() && req.size() == 4
            && req["role"] == "host" && req["transport"] == "signal_server";
    }
    if (pairCommand(op)) return updateEnabled() && !pairInfo.isEmpty();
    if (op == "unpair-device" || controllerCommand(op)) {
        if (!controllerAvailable() && !hostManageable()) return false;
        const auto id = req.value("deviceId").toString();
        if (id.isEmpty()) return false;
        const auto matches = [&id](const QVariant &row) {
            return row.toMap().value("deviceId").toString() == id;
        };
        const bool listed = std::any_of(controllerRows.cbegin(), controllerRows.cend(), matches);
        if (controllerCommand(op)) return listed || (op == "host-block-controller" && inboundInfo.value("deviceId") == id);
        if (req.contains("direction") && !oneOf(req["direction"], {"all", "inbound"})) return false;
        return listed || (controllerAvailable() && std::any_of(rows.cbegin(), rows.cend(), matches));
    }
    if (groupCommand(op)) return controllerAvailable() && !managedMode() && !blocked;
    if (op == "clear-all-peers") return controllerAvailable();
    if (op == "reset-local-identity") return canResetIdentity();
    if (maintenanceCommand(op) || diagCommand(op) || signalCommand(op) || op == "manage-service" || op == "list-audio-outputs" || isUpdateRequest(op)) return updateEnabled();
    if (op == "file-manager-list-local") return updateEnabled();
    if (supportsViewerSet && (isFileManagerRequest(op) || op == "send-files" || op == "cancel-transfer")) {
        const auto session = req["sessionId"].toString();
        if (session.isEmpty() || sessionForDevice(req["deviceId"].toString()) != session || viewerStops.contains(session))
            return false;
        if (isFileManagerRequest(op) && !fileManagerSession.isEmpty() && session != fileManagerSession) return false;
    }
    if (isFileManagerRequest(op)) {
        const auto id = req["deviceId"].toString();
        return controllerAvailable() && !id.isEmpty() && fileManagerInfo.value("available").toBool()
            && fileManagerInfo.value("deviceId").toString() == id;
    }
    if (isSharedPreference(op)) {
        if (!updateEnabled()) return false;
        if (op == "viewport.update") {
            const auto revision = req["expectedRevision"].toString();
            bool ok = false;
            const auto n = revision.toULongLong(&ok);
            return childProcess_ && WaitForSingleObject(childProcess_.get(), 0) == WAIT_TIMEOUT &&
                   !viewportState_.isEmpty() && ok && n && QString::number(n) == revision &&
                   viewer::validViewportPatch(req["patch"].toObject(), false);
        }
        const auto value = req.value("mode");
        if (op == "set-close-mode") return value == "hide" || value == "exit" || value == "ask";
        if (op == "set-viewer-shortcuts") {
            ShortcutMap map;
            return viewer::parseShortcuts(req["viewerShortcuts"].toObject().toVariantMap(), map);
        }
        if (op == "set-theme-mode") return value == "light" || value == "dark";
        return true;
    }
    if (op == "disconnect") return canDisconnect();
    if (op == "set-control") {
        const auto target = req.value("mode").toString();
        return (target == "read-only" && controlPolicy() == "allowed")
            || (target == "allowed" && !blocked && !approvalPending() && controlPolicy() == "read-only");
    }
    if (!controllerAvailable()) return false;
    if (op == "set-audio-mute") {
        const auto value = req.value("mode").toString();
        return value == "muted" || value == "unmuted";
    }
    if (op == "cancel-transfer") return transferInfo.value("active").toBool()
        && (!supportsViewerSet || req["deviceId"].toString() == transferInfo.value("deviceId").toString());
    if (op == "reveal" && supportsViewerSet) {
        const auto session = req["sessionId"].toString();
        return !session.isEmpty() && !viewerStops.contains(session) && sessionForDevice(req["deviceId"].toString()) == session;
    }
    if (op == "refresh") return true;
    const QString phase = op == "start" ? "ready" : "connected";
    for (const QVariant &row : rows) {
        const auto map = row.toMap();
        if (op == "set-super-screen-on-connect") {
            if (map.value("deviceId").toString() == req.value("peer").toString()) return true;
            continue;
        }
        if (map.value("deviceId").toString() != req.value("deviceId").toString()) continue;
        if (op == "set-media-prefs" || op == "set-clipboard-sync" || op == "set-file-transfer") return true;
        if (op == "send-files") return map.value("canSendFiles").toBool() && map.value("fileTransfer").toBool() && map.value("phase") == "connected";
        if (op == "start") {
            if (blocked) return false;
            if (managedMode() && map.contains("canAttemptViewer"))
                return map.value("canAttemptViewer").toBool() && (map.value("phase") == "unknown" || map.value("phase") == "ready");
        }
        return (op == "start" || op == "reveal") && map.value("phase").toString() == phase;
    }
    return false;
}

void Bridge::action(QJsonObject req, bool requireInbound)
{
    const QString op = req.value("op").toString();
    if (flushing || !allowed(req) || (requireInbound && !canDisconnect())) {
        if (isPreference(op)) emit preferenceFinished(op, false);
        else if (peerManageCommand(op)) emit peerActionFinished(op, false, tr("当前无法执行该操作，请稍后重试。"));
        else if (groupCommand(op)) emit groupActionFinished(op, false, tr("当前无法执行该操作，请检查设备和授权状态。"));
        return;
    }
    if (busy() && (!isPreference(op) || !queued.isEmpty() || op == "set-close-mode")) {
        // Closing is possible even while a device action or settings save is underway.
        if (op == "set-close-mode") deferredClose = std::move(req);
        else if (isPreference(op)) emit preferenceFinished(op, false);
        else if (peerManageCommand(op)) emit peerActionFinished(op, false, tr("工作台正忙，请稍后重试。"));
        else if (groupCommand(op)) emit groupActionFinished(op, false, tr("工作台正忙，请稍后重试。"));
        return;
    }
    if (grantForeground && viewers.isEmpty() && req.value("op") == "reveal"
        && QGuiApplication::applicationState() == Qt::ApplicationActive
        && child.state() == QProcess::Running && child.processId() > 0)
        grantForeground(child.processId()); // local click, never a poll
    if (!pending.isEmpty() || !automationSlot.isEmpty() || !cancelSlot.isEmpty() || !viewerStops.isEmpty() || viewerFocus) {
        queued = std::move(req); // one local intent; revalidate after the outstanding snapshot
        queuedRequiresInbound = requireInbound;
        dispatchNext();
        if (!queued.isEmpty()) emit changed();
    } else writeRequest(std::move(req));
}

void Bridge::dispatchNext()
{
    while (updateEnabled() && pending.isEmpty()) {
        QJsonObject next;
        bool requireInbound = false;
        if (!viewerStops.isEmpty()) {
            const auto session = viewerStops.dequeue();
            const auto it = viewers.constFind(session);
            if (it == viewers.cend()) continue;
            auto stop = request(it->ephemeral ? "assist-disconnect-outbound" : "stop-viewer");
            if (it->ephemeral && !allowed(stop)) continue;
            if (supportsViewerSet && !it->ephemeral) {
                stop["deviceId"] = it->device;
                stop["sessionId"] = session;
            }
            if (isUpdateRequest(queued.value("op").toString()) && !isPreference(queued.value("op").toString()))
                rejectUpdate(std::exchange(queued, {}), "cancelled");
            writeRequest(stop);
            return;
        }
        if (viewerFocus && !flushing) {
            const auto session = *std::exchange(viewerFocus, std::nullopt);
            if (!controllerAvailable() || viewers.isEmpty() || (!session.isEmpty() && !viewers.contains(session))) continue;
            auto focus = request("set-focused-viewer");
            focus["deviceId"] = session.isEmpty() ? QStringLiteral("") : viewers.value(session).device;
            if (!session.isEmpty()) focus["sessionId"] = session;
            writeRequest(focus);
            return;
        }
        if (!automationSlot.isEmpty()) next = std::exchange(automationSlot, {});
        else if (!cancelSlot.isEmpty()) next = std::exchange(cancelSlot, {});
        else if (flushing) return;
        else if (!queued.isEmpty()) {
            next = std::exchange(queued, {});
            requireInbound = queuedRequiresInbound;
        } else if (!viewerStarts.isEmpty()) next = viewerStarts.dequeue();
        else if (!deferredClose.isEmpty()) next = std::exchange(deferredClose, {});
        else if (std::exchange(checkPending, false)) {
            if (updateInfo.value("checkingInBackground").toBool()) { emit changed(); continue; }
            next = request("check-update");
        }
        else if (!probeSlot.isEmpty()) next = std::exchange(probeSlot, {});
        else if (negotiated() && resumePending) {
            writeRequest(request("snapshot"));
            return;
        } else return;
        const auto op = next.value("op").toString();
        if (allowed(next) && (!requireInbound || canDisconnect()) && (!next.contains("requestId") || validUpdateRequest(next))) {
            writeRequest(std::move(next));
            return;
        }
        rejectUpdate(next, "rejected");
        if (isPreference(op)) emit preferenceFinished(op, false);
        if (groupCommand(op)) emit groupActionFinished(op, false, tr("设备状态已变更，请重试。"));
        if (peerManageCommand(op)) emit peerActionFinished(op, false, tr("设备状态已变更，请重试。"));
        emit changed();
    }
}

void Bridge::writeRequest(QJsonObject req)
{
    pending = req.value("op").toString();
    pendingSession = req.value("sessionId").toString();
    pendingDevice = req.value("deviceId").toString();
    // File operations are still v1 device-scoped on the wire. Their captured
    // session ID only fences a queued intent against a close and reopen.
    if (isFileManagerRequest(pending) || pending == "send-files" || pending == "cancel-transfer")
        req.remove("sessionId");
    if (pending == "prepare-update" || pending == "apply-update") permitId.clear();
    if (pending == "snapshot" && schemaOffered) {
        req["updateSchema"] = 4;
        if (negotiated() && std::exchange(resumePending, false)) req["updateResume"] = true;
    }
    if (req.contains("requestId") && isUpdateRequest(pending)) {
        activeUpdate = scalars(req, {"op", "requestId", "releaseId", "downloadId", "preflightId", "manual"});
        if (!negotiated()) {
            // Correlate legacy replies locally. Never extend their JSONL request.
            req.remove("requestId");
        } else if (pending == "set-update-automation") {
            // Immediate controls can follow another toggle. A draft keeps its own revision.
            const auto revision = updateInfo.value("configRevision").toString();
            if (!revision.isEmpty()) req["configRevision"] = revision;
        }
    }
    if (pending == "set-update-config") configSecret = req["token"].toString();
    const bool mediaCommand = pending == "set-audio-output" || pending == "set-media-prefs" || pending == "set-audio-volume" || pending == "set-hud-visible";
    QByteArray line;
    if (pending == "file-manager-task-action") {
        // JSONL needs a numeric uint64, but QML and QJsonValue cannot represent
        // all uint64 values. The invokable checked this exact decimal text.
        const auto id = req.take("transferId").toString().toLatin1();
        line = QJsonDocument(req).toJson(QJsonDocument::Compact);
        line.chop(1);
        line += ",\"transferId\":" + id + '}';
    } else if (mediaCommand) {
        // HDR extends desktop JSONL only. The shared viewer serializer has a fixed field list.
        const auto hdr = req.take("hdr");
        line = media::commandBytes(req);
        if (hdr.isBool()) {
            line.chop(1);
            line += hdr.toBool() ? ",\"hdr\":true}" : ",\"hdr\":false}";
        }
    } else {
        line = QJsonDocument(req).toJson(QJsonDocument::Compact);
    }
    line += '\n';
    req = {};
    if (signalCommand(pending) && line.size() >= 65536) {
        line.fill(0);
        const auto op = std::exchange(pending, {});
        signalFailure(op, tr("信令请求过大，请减少配置内容。"));
        if (isPreference(op)) emit preferenceFinished(op, false);
        emit changed();
        return;
    }
    const auto sent = child.write(line);
    if (diagCommand(pending) || signalCommand(pending) || pairCommand(pending) || groupCommand(pending)
        || pending == "assist-connect" || pending == "set-update-config") line.fill(0);
    if (sent != line.size()) { fail(tr("无法向本地服务发送请求。")); return; }
    deadline.start((pending == "manage-service" || pending == "repair-firewall") ? 90000 : pending == "snapshot" ? std::min(timeout, 8000) : timeout);
    if (pending != "snapshot" && pending != "signal-probe-status") emit changed();
}

void Bridge::readReply()
{
    if (failed || stopping || recycle == Recycle::Closing) {
        if (child.bytesAvailable() > maxLine) child.closeReadChannel(QProcess::StandardOutput);
        else child.readAllStandardOutput();
        return;
    }
    if (child.bytesAvailable() > maxLine - buffer.size()) { fail(tr("本地服务响应过大。")); return; }
    const auto previousSize = buffer.size();
    buffer += child.readAllStandardOutput();
    if (pending.isEmpty()) { fail(tr("本地服务返回了未请求的数据。")); return; }
    const auto lf = buffer.indexOf('\n', previousSize);
    if (lf < 0) return;
    if (!viewer::uniqueJsonKeys(buffer)) {
        fail(tr("本地服务返回的设置字段重复或无效。")); return;
    }
    const auto doc = QJsonDocument::fromJson(buffer);
    const auto reply = doc.object();
    const auto info = reply["update"].toObject();
    const bool serviceRequest = pending == "manage-service";
    // Managed action acknowledgments have a zero-value update projection. A
    // fenced snapshot can carry just an install result from the reboot journal.
    const bool managed = reply["managedMode"].toBool();
    const bool fenced = managed && (reply["controllerAvailable"] == false || reply["recoveryRequired"] == true
        || reply["upgradeRequired"] == true || reply["serviceStatus"] == "maintenance");
    const bool partial = managed && (!info.contains("updateSchema") || info["updateSchema"] == 0)
        && (fenced || (pending != "snapshot" && !isUpdateRequest(pending)));
    const bool metadata = serviceRequest || maintenanceCommand(pending) || pending == "viewport.update" || pending == "request_host_update" || diagCommand(pending) || signalCommand(pending)
        || reply["code"] == "bad-request" || partial;
    auto nextUpdate = metadata || (!reply.contains("update") && !schemaOffered) ? updateInfo
        : updateSnapshot(info, reply["appVersion"].toString(version), configSecret);
    const bool offer = !schemaOffered && pending == "snapshot" && nextUpdate.value("updateSchema") == 4;
    if (lf != buffer.size() - 1 || !doc.isObject() || reply["v"] != 1 || !reply["ok"].isBool()
        || !reply["code"].isString() || nextUpdate.isEmpty() || (offer && !validPolicy(reply))
        || (reply.contains("assist") && !validAssistState(reply["assist"].toObject()))
        || (!metadata && nextUpdate.value("updateNegotiated").toBool() != schemaOffered)) {
        fail(tr("本地服务协议不兼容。请检查前后端版本。")); return;
    }
    if (groupCommand(pending) || reply.contains("viewerSession") || reply.contains("viewerSessions")) buffer.fill(0);
    buffer.clear();
    if (offer) {
        // Publish a single coherent initial snapshot after the backend acknowledges V4.
        schemaOffered = true;
        writeRequest(request("snapshot"));
        return;
    }
    if (partial && fenced && pending == "snapshot") {
        // Never retain a ready release or permit while the service cannot attest to it.
        nextUpdate = updateSnapshot({}, version);
        nextUpdate["updateSchema"] = updateInfo.value("updateSchema");
        nextUpdate["updateNegotiated"] = negotiated();
        if (oneOf(info["installOutcome"], {"reboot_required", "recovery_failed", "unknown", "setup_failed", "installed"})) {
            nextUpdate["installOutcome"] = info["installOutcome"].toString();
            nextUpdate["installNotice"] = info["installNotice"].toString();
        }
    }
    const auto phase = reply["maintenancePhase"].toString();
    if (!phase.isEmpty() && phase != "idle" && nextUpdate.value("installOutcome").toString().isEmpty()
        && (updateInfo.value("installOutcome") == "reboot_required" || updateInfo.value("installOutcome") == "recovery_failed")) {
        nextUpdate["installOutcome"] = updateInfo.value("installOutcome");
        nextUpdate["installNotice"] = updateInfo.value("installNotice");
    }
    QVariantMap receipt, preflight;
    if (!activeUpdate.isEmpty()) {
        receipt = updateReceipt(reply, activeUpdate, negotiated());
        if (receipt.isEmpty())
            receipt = localReceipt(activeUpdate, "rejected", tr("无法核对更新操作，请重试。"));
        if (!configSecret.isEmpty() && receipt.value("reason").toString().contains(configSecret))
            receipt["reason"] = QString{};
        if (pending == "prepare-update") {
            preflight = updatePreflight(reply, receipt, negotiated());
            if (preflight.value("blocked").toBool())
                receipt = localReceipt(activeUpdate, "rejected", preflight.value("blockReason").toString());
        }
    }
    configSecret.clear();
    const bool committing = !serviceRequest && commitsUpdate(reply, pending)
        && (pending != "apply-update" || receipt.value("status") == "accepted");
    if (!applyReply(reply, committing, nextUpdate)) {
        fail(tr("本地服务协议不兼容。请检查前后端版本。")); return;
    }
    if (failed || stopping) return;
    const bool wasBusy = busy();
    deadline.stop();
    const QString finished = std::exchange(pending, {});
    const auto submitted = std::exchange(activeUpdate, {});
    if (finished == "clear-cache")
        emit cacheActionFinished(reply["ok"].toBool(), reply["message"].toString());
    if (firewallCommand(finished))
        emit firewallActionFinished(reply["ok"].toBool(), reply["message"].toString());
    if (serviceRequest) {
        const bool restart = reply["restartBridge"].toBool();
        if (restart) recycleBridge();
        emit serviceActionFinished(reply["ok"].toBool(), reply["message"].toString());
        emit changed();
        if (restart || stopping || failed) return;
    }
    if (finished == "set-signal-config" && reply["ok"].toBool() && reply["restartBridge"].toBool()) {
        if (!flushing) emit preferenceFinished(finished, true);
        recycleBridge();
        emit changed();
        return;
    }
    if (groupCommand(finished)) {
        const bool ok = reply["ok"].toBool();
        if (ok && (finished == "group-create" || finished == "group-export-vault" || finished == "group-change-passphrase")
            && !reply["vaultJson"].toString().isEmpty())
            emit groupVaultCreated(finished == "group-create" ? reply["secretKey"].toString() : QString{},
                                   reply["vaultJson"].toString());
        emit groupActionFinished(finished, ok, reply["message"].toString());
    }
    if (peerManageCommand(finished)) {
        const bool restart = reply["restartBridge"].toBool();
        if (restart) recycleBridge();
        emit peerActionFinished(finished, reply["ok"].toBool(), reply["message"].toString());
        if (restart || stopping || failed) {
            emit changed();
            return;
        }
    }
    const bool restarted = recycle == Recycle::Starting && finished == "snapshot";
    if (restarted) recycle = Recycle::None;
    // Full snapshots replace assistance state. Metadata-only acknowledgements
    // do not observe inbound sharing and must not hide the safety controls.
    if (!controllerAvailable() && !hostManageable()) setHostAccess();
    else if (finished == "snapshot" || reply["group"].isObject() || reply["controllers"].isArray())
        setHostAccess(reply);
    if (!controllerAvailable()) setAssistState();
    else if (finished == "snapshot" || isAssistCommand(finished) || reply.contains("assist") || reply.contains("devices"))
        setAssistState(reply["assist"].toObject());
    if (restarted) {
        emit changed();
        emit bridgeRestarted();
    }
    // A viewer stop may have cancelled this request while its reply was in flight.
    if (!submitted.isEmpty()) emit updateOperationReceipt(receipt);
    if (committing && !handoffCommitted) {
        handoffCommitted = true;
        emit updateLaunching(); // The shell may synchronously begin shutdown and send quit.
        if (failed || stopping) return;
    }
    if (wasBusy && !busy()) emit changed();
    // Settings can submit their next field synchronously. Always acknowledge the
    // completed field, even when an independent control operation is waiting.
    if (isPreference(finished) && !flushing) {
        const bool saved = finished != "set-update-config" || !negotiated()
            || (receipt.value("applied").toBool() && receipt.value("persisted").toBool()
                && receipt.value("status") == "applied");
        emit preferenceFinished(finished, reply["ok"].toBool() && saved);
    }
    if (!preflight.isEmpty() && !submitted.isEmpty() && !failed && !stopping && !flushing) {
        if (negotiated() && !preflight.value("blocked").toBool() && updateInfo.value("releaseId") == preflight.value("releaseId")) {
            // The server also enforces identity, expiry and single use. Never queue
            // a different permit or dispatch one that expired behind a control.
            permitId = preflight.value("preflightId").toString();
            permitExpiryMs = QDateTime::fromString(preflight.value("expiresAt").toString(), Qt::ISODate).toMSecsSinceEpoch();
        }
        emit boundUpdatePreflightReady(submitted.value("requestId").toString(), preflight);
        emit updatePreflightReady(preflight);
    }
    dispatchNext();
    if (flushing) return;
    if (!failed && !stopping && pending.isEmpty() && std::exchange(cancelPairPending, false))
        cancelPair();
    if (!failed && !stopping && pending.isEmpty() && finished == "reset-pair" && controllerAvailable())
        refresh();
    if (!failed && !stopping && pending.isEmpty() && std::exchange(cancelProbePending, false))
        cancelSignalProbe();
    if (!failed && !stopping && pending.isEmpty() && std::exchange(getDiagPending, false))
        getDiagConfig();
    if (!failed && !stopping && pending.isEmpty() && std::exchange(getSignalPending, false))
        getSignalConfig();
    if (!failed && !stopping && pending.isEmpty() && std::exchange(firewallPending, false))
        getFirewallStatus();
    if (!failed && !stopping && pending.isEmpty() && std::exchange(cachePending, false))
        getCacheInfo();
    if (!failed && !stopping && pending.isEmpty() && std::exchange(outputRefreshPending_, false))
        listAudioOutputs();
    if (!failed && !stopping) {
        publishFileManagerResult(reply, finished);
        flushFileManagerQueue();
    }
    if (!failed && !stopping && finished != "signal-probe-status") poll.start();
}

bool Bridge::applyAudioOutput(const QJsonObject &reply)
{
    // Enumeration completes asynchronously. A route change can arrive before
    // the next device list, and a partial reply must not clear a saved pin.
    const auto id = reply["audioOutputDeviceId"].toString(outputId_);
    const auto supported = reply["audioOutputsSupported"].toBool(outputsSupported_);
    const auto devices = reply.contains("audioOutputs") ? reply["audioOutputs"].toArray().toVariantList() : outputs_;
    const auto state = reply.contains("audioOutputState") ? reply["audioOutputState"].toObject().toVariantMap() : outputState_;
    const auto error = reply.contains("audioOutputs") || reply.contains("audioOutputError")
        ? reply["audioOutputError"].toString() : outputError_;
    if (id == outputId_ && supported == outputsSupported_ && devices == outputs_
        && state == outputState_ && error == outputError_) return false;
    outputId_ = id;
    outputsSupported_ = supported;
    outputs_ = devices;
    outputState_ = state;
    outputError_ = error;
    return true;
}

bool Bridge::applyAppInfo(const QJsonObject &reply, const QVariantMap &nextUpdate)
{
    // A service may be from another build. Its version belongs to the updater
    // snapshot. Keep the workbench version consistent with the CLI and CMake.
    const auto nextCommit = reply["appCommit"].toString(QStringLiteral(LANDREMOTE_COMMIT));
    const bool nextInstalled = reply["serviceInstalled"].toBool();
    const bool nextRunning = reply["serviceRunning"].toBool();
    const auto nextMode = reply["closeMode"].toString(mode);
    const bool nextConfigured = reply["closeModeConfigured"].toBool(configured);
    auto nextShortcuts = shortcuts_;
    if (reply.contains("viewerShortcuts")) {
        ShortcutMap map;
        nextShortcuts = reply["viewerShortcuts"].toObject().toVariantMap();
        if (!viewer::parseShortcuts(nextShortcuts, map)) nextShortcuts = viewer::defaultShortcuts();
    }
    const auto nextTheme = reply["themeMode"].toString(theme);
    const int nextVolume = reply["audioVolume"].toInt(volume_);
    const bool nextExperimental = reply["experimentalFeatures"].toBool(experimentalFeatures_);
    const bool nextHud = reply["hudVisible"].toBool(hudVisible_);
    const bool nextHostClipboard = reply["hostClipboardAllowed"].toBool(hostClipboardAllowed_);
    const bool ready = prefsReady || !backendMode.isEmpty();
    const bool outputChanged = applyAudioOutput(reply);
    const bool notify = outputChanged || commit != nextCommit || installed != nextInstalled
        || running != nextRunning || updateInfo != nextUpdate || mode != nextMode || configured != nextConfigured
        || shortcuts_ != nextShortcuts || theme != nextTheme || volume_ != nextVolume || hudVisible_ != nextHud || prefsReady != ready
        || experimentalFeatures_ != nextExperimental || hostClipboardAllowed_ != nextHostClipboard;
    commit = nextCommit;
    installed = nextInstalled;
    running = nextRunning;
    if (nextUpdate.value("state") != "ready" || nextUpdate.value("releaseId") != updateInfo.value("releaseId")
        || nextUpdate.value("source") != updateInfo.value("source")) permitId.clear();
    updateInfo = nextUpdate;
    mode = nextMode;
    configured = nextConfigured;
    shortcuts_ = nextShortcuts;
    theme = nextTheme;
    volume_ = nextVolume;
    experimentalFeatures_ = nextExperimental;
    hudVisible_ = nextHud;
    prefsReady = ready;
    if (hostClipboardAllowed_ != nextHostClipboard) {
        hostClipboardAllowed_ = nextHostClipboard;
        emit stateChanged();
    }
    updatePollInterval();
    return notify;
}

void Bridge::updatePollInterval() {
    const auto state = updateInfo.value("state").toString();
    const bool remoteUpdate = std::any_of(viewers.cbegin(), viewers.cend(), [](const ViewerEntry &entry) {
        const auto remote = entry.update.value("state").toString();
        return remote == "requesting" || remote == "updating" || remote == "reconnecting";
    });
    const bool activeUpdate = remoteUpdate
        || state == "checking" || state == "downloading" || state == "authorizing"
        || state == "draining" || state == "launching" || state == "applying"
        || updateInfo.value("automationPending").toBool() || updateInfo.value("checkingInBackground").toBool()
        || updateInfo.value("revalidating").toBool() || updateInfo.value("mirrorProbe").toMap().value("state") == "probing"
        || updateInfo.value("githubProbe").toMap().value("state") == "probing";
    const auto tasks = fileManagerInfo.value("tasks").toList();
    const bool activeTask = std::any_of(tasks.cbegin(), tasks.cend(), [](const QVariant &task) {
        const auto state = task.toMap().value("state").toString();
        return state == "queued" || state == "running";
    });
    const int interval = approvalPending() || pairInfo.value("active").toBool() || transferInfo.value("active").toBool() || activeUpdate || fileManagerOpen || activeTask || diagUploading
        ? 500 : 2000;
    if (poll.interval() != interval) poll.setInterval(interval);
}

void Bridge::clearViewers()
{
    const auto previous = std::exchange(viewers, {});
    viewerRows.clear();
    viewerStarts.clear();
    viewerStops.clear();
    viewerFocus.reset();
    primaryViewer.clear();
    supportsViewerSet = false;
    fileManagerSession.clear();
    if (previous.isEmpty()) return;
    for (const auto &entry : previous) emit viewerSessionEndedFor(entry.device);
    emit viewerSessionsChanged();
    emit remoteHostUpdateChanged();
    emit viewerSessionEnded();
}

bool Bridge::syncViewers(const QJsonObject &reply, const QSet<QString> &devices)
{
    // An omitted list is common on preference/operation ACKs. Only a complete
    // list (including []) can retire members once the bridge supports it.
    const auto legacy = reply["viewerSession"].toObject();
    const bool assist = legacy["ephemeral"] == true || viewers.value(primaryViewer).ephemeral;
    const bool full = reply["viewerSessions"].isArray();
    if (reply.contains("viewerSessions") && !full && !reply["viewerSessions"].isNull()) return false;
    auto descriptors = reply["viewerSessions"].toArray();
    if (!full) {
        if (supportsViewerSet && !assist && pending != "assist-connect") return true;
        if (pending != "snapshot" && pending != "start" && pending != "stop-viewer"
            && pending != "assist-connect" && pending != "assist-disconnect-outbound"
            && !peerManageCommand(pending)) return true;
        if (legacy.isEmpty() && (pending == "start" || pending == "assist-connect")) return true;
        if (!legacy.isEmpty()) descriptors.append(legacy);
    }
    if (descriptors.size() > 4 || (managedMode() && descriptors.size() > 1)) return false;

    QHash<QString, ViewerEntry> next;
    QVariantList summaries;
    QList<QVariantMap> starts;
    QSet<QString> seenDevices, seenPipes;
    QString focused;
    static const QRegularExpression assistId("^assist:[0-9]{9}\\z");
    for (const auto &item : descriptors) {
        const auto descriptor = item.toObject();
        const auto id = descriptor["sessionId"].toString();
        ViewerEntry entry;
        entry.device = descriptor["deviceId"].toString();
        entry.pipe = descriptor["pipeName"].toString();
        entry.ephemeral = descriptor["ephemeral"].toBool();
        if (id.isEmpty() || next.contains(id) || entry.device.isEmpty() || seenDevices.contains(entry.device)
            || !entry.pipe.startsWith(QStringLiteral("\\\\.\\pipe\\landremote-qt-viewer-"))
            || seenPipes.contains(entry.pipe)) return false;
        seenDevices.insert(entry.device);
        seenPipes.insert(entry.pipe);
        for (const auto key : {"ephemeral", "readOnly", "focused", "audioActive"})
            if (descriptor.contains(key) && !descriptor[key].isBool()) return false;
        if (entry.ephemeral) {
            if (descriptors.size() != 1 || !assistId.match(entry.device).hasMatch()) return false;
            for (const auto key : {"hostUpdateControls", "clipboardControls"})
                if (descriptor.contains(key) && descriptor[key] != false) return false;
        } else if (entry.device.startsWith("assist:")) return false;
        if (descriptor["focused"].toBool()) {
            if (!focused.isEmpty()) return false;
            focused = id;
        }
        const auto current = viewers.constFind(id);
        if (current == viewers.cend()) {
            if ((!entry.ephemeral && !devices.contains(entry.device)) || descriptor["token"].toString().size() != 64)
                return false;
            auto session = entry.ephemeral ? assistViewerDescriptor(descriptor) : descriptor.toVariantMap();
            if (session.isEmpty()) return false;
            session["_viewerBridge"] = QVariant::fromValue(static_cast<QObject *>(this));
            session["_workbenchHwnd"] = qulonglong(workbenchHwnd_);
            starts.append(session);
        } else if (current->device != entry.device || current->pipe != entry.pipe || current->ephemeral != entry.ephemeral) {
            return false;
        }
        readViewerUpdate(entry, descriptor);
        next.insert(id, entry);
        summaries.append(scalars(descriptor, {"deviceId", "sessionId", "state", "readOnly",
                                             "ephemeral", "focused", "audioActive"}).toVariantMap());
    }

    // Register the complete set before emitting any creation signals. The
    // window's synchronous pipe setup must be able to validate its own entry.
    const auto oldUpdate = remoteHostUpdate();
    const auto previous = std::exchange(viewers, next);
    supportsViewerSet |= full;
    primaryViewer = focused.isEmpty() ? legacy["sessionId"].toString() : focused;
    if (!viewers.contains(primaryViewer)) primaryViewer = viewers.size() == 1 ? viewers.constBegin().key() : QString{};
    const bool changedRows = summaries != viewerRows;
    viewerRows = std::move(summaries);
    for (auto it = previous.cbegin(); it != previous.cend(); ++it) {
        if (viewers.contains(it.key())) continue;
        viewerStops.removeAll(it.key());
        if (viewerFocus == it.key()) viewerFocus.reset();
        emit viewerSessionEndedFor(it->device);
    }
    if (!previous.isEmpty() && viewers.isEmpty()) emit viewerSessionEnded();
    for (const auto &session : std::as_const(starts)) {
        if (stopping || failed) return true;
        emit viewerSessionStarted(session);
    }
    for (auto it = next.cbegin(); it != next.cend(); ++it) {
        const auto old = previous.value(it.key());
        if (old.generation != it->generation || old.update != it->update || old.offer != it->offer)
            emit viewerUpdateChanged(it.key(), it->generation, it->update);
    }
    if (changedRows) emit viewerSessionsChanged();
    if (oldUpdate != remoteHostUpdate()) emit remoteHostUpdateChanged();
    return true;
}

bool Bridge::applyReply(const QJsonObject &reply, bool committing, const QVariantMap &nextUpdate)
{
    if (pending == "request_host_update") {
        auto it = viewers.find(pendingSession);
        if (it == viewers.end()) return true;
        it->offer.clear();
        it->update["eligible"] = false;
        it->update["state"] = reply["ok"].toBool() ? "requesting" : "failed";
        it->update["message"] = reply["message"].toString().left(256);
        emit viewerUpdateChanged(pendingSession, it->generation, it->update);
        if (pendingSession == primaryViewer) emit remoteHostUpdateChanged();
        updatePollInterval();
        return true;
    }
    if (reply.contains("viewportState")) {
        const auto state = reply["viewportState"].toObject();
        if (!viewer::validViewportState(state) || !state["override"].toObject().isEmpty()) return false;
        if (pending == "viewport.update" && reply["ok"].toBool() != (state["result"] == "ok")) return false;
        const auto next = state.toVariantMap();
        if (next != viewportState_) {
            viewportState_ = next;
            emit changed();
        }
    }
    if (pending == "viewport.update") return !reply["ok"].toBool() || reply.contains("viewportState");
    // stop-viewer and local mute can return before readUI, with no preference
    // observation. Do not consume their zero-value preference fields.
    const bool localAck = reply["managedMode"] == true && (pending == "set-audio-mute" || pending == "stop-viewer")
        && reply["closeMode"] == "" && reply["themeMode"] == "";
    if (!validPolicy(reply) || (!localAck && !validPreferences(reply)) || !validFileManagerReply(reply)) return false;
    for (const auto key : {"controllerAvailable", "hostObservable", "hostManageable", "serviceStartFailed"})
        if (reply.contains(key) && !reply[key].isBool()) return false;
    bool policyChanged = false;
    const bool observedPolicy = reply.contains("managedMode") && reply["code"] != "bad-request" && !localAck
        && (reply["managedMode"] == true || (!maintenanceCommand(pending) && !signalCommand(pending) && !diagCommand(pending)));
    if (pending == "snapshot" || observedPolicy) {
        auto status = scalars(reply, {"managedMode", "approvalPending", "approvalStatus", "recoveryRequired",
                                      "upgradeRequired", "serviceStatus", "maintenancePhase"});
        if (reply["managedMode"] == true && pending != "snapshot" && !isUpdateRequest(pending)
            && status["maintenancePhase"] == "idle")
            status["maintenancePhase"] = maintenancePhase();
        policyChanged = policyInfo != status;
        policyInfo = status;
        if (recoveryRequired() || upgradeRequired() || serviceStatus() == "maintenance") permitId.clear();
    }
    if (policyChanged && (diagCommand(pending) || signalCommand(pending))) emit changed();
    if (reply.contains("restartBridge") && !reply["restartBridge"].isBool()) return false;
    if (reply["firewall"].isObject()) {
        const auto h = reply["firewall"].toObject();
        if (!oneOf(h["status"], {"ok", "blocked_auto", "blocked_custom", "missing_allow", "unknown"})
            || !h["summary"].isString() || !h["ok"].isBool() || !h["repairable"].isBool()) return false;
        QStringList profiles;
        for (const auto &profile : h["activeProfiles"].toArray())
            if (oneOf(profile, {"domain", "private", "public"})) profiles.append(profile.toString());
        const QVariantMap next{{"status", h["status"].toString()}, {"summary", h["summary"].toString()},
            {"ok", h["ok"].toBool()}, {"repairable", h["repairable"].toBool()}, {"activeProfiles", profiles}};
        if (next != firewallData) { firewallData = next; emit changed(); }
    }
    if (maintenanceCommand(pending)) {
        if (reply["cacheInfo"].isObject()) {
            const auto info = reply["cacheInfo"].toObject();
            QVariantMap next;
            for (auto key : {"totalBytes", "cleanableBytes", "fileCount", "protectedCount", "freedBytes", "skippedCount"}) {
                if (info[key].toInteger(-1) < 0) return false;
                next[key] = info[key].toInteger();
            }
            next["message"] = info["message"].toString();
            cacheData = next;
        }
        emit changed();
        return true;
    }
    if (pending == "manage-service") {
        if (!reply["message"].isString() || (reply.contains("restartBridge") && !reply["restartBridge"].isBool()))
            return false;
        installed = reply["serviceInstalled"].toBool(installed);
        running = reply["serviceRunning"].toBool(running);
        return true;
    }
    if (diagCommand(pending)) return applyDiag(reply);
    if (pending == "snapshot" && diagUploading && (reply.contains("diagUpload") || reply.contains("diagUploadError"))) {
        if (!finishDiagUpload(reply)) return false;
        emit changed();
    }
    applySignal(reply);
    if (signalCommand(pending)) return true;
    if (reply.contains("pairState")) {
        const auto state = reply["pairState"].toObject();
        if (!validPairState(state, managedMode())) return false;
        const auto next = state.toVariantMap();
        if (pairInfo != next) {
            pairInfo = next;
            emit changed();
        }
    } else if (managedMode() && (pending == "snapshot" || reply["controllerAvailable"] == false)) {
        if (!pairInfo.isEmpty()) { pairInfo.clear(); policyChanged = true; }
    } else if (pairCommand(pending)) {
        if (reply["code"] != "bad-request") return false;
        pairInfo["phase"] = "failed";
        pairInfo["error"] = tr("请检查配对码、地址和端口格式。");
        emit changed();
        return true;
    }
    // A successful approval submission is not a new observation of devices,
    // control policy or inbound sharing. Keep emergency actions available.
    if (managedMode() && (localAck || pending == "request-operator" || peerManageCommand(pending) || groupCommand(pending) || pairCommand(pending)
        || pending == "set-control" || pending == "disconnect" || pending == "set-host-clipboard-allowed")) {
        if (pending == "set-audio-mute" && reply["ok"] == true) {
            if (!reply["audioMuted"].isBool()) return false;
            muted = reply["audioMuted"].toBool();
        }
        statusText = reply["message"].toString();
        if (reply["ok"] == false && statusText.isEmpty()) statusText = tr("系统服务未接受请求。");
        updatePollInterval();
        emit changed();
        return true;
    }
    // A rejected JSONL request can carry the generic, empty bridge snapshot.
    // Report the input error to the dialog and retain the live session state.
    if ((isFileManagerRequest(pending) || groupCommand(pending)) && reply["code"] == "bad-request" && !reply["ok"].toBool()) return true;
    const auto text = reply.value("message");
    const bool ok = reply.value("ok").toBool();
    // Legacy update/preference replies can omit the entire resident snapshot.
    const bool conflict = reply["code"] == "resident-in-use" || reply["mode"] == "resident-in-use";
    const bool metadata = isUpdateRequest(pending) || isSharedPreference(pending);
    if (!conflict && metadata && !reply.contains("mode") && (isUpdateRequest(pending) || !valid)) {
        if (applyAppInfo(reply, nextUpdate)) emit changed();
        return true;
    }
    const QString nextMode = conflict ? QStringLiteral("resident-in-use")
        : reply["mode"].toString(QStringLiteral("resident"));
    if (!conflict && nextMode != "resident" && nextMode != "service-controller") return false;
    const bool legacyReady = ok || valid;
    const bool fresh = !conflict && reply["controllerAvailable"].toBool(legacyReady);
    const bool show = !conflict && reply["hostObservable"].toBool(fresh);
    const bool manage = !conflict && reply["hostManageable"].toBool(show);
    const bool startFailed = reply["serviceStartFailed"].toBool();
    const bool capabilityChange = policyChanged || backendMode != nextMode || valid != fresh || observable != show || manageable != manage
        || serviceStartFailed_ != startFailed;
    serviceStartFailed_ = startFailed;
    backendMode = nextMode;
    observable = show;
    manageable = manage;
    valid = fresh;
    const auto manager = reply.value("fileManager");
    const bool replaceFileManager = !fresh || manager.isObject() || pending == "snapshot" || pending == "stop-viewer";
    auto nextFileManager = fresh ? manager.toObject().toVariantMap() : QVariantMap{};
    // Opening the dialog pins its target. A focus change must not replace the
    // queue with another host's tasks before the first explicit listing.
    if (fresh && !fileManagerSession.isEmpty()) {
        const auto device = viewers.value(fileManagerSession).device;
        if (device.isEmpty()) nextFileManager.clear();
        else if (nextFileManager.value("deviceId") != device) {
            nextFileManager.clear();
            for (const auto &row : reply["devices"].toArray()) {
                const auto item = row.toObject();
                if (item["deviceId"] == device && item["canFileManager"] == true) nextFileManager = fileManagerInfo;
            }
        }
    }
    const bool fileManagerChanged = replaceFileManager && fileManagerInfo != nextFileManager;
    if (replaceFileManager) fileManagerInfo = nextFileManager;
    if (!fresh) {
        transferInfo.clear();
        setAssistState();
        if (!committing && (!supportsViewerSet || conflict || reply["code"] == "identity-changed")) clearViewers();
        if (!rows.isEmpty()) { rows.clear(); emit devicesChanged(); }
    }
    if (!show && !manage && !fresh) {
        const auto message = text.toString();
        const bool notify = capabilityChange || fileManagerChanged || statusText != message;
        hostText.clear();
        disconnectAllowed = false;
        policy = QStringLiteral("unavailable");
        statusText = message;
        if (applyAppInfo(reply, nextUpdate) || notify) emit changed();
        return true;
    }
    if (!reply.contains("closeMode") || !reply.value("devices").isArray() || !text.isString()
        || !reply.value("host").isString() || !reply.value("canDisconnect").isBool()) return false;
    QVariantList next; QSet<QString> ids;
    for (const auto &value : reply.value("devices").toArray()) {
        const auto item = value.toObject();
        const auto id = item.value("deviceId").toString();
        if (id.isEmpty() || ids.contains(id) || !item.value("name").isString() || !item.value("phase").isString()) return false;
        ids.insert(id);
        for (auto key : {"clipboardSync", "fileTransfer", "canSendFiles", "canFileManager", "firewallBlocked", "superScreenOnConnect"})
            if (item.contains(key) && !item.value(key).isBool()) return false;
        auto prefs = item.contains("mediaPrefs") ? item["mediaPrefs"].toObject() : media::defaults();
        if (!mergeDesktopPrefs(prefs, item)) return false;
        QVariantMap row{{"firewallBlocked", item["firewallBlocked"].toBool()}, {"superScreenOnConnect",item.value("superScreenOnConnect").toBool()}, {"mediaPrefs", prefs.toVariantMap()}, {"clipboardSync", item.value("clipboardSync").toBool(true)},
            {"fileTransfer", item.value("fileTransfer").toBool(true)}, {"canSendFiles", item.value("canSendFiles").toBool(false)},
            {"canFileManager", item.value("canFileManager").toBool(false)}, {"deviceId", id},
            {"name", item.value("name").toString()}, {"phase", item.value("phase").toString()}};
        if (item.contains("canAttemptViewer")) row["canAttemptViewer"] = item["canAttemptViewer"].toBool();
        if (item["groupAccess"].toBool()) row["groupAccess"] = true;
        row["lastConnectedAt"] = std::max<qint64>(0, item["lastConnectedAt"].toInteger());
        row["lastRoute"] = oneOf(item["lastRoute"], {"lan", "mesh", "direct", "signal"})
            ? item["lastRoute"].toString() : QString{};
        row["lastRttMs"] = std::max(0, item["lastRttMs"].toInt());
        next.append(row);
    }
    const QString host = reply.value("host").toString();
    const auto audio = reply.value("audioMuted");
    if (!audio.isUndefined() && !audio.isBool()) return false;
    const bool nextMuted = audio.toBool(false);
    const bool can = reply.value("canDisconnect").toBool();
    QString nextPolicy = reply.value("controlPolicy").toString();
    if (nextPolicy != "allowed" && nextPolicy != "read-only") nextPolicy = QStringLiteral("unavailable");
    if (!fresh) next.clear();
    else if (!ok && next.isEmpty() && pending != "snapshot") next = rows;
    const QString message = !ok && text.toString().isEmpty() ? tr("操作未完成。") : text.toString();
    const auto progress = reply.value("transfer");
    if (!progress.isUndefined() && !progress.isObject()) return false;
    const QVariantMap nextTransfer = progress.toObject().toVariantMap();
    const bool notify = capabilityChange || fileManagerChanged || transferInfo != nextTransfer || muted != nextMuted
        || policy != nextPolicy || hostText != host || disconnectAllowed != can || statusText != message;
    // Failed observations and metadata-only replies never prove that a
    // viewer ended. During handoff the shell owns final teardown.
    if (!committing && fresh && (ok || reply["code"] == "setting-failed")
        && !syncViewers(reply, ids)) return false;
    transferInfo = nextTransfer;
    muted = nextMuted; policy = nextPolicy; hostText = host; disconnectAllowed = can; statusText = message;
    if (next != rows) { rows = std::move(next); emit devicesChanged(); }
    if (applyAppInfo(reply, nextUpdate) || notify) emit changed();
    return true;
}

void Bridge::resetUpdateSession(const QString &status)
{
    epoch.clear();
    permitId.clear();
    schemaOffered = resumePending = checkPending = false;
    updateInfo["updateSchema"] = 0;
    updateInfo["updateNegotiated"] = false;
    for (auto *slot : {&activeUpdate, &automationSlot, &cancelSlot, &probeSlot, &queued})
        if (slot->contains("requestId")) rejectUpdate(std::exchange(*slot, {}), status);
}

void Bridge::fail(const QString &message)
{
    pairInfo.clear();
    if (failed || stopping) return;
    const bool managing = serviceBusy();
    recycle = Recycle::None;
    failed = true; valid = false;
    setHostAccess();
    setAssistState();
    diagUploading = false;
    configSecret.clear();
    clearViewers();
    const auto op = queued.isEmpty() ? pending : queued.value("op").toString();
    const bool closeWaiting = !deferredClose.isEmpty() && op != "set-close-mode";
    resetUpdateSession("rejected");
    deadline.stop(); probePoll.stop(); poll.stop(); pending.clear(); queued = {}; deferredClose = {}; buffer.clear();
    serviceStartFailed_ = false;
    transferInfo.clear(); fileManagerInfo.clear(); fileManagerQueue.clear(); hostText.clear(); statusText = message;
    if (!rows.isEmpty()) { rows.clear(); emit devicesChanged(); }
    emit changed();
    if (op == "clear-cache") emit cacheActionFinished(false, message);
    if (firewallCommand(op)) emit firewallActionFinished(false, message);
    if (managing) emit serviceActionFinished(false, message);
    if (peerManageCommand(op)) emit peerActionFinished(op, false, message);
    if (groupCommand(op)) emit groupActionFinished(op, false, message);
    if (isPreference(op)) emit preferenceFinished(op, false);
    if (closeWaiting) emit preferenceFinished("set-close-mode", false);
    child.closeReadChannel(QProcess::StandardOutput);
    child.closeWriteChannel();
    if (child.state() != QProcess::NotRunning && !reap.isActive()) reap.start();
}

void Bridge::recycleBridge()
{
    recycle = Recycle::Closing;
    clearViewers();
    setHostAccess();
    setAssistState();
    poll.stop();
    probePoll.stop();
    deadline.stop();
    resetUpdateSession("cancelled");
    // EOF ends the old child's lifetime lease. Wait for it to relinquish
    // the resident mutex before the new process chooses its mode.
    child.closeWriteChannel();
    if (child.state() != QProcess::NotRunning) reap.start();
}

void Bridge::ended(int code, QProcess::ExitStatus status)
{
    childFinished = true;
    exitCode = code;
    exitStatus = status;
    // The last reply (in particular resident-in-use) may arrive along with EOF.
    if (!failed && !stopping && child.bytesAvailable()) readReply();
    reap.stop();
    if (stopping) finishShutdown();
    else if (recycle == Recycle::Closing) {
        recycle = Recycle::Starting;
        // The replacement child must establish its own shutdown verdict.
        childStarted = childFinished = failedToStart = forced = false;
        exitCode = -1;
        exitStatus = QProcess::CrashExit;
        epoch = newUpdateId();
        deadline.start(std::min(timeout, 8000));
        child.start(QIODevice::ReadWrite); // same executable, arguments and host HWND
    }
    else if (!failed) fail(tr("本地服务已退出。请重新打开工作台。"));
}

void Bridge::flushUpdateControls()
{
    // Consume replies in order so a queued toggle uses the revision acknowledged
    // by the preceding operation. No nested GUI event loop or ordinary saves.
    // One in-flight drain and one coalesced successor can each take five seconds.
    QDeadlineTimer budget(std::min(11000, reap.interval()));
    while (updateEnabled() && (!automationSlot.isEmpty() || !cancelSlot.isEmpty()
            || pending == "set-update-automation" || pending == "cancel-update")) {
        dispatchNext();
        if (pending.isEmpty() || budget.hasExpired()) break;
        if (!child.waitForReadyRead(int(budget.remainingTime()))) break;
    }
}

void Bridge::shutdown()
{
    if (stopping || flushing) return;
    flushing = true;
    QDeadlineTimer grace(reap.interval());
    probePoll.stop(); poll.stop(); audioFollowUp.stop();
    if (installRequest(pending)) rejectUpdate(std::exchange(activeUpdate, {}), "cancelled");
    flushUpdateControls();
    stopping = true;
    clearViewers();
    setAssistState();
    flushing = false;
    deadline.stop();
    resetUpdateSession("cancelled");
    configSecret.clear();
    if (deferredClose.isEmpty() && queued.value("op") == "set-close-mode") deferredClose = queued;
    // A size read or focus notification can finish ahead of quit on the
    // serial pipe. Neither needs interactive confirmation during shutdown.
    const bool canSendQuit = pending.isEmpty() || pending == "get-cache-info" || pending == "set-focused-viewer";
    pending.clear();
    queued = {};
    fileManagerInfo.clear();
    fileManagerQueue.clear();
    emit changed();
    if (child.state() == QProcess::NotRunning) { finishShutdown(); return; }
    // Flush a first-close choice behind any in-flight request before EOF. No
    // device actions are replayed, and no further replies are consumed as state.
    if (!failed && recycle != Recycle::Closing && child.state() == QProcess::Running) {
        if (!deferredClose.isEmpty()) child.write(QJsonDocument(deferredClose).toJson(QJsonDocument::Compact) + '\n');
        else if (canSendQuit) child.write(QJsonDocument(request("quit")).toJson(QJsonDocument::Compact) + '\n');
    }
    child.closeWriteChannel();
    if (!reap.isActive() && !forced) reap.start(int(grace.remainingTime()));
}

void Bridge::forceStop()
{
    if (forced || child.state() == QProcess::NotRunning) return;
    forced = true;
    reap.stop();
    qWarning("Desktop bridge shutdown timed out. Host display restoration is unconfirmed.");
    child.kill(); // only our direct child
}

bool Bridge::waitForShutdown(int timeoutMs)
{
    const QDeadlineTimer budget(timeoutMs);
    shutdown();
    if (child.state() != QProcess::NotRunning) {
        // A previous failure or asynchronous shutdown may have used part of the grace period.
        const int remaining = std::max(0, std::min(timeoutMs, reap.remainingTime()));
        if (!child.waitForFinished(remaining) && child.state() != QProcess::NotRunning) {
            // WM_ENDSESSION can exit the event loop before the asynchronous reap timer fires.
            forceStop();
            child.waitForFinished(2000);
        }
    }
    if (audioStopControl && !budget.hasExpired())
        audioStopControl->waitForFinished(int(std::min<qint64>(budget.remainingTime(), 2500)));
    return finishShutdown();
}

bool Bridge::finishShutdown()
{
    if (shutdownVerdict.has_value()) return *shutdownVerdict;
    // NotRunning can precede the terminal signal. A timeout alone proves nothing.
    if (!stopping || audioStopControl || child.state() != QProcess::NotRunning) return false;
    if (startRequested && !failedToStart && !childFinished) return false;

    const bool clean = !startRequested || (childStarted && !failedToStart && !forced
        && exitStatus == QProcess::NormalExit && exitCode == 0);
    reap.stop();
    shutdownVerdict = clean;
    // A prior protocol or startup error is more informative than its aftermath.
    if (!clean && !failed) {
        if (failedToStart) statusText = tr("本地服务启动失败。");
        else if (forced) statusText = tr("本地服务关闭超时，已强制停止。");
        else if (exitStatus == QProcess::CrashExit) statusText = tr("本地服务在关闭时崩溃。");
        else statusText = tr("本地服务关闭失败，退出码为 %1。").arg(exitCode);
        emit changed();
    }
    emit shutdownComplete();
    return clean;
}
