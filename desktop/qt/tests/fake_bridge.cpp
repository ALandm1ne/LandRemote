// Test-only peer. Refuse to run without a fixture marker in the explicit state directory.
#include <QCoreApplication>
#include <QDateTime>
#include <QRegularExpression>
#include <QDir>
#include <QFile>
#include <QJsonArray>
#include <QJsonDocument>
#include <QJsonObject>
#include <QMap>
#include <QThread>
#include <QUuid>
#include <iostream>

static QJsonObject idleUpdate(const QString &repo, bool hasToken, const QString &version)
{
    return {{"state", "idle"}, {"repo", repo}, {"hasToken", hasToken}, {"currentVersion", version},
            {"source", "github"}, {"mirrorUrl", ""}, {"defaultMirrorUrl", ""},
            {"latestVersion", ""}, {"releaseName", ""}, {"releaseNotes", ""}, {"releaseUrl", ""},
            {"assetName", ""}, {"assetSize", 0}, {"downloadedBytes", 0}, {"progress", 0},
            {"downloadMode", ""}, {"activeWorkers", 0}, {"bytesPerSecond", 0}, {"handoffCommitted", false},
            {"message", ""}, {"checkedAt", ""}};
}

static void setRelease(QJsonObject &update, bool ready)
{
    update["state"] = ready ? "ready" : "available";
    update["message"] = ready ? "下载完成" : "发现新版本";
    update["latestVersion"] = "1.3.0";
    update["releaseName"] = "LandRemote 1.3";
    update["releaseNotes"] = "改进远程画面与文件传输。\n\n合成测试内容 <b>纯文本</b>";
    update["releaseUrl"] = update["source"] == "mirror" ? "" : "https://example.invalid/release";
    update["assetName"] = "LandRemote-1.3.0-Setup.exe";
    update["assetSize"] = 67108864;
    update["downloadedBytes"] = ready ? 67108864 : 0;
    update["progress"] = ready ? 100 : 0;
    update["downloadMode"] = "";
    update["activeWorkers"] = 0;
    update["bytesPerSecond"] = 0;
}

// The fixture name selects protocol support. Keep the pre-negotiation reply
// wire-compatible with the old peer so a V4-only request cannot slip through.
struct UpdateProtocol {
    bool v4;
    bool negotiated = false;
    bool autoCheck = true, autoDownload = true;
    int revision = 1;
    const QString releaseId = QString(64, 'a');
    QString downloadId, permit;
    static QString id() { return QUuid::createUuid().toString(QUuid::Id128); }
    QString configRevision() const { return QString::number(revision, 16).rightJustified(64, '0'); }

    bool validate(const QJsonObject &req, bool first, const QByteArray &scenario)
    {
        const auto op = req["op"].toString();
        if (first && op != "snapshot") return false;
        if (op == "snapshot") {
            if (first || !v4) return req.size() == 2;
            const bool resume = req.contains("updateResume");
            if (req.size() != 3 + resume || req["updateSchema"] != QJsonValue(4)
                || (resume && (!negotiated || req["updateResume"] != QJsonValue(true)))) return false;
            negotiated = true;
            return true;
        }
        if (op == "check-update") return req.size() == 2;
        if (negotiated) {
            const auto key = req["requestId"].toString();
            if (key.size() != 32 || key.contains(QRegularExpression("[^0-9a-f]"))) return false;
        }
        if (op == "set-update-config" || op == "set-update-automation") {
            if (negotiated && req["configRevision"].toString().size() != 64) return false;
            if (op == "set-update-automation") {
                const bool check = req.contains("autoCheck"), download = req.contains("autoDownload");
                return negotiated && (check || download) && req.size() == 4 + check + download
                    && (!check || req["autoCheck"].isBool()) && (!download || req["autoDownload"].isBool());
            }
            const bool source = req.contains("source"), mirror = req.contains("mirrorUrl"), repo = req.contains("repo");
            return req.size() == (negotiated ? 6 : 4) + repo + source + mirror
                && ((!repo && negotiated) || req["repo"].isString())
                && req["token"].isString() && req["clearToken"].isBool() && (!mirror || req["mirrorUrl"].isString())
                && (!source || req["source"] == "mirror" || req["source"] == "github"
                    || (negotiated && req["source"] == "auto"));
        }
        if (op == "probe-update-sources") return negotiated && req.size() == 4 && req["manual"].isBool();
        if (op == "cancel-update") return negotiated
            ? req.size() == 4 && !downloadId.isEmpty() && req["downloadId"] == downloadId : req.size() == 2;
        if (negotiated && scenario == "unsigned" && op == "download-update")
            return req.size() == 4 && req["releaseId"] == "";
        if (negotiated && req["releaseId"] != releaseId) return false;
        if (op == "apply-update") {
            const auto pid = req["clientPid"].toInteger();
            if (!req["allowDisconnect"].isBool() || pid <= 0 || pid > UINT32_MAX) return false;
            if (!negotiated) return req.size() == 4;
            if (req.size() != 7 || permit.isEmpty() || req["preflightId"] != permit) return false;
            permit.clear();
            return true;
        }
        return (op == "download-update" || op == "prepare-update") && req.size() == (negotiated ? 4 : 2);
    }

    void publish(const QJsonObject &req, QJsonObject &reply, const QByteArray &scenario)
    {
        if (!v4) return;
        const auto op = req["op"].toString();
        auto info = reply["update"].toObject();
        const auto state = info["state"].toString();
        const bool release = !info["assetName"].toString().isEmpty();
        const bool ok = reply["ok"].toBool();
        const auto previousRevision = configRevision();
        if (op == "set-update-automation" && ok) {
            autoCheck = req["autoCheck"].toBool(autoCheck);
            autoDownload = req["autoDownload"].toBool(autoDownload);
        }
        if ((op == "set-update-automation" || op == "set-update-config") && ok) ++revision;
        if (state == "downloading" && downloadId.isEmpty()) downloadId = id();
        if (!release || state == "available") downloadId.clear();
        const auto origin = scenario == "automatic" ? "automatic"
            : scenario == "update-recovery" ? "recovery" : release ? "manual" : "";
        if (scenario == "changed-download" && state == "ready") downloadId = QString(32, 'b');
        if (scenario == "toolbar" && release) {
            info["latestVersion"] = "v1.3.0";
            info["releaseUrl"] = "https://github.com/test/desktop/releases/tag/v1.3.0?other";
        }
        if (release && scenario != "release-missing") info["releaseRepo"] = info["repo"];
        if (scenario == "release-auto" && release) {
            info["releaseRepo"] = "official/desktop";
            info["releaseUrl"] = "https://github.com/official/desktop/releases/tag/1.3.0";
        }
        if (scenario == "release-missing" && release)
            info["releaseUrl"] = "https://github.com/test/desktop/releases/tag/1.3.0";
        const auto probe = [](int latency, const char *quality) {
            return QJsonObject{{"state","ok"},{"latencyMs",latency},{"quality",quality},{"checkedAt","2026-12-18T12:00:00Z"}};
        };
        const bool effective = negotiated && autoCheck && scenario != "unsigned";
        const bool identified = release && (scenario != "unsigned" || state == "ready");
        const bool recoveryFailed = scenario == "recovery-reboot";
        const QJsonObject fields{
            {"updateSchema",4},{"updateNegotiated",negotiated},{"automationSupported",negotiated},
            {"boundInstallSupported",true},{"sourceProbeSupported",true},{"cacheSupported",true},
            {"configValid",true},{"configRevision",configRevision()},{"autoCheck",autoCheck},{"autoDownload",autoDownload},
            {"autoCheckEffective",effective},{"autoDownloadEffective",effective && autoDownload},
            {"automationPending",false},{"automationPersisted",true},
            {"resolvedSource",info["source"] == "auto" ? "mirror" : info["source"].toString()},
            {"downloadSource",downloadId.isEmpty() ? "" : "github"},{"operationOrigin",origin},
            {"releaseId",identified ? releaseId : QString{}},{"downloadId",downloadId},
            {"signatureVerified",release && scenario != "unsigned"},
            {"securityCritical",release && (scenario == "toolbar" || scenario == "unsigned")},
            {"downloadDeferred",scenario == "toolbar" && state == "available"},
            {"checkingInBackground",scenario.endsWith("background")},{"revalidating",false},
            {"mirrorProbe",probe(186,"fast")},{"githubProbe",probe(520,"normal")},
            {"summary",release ? "摘要 <b>纯文本</b>" : ""},{"notes",info["releaseNotes"]},
            {"installOutcome",recoveryFailed ? "recovery_failed" : state == "outcome_unknown" ? "unknown" : ""},
            {"installNotice",recoveryFailed ? "主机服务恢复失败。请重启 Windows 以完成更新。" : state == "outcome_unknown" ? "安装状态未知" : ""}
        };
        for (auto it = fields.begin(); it != fields.end(); ++it) info[it.key()] = it.value();
        if (!negotiated) info["source"] = info["resolvedSource"];
        reply["update"] = info;
        if (!req.contains("requestId")) return;
        const bool accepted = op == "download-update" || op == "probe-update-sources" || op == "apply-update";
        const bool saved = ok && (op == "set-update-automation" || op == "set-update-config");
        const bool applied = saved || (ok && op == "cancel-update") ||
            (ok && op == "prepare-update" && !reply["updatePreflight"].toObject()["blocked"].toBool());
        QJsonObject receipt{{"requestId",req["requestId"]},{"operation",op},
            {"status",!ok ? "rejected" : accepted ? "accepted" : "applied"},
            {"applied",applied},{"persisted",saved},{"reason",ok ? "" : "测试拒绝"}};
        if (saved && op == "set-update-automation") {
            receipt["previousConfigRevision"] = previousRevision;
            receipt["configRevision"] = configRevision();
        }
        if (!req["releaseId"].toString().isEmpty()) receipt["releaseId"] = req["releaseId"];
        if (op == "download-update" && ok) receipt["downloadId"] = downloadId;
        if (op == "cancel-update") receipt["downloadId"] = req["downloadId"];
        if (op == "apply-update") receipt["preflightId"] = req["preflightId"];
        if (op == "prepare-update") {
            auto preflight = reply["updatePreflight"].toObject();
            preflight["requestId"] = req["requestId"];
            preflight["releaseId"] = releaseId;
            if (preflight["blocked"].toBool()) {
                receipt["status"] = "rejected";
                receipt["reason"] = preflight["blockReason"];
            } else {
                permit = id();
                receipt["preflightId"] = permit;
                if (scenario != "update-unbound") preflight["preflightId"] = permit;
                preflight["expiresAt"] = QDateTime::currentDateTimeUtc().addSecs(60).toString(Qt::ISODateWithMs);
            }
            reply["updatePreflight"] = preflight;
        }
        reply["updateReceipt"] = receipt;
    }
};

