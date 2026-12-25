#include "bridge.h"
#include "media_prefs.h"
#include "remote_viewer_controller.h"
#include <QClipboard>
#include <QCoreApplication>
#include <QDir>
#include <QFileDialog>
#include <QGuiApplication>
#include <algorithm>
#include <QJsonArray>
#include <QJsonDocument>
#include <QProcessEnvironment>
#include <QRegularExpression>
#include <QSet>
#include <QUrl>
#include <utility>
#include <windows.h>

namespace {
constexpr qsizetype maxLine = 1024 * 1024;
QJsonObject request(const QString &op) { return {{"v", 1}, {"op", op}}; }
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
    return op == "start-pair" || op == "cancel-pair" || op == "reset-pair";
}

bool validPairState(const QJsonObject &s) {
    if (s.size() != 15 || !s["directEndpoints"].isArray()) return false;
    for (const auto key : {"active", "canPairServer", "canPairDirect", "serviceManaged"})
        if (!s[key].isBool()) return false;
    for (const auto key : {"phase", "role", "transport", "code", "sas", "peerId", "peerName", "error", "notice"})
        if (!s[key].isString() || s[key].toString().size() > 256) return false;
    const auto phase = s["phase"].toString();
    const auto role = s["role"].toString();
    const auto transport = s["transport"].toString();
    const bool active = phase == "waiting" || phase == "connecting";
    const bool paired = phase == "paired";
    if (!active && !paired && phase != "idle" && phase != "failed" && phase != "cancelled") return false;
    if (phase == "idle" ? !role.isEmpty() || !transport.isEmpty()
        : (role != "controller" && role != "host") || (transport != "direct" && transport != "signal_server")) return false;
    const int secs = s["expiresInSec"].toInt(-1);
    if (active != s["active"].toBool() || secs < 0 || secs > (active ? 120 : 0)
        || (phase == "failed") != !s["error"].toString().isEmpty()) return false;
    static const QRegularExpression code("^[A-HJ-NP-Z2-9]{4}(-[A-HJ-NP-Z2-9]{4}){3}\\z");
    static const QRegularExpression sas("^[0-9]{6}\\z"), id("^[a-f0-9]{12}\\z");
    if (phase == "waiting" ? role != "host" || !code.match(s["code"].toString()).hasMatch()
                            : !s["code"].toString().isEmpty()) return false;
    if (paired ? !sas.match(s["sas"].toString()).hasMatch() || !id.match(s["peerId"].toString()).hasMatch()
        : !s["sas"].toString().isEmpty() || !s["peerId"].toString().isEmpty() || !s["peerName"].toString().isEmpty()) return false;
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

bool backgroundRequest(const QString &op) {
    return op == "snapshot" || op == "list-audio-outputs" || op == "signal-probe-status";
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
        || op == "cancel-update" || op == "prepare-update" || op == "apply-update";
}
bool isSharedPreference(const QString &op) {
    return op == "set-audio-output" || op == "set-theme-mode" || op == "set-close-mode" || op == "set-audio-volume"
        || op == "set-experimental-features" || op == "set-hud-visible" || op == "set-host-clipboard-allowed";
}
bool isPreference(const QString &op) {
    return op == "set-diag-config" || op == "set-signal-config" || isSharedPreference(op) || op == "set-control" || op == "set-audio-mute" || op == "set-update-config";
}
bool validPreferences(const QJsonObject &reply) {
    if (reply.contains("audioOutputState")) {
        const auto state = reply["audioOutputState"].toObject();
        if (state.size() != 6 || !media::validOutputId(state["requestedId"]) || !media::validRoute(state))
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

QVariantMap updatePreflight(const QJsonObject &reply) {
    const auto info = reply["updatePreflight"].toObject();
    QVariantMap result;
    for (const auto *key : {"needsConfirmation", "inboundActive", "outboundActive", "superScreenActive",
                            "canDisconnectInbound", "canStopOutbound", "serviceManaged", "blocked"})
        result.insert(key, info[key].toBool());
    for (const auto *key : {"blockReason", "sessionSummary"})
        result.insert(key, info[key].toString());
    // A missing or malformed decision must never be treated as permission to install.
    if (!reply["ok"].toBool() || !info["needsConfirmation"].isBool() || !info["blocked"].isBool()) {
        result["blocked"] = true;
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
    : QObject(parent), updateInfo(updateSnapshot({}, version)), timeout(requestTimeoutMs)
{
    RemoteViewerController::registerTypes();
    poll.setInterval(2000);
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
        if (!stopping && !failed) {
            writeRequest(request("snapshot"));
            emit changed(); // Update commands can queue behind the first snapshot.
        }
    });
    connect(&child, &QProcess::readyReadStandardOutput, this, &Bridge::readReply);
    connect(&child, &QProcess::errorOccurred, this, [this](QProcess::ProcessError e) {
        if (!stopping && !failed) {
            if (e == QProcess::FailedToStart) fail(tr("无法启动同目录的 landremote.exe。请检查安装文件。"));
            else if (e != QProcess::Crashed) fail(tr("与本地服务的通信中断。"));
        }
        if (e == QProcess::FailedToStart && stopping) finishShutdown();
    });
    connect(&child, &QProcess::finished, this, &Bridge::ended);
}

void Bridge::open(const QString &stateDir, quintptr hostWindow)
{
    if (opened || stopping) return;
    opened = true;
    const QString program = QDir(QCoreApplication::applicationDirPath()).absoluteFilePath("landremote.exe");
    auto env = QProcessEnvironment::systemEnvironment();
    env.remove("LANDREMOTE_HOST_WINDOW"); // only our actual management window may be offered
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

bool Bridge::busy() const { return !queued.isEmpty() || (!pending.isEmpty() && !backgroundRequest(pending)); }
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
    auto req = request("set-update-config");
    // An unchanged draft field keeps its stored value, including an automatic default.
    if (!source.isNull()) req["source"] = source.toString();
    if (!mirrorUrl.isNull()) req["mirrorUrl"] = mirrorUrl.toString();
    req["repo"] = repo;
    req["token"] = token;
    req["clearToken"] = clearToken;
    action(req);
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

void Bridge::getSignalConfig() {
    if (busy()) { getSignalPending = true; return; }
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
        if (summary["scope"].isString() && summary["scope"].toString() != signalInfo.value("scope").toString())
            getSignalPending = true;
    }
    if (!signalCommand(pending)) return;
    if (!reply["ok"].toBool()) {
        // Never pass through arbitrary backend error text containing user input.
        if (pending == "get-signal-config") { signalInfo.clear(); emit changed(); }
        if (pending == "signal-probe-status") probePoll.stop();
        signalFailure(pending, pending == "preview-signal-import" ? tr("配置包无效，请检查格式并移除凭据。")
            : pending == "get-signal-config" ? tr("无法读取信令配置，请检查配置文件。")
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

void Bridge::checkUpdate() { action(request("check-update")); }
void Bridge::downloadUpdate() { action(request("download-update")); }
void Bridge::cancelUpdate() { action(request("cancel-update")); }
void Bridge::prepareUpdate() { action(request("prepare-update")); }
void Bridge::applyUpdate(bool allowDisconnect) {
    auto req = request("apply-update");
    req["allowDisconnect"] = allowDisconnect;
    req["clientPid"] = QCoreApplication::applicationPid();
    action(req);
}
void Bridge::refresh() { action(request("refresh")); }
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
void Bridge::disconnectSession() { action(request("disconnect")); }
void Bridge::startDevice(const QString &id, bool readOnly) {
    auto req = request("start");
    req.insert("deviceId", id);
    if (readOnly) req.insert("readOnly", true);
    action(req);
}
void Bridge::stopViewer() {
    if (!controllerAvailable() || viewerId.isEmpty()) return;
    stopId = viewerId;
    if (pending.isEmpty()) writeRequest(request("stop-viewer"));
}
void Bridge::revealDevice(const QString &id) {
    auto req = request("reveal"); req.insert("deviceId", id); action(req);
}
void Bridge::setAudioMuted(bool value) {
    auto req = request("set-audio-mute");
    req.insert("mode", value ? "muted" : "unmuted");
    action(req);
}

void Bridge::setMediaPrefs(QString deviceId, QVariantMap prefs)
{
    const auto values = QJsonObject::fromVariantMap(prefs);
    auto req = values;
    req.remove("videoCodec");
    req.remove("chroma444");
    if (!media::validDesktopPrefs(req) || !media::mergeVideoPrefs(req, values)) return;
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
    action(req);
}
void Bridge::cancelTransfer() { action(request("cancel-transfer")); }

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

void Bridge::setFileManagerOpen(bool open) {
    if (fileManagerOpen == open) return;
    fileManagerOpen = open;
    updatePollInterval();
}

void Bridge::fileManagerAction(QJsonObject req) {
    const auto op = req["op"].toString();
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
    if (pairCommand(op)) return updateEnabled() && !pairInfo.isEmpty();
    if (diagCommand(op) || signalCommand(op) || op == "list-audio-outputs" || isUpdateRequest(op)) return updateEnabled();
    if (op == "file-manager-list-local") return updateEnabled();
    if (isFileManagerRequest(op)) {
        const auto id = req["deviceId"].toString();
        return controllerAvailable() && !id.isEmpty() && fileManagerInfo.value("available").toBool()
            && fileManagerInfo.value("deviceId").toString() == id;
    }
    if (isSharedPreference(op)) {
        if (!updateEnabled()) return false;
        const auto value = req.value("mode");
        if (op == "set-close-mode") return value == "hide" || value == "exit" || value == "ask";
        if (op == "set-theme-mode") return value == "light" || value == "dark";
        return true;
    }
    if (op == "disconnect") return canDisconnect();
    if (op == "set-control") {
        const auto target = req.value("mode").toString();
        return (target == "read-only" && controlPolicy() == "allowed")
            || (target == "allowed" && controlPolicy() == "read-only"); // permission for future sessions only
    }
    if (!controllerAvailable()) return false;
    if (op == "set-audio-mute") {
        const auto value = req.value("mode").toString();
        return value == "muted" || value == "unmuted";
    }
    if (op == "cancel-transfer") return transferInfo.value("active").toBool();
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
        return (op == "start" || op == "reveal") && map.value("phase").toString() == phase;
    }
    return false;
}

void Bridge::action(QJsonObject req, bool requireInbound)
{
    const QString op = req.value("op").toString();
    if (!allowed(req) || (requireInbound && !canDisconnect())) {
        if (isPreference(op)) emit preferenceFinished(op, false);
        return;
    }
    if (busy()) {
        // Closing is possible even while a device action or settings save is underway.
        if (op == "set-close-mode") deferredClose = std::move(req);
        return;
    }
    if (grantForeground && viewerId.isEmpty() && req.value("op") == "reveal"
        && QGuiApplication::applicationState() == Qt::ApplicationActive
        && child.state() == QProcess::Running && child.processId() > 0)
        grantForeground(child.processId()); // local click, never a poll
    if (backgroundRequest(pending)) {
        queued = std::move(req); // one local intent; revalidate after the outstanding snapshot
        queuedRequiresInbound = requireInbound;
        emit changed();
    } else writeRequest(std::move(req));
}

void Bridge::writeRequest(QJsonObject req)
{
    pending = req.value("op").toString();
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
    } else {
        line = mediaCommand ? media::commandBytes(req) : QJsonDocument(req).toJson(QJsonDocument::Compact);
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
    if (diagCommand(pending) || signalCommand(pending) || pairCommand(pending)) line.fill(0);
    if (sent != line.size()) { fail(tr("无法向本地服务发送请求。")); return; }
    deadline.start(pending == "snapshot" ? std::min(timeout, 8000) : timeout);
    if (pending != "snapshot" && pending != "signal-probe-status") emit changed();
}

void Bridge::readReply()
{
    if (failed || stopping) {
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
    const auto doc = QJsonDocument::fromJson(buffer);
    const auto reply = doc.object();
    const bool committing = commitsUpdate(reply, pending);
    if (lf != buffer.size() - 1 || !doc.isObject() || !applyReply(reply, committing)) {
        fail(tr("本地服务协议不兼容。请检查前后端版本。")); return;
    }
    buffer.clear();
    if (failed || stopping) return;
    const bool wasBusy = busy();
    deadline.stop();
    const QString finished = std::exchange(pending, {});
    if (committing && !handoffCommitted) {
        handoffCommitted = true;
        emit updateLaunching(); // The shell may synchronously begin shutdown and send quit.
        if (failed || stopping) return;
    }
    if (backgroundRequest(finished) && !stopId.isEmpty() && stopId == viewerId) {
        // A viewer close still takes precedence over a queued device action.
        // Retain settings edits for revalidation after the viewer stops.
        const auto queuedOp = queued.value("op").toString();
        if (!isPreference(queuedOp) && !signalCommand(queuedOp) && !diagCommand(queuedOp)) queued = {};
        writeRequest(request("stop-viewer"));
        publishFileManagerResult(reply, finished);
        return;
    }
    auto next = std::exchange(queued, {});
    if (!next.isEmpty() && allowed(next) && (!queuedRequiresInbound || canDisconnect())) {
        writeRequest(std::move(next));
    } else {
        if (wasBusy) emit changed();
        // Publish the result with busy cleared. Settings may submit the next edit
        // synchronously, but only after a successful reply for the preceding one.
        if (isPreference(finished)) emit preferenceFinished(finished, reply["ok"].toBool());
        if (finished == "prepare-update" && !failed && !stopping)
            emit updatePreflightReady(updatePreflight(reply));
        const auto rejected = next.value("op").toString();
        if (isPreference(rejected)) emit preferenceFinished(rejected, false);
        if (!failed && !stopping && pending.isEmpty()) {
            if (!stopId.isEmpty() && stopId == viewerId) writeRequest(request("stop-viewer"));
            else if (!deferredClose.isEmpty()) writeRequest(std::exchange(deferredClose, {}));
        }
    }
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
    if (!failed && !stopping && pending.isEmpty() && std::exchange(outputRefreshPending_, false))
        listAudioOutputs();
    if (!failed && !stopping) {
        publishFileManagerResult(reply, finished);
        flushFileManagerQueue();
    }
    if (!failed && !stopping && finished != "signal-probe-status") poll.start();
}

bool Bridge::applyAppInfo(const QJsonObject &reply)
{
    // A service may be from another build. Its version belongs to the updater
    // snapshot. Keep the workbench version consistent with the CLI and CMake.
    const auto backendVersion = reply["appVersion"].toString(version);
    const auto nextCommit = reply["appCommit"].toString(QStringLiteral(LANDREMOTE_COMMIT));
    const bool nextInstalled = reply["serviceInstalled"].toBool();
    const bool nextRunning = reply["serviceRunning"].toBool();
    const auto nextUpdate = pending == "prepare-update" && !reply.contains("update") ? updateInfo
        : updateSnapshot(reply["update"].toObject(), backendVersion, std::exchange(configSecret, {}));
    const auto nextMode = reply["closeMode"].toString(mode);
    const bool nextConfigured = reply["closeModeConfigured"].toBool(configured);
    const auto nextTheme = reply["themeMode"].toString(theme);
    const int nextVolume = reply["audioVolume"].toInt(volume_);
    const bool nextExperimental = reply["experimentalFeatures"].toBool(experimentalFeatures_);
    const bool nextHud = reply["hudVisible"].toBool(hudVisible_);
    const bool nextHostClipboard = reply["hostClipboardAllowed"].toBool(hostClipboardAllowed_);
    const bool ready = prefsReady || !backendMode.isEmpty();
    bool outputChanged = false;
    if (reply.contains("audioOutputsSupported")) {
        const auto id = reply["audioOutputDeviceId"].toString();
        const auto supported = reply["audioOutputsSupported"].toBool();
        const auto devices = reply["audioOutputs"].toArray().toVariantList();
        const auto state = reply["audioOutputState"].toObject().toVariantMap();
        const auto error = reply["audioOutputError"].toString();
        outputChanged = id != outputId_ || supported != outputsSupported_ || devices != outputs_
            || state != outputState_ || error != outputError_;
        outputId_ = id;
        outputsSupported_ = supported;
        outputs_ = devices;
        outputState_ = state;
        outputError_ = error;
    }
    const bool notify = outputChanged || commit != nextCommit || installed != nextInstalled
        || running != nextRunning || updateInfo != nextUpdate || mode != nextMode || configured != nextConfigured
        || theme != nextTheme || volume_ != nextVolume || hudVisible_ != nextHud || prefsReady != ready
        || experimentalFeatures_ != nextExperimental || hostClipboardAllowed_ != nextHostClipboard;
    commit = nextCommit;
    installed = nextInstalled;
    running = nextRunning;
    updateInfo = nextUpdate;
    mode = nextMode;
    configured = nextConfigured;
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
    const bool activeUpdate = state == "checking" || state == "downloading" || state == "authorizing"
        || state == "draining" || state == "launching";
    const auto tasks = fileManagerInfo.value("tasks").toList();
    const bool activeTask = std::any_of(tasks.cbegin(), tasks.cend(), [](const QVariant &task) {
        const auto state = task.toMap().value("state").toString();
        return state == "queued" || state == "running";
    });
    const int interval = pairInfo.value("active").toBool() || transferInfo.value("active").toBool() || activeUpdate || fileManagerOpen || activeTask || diagUploading
        ? 500 : 2000;
    if (poll.interval() != interval) poll.setInterval(interval);
}

bool Bridge::applyReply(const QJsonObject &reply, bool committing)
{
    if (reply.value("v") != QJsonValue(1) || !reply.value("ok").isBool()
        || !reply.value("code").isString() || !validPreferences(reply) || !validFileManagerReply(reply)) return false;
    if (diagCommand(pending)) return applyDiag(reply);
    if (pending == "snapshot" && diagUploading && (reply.contains("diagUpload") || reply.contains("diagUploadError"))) {
        if (!finishDiagUpload(reply)) return false;
        emit changed();
    }
    applySignal(reply);
    if (signalCommand(pending)) return true;
    if (reply.contains("pairState")) {
        const auto state = reply["pairState"].toObject();
        if (!validPairState(state)) return false;
        const auto next = state.toVariantMap();
        if (pairInfo != next) {
            pairInfo = next;
            emit changed();
        }
    } else if (pairCommand(pending)) {
        if (reply["code"] != "bad-request") return false;
        pairInfo["phase"] = "failed";
        pairInfo["error"] = tr("请检查配对码、地址和端口格式。");
        emit changed();
        return true;
    }
    // A rejected JSONL request can carry the generic, empty bridge snapshot.
    // Report the input error to the dialog and retain the live session state.
    if (isFileManagerRequest(pending) && reply["code"] == "bad-request" && !reply["ok"].toBool()) return true;
    const auto text = reply.value("message");
    const bool ok = reply.value("ok").toBool();
    // Legacy update/preference replies can omit the entire resident snapshot.
    const bool conflict = reply["code"] == "resident-in-use" || reply["mode"] == "resident-in-use";
    const bool metadata = isUpdateRequest(pending) || isSharedPreference(pending);
    if (!conflict && metadata && !reply.contains("mode") && (isUpdateRequest(pending) || !valid)) {
        if (applyAppInfo(reply)) emit changed();
        return true;
    }
    for (const auto key : {"controllerAvailable", "hostObservable", "hostManageable"})
        if (reply.contains(key) && !reply[key].isBool()) return false;
    const QString nextMode = conflict ? QStringLiteral("resident-in-use")
        : reply["mode"].toString(QStringLiteral("resident"));
    if (!conflict && nextMode != "resident" && nextMode != "service-controller") return false;
    const bool legacyReady = ok || valid;
    const bool fresh = !conflict && reply["controllerAvailable"].toBool(legacyReady);
    const bool show = !conflict && reply["hostObservable"].toBool(fresh);
    const bool manage = !conflict && reply["hostManageable"].toBool(show);
    const bool capabilityChange = backendMode != nextMode || valid != fresh || observable != show || manageable != manage;
    backendMode = nextMode;
    observable = show;
    manageable = manage;
    valid = fresh;
    const auto manager = reply.value("fileManager");
    const bool replaceFileManager = !fresh || manager.isObject() || pending == "snapshot" || pending == "stop-viewer";
    const auto nextFileManager = fresh ? manager.toObject().toVariantMap() : QVariantMap{};
    const bool fileManagerChanged = replaceFileManager && fileManagerInfo != nextFileManager;
    if (replaceFileManager) fileManagerInfo = nextFileManager;
    if (!fresh) {
        transferInfo.clear();
        if (!viewerId.isEmpty() && !committing) { viewerId.clear(); stopId.clear(); emit viewerSessionEnded(); }
        if (!rows.isEmpty()) { rows.clear(); emit devicesChanged(); }
    }
    if (!show && !manage && !fresh) {
        const auto message = text.toString();
        const bool notify = capabilityChange || fileManagerChanged || statusText != message;
        hostText.clear();
        disconnectAllowed = false;
        policy = QStringLiteral("unavailable");
        statusText = message;
        if (applyAppInfo(reply) || notify) emit changed();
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
        for (auto key : {"clipboardSync", "fileTransfer", "canSendFiles", "canFileManager", "superScreenOnConnect"})
            if (item.contains(key) && !item.value(key).isBool()) return false;
        auto prefs = item.contains("mediaPrefs") ? item["mediaPrefs"].toObject() : media::defaults();
        if (!media::validDesktopPrefs(prefs) || !media::mergeVideoPrefs(prefs, item)) return false;
        next.append(QVariantMap{{"superScreenOnConnect",item.value("superScreenOnConnect").toBool()}, {"mediaPrefs", prefs.toVariantMap()}, {"clipboardSync", item.value("clipboardSync").toBool(true)},
            {"fileTransfer", item.value("fileTransfer").toBool(true)}, {"canSendFiles", item.value("canSendFiles").toBool(false)},
            {"canFileManager", item.value("canFileManager").toBool(false)}, {"deviceId", id},
            {"name", item.value("name").toString()}, {"phase", item.value("phase").toString()}});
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
    const auto descriptor = reply.value("viewerSession").toObject();
    const auto id = descriptor.value("sessionId").toString();
    // A peer preferences warning can accompany an already reserved viewer.
    const bool reserved = !id.isEmpty() && ids.contains(descriptor["deviceId"].toString())
        && descriptor["pipeName"].toString().startsWith(QStringLiteral("\\\\.\\pipe\\landremote-qt-viewer-"))
        && descriptor["token"].toString().size() == 64;
    if (pending == "stop-viewer") stopId.clear();
    const bool syncViewer = pending == "snapshot" || pending == "stop-viewer";
    const bool warningWithState = reply["code"] == "setting-failed" && (reserved || (syncViewer && descriptor.isEmpty()));
    // The shell owns the final viewer teardown. Do not start or synchronously
    // close a viewer while consuming the committed snapshot.
    if (!committing && fresh && (syncViewer || pending == "start") && (ok || warningWithState)) {
        if (id != viewerId) {
            if (!viewerId.isEmpty()) emit viewerSessionEnded();
            stopId.clear();
            viewerId = id;
            if (!id.isEmpty()) emit viewerSessionStarted(descriptor.toVariantMap());
        }
    }
    transferInfo = nextTransfer;
    muted = nextMuted; policy = nextPolicy; hostText = host; disconnectAllowed = can; statusText = message;
    if (next != rows) { rows = std::move(next); emit devicesChanged(); }
    if (applyAppInfo(reply) || notify) emit changed();
    return true;
}

void Bridge::fail(const QString &message)
{
    pairInfo.clear();
    if (failed || stopping) return;
    failed = true; valid = false;
    diagUploading = false;
    configSecret.clear();
    if (!viewerId.isEmpty()) { viewerId.clear(); emit viewerSessionEnded(); }
    const auto op = queued.isEmpty() ? pending : queued.value("op").toString();
    const bool closeWaiting = !deferredClose.isEmpty() && op != "set-close-mode";
    deadline.stop(); probePoll.stop(); poll.stop(); pending.clear(); queued = {}; deferredClose = {}; buffer.clear();
    transferInfo.clear(); fileManagerInfo.clear(); fileManagerQueue.clear(); hostText.clear(); statusText = message;
    if (!rows.isEmpty()) { rows.clear(); emit devicesChanged(); }
    emit changed();
    if (isPreference(op)) emit preferenceFinished(op, false);
    if (closeWaiting) emit preferenceFinished("set-close-mode", false);
    child.closeReadChannel(QProcess::StandardOutput);
    child.closeWriteChannel();
    if (child.state() != QProcess::NotRunning && !reap.isActive()) reap.start();
}

void Bridge::ended()
{
    // The last reply (in particular resident-in-use) may arrive along with EOF.
    if (!failed && !stopping && child.bytesAvailable()) readReply();
    reap.stop();
    if (stopping) finishShutdown();
    else if (!failed) fail(tr("本地服务已退出。请重新打开工作台。"));
}

void Bridge::shutdown()
{
    if (stopping) return;
    stopping = true; probePoll.stop(); poll.stop(); deadline.stop();
    configSecret.clear();
    if (deferredClose.isEmpty() && queued.value("op") == "set-close-mode") deferredClose = queued;
    const bool wasIdle = pending.isEmpty();
    pending.clear();
    queued = {};
    fileManagerInfo.clear();
    fileManagerQueue.clear();
    emit changed();
    if (child.state() == QProcess::NotRunning) { finishShutdown(); return; }
    // Flush a first-close choice behind any in-flight request before EOF. No
    // device actions are replayed, and no further replies are consumed as state.
    if (!failed && child.state() == QProcess::Running) {
        if (!deferredClose.isEmpty()) child.write(QJsonDocument(deferredClose).toJson(QJsonDocument::Compact) + '\n');
        else if (wasIdle) child.write(QJsonDocument(request("quit")).toJson(QJsonDocument::Compact) + '\n');
    }
    child.closeWriteChannel();
    if (!reap.isActive() && !forced) reap.start();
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
    shutdown();
    if (child.state() == QProcess::NotRunning) return !forced;
    // A previous failure or asynchronous shutdown may have used part of the grace period.
    const int remaining = std::max(0, std::min(timeoutMs, reap.remainingTime()));
    if (!child.waitForFinished(remaining)) {
        // WM_ENDSESSION can exit the event loop before the asynchronous reap timer fires.
        if (child.state() != QProcess::NotRunning) {
            forceStop();
            child.waitForFinished(2000);
        }
        return false;
    }
    return !forced && child.exitStatus() == QProcess::NormalExit && child.exitCode() == 0;
}

void Bridge::finishShutdown()
{
    if (!completed) { completed = true; emit shutdownComplete(); }
}