// Deterministic progress advances on the GUI's next poll. Never run a real updater.
static void handleUpdate(const QJsonObject &req, QJsonObject &update, QJsonObject &reply,
                         const QByteArray &scenario, bool outbound, int &attempts)
{
    const auto op = req["op"].toString();
    const bool inbound = reply["canDisconnect"].toBool();
    const bool blocked = scenario == "resident";
    if (op == "set-update-config") {
        if (req["repo"] == "test/error") {
            reply["ok"] = false;
            reply["code"] = "update_launching"; // A failed reply must never close the GUI.
            reply["action"] = "update_launching";
            update["state"] = "error";
            update["message"] = "无法保存更新源";
        } else {
            const bool keep = update["hasToken"].toBool() || !req["token"].toString().isEmpty();
            const auto source = req["source"].toString(update["source"].toString());
            const auto defaultMirror = update["defaultMirrorUrl"].toString();
            const auto mirrorUrl = req["mirrorUrl"].toString(update["mirrorUrl"].toString());
            const auto repo = req["repo"].toString(update["repo"].toString());
            update = idleUpdate(repo, keep && !req["clearToken"].toBool(), update["currentVersion"].toString());
            update["source"] = source;
            update["defaultMirrorUrl"] = defaultMirror;
            update["mirrorUrl"] = mirrorUrl.isEmpty() ? defaultMirror : mirrorUrl;
            update["message"] = "更新源已保存";
        }
    } else if (op == "check-update") {
        update["state"] = "checking";
        update["message"] = "正在检查";
    } else if (op == "snapshot" && update["state"] == "checking") {
        update["checkedAt"] = "2026-12-18T12:00:00Z";
        if (update["repo"] == "test/current") {
            update["state"] = "up_to_date";
            update["latestVersion"] = update["currentVersion"];
            update["message"] = "已是最新版本";
        } else setRelease(update, false);
    } else if (op == "download-update" && scenario == "rejected") {
        reply["ok"] = false;
        reply["code"] = "update_failed";
    } else if (op == "download-update" && update["state"] == "available") {
        update["state"] = "downloading";
        update["message"] = "正在下载";
        update["downloadedBytes"] = 33554432;
        update["progress"] = 50;
        const bool single = scenario == "empty";
        update["downloadMode"] = single ? "single" : "parallel";
        update["activeWorkers"] = single ? 1 : 4;
        update["bytesPerSecond"] = single ? 820 * 1024 : 13002342;
    } else if (op == "cancel-update" && update["state"] == "downloading") {
        setRelease(update, false);
        update["message"] = "已取消下载";
    } else if (op == "snapshot" && update["state"] == "downloading") {
        if (update["progress"].toInt() < 99) {
            update["downloadedBytes"] = update["assetSize"];
            update["progress"] = 99;
            update["activeWorkers"] = 0;
            update["bytesPerSecond"] = 0;
        } else setRelease(update, true);
    } else if (op == "prepare-update" && update["state"] == "ready") {
        QJsonObject preflight{
            {"needsConfirmation", inbound || outbound}, {"inboundActive", inbound}, {"outboundActive", outbound},
            {"superScreenActive", outbound}, {"canDisconnectInbound", inbound && !blocked},
            {"canStopOutbound", outbound}, {"serviceManaged", reply["serviceRunning"].toBool()},
            {"blocked", blocked}, {"blockReason", blocked ? "其他用户的远程会话正在使用本机，请稍后重试。" : ""},
            {"sessionSummary", outbound ? "正在控制远程设备" : inbound ? "本机屏幕正在共享" : ""},
            {"token", "preflight-secret"} // Must not escape the bridge allowlist.
        };
        if (scenario == "update-invalid") preflight["needsConfirmation"] = "false";
        reply["updatePreflight"] = preflight;
    } else if (op == "apply-update" && update["state"] == "ready") {
        if (blocked || ((inbound || outbound) && !req["allowDisconnect"].toBool())) {
            reply["ok"] = false;
            reply["code"] = "session-active";
            update["message"] = "无法断开远程会话";
        } else if (scenario == "update-legacy") {
            update["state"] = "applying";
            reply["action"] = "update_launching";
        } else if (scenario == "update-committed") {
            update["state"] = "launching";
            reply["handoffCommitted"] = true;
        } else {
            ++attempts;
            update["state"] = "authorizing";
            update["message"] = "正在请求管理员授权";
        }
    } else if (op == "snapshot" && update["state"] == "authorizing") {
        if (scenario == "update-retry" && attempts == 1) {
            update["state"] = "ready";
            update["message"] = "已取消管理员授权";
        } else {
            update["state"] = "draining";
            update["message"] = "正在断开连接";
        }
    } else if (op == "snapshot" && update["state"] == "draining") {
        if (scenario == "update-retry" && attempts == 2) {
            update["state"] = "ready";
            update["message"] = "无法断开远程会话";
        } else {
            update["state"] = "launching";
            update["message"] = "正在启动安装程序";
            reply["code"] = "update_launching"; // A status code alone does not commit the handoff.
        }
    } else if (op == "snapshot" && update["state"] == "launching") {
        update["handoffCommitted"] = true;
    }
    reply["appVersion"] = update["currentVersion"];
    reply["appCommit"] = "abc1234";
    reply["update"] = update;
    if (op == "set-update-config") {
        auto unexpected = update;
        unexpected["token"] = req["token"];
        unexpected["pat"] = req["token"];
        if (!reply["ok"].toBool()) unexpected["message"] = "rejected " + req["token"].toString();
        reply["update"] = unexpected;
    }
}

class FileManagerFixture {
public:
    static constexpr qint64 uploadId = 9007199254740993LL;
    static constexpr qint64 downloadId = 9007199254740994LL;

    void reply(const QJsonObject &request, bool available, QJsonObject &response)
    {
        const auto op = request["op"].toString();
        const auto device = request["deviceId"].toString();
        if (op == "snapshot") {
            if (uploadState == "running") {
                uploadBytes = qMin(uploadBytes + 128 * 1024, resumed ? total : total / 2);
                if (uploadBytes == total) uploadState = "complete";
            }
            if (!pending.isEmpty()) {
                const auto result = pending.takeFirst();
                response["fileManagerResult"] = result.first;
                if (!result.second.isEmpty()) response["fileManagerDir"] = result.second;
            }
        } else if (op == "file-manager-list-local") {
            finishLater(response, op, {});
            const auto path = request["path"].toString();
            const bool computer = path == "computer";
            QJsonArray entries = computer ? drives() : QJsonArray{entry("local.txt", false)};
            if (!computer && downloadState == "complete") entries.append(entry("remote.txt", false));
            pending.last().second = {{"side", "local"}, {"path", path.isEmpty() ? "C:/QA" : path},
                {"parent", computer ? "computer" : "C:/"}, {"entries", entries}, {"truncated", false},
                {"quickRoots", roots("C:/QA")}};
        } else if (op.startsWith("file-manager-")) {
            if (!available || device != "synthetic-id") {
                response["ok"] = false;
                response["code"] = "file-manager-unavailable";
                response["message"] = "文件管理不可用";
            } else if (op == "file-manager-list-remote") {
                finishLater(response, op, device);
                const auto path = request["path"].toString();
                QJsonArray entries;
                if (path == "computer") {
                    entries = drives();
                } else if (path == "D:") {
                    entries.append(entry("Projects", true));
                } else if (path.isEmpty()) {
                    entries = {entry("Documents", true), entry("remote.txt", false)};
                    if (uploadState == "complete") entries.append(entry("local.txt", false));
                    if (!createdFolder.isEmpty()) entries.append(entry(createdFolder, true));
                } else if (path == "Documents") {
                    entries.append(entry("notes.txt", false));
                }
                pending.last().second = {{"side", "remote"}, {"path", path}, {"entries", entries},
                    {"parent", path == "D:" ? "computer" : ""}, {"quickRoots", roots("")},
                    {"truncated", false}, {"deviceId", device}};
            } else if (op == "file-manager-mkdir" || op == "file-manager-rename" || op == "file-manager-delete") {
                finishLater(response, op, device);
                if (op == "file-manager-mkdir") createdFolder = request["path"].toString();
                else if (op == "file-manager-rename") createdFolder = request["destination"].toString();
                else createdFolder.clear();
            } else if (op == "file-manager-upload") {
                uploadState = "running";
                uploadBytes = 0;
                resumed = false;
            } else if (op == "file-manager-download") {
                // First attempt prepares, retry progresses, a subsequent download
                // fails with a resumable prefix alongside the completed upload.
                downloadBytes = downloadState.isEmpty() ? 0 : 128 * 1024;
                downloadState = downloadState == "complete" ? "failed" : "running";
            } else if (op == "file-manager-task-action") {
                const auto action = request["action"].toString();
                const auto id = request["transferId"].toInteger();
                if (id == uploadId && action == "pause") uploadState = "paused";
                else if (id == uploadId && action == "resume") {
                    resumed = true;
                    uploadState = "running";
                } else if (id == downloadId && action == "pause") {
                    downloadState = "paused";
                } else if (id == downloadId && action == "resume") {
                    downloadBytes = total;
                    downloadState = "complete";
                } else if (id == downloadId && action == "cancel") {
                    downloadState = "cancelled";
                } else {
                    response["ok"] = false;
                    response["code"] = "invalid-request";
                    response["message"] = "无效的任务操作";
                }
            } else if (op == "file-manager-clear-tasks") {
                if (uploadState == "complete") uploadState.clear();
                if (downloadState == "cancelled" || downloadState == "complete") downloadState.clear();
            }
        }
        QJsonArray tasks;
        if (!uploadState.isEmpty())
            tasks.append(task(uploadId, "upload", "local.txt", uploadState, uploadBytes));
        if (!downloadState.isEmpty())
            tasks.append(task(downloadId, "download", "remote.txt", downloadState, downloadBytes));
        response["fileManager"] = QJsonObject{{"available", available}, {"deviceId", "synthetic-id"}, {"tasks", tasks}};
    }

private:
    static constexpr int total = 512 * 1024;
    int uploadBytes = 0, downloadBytes = 0;
    bool resumed = false;
    QString uploadState, downloadState, createdFolder;
    QList<QPair<QJsonObject, QJsonObject>> pending;

    static QJsonArray drives() { return {entry("C:", true), entry("D:", true)}; }
    static QJsonArray roots(const QString &home) {
        const auto prefix = home.isEmpty() ? QString{} : home + "/";
        return {QJsonObject{{"name", "此电脑"}, {"path", "computer"}},
                QJsonObject{{"name", "用户目录"}, {"path", home}},
                QJsonObject{{"name", "桌面"}, {"path", prefix + "Desktop"}},
                QJsonObject{{"name", "下载"}, {"path", prefix + "Downloads"}},
                QJsonObject{{"name", "文档"}, {"path", prefix + "Documents"}}};
    }
    static QJsonObject entry(const QString &name, bool directory)
    {
        return {{"name", name}, {"isDir", directory}, {"size", directory ? 0 : total},
                {"modTime", "2026-12-21T00:00:00Z"}, {"readOnly", false}};
    }

    static QJsonObject task(qint64 id, const QString &direction, const QString &name, const QString &state, int bytes)
    {
        return {{"id", QString::number(id)}, {"direction", direction}, {"fileName", name}, {"state", state},
                {"bytesTotal", total}, {"bytesTransferred", bytes}, {"bytesPerSecond", state == "running" ? 256 * 1024 : 0},
                {"error", state == "failed" ? "连接已中断。请检查网络后继续传输。" : ""}};
    }

    void finishLater(QJsonObject &response, const QString &op, const QString &device)
    {
        response["code"] = "file-manager-pending";
        QJsonObject result{{"op", op}, {"ok", true}};
        if (!device.isEmpty()) result["deviceId"] = device;
        pending.append({result, {}});
    }
};

static int hostAudioControl()
{
    const auto path = qEnvironmentVariable("SYNTHETIC_AUDIO_FIXTURE");
    const QDir dir(path);
    QFile config(dir.filePath("synthetic.fixture"));
    if (path.isEmpty() || !dir.isAbsolute() || !config.open(QIODevice::ReadOnly)) return 2;
    const auto scenario = config.readAll();
    std::string line;
    if (!std::getline(std::cin, line) || line.size() > 1024) return 5;
    const auto req = QJsonDocument::fromJson(QByteArray::fromStdString(line)).object();
    const auto id = req["requestID"].toString(), intent = req["intent"].toString();
    const auto worker = QString(32, 'a');
    const bool query = intent == "query", off = intent == "off", process = intent == "process";
    const bool apply = !query && !off;
    const auto op = query ? "host-audio-status" : off ? "host-audio-stop" : "host-audio-apply";
    if (req["v"] != 1 || req.size() != 6 + apply || req["op"] != op
        || !QRegularExpression("^[0-9a-f]{32}\\z").match(id).hasMatch()
        || req["crossDeviceConsentVersion"] != QJsonValue(process ? 1 : 0)
        || (apply && (req["workerInstance"] != worker || (!process && intent != "endpoint")))
        || req["expectedGeneration"] != (apply ? "9007199254740993" : "0")) return 7;
    QFile log(dir.filePath("synthetic.audio.trace"));
    if (!log.open(QIODevice::WriteOnly | QIODevice::Append)) return 4;
    log.write(QByteArray::fromStdString(line) + '\n');
    log.close();
    if (scenario == "audio-legacy") return 2;
    if (scenario == "audio-standalone") {
        const QJsonObject audio{{"capable",false},{"canElevate",false},{"workerInstance",""},
            {"processAvailable",false},{"reason","未托管，需在本机为本次运行确认共享"},
            {"saved",false},{"applied",false},{"revoked",false},{"generation","0"},
            {"configured","off"},{"active","none"},{"state","unconfirmed"}};
        const QJsonObject reply{{"v",1},{"ok",false},{"code","access-denied"},{"requestID",id},{"hostAudio",audio}};
        std::cout << QJsonDocument(reply).toJson(QJsonDocument::Compact).constData() << std::endl;
        return 0;
    }
    QFile stopped(dir.filePath("audio.stopped"));
    if (off && !stopped.open(QIODevice::WriteOnly)) return 4;
    if (off && scenario == "audio-only") QThread::msleep(90);
    if (process) {
        // Hold the enable reply until a completely independent stop has run.
        for (int i = 0; i < 200 && !stopped.exists(); ++i) QThread::msleep(10);
        QThread::msleep(250);
    }
    const bool pending = off && scenario == "audio-pending";
    const bool revoked = !pending && !apply && (stopped.exists() || scenario == "workbench" || scenario == "audio-only");
    const bool saved = !pending && scenario != "audio-store-failed";
    const auto mode = revoked ? "off" : process ? "process" : "endpoint";
    const QJsonObject audio{{"capable",true},{"canElevate",!pending},{"workerInstance",worker},
        {"processAvailable",scenario == "audio-control"},{"reason",revoked && !saved ? "已阻断，保存未确认" : ""},
        {"saved",saved},{"applied",!pending},{"revoked",revoked},
        {"generation",revoked && stopped.exists() ? "9007199254740995" : apply ? "9007199254740994" : "9007199254740993"},
        {"configured",mode},{"active",revoked ? "none" : mode},
        {"state",pending ? "closing" : !revoked ? "active" : saved ? "off" : "blocked"}};
    const QJsonObject reply{{"v",1},{"ok",saved},{"code",pending ? "pending" : saved ? "ok" : "storage-failed"},
        {"requestID",id},{"hostAudio",audio}};
    std::cout << QJsonDocument(reply).toJson(QJsonDocument::Compact).constData() << std::endl;
    return 0;
}

// Each test supplies a unique pipe prefix. The two servers live in shell_test
// so it can drive independent SessionState frames while JSONL is in flight.
struct MultiViewerFixture {
    QMap<QString, QJsonObject> sessions;
    QString focused;

    bool reply(const QByteArray &scenario, const QJsonObject &req, QJsonObject &out)
    {
        const QStringList peers{QString(64, '1'), QString(64, '2')};
        const auto name = [&](const QString &peer) { return peer == peers.first() ? "办公室电脑" : "客厅电脑"; };
        const auto op = req["op"].toString();
        const auto id = req["deviceId"].toString();
        if (op == "start") {
            if (!peers.contains(id) || sessions.contains(id)) return false;
            sessions[id] = {{"deviceId", id}, {"deviceName", name(id)}, {"state", "connected"},
                {"readOnly", req["readOnly"].toBool()}, {"sessionId", QUuid::createUuid().toString(QUuid::Id128)},
                {"pipeName", QStringLiteral("\\\\.\\pipe\\landremote-qt-viewer-") + QString::fromLatin1(scenario) + "-" + id},
                {"token", QString(64, id == peers.first() ? 'a' : 'b')}};
        } else if (op == "stop-viewer" || op == "set-focused-viewer" || op == "reveal") {
            if (!id.isEmpty() && (!sessions.contains(id) || req["sessionId"] != sessions.value(id)["sessionId"]))
                return false;
            if (op == "set-focused-viewer") focused = id;
            if (op == "stop-viewer") {
                if (id.isEmpty()) sessions.clear();
                else sessions.remove(id);
                if (!sessions.contains(focused)) focused.clear();
            }
        }
        QJsonArray devices, viewers;
        for (const auto &peer : peers) {
            devices.append(QJsonObject{{"deviceId", peer}, {"name", name(peer)},
                {"phase", sessions.contains(peer) ? "connected" : "ready"}});
            if (!sessions.contains(peer)) continue;
            auto descriptor = sessions.value(peer);
            descriptor["focused"] = peer == focused;
            descriptor["audioActive"] = peer == focused && !out["audioMuted"].toBool();
            viewers.append(descriptor);
            if (peer == (op == "start" ? id : focused)) out["viewerSession"] = descriptor;
        }
        out["devices"] = devices;
        // A preference ACK has no membership information. An empty full
        // snapshot, in contrast, explicitly ends the last viewer.
        if (op == "set-audio-mute") {
            out.remove("viewerSession");
        } else {
            out["viewerSessions"] = viewers;
            if (!viewers.isEmpty() && !out.contains("viewerSession")) out["viewerSession"] = viewers.first();
        }
        return true;
    }
};

struct AssistFixture {
    QJsonObject state{
        {"available",true},{"reason",""},{"allowIncoming",true},{"deviceId","123456789"},
        {"formattedDeviceId","123 456 789"},{"code","QWER2345"},{"refreshPolicy","after_session"},
        {"hostPhase","ready"},{"hostError",""},{"inboundActive",false},{"inboundControlPolicy","allowed"},
        {"inboundCanRevoke",false},{"inboundCanDisconnect",false},{"outboundPhase","idle"},
        {"outboundTargetId",""},{"outboundError",""},{"recentIds",QJsonArray{"677949564","012345678"}},
        {"unexpected",QJsonObject{{"private","must not reach QML"}}}
    };
    QJsonObject viewer;

    void reply(const QByteArray &scenario, const QJsonObject &req, QJsonObject &result)
    {
        const auto op = req["op"].toString();
        // Negative cases patch one field of a known-good reply after initial synchronization.
        const auto patch = [&](QJsonObject &obj) {
            const auto fields = QJsonDocument::fromJson(scenario.sliced(scenario.indexOf('{'))).object();
            for (auto it = fields.begin(); it != fields.end(); ++it) obj[it.key()] = it.value();
        };
        if (op == "refresh") {
            if (scenario == "assist-omitted") return;
            if (scenario == "assist-offline") result["controllerAvailable"] = false;
            if (scenario.startsWith("assist-state{")) patch(state);
        } else if (op == "assist-set-enabled") {
            state["allowIncoming"] = req["enabled"];
            state["hostPhase"] = req["enabled"].toBool() ? "ready" : "disabled";
            state["code"] = req["enabled"].toBool() ? "QWER2345" : "";
        } else if (op == "assist-refresh-code") {
            state["code"] = "ABCD6789";
        } else if (op == "assist-set-refresh-policy") {
            state["refreshPolicy"] = req["policy"];
        } else if (op == "assist-remove-recent") {
            auto recent = state["recentIds"].toArray();
            for (int i = recent.size()-1; i >= 0; --i)
                if (recent.at(i) == req["targetId"]) recent.removeAt(i);
            state["recentIds"] = recent;
        } else if (op == "assist-clear-recent") {
            state["recentIds"] = QJsonArray{};
        } else if (op == "assist-set-inbound-control") {
            state["inboundControlPolicy"] = req["mode"];
            state["inboundCanRevoke"] = false;
        } else if (op == "assist-disconnect-inbound") {
            state["inboundActive"] = state["inboundCanRevoke"] = state["inboundCanDisconnect"] = false;
            state["hostPhase"] = "ready";
        } else if (op == "assist-connect") {
            state["outboundTargetId"] = req["targetId"];
            state["outboundPhase"] = "connected";
            if (scenario.startsWith("assist-viewer{")) {
                viewer = {{"sessionId","assist-session"},{"deviceId","assist:" + req["targetId"].toString()},
                    {"deviceName","QA"},{"state","connecting"},{"readOnly",req["readOnly"]},{"token",QString(64,'a')},
                    {"pipeName",QStringLiteral("\\\\.\\pipe\\landremote-qt-viewer-")+QString::number(QCoreApplication::applicationPid())},
                    {"ephemeral",true},{"hostUpdateControls",false},{"clipboardControls",false}};
                patch(viewer);
            }
        } else if (op == "assist-disconnect-outbound") {
            viewer = {};
            state["outboundPhase"] = "idle";
            state["outboundTargetId"] = "";
        }
        if (!viewer.isEmpty()) result["viewerSession"] = viewer;
        result["assist"] = state;
    }
};

int main(int argc, char **argv)
{
    QCoreApplication app(argc, argv);
    const auto args = app.arguments();
    if (args.size() == 2 && args[1] == "host-audio-control") return hostAudioControl();
    if (args.size() != 4 || args[1] != "desktop-bridge" || args[2] != "--state-dir") return 2;
    QDir dir(args[3]);
    QFile config(dir.filePath("synthetic.fixture"));
    if (!config.open(QIODevice::ReadOnly)) return 3;
    auto scenario = config.readAll();
    if (scenario == "audio-only") return 3; // no ordinary desktop-bridge capability
    UpdateProtocol protocol{scenario.startsWith("v4-")};
    if (protocol.v4) scenario.remove(0, 3);
    QFile log(dir.filePath("synthetic.trace"));
    if (!log.open(QIODevice::WriteOnly | QIODevice::Append)) return 4;
    auto record = [&](QByteArray line) { log.write(line + '\n'); log.flush(); };
    record("opened");
    const auto hostWindow = qgetenv("LANDREMOTE_HOST_WINDOW");
    if (!hostWindow.isEmpty()) record("host-window:" + hostWindow);
    std::cerr << "PRIVATE-STDERR" << std::endl;
    const bool b2 = scenario.startsWith("b2-");
    // Only a new child observes a mode change. The test's state directory is private.
    QFile serviceState(dir.filePath("synthetic.service"));
    const auto state = serviceState.open(QIODevice::ReadOnly) ? serviceState.readAll() : QByteArray{};
    serviceState.close();
    const bool service = state.isEmpty()
        ? b2 || scenario == "service-controller" || scenario == "restart" || scenario == "unconfigured"
        : state == "running";
    bool approvalPending = false;
    int maintenanceSnapshots = 0;
    const bool managedMirror = scenario == "managed-mirror";
    const bool resident = scenario == "resident" || scenario == "managed" || managedMirror || scenario == "resident-denied-clipboard";
    bool rejectClipboard = scenario.endsWith("denied-clipboard");
    bool hostClipboardAllowed = !rejectClipboard;
    const bool workbench = scenario == "workbench" || scenario == "dark" || scenario.startsWith("matrix");
    const bool showcase = workbench || scenario == "managed" || managedMirror;
    QString phase = scenario == "b2-viewer" ? "unknown" : "ready", mode = "hide", policy = "allowed";
    QJsonObject shortcuts;
    QString theme = scenario == "dark" ? "dark" : "light";
    bool configured = scenario == "empty" || scenario == "denied-start";
    bool superScreenOnConnect = false;
    bool muted = false, clipboard = true, files = true, transfer = false;
    QString outputId;
    int volume = scenario == "media" ? 37 : 100;
    bool experimental = false;
    bool hud = scenario != "media";
    QJsonObject formatPrefs{{"hdr",false}};
    QJsonObject media{{"bitrateMbps",14},{"fpsCap",30},{"encoderMode","software"},
                      {"audioBitrateKbps",96},{"audioJitterMode","low"}};
    int count = 0, attempts = 0;
    auto update = idleUpdate("test/desktop", false, showcase ? "0.1.1" : "1.2.3");
    if (scenario == "automation") update["source"] = "auto";
    if (scenario == "stale-draft") update["source"] = "mirror";
    if (scenario == "unknown") update["state"] = "outcome_unknown";
    if (managedMirror) {
        update["hasToken"] = true;
        update["defaultMirrorUrl"] = "https://updates.example.com/latest.json";
        update["mirrorUrl"] = update["defaultMirrorUrl"];
    }
    const bool readyUpdate = scenario.startsWith("update-");
    if (readyUpdate) setRelease(update, true);
    if (scenario == "rejected" || scenario == "preempt" || scenario == "unsigned" || scenario == "changed-download"
        || scenario == "automatic" || scenario == "lost-child" || scenario == "background"
        || scenario == "release-missing") setRelease(update, false);
    if (!protocol.v4 && scenario == "release-missing")
        update["releaseUrl"] = "https://github.com/test/desktop/releases/tag/1.3.0";
    bool inbound = scenario != "empty" && !showcase && !readyUpdate && !scenario.startsWith("service-action");
    if (scenario == "matrix-inbound") inbound = true;
    AssistFixture assist;
    MultiViewerFixture multiViewer;
    const bool hostGroup = scenario.endsWith("host-group");
    bool revokedInbound = false, groupDenied = false, created = false;
    const QString memberId(64, 'c');
    if (scenario.startsWith("assist")) inbound = false;
    if (scenario == "assist-inbound") {
        assist.state["inboundActive"] = assist.state["inboundCanRevoke"] = assist.state["inboundCanDisconnect"] = true;
        assist.state["hostPhase"] = "active";
    }
    QJsonObject home{{"id","home"},{"name","家庭"},{"mode","signal_server"},{"url","wss://home.invalid/v1/ws"},
        {"tls_policy","system_ca"},{"token_required",true},{"hasToken",true},{"tokenRef","unexpected-secret"}};
    if (scenario == "campus") home["id"] = "builtin-default";
    QJsonArray profiles{home};
    QString defaultId = home["id"].toString();
    int revision = 1, polls = 0;
    QJsonObject probe;
    FileManagerFixture fileManager;
    QJsonObject idlePair{{"active",false},{"phase","idle"},{"role",""},{"transport",""},
        {"code",""},{"directEndpoints",QJsonArray{}},{"expiresInSec",0},{"sas",""},{"peerId",""},
        {"peerName",""},{"error",""},{"canPairServer",scenario != "unconfigured" && scenario != "empty"},
        {"canPairDirect",true},{"serviceManaged",service},
        {"notice",(scenario == "unconfigured" || scenario == "empty") ? "可直接配对。使用服务器配对前，请在设置中配置默认信令服务器。" : ""}};
    if (b2) {
        idlePair["canPairDirect"] = false;
        idlePair["canPairServer"] = scenario != "b2-approval";
        idlePair["notice"] = scenario == "b2-approval" ? "请先申请操作员权限。" : "配对由系统服务管理，保存设备需要管理员批准。";
    }
    auto pairing = idlePair;
    QString pairedDevice;
    QSet<QString> removedPeers;
    std::string line;
    while (std::getline(std::cin, line)) {
        auto req = QJsonDocument::fromJson(QByteArray::fromStdString(line)).object();
        auto op = req.value("op").toString();
        if (req.value("v") != QJsonValue(1)) return 5;
        const bool updateOp = op == "set-update-config" || op == "check-update" || op == "download-update"
            || op == "cancel-update" || op == "prepare-update" || op == "apply-update"
            || op == "set-update-automation" || op == "probe-update-sources";
        if ((updateOp || op == "snapshot") && !protocol.validate(req, count == 0, scenario)) return 7;
        const bool signaling = op.contains("signal");
        if (op == "request-operator" || op == "confirm-pair") {
            if (!b2 || req.size() != 2 || approvalPending) return 7;
            if (op == "confirm-pair" && pairing["phase"] != "approval-pending") return 7;
            approvalPending = true;
            record(QByteArray::fromStdString(line));
        } else if (b2 && op == "start-pair") {
            if (req.size() != 4 || req["role"] != "host" || req["transport"] != "signal_server") return 7;
            record(QByteArray::fromStdString(line));
        } else if (op.startsWith("group-")) {
            record(QJsonDocument(QJsonObject{{"op", op}}).toJson(QJsonDocument::Compact));
        } else if (signaling || op.endsWith("-pair")) {
            record(QJsonDocument(QJsonObject{{"op",op}}).toJson(QJsonDocument::Compact));
        } else if (op == "assist-connect") {
            if (req["code"] != "WUQ4HACF") return 7;
            auto redacted = req;
            redacted["code"] = "";
            record(QJsonDocument(redacted).toJson(QJsonDocument::Compact));
        } else if (op == "set-update-config") {
            auto redacted = req;
            redacted["token"] = "";
            record(QJsonDocument(redacted).toJson(QJsonDocument::Compact));
        } else {
            if (req.contains("token")) return 7;
            record(QByteArray::fromStdString(line));
        }
        ++count;
        if (op == "set-audio-volume" && scenario == "audio-control") {
            for (int i = 0; i < 250 && !dir.exists("audio.stopped"); ++i) QThread::msleep(10);
            QThread::msleep(400);
        }
        if (op == "download-update" && scenario == "lost-child") return 6;
        if (op == "set-update-automation" && scenario == "automation-shutdown") QThread::msleep(3000);
        if ((op == "list-audio-outputs" && scenario == "automation")
            || (op == "prepare-update" && scenario == "update-late")) QThread::msleep(150);
        if (scenario == "hang") QThread::sleep(20);
        if (scenario == "slow" || (scenario == "stale" && count == 2)) QThread::msleep(300);
        // Report a Windows exception status to QProcess without crashing the runner.
        if (scenario == "crash" && count == 2) return int(0xc0000005u);
        if (scenario == "bad-json") { std::cout << "PRIVATE-INVALID\n" << std::flush; continue; }
        if (scenario == "jumbo") { std::cout << std::string(1048577, 'x') << std::flush; continue; }
        if (scenario == "partial-exit") { std::cout << "{" << std::flush; return 0; }
        if (op == "start" && scenario != "denied-start") phase = "connected";
        if (op == "disconnect") inbound = false;
        if (op == "start-pair") {
            pairing = idlePair;
            pairing["role"] = req["role"];
            pairing["transport"] = req["transport"];
            if (b2) {
                pairing["active"] = true;
                pairing["phase"] = "connecting";
            } else if (req["role"] == "host" || (req["role"] == "both" && !req.contains("code"))) {
                if (req.contains("code") || req.contains("directAddr")) return 7;
                pairing["active"] = true;
                pairing["phase"] = "waiting";
                pairing["code"] = "ABCD-EFGH-JKLM-NPQR";
                pairing["expiresInSec"] = 119;
                if (req["transport"] == "direct")
                    pairing["directEndpoints"] = QJsonArray{"studio.local:19443", "studio.mesh:19443"};
            } else if (req["directAddr"] == "offline.local:19443") {
                pairing["phase"] = "failed";
                pairing["error"] = "无法连接到目标设备。";
            } else {
                if (req["code"] != "ABCDEFGHJKLMNPQR" || (req["transport"] == "direct" && req["directAddr"] != "studio.local:19443")) return 7;
                pairing["phase"] = "paired";
                pairing["sas"] = "024681";
                pairing["peerName"] = "工作站";
                pairing["peerId"] = "0123456789ab";
                pairedDevice = pairing["peerId"].toString() + QString(52, 'a');
            }
        } else if (b2 && op == "snapshot" && pairing["phase"] == "connecting") {
            pairing["phase"] = "approval-pending";
            pairing["sas"] = "024681";
            pairing["peerId"] = QString(64, 'a');
            pairing["notice"] = "请核对两端的安全码，然后请求管理员确认。";
        } else if (op == "cancel-pair") {
            pairing = idlePair;
            pairing["phase"] = "cancelled";
            pairing["role"] = "host";
            pairing["transport"] = b2 ? "signal_server" : "direct";
        } else if (op == "reset-pair") pairing = idlePair;
        if (op == "stop-viewer") phase = "ready";
        if (scenario == "file-manager" && op == "refresh") phase = "offline";
        if (op == "set-audio-mute") muted = req.value("mode") == "muted";
        if (op == "set-control") {
            const auto target = req.value("mode").toString();
            if (target != "read-only" && target != "allowed") return 7;
            policy = target; // does not start, disconnect or renegotiate the synthetic session
        }
        const bool sharedPreference = op == "set-viewer-shortcuts" || op == "set-close-mode" || op == "set-theme-mode"
            || op == "set-audio-output" || op == "set-audio-volume" || op == "set-experimental-features" || op == "set-hud-visible" || op == "set-host-clipboard-allowed";
        if (sharedPreference && req.size() != 3) return 7;
        const bool clipboardFailure = op == "set-host-clipboard-allowed" && rejectClipboard;
        if (op == "set-host-clipboard-allowed") {
            if (!req["enabled"].isBool()) return 7;
            if (!clipboardFailure) hostClipboardAllowed = req["enabled"].toBool();
            rejectClipboard = false; // Allow the same draft to be retried.
        }
        if (op == "set-close-mode" && scenario != "denied-setting") {
            const auto choice = req.value("mode").toString();
            if (choice != "hide" && choice != "exit" && choice != "ask") return 7;
            configured = choice != "ask";
            if (configured) mode = choice;
        }
        if (op == "set-viewer-shortcuts") shortcuts = req.value("viewerShortcuts").toObject();
        if (op == "set-theme-mode") {
            theme = req.value("mode").toString();
            if (theme != "light" && theme != "dark") return 7;
        }
        if (op == "list-audio-outputs" && req.size() != 2) return 7;
        if (op == "set-audio-output") {
            if (!req["audioOutputDeviceId"].isString()) return 7;
            outputId = req["audioOutputDeviceId"].toString();
        }
        if (op == "set-audio-volume") {
            volume = req["volume"].toInt(-1);
            if (volume < 0 || volume > 100) return 7;
        }
        if (op == "set-experimental-features") {
            if (!req["enabled"].isBool() || req.size() != 3) return 7;
            experimental = req["enabled"].toBool();
        }
        if (op == "set-hud-visible") {
            if (!req["visible"].isBool()) return 7;
            hud = req["visible"].toBool();
        }
        if (scenario == "stale" && count >= 2) { phase = "offline"; inbound = false; }
        if (op == "set-super-screen-on-connect") {
            if (req["peer"] != "synthetic-id" || !req["enabled"].isBool()) return 7;
            superScreenOnConnect = req["enabled"].toBool();
        }
        if (op == "set-clipboard-sync") clipboard = req.value("mode") == "on";
        if (op == "set-file-transfer") files = req.value("mode") == "on";
        if (op == "send-files") transfer = true;
        if (op == "cancel-transfer") transfer = false;
        QJsonObject row{{"name", showcase ? "设计工作站" : "合成工作站 <QA-01>"}, {"phase", phase}, {"deviceId", "synthetic-id"}};
        row["superScreenOnConnect"] = superScreenOnConnect;
        if (scenario == "b2-denied") row["canAttemptViewer"] = false;
        if (b2 && phase == "unknown") row["canAttemptViewer"] = true;
        if (scenario == "bad-canAttemptViewer") row["canAttemptViewer"] = "false";
        if (scenario == "media") {
            if (op == "set-media-prefs") {
                for (auto key : {"videoCodec","chroma444","hdr"})
                    if (req.contains(key)) formatPrefs[key] = req.value(key);
                for (auto it = media.begin(); it != media.end(); ++it)
                    if (req.contains(it.key())) it.value() = req.value(it.key());
                if (req.contains("audioOutputDeviceId")) {
                    if (req["audioOutputDeviceId"].isNull()) media.remove("audioOutputDeviceId");
                    else if (req["audioOutputDeviceId"].isString()) media["audioOutputDeviceId"] = req["audioOutputDeviceId"];
                    else return 7;
                }
            }
            row["mediaPrefs"] = media;
            for (auto it = formatPrefs.begin(); it != formatPrefs.end(); ++it) row[it.key()] = it.value();
        }
        if (scenario == "file-manager") row["canFileManager"] = files && phase == "connected";
        if (scenario == "transfer" || scenario == "file-manager" || service) {
            row["clipboardSync"] = clipboard; row["fileTransfer"] = files; row["canSendFiles"] = files && phase == "connected";
        }
        bool busy = resident && !updateOp && !sharedPreference, transient = scenario == "retry" && count == 1;
        QJsonObject reply{{"v", 1}, {"ok", !busy && !transient}, {"code", busy ? "resident-in-use" : transient ? "unavailable" : "ok"},
            {"devices", scenario == "empty" ? QJsonArray{} : QJsonArray{row}}, {"host", "测试主机"}, {"message", busy ? "已有管理者" : transient ? "稍后再试" : "测试快照"},
            {"canDisconnect", inbound}, {"closeMode", mode}};
        if (!pairedDevice.isEmpty()) {
            auto devices = reply["devices"].toArray();
            devices.append(QJsonObject{{"deviceId", pairedDevice}, {"name", "工作站"}, {"phase", "ready"}});
            reply["devices"] = devices;
        }
        if (op == "get-diag-config")
            reply["diagConfig"] = QJsonObject{{"uploadUrl",""},{"hasToken",false},{"defaultExportDir","C:/Downloads"}};
        if (scenario == "service-action-stopped") reply["message"] = "主机诊断\n连接状态";
        if (scenario == "matrix-four") {
            reply["devices"] = QJsonArray{row,
                QJsonObject{{"name","客厅电脑"},{"phase","ready"},{"deviceId","living"}},
                QJsonObject{{"name","开发主机"},{"phase","reconnecting"},{"deviceId","dev"}},
                QJsonObject{{"name","旅行笔记本"},{"phase","offline"},{"deviceId","travel"}}};
        }
        if (scenario == "bad-pair") pairing["code"] = "ABCD-EFGH-JKLM-NPQR";
        if (scenario != "legacy") reply["pairState"] = pairing;
        if (showcase) {
            reply["host"] = "工作笔记本";
            reply["message"] = resident ? "系统服务正在运行" : "本机已就绪";
        }
        if (scenario != "legacy") {
            reply["serviceInstalled"] = state.isEmpty() ? resident || service || workbench || scenario == "ok" || scenario == "service-action-stopped" : state != "absent";
            reply["serviceRunning"] = resident || service;
            if (service || scenario == "managed" || managedMirror) {
                const bool ready = service && scenario != "unconfigured" && !(scenario == "restart" && count == 2);
                reply["mode"] = "service-controller";
                for (auto key : {"controllerAvailable", "hostObservable", "hostManageable"})
                    reply[key] = ready;
                if (!ready) {
                    reply["code"] = "service-unavailable";
                    if (scenario == "unconfigured") reply["serviceStartFailed"] = true;
                    reply["message"] = scenario == "unconfigured"
                        ? "尚未配置信令服务器，请在「设置 → 网络与信令」完成配置。"
                        : "正在连接后台系统服务…";
                }
            }
            if (scenario == "stale-draft" && req["updateResume"].toBool()) {
                update["repo"] = "other/desktop";
                ++protocol.revision;
            }
            if (op == "set-update-config" && protocol.negotiated && req["configRevision"] != protocol.configRevision()) {
                reply["ok"] = false;
                reply["code"] = "update_failed";
                reply["update"] = update;
            } else {
                handleUpdate(req, update, reply, scenario, phase == "connected", attempts);
            }
            if (scenario == "automatic" && count == 2) {
                update["state"] = "downloading";
                reply["update"] = update;
            }
            protocol.publish(req, reply, scenario);
            if (!shortcuts.isEmpty()) reply["viewerShortcuts"] = shortcuts;
            reply["themeMode"] = theme;
            reply["closeModeConfigured"] = configured;
            reply["audioOutputDeviceId"] = outputId;
            reply["audioOutputsSupported"] = true;
            const bool waiting = scenario == "media" && outputId == "headset";
            reply["audioOutputs"] = QJsonArray{
                QJsonObject{{"id","speakers"},{"name","扬声器"},{"active",true},{"isDefault",true}},
                QJsonObject{{"id","headset"},{"name","耳机"},{"active",!waiting},{"isDefault",false}}};
            reply["audioOutputState"] = QJsonObject{{"requestedId",outputId},{"activeId",""},{"activeName",""},
                {"status",waiting ? "waiting_pinned" : "idle"},{"fallbacks",0},{"error",""}};
            reply["audioVolume"] = volume;
            reply["experimentalFeatures"] = experimental;
            reply["hudVisible"] = hud;
            reply["hostClipboardAllowed"] = hostClipboardAllowed;
        }
        if (scenario == "viewer-warning") {
            reply["devices"] = QJsonArray{row, QJsonObject{{"name","Other"},{"phase","offline"},{"deviceId","other-id"}}};
            reply["controllerAvailable"] = true;
            reply["ok"] = false;
            reply["code"] = "setting-failed";
            reply["message"] = "other-id media preferences invalid";
        }
        if ((scenario == "viewer" || scenario == "viewer-warning" || scenario == "wait-for-eof" || scenario == "preempt")
            && phase == "connected" && (op == "start" || op == "snapshot"))
            reply["viewerSession"] = QJsonObject{{"sessionId","fixture-session"},{"deviceId","synthetic-id"},
                {"deviceName","QA"},{"state","connecting"},{"readOnly",true},{"token",QString(64,'a')},
                {"pipeName",QStringLiteral("\\\\.\\pipe\\landremote-qt-viewer-")+QString::number(QCoreApplication::applicationPid())}};
        if (scenario.startsWith("assist") || scenario == "matrix-four") assist.reply(scenario, req, reply);
        if (scenario == "file-manager") fileManager.reply(req, files && phase == "connected", reply);
        if (transfer) reply["transfer"] = QJsonObject{{"active", true}, {"state", "sending"},
            {"bytesTransferred", 12}, {"bytesTotal", 24}, {"currentFile", "样本.txt"}};
        if (scenario != "legacy") reply["audioMuted"] = muted;
        if (scenario.startsWith("multi-viewer-") && !multiViewer.reply(scenario, req, reply)) return 7;
        if (scenario != "legacy") reply["controlPolicy"] = scenario == "unknown-policy" ? "future-mode" : scenario == "unavailable" ? "unavailable" : policy;
        if (scenario == "policy-loss" && count >= 2) reply["controlPolicy"] = "unavailable";
        if (resident) {
            for (const auto *field : {"devices", "host", "canDisconnect", "controlPolicy", "audioMuted"}) reply.remove(field);
        }
        if (clipboardFailure || (scenario == "denied-setting" && op == "set-close-mode")) {
            reply["ok"] = false; reply["code"] = "setting-failed";
        }
        if (scenario == "denied-reveal" && op == "reveal") {
            reply["ok"] = false; reply["code"] = "no-viewer";
        }
        if (scenario == "denied-start" && op == "start") {
            reply["ok"] = false; reply["code"] = "not-ready"; reply["message"] = "not ready";
        }
        if (scenario == "foreground-denied" && op == "reveal") {
            reply["ok"] = false; reply["code"] = "not-foreground"; reply["message"] = "see taskbar";
        }
        if (scenario == "bad-type") reply["canDisconnect"] = "true";
        if (scenario == "bad-theme") reply["themeMode"] = "auto";
        if (scenario == "bad-close-configured") reply["closeModeConfigured"] = "false";
        if (scenario == "bad-volume") reply["audioVolume"] = 101;
        if (scenario == "bad-hud") reply["hudVisible"] = 1;
        if (scenario == "bad-host-clipboard") reply["hostClipboardAllowed"] = "false";
        if (scenario.startsWith("bad-policy-")) reply[QString::fromLatin1(scenario.sliced(11))] = 1;
        if (scenario == "standalone" || b2) {
            reply["managedMode"] = b2;
            reply["approvalPending"] = approvalPending;
            if (approvalPending) reply["approvalStatus"] = "pending";
            reply["recoveryRequired"] = scenario == "b2-recovery";
            reply["upgradeRequired"] = scenario == "b2-upgrade";
            reply["serviceStatus"] = b2 ? "management-ready" : "not-installed";
            reply["maintenancePhase"] = "idle";
        }
        if (b2) {
            // Go's idleDesktopReply carries a zero-valued updater even after V4 negotiation.
            auto emptyUpdate = idleUpdate("", false, "");
            emptyUpdate["source"] = "";
            emptyUpdate["state"] = "";
            emptyUpdate["updateSchema"] = 0;
            emptyUpdate["updateNegotiated"] = false;
            emptyUpdate["installOutcome"] = "";
            emptyUpdate["installNotice"] = "";
            if (scenario == "b2-maintenance" && op == "snapshot" && (req["updateResume"].toBool() || maintenanceSnapshots))
                ++maintenanceSnapshots;
            if (scenario == "b2-upgrade" || maintenanceSnapshots) {
                for (auto key : {"controllerAvailable", "hostObservable", "hostManageable", "serviceRunning", "canDisconnect", "ok"})
                    reply[key] = false;
                reply["serviceStatus"] = maintenanceSnapshots ? "maintenance" : "upgrade-required";
                reply["code"] = reply.value("serviceStatus");
                if (maintenanceSnapshots == 1) {
                    reply["maintenancePhase"] = "reboot_required";
                    emptyUpdate["installOutcome"] = "reboot_required";
                    emptyUpdate["installNotice"] = "更新需要重启 Windows 才能完成，请保存工作后手动重启。";
                } else if (maintenanceSnapshots) reply["maintenancePhase"] = "maintenance";
                reply.remove("pairState");
                reply["devices"] = QJsonArray{};
                reply["update"] = emptyUpdate;
            } else if (op != "snapshot" && !updateOp) {
                reply["update"] = emptyUpdate;
                if (op == "request-operator" || op.endsWith("-pair")) {
                    reply["devices"] = QJsonArray{};
                    reply["canDisconnect"] = false;
                    reply["controlPolicy"] = "unavailable";
                    if (op == "request-operator") reply.remove("pairState");
                    if (approvalPending) reply["code"] = "approval-pending";
                }
            }
        }
        if (scenario == "duplicate-id") reply["devices"] = QJsonArray{row, row};
        if (op == "manage-service") {
            const auto action = req.value("action").toString();
            const bool installed = reply["serviceInstalled"].toBool();
            const bool running = reply["serviceRunning"].toBool();
            if (req.size() != 3 || !((action == "install" && !installed)
                || (action == "start" && installed && !running) || (action == "restart" && running))) return 7;
            if (scenario == "service-action-busy") {
                reply["ok"] = false;
                reply["code"] = "busy";
                reply["message"] = "请先结束当前远控会话或等待更新完成后再操作后台服务。";
            } else if (scenario == "service-action-cancelled") {
                reply["ok"] = false;
                reply["code"] = "cancelled";
                reply["message"] = "已取消管理员授权。";
                reply["restartBridge"] = action == "install" || action == "start";
            } else {
                const QByteArray next = "running";
                if (!serviceState.open(QIODevice::WriteOnly) || serviceState.write(next) != next.size()) return 7;
                serviceState.close();
                reply["serviceInstalled"] = true;
                reply["serviceRunning"] = true;
                reply["restartBridge"] = action != "restart";
                reply["message"] = "系统服务操作已完成。";
            }
        }
        if (op == "unpair-device") {
            const auto target = req["deviceId"].toString();
            if (hostGroup && req["direction"] == "inbound") {
                if (req.size() != 4 || target != "synthetic-id") return 7;
                revokedInbound = true;
                inbound = false;
            } else {
                if (req.size() != 3 || target.isEmpty()) return 7;
                removedPeers.insert(target);
            }
        } else if (op == "clear-all-peers") {
            if (req.size() != 2) return 7;
            removedPeers.insert("synthetic-id");
            removedPeers.insert("living");
            removedPeers.insert("dev");
            removedPeers.insert("travel");
        } else if (op == "reset-local-identity") {
            if (req.size() != 2) return 7;
            removedPeers.insert("synthetic-id");
            reply["ok"] = true;
            reply["code"] = "ok";
            reply["message"] = service ? "已重置本机设备身份，后台服务正在重新上线…" : "已重置本机设备身份，正在重新上线…";
            reply["restartBridge"] = true;
        }
        if (op == "unpair-device" || op == "clear-all-peers") {
            reply["ok"] = true;
            reply["code"] = "ok";
            reply["message"] = op == "unpair-device" ? "已解除配对。" : "已清空全部配对设备。";
        }
        if (op == "unpair-device" || op == "clear-all-peers" || (op == "reset-local-identity" && reply.value("ok").toBool()) || !removedPeers.isEmpty()) {
            QJsonArray filtered;
            for (const auto &entry : reply["devices"].toArray()) {
                if (!removedPeers.contains(entry.toObject()["deviceId"].toString())) filtered.append(entry);
            }
            reply["devices"] = filtered;
        }
        if (hostGroup || scenario == "group-create") {
            if (op == "host-block-controller" || op == "host-unblock-controller") {
                if (req["deviceId"] == memberId) groupDenied = op == "host-block-controller";
                else if (req["deviceId"] == "synthetic-id") {
                    revokedInbound = true;
                    inbound = false;
                } else return 7;
            }
            if (op == "group-create") {
                if (req["name"] != "我的设备" || req["passphrase"] != "test-recovery") return 7;
                created = true;
                reply["secretKey"] = QString(32, 'f');
                reply["vaultJson"] = R"({"ciphertext":"encrypted"})";
            }
            const bool initialized = (hostGroup || created) && !b2;
            QJsonArray controllers, members;
            const bool active = inbound && hostGroup;
            if (hostGroup && !revokedInbound && !removedPeers.contains("synthetic-id"))
                controllers.append(QJsonObject{{"deviceId", "synthetic-id"}, {"name", "办公室电脑"},
                    {"role", "both"}, {"source", "pairwise"}, {"canHost", true}, {"canController", true},
                    {"active", active}, {"denied", false}});
            if (initialized) {
                members.append(QJsonObject{{"deviceId", QString(64, 'e')}, {"name", "工作笔记本"}, {"canHost", true},
                    {"canController", true}, {"isAdmin", true}, {"isLocal", true}, {"syncStatus", "synced"}});
                if (hostGroup) {
                    QJsonObject member{{"deviceId", memberId}, {"name", "客厅电脑"}, {"canHost", false},
                        {"canController", true}, {"syncStatus", "pending"}};
                    members.append(member);
                    member["source"] = "group";
                    member["role"] = "controller";
                    member["denied"] = groupDenied;
                    controllers.append(member);
                }
            }
            reply["controllers"] = controllers;
            reply["canDisconnect"] = active;
            if (active) reply["activeInbound"] = QJsonObject{{"deviceId", "synthetic-id"}, {"name", "办公室电脑"},
                {"source", "pairwise"}, {"controlPolicy", b2 ? QStringLiteral("read-only") : policy}, {"connectedAt", 1720000000}};
            reply["group"] = QJsonObject{{"initialized", initialized}, {"managedBlocked", b2},
                {"groupId", QString(64, 'a')}, {"groupName", "我的设备"}, {"isAdmin", initialized},
                {"localDeviceId", QString(64, 'e')}, {"localPublicKey", "public-key"}, {"hasVault", initialized},
                {"rosterRevision", 3}, {"adminRevision", 1}, {"members", members}, {"pendingCount", hostGroup ? 1 : 0},
                {"secretKey", "must-not-leak"}};
        }
        if (signaling) {
            const bool managed = service || resident;
            reply["ok"] = true;
            const auto draftProfiles = req["bundle"].toObject()["profiles"].toArray();
            const auto first = draftProfiles.isEmpty() ? QJsonObject{} : draftProfiles.first().toObject();
            const auto endpoints = first["endpoints"].toArray();
            if (op == "set-signal-config" && first["listen_port"].toInt() > 0 && !endpoints.isEmpty()
                && endpoints.first().toObject()["transport"] == "tcp-tls") {
                reply["ok"] = false;
                reply["code"] = "direct-tls";
                reply["message"] = "unexpected-secret";
            } else if (op == "set-signal-config") {
                if (req["revision"].toString() != QString::number(revision)) return 8;
                if (scenario == "signal-hot-reload") reply["restartBridge"] = true;
                const auto config = req["bundle"].toObject();
                profiles = config["profiles"].toArray();
                defaultId = config["default_profile_id"].toString();
                ++revision;
                for (int i = 0; i < profiles.size(); ++i) {
                    auto p = profiles[i].toObject();
                    const auto edit = req["tokens"].toObject()[p["id"].toString()].toObject();
                    if (p.contains("token") || p.contains("hasToken")) return 9;
                    p["hasToken"] = !edit["clear"].toBool() && (p["id"] == "home" || !edit["token"].toString().isEmpty());
                    p["token"] = edit["token"]; // simulate an incompatible peer
                    auto servers = p["ice_servers"].toArray();
                    const auto credentials = req["iceCredentials"].toObject()[p["id"].toString()].toObject();
                    for (int j = 0; j < servers.size(); ++j) {
                        auto server = servers[j].toObject();
                        if (server.contains("credential") || server.contains("hasCredential")) return 9;
                        const auto value = credentials[QString::number(j)].toObject();
                        server["hasCredential"] = !value["clear"].toBool() && !value["credential"].toString().isEmpty();
                        server["credential"] = "unexpected-secret";
                        servers[j] = server;
                    }
                    if (!servers.isEmpty()) p["ice_servers"] = servers;
                    profiles[i] = p;
                }
            }
            if (op == "get-signal-config" || op == "set-signal-config") {
                reply["signalConfig"] = QJsonObject{{"revision",QString::number(revision)},{"editable",!b2},
                    {"scope",b2 ? "service" : managed ? "service-managed" : "user"},{"source","profiles"},{"profiles",profiles},
                    {"defaultProfileId",defaultId},{"token","unexpected-secret"},
                    {"notice",b2 ? "信令由系统服务管理" : managed && op == "set-signal-config" ? "信令配置已保存，后台服务已自动重载。"
                        : reply.value("restartBridge").toBool() ? "信令配置已保存，正在自动重连…" : ""}};
            } else if (op == "probe-signal") {
                polls = 0;
                const auto draft = req["draft"].toObject();
                if (draft["mode"] != "signal_server" && (req.contains("token") || req.contains("clearToken"))) return 9;
                probe = {{"probeId",1},{"profileId",req["draft"].toObject()["id"]},{"running",true},
                         {"stage","tcp"},{"dns_ms",8},{"token","unexpected-secret"}};
                probe["finalStage"] = draft["mode"] == "signal_server" ? "auth"
                    : draft["endpoints"].toArray().first().toObject()["transport"] == "tcp" ? "tcp" : "tls";
            } else if (op == "cancel-signal-probe") {
                probe["running"] = false;
                probe["cancelled"] = true;
                probe["code"] = "canceled";
            } else if (op == "signal-probe-status" && ++polls == 4) {
                probe["running"] = false;
                probe["stage"] = probe["finalStage"];
                probe["ok"] = scenario != "campus";
                if (scenario == "campus") probe["code"] = "auth_rejected";
                probe["auth_ms"] = 13;
                if (probe["stage"] != "tcp") probe["observed_pin"] = "sha256:" + QString(64, 'a');
            } else if (op == "preview-signal-import") {
                const auto parsed = QJsonDocument::fromJson(req["jsonText"].toString().toUtf8()).object();
                reply["signalPreview"] = QJsonObject{{"profiles",parsed["profiles"]},
                    {"defaultProfileId",parsed["default_profile_id"]},{"missingTokenProfileIds",QJsonArray{"imported"}}};
            } else if (op == "export-signal-config") {
                QJsonObject bundle{{"version",1},{"profiles",profiles},{"default_profile_id",defaultId},
                    {"token_refs","unexpected-secret"}};
                reply["signalExport"] = QString::fromUtf8(QJsonDocument(bundle).toJson());
            }
            reply["signal"] = QJsonObject{{"probe",probe}};
        }
        auto bytes = QJsonDocument(reply).toJson(QJsonDocument::Compact);
        if (scenario == "extra-line") bytes += "\n{}";
        std::cout << bytes.left(6).toStdString() << std::flush;
        QThread::msleep(15);
        std::cout << bytes.mid(6).toStdString() << '\n' << std::flush;
        if (reply["restartBridge"].toBool()) break;
        if (op == "quit") {
            if (scenario == "wait-for-eof") {
                if (std::getline(std::cin, line) || !std::cin.eof()) return 8;
                record("eof");
                QThread::msleep(150);
            }
            break;
        }
    }
    record("closed");
    return scenario == "nonzero-exit" ? 23 : 0;
}
