#pragma once
#include <QHash>
#include <QJsonObject>
#include <QProcess>
#include <QQueue>
#include <QSet>
#include <QTimer>
#include <QVariantList>
#include <QPointer>
#include <QWindow>
#include <functional>
#include <memory>
#include <optional>

// Only an explicit service handoff replaces the child. No reconnect/replay on failure.
// Host audio uses bounded one-shot processes so a stalled bridge cannot queue a stop.
class Bridge final : public QObject {
    Q_OBJECT
    Q_PROPERTY(QVariantList devices READ devices NOTIFY devicesChanged)
    Q_PROPERTY(QVariantList viewerSessions READ viewerSessions NOTIFY viewerSessionsChanged)
    Q_PROPERTY(QVariantList controllers READ controllers NOTIFY hostAccessChanged)
    Q_PROPERTY(QVariantMap activeInbound READ activeInbound NOTIFY hostAccessChanged)
    Q_PROPERTY(QVariantMap groupState READ groupState NOTIFY hostAccessChanged)
    Q_PROPERTY(QVariantMap pairState READ pairState NOTIFY changed)
    Q_PROPERTY(QVariantMap assistState READ assistState NOTIFY assistStateChanged)
    Q_PROPERTY(QVariantMap transfer READ transfer NOTIFY changed)
    Q_PROPERTY(QVariantMap fileManager READ fileManager NOTIFY changed)
    Q_PROPERTY(QString appVersion READ appVersion CONSTANT)
    Q_PROPERTY(QString appCommit READ appCommit NOTIFY changed)
    Q_PROPERTY(bool serviceInstalled READ serviceInstalled NOTIFY changed)
    Q_PROPERTY(bool serviceRunning READ serviceRunning NOTIFY changed)
    Q_PROPERTY(QVariantMap cacheInfo READ cacheInfo NOTIFY changed)
    Q_PROPERTY(QVariantMap firewallStatus READ firewallStatus NOTIFY changed)
    Q_PROPERTY(bool firewallBusy READ firewallBusy NOTIFY changed)
    Q_PROPERTY(bool serviceBusy READ serviceBusy NOTIFY changed)
    Q_PROPERTY(bool managedMode READ managedMode NOTIFY changed)
    Q_PROPERTY(bool approvalPending READ approvalPending NOTIFY changed)
    Q_PROPERTY(QString approvalStatus READ approvalStatus NOTIFY changed)
    Q_PROPERTY(bool recoveryRequired READ recoveryRequired NOTIFY changed)
    Q_PROPERTY(bool upgradeRequired READ upgradeRequired NOTIFY changed)
    Q_PROPERTY(QString serviceStatus READ serviceStatus NOTIFY changed)
    Q_PROPERTY(QString maintenancePhase READ maintenancePhase NOTIFY changed)
    Q_PROPERTY(QVariantMap diagConfig READ diagConfig NOTIFY changed)
    Q_PROPERTY(QVariantMap diagState READ diagState NOTIFY changed)
    Q_PROPERTY(QVariantMap signalConfig READ signalConfig NOTIFY changed)
    Q_PROPERTY(QVariantMap signalProbe READ signalProbe NOTIFY changed)
    Q_PROPERTY(QVariantMap update READ update NOTIFY changed)
    Q_PROPERTY(QVariantMap remoteHostUpdate READ remoteHostUpdate NOTIFY remoteHostUpdateChanged)
    Q_PROPERTY(QString bridgeEpoch READ bridgeEpoch NOTIFY changed)
    Q_PROPERTY(bool updateEnabled READ updateEnabled NOTIFY changed)
    Q_PROPERTY(bool updateHandoffCommitted READ updateHandoffCommitted NOTIFY updateLaunching)
    Q_PROPERTY(bool preferencesAvailable READ preferencesAvailable NOTIFY changed)
    Q_PROPERTY(QString mode READ bridgeMode NOTIFY changed)
    Q_PROPERTY(bool serviceStartFailed READ serviceStartFailed NOTIFY changed)
    Q_PROPERTY(bool controllerAvailable READ controllerAvailable NOTIFY changed)
    Q_PROPERTY(bool hostObservable READ hostObservable NOTIFY changed)
    Q_PROPERTY(bool hostManageable READ hostManageable NOTIFY changed)
    Q_PROPERTY(bool ownedHostAvailable READ ownedHostAvailable NOTIFY changed)
    Q_PROPERTY(QString host READ host NOTIFY changed)
    Q_PROPERTY(QString message READ message NOTIFY changed)
    Q_PROPERTY(QString closeMode READ closeMode NOTIFY changed)
    Q_PROPERTY(bool closeModeConfigured READ closeModeConfigured NOTIFY changed)
    Q_PROPERTY(QVariantMap viewerShortcuts READ viewerShortcuts NOTIFY changed)
    Q_PROPERTY(QString themeMode READ themeMode NOTIFY changed)
    Q_PROPERTY(bool hostClipboardAllowed READ hostClipboardAllowed NOTIFY stateChanged)
    Q_PROPERTY(QString audioOutputDeviceId READ audioOutputDeviceId NOTIFY changed)
    Q_PROPERTY(bool audioOutputsSupported READ audioOutputsSupported NOTIFY changed)
    Q_PROPERTY(QVariantList audioOutputs READ audioOutputs NOTIFY changed)
    Q_PROPERTY(QString audioOutputError READ audioOutputError NOTIFY changed)
    Q_PROPERTY(QVariantMap audioOutputState READ audioOutputState NOTIFY changed)
    Q_PROPERTY(QVariantMap viewportState READ viewportState NOTIFY changed)
    Q_PROPERTY(QVariantMap legacyViewport READ legacyViewport NOTIFY changed)
    Q_PROPERTY(int audioVolume READ audioVolume NOTIFY changed)
    Q_PROPERTY(bool experimentalFeatures READ experimentalFeatures NOTIFY changed)
    Q_PROPERTY(bool hudVisible READ hudVisible NOTIFY changed)
    Q_PROPERTY(bool audioMuted READ audioMuted NOTIFY changed)
    Q_PROPERTY(QVariantMap hostAudio READ hostAudio NOTIFY hostAudioChanged)
    Q_PROPERTY(bool hostAudioPending READ hostAudioPending NOTIFY hostAudioChanged)
    Q_PROPERTY(bool hostAudioWritable READ hostAudioWritable NOTIFY changed)
    Q_PROPERTY(bool available READ available NOTIFY changed)
    Q_PROPERTY(bool busy READ busy NOTIFY changed)
    Q_PROPERTY(bool refreshing READ refreshing NOTIFY changed)
    Q_PROPERTY(bool canDisconnect READ canDisconnect NOTIFY changed)
    Q_PROPERTY(bool canRevokeControl READ canRevokeControl NOTIFY changed)
    Q_PROPERTY(QString controlPolicy READ controlPolicy NOTIFY changed)
    Q_PROPERTY(QString inboundStatus READ inboundStatus NOTIFY changed)
public:
    // Match winservice.HostTeardownBudget (25 s) plus the worker's exit margin.
    static constexpr int shutdownGraceMs = 30000;
    explicit Bridge(QObject *parent = nullptr, int requestTimeoutMs = 60000,
                    int shutdownTimeoutMs = shutdownGraceMs);
    QVariantMap transfer() const { return transferInfo; }
    QVariantMap fileManager() const {
        if (fileManagerInfo.isEmpty()) return {{"available", false}, {"tasks", QVariantList{}}};
        return fileManagerInfo;
    }
    QString appVersion() const { return version; }
    QString appCommit() const { return commit; }
    bool serviceInstalled() const { return installed; }
    bool serviceRunning() const { return running; }
    bool canResetIdentity() const {
        return !managedMode() && updateEnabled() && (backendMode == "resident" || backendMode == "service-controller");
    }
    QVariantMap cacheInfo() const { return cacheData; }
    QVariantMap firewallStatus() const { return firewallData; }
    bool firewallBusy() const;
    Q_INVOKABLE void getCacheInfo();
    Q_INVOKABLE void clearCache();
    Q_INVOKABLE void getFirewallStatus();
    Q_INVOKABLE void repairFirewall();
    bool serviceBusy() const { return pending == "manage-service" || queued.value("op") == "manage-service"; }
    Q_INVOKABLE void manageService(const QString &action);
    bool managedMode() const { return policyInfo["managedMode"].toBool(); }
    bool approvalPending() const { return policyInfo["approvalPending"].toBool(); }
    QString approvalStatus() const { return policyInfo["approvalStatus"].toString(); }
    bool recoveryRequired() const { return policyInfo["recoveryRequired"].toBool(); }
    bool upgradeRequired() const { return policyInfo["upgradeRequired"].toBool(); }
    QString serviceStatus() const { return policyInfo["serviceStatus"].toString(); }
    QString maintenancePhase() const { return policyInfo["maintenancePhase"].toString(); }
    Q_INVOKABLE void requestOperator();
    Q_INVOKABLE void confirmPair();
    QVariantMap signalConfig() const { return signalInfo; }
    QVariantMap pairState() const { return pairInfo; }
    Q_INVOKABLE void startPair(const QVariantMap &params);
    Q_INVOKABLE void cancelPair();
    Q_INVOKABLE void resetPair();
    Q_INVOKABLE void unpairDevice(const QString &deviceId);
    QVariantList controllers() const { return controllerRows; }
    QVariantMap activeInbound() const { return inboundInfo; }
    QVariantMap groupState() const { return groupInfo; }
    Q_INVOKABLE void unpairDeviceDirection(const QString &deviceId, const QString &direction);
    Q_INVOKABLE void blockController(const QString &deviceId);
    Q_INVOKABLE void unblockController(const QString &deviceId);
    Q_INVOKABLE void createGroup(const QString &name, const QString &passphrase);
    Q_INVOKABLE void joinGroup(const QString &groupId);
    Q_INVOKABLE void addGroupMember(const QString &deviceId, const QString &publicKey, const QString &name,
                                    bool canHost, bool canController);
    Q_INVOKABLE void changeGroupMember(const QString &deviceId, const QString &name, bool canHost, bool canController);
    Q_INVOKABLE void removeGroupMember(const QString &deviceId);
    Q_INVOKABLE void changeGroupPassphrase(const QString &oldPassphrase, const QString &secretKey, const QString &newPassphrase);
    Q_INVOKABLE void exportGroupVault();
    Q_INVOKABLE bool saveGroupVault(const QString &vaultJson);
    Q_INVOKABLE void revokeGroupAdmin(const QString &targetDeviceId, const QString &passphrase, const QString &secretKey);
    Q_INVOKABLE void syncGroupNow();
    Q_INVOKABLE void clearAllPeers();
    Q_INVOKABLE void resetLocalIdentity();
    QVariantMap assistState() const { return assistInfo; }
    Q_INVOKABLE void setAssistEnabled(bool enabled);
    Q_INVOKABLE void refreshAssistCode();
    Q_INVOKABLE void setAssistRefreshPolicy(const QString &policy);
    Q_INVOKABLE void startAssistConnect(const QString &targetId, const QString &code, bool readOnly = false);
    Q_INVOKABLE void disconnectAssistOutbound();
    Q_INVOKABLE void setAssistInboundControl(const QString &mode);
    Q_INVOKABLE void disconnectAssistInbound();
    Q_INVOKABLE void removeAssistRecent(const QString &targetId);
    Q_INVOKABLE void clearAssistRecent();
    Q_INVOKABLE bool copyAssistInvite();
    Q_INVOKABLE QVariantMap inspectAssistClipboard();
    Q_INVOKABLE QVariantMap takeNewAssistInvite();
    QVariantMap signalProbe() const { return probeInfo; }
    QVariantMap diagConfig() const { return diagInfo; }
    QVariantMap diagState() const;
    Q_INVOKABLE void getDiagConfig();
    Q_INVOKABLE void setDiagConfig(const QString &url, const QString &token, bool clearToken);
    Q_INVOKABLE void exportDiagnostics();
    Q_INVOKABLE void uploadDiagnostics();
    Q_INVOKABLE void revealDiagFile(const QString &path);
    Q_INVOKABLE void copyDiagReference();
    Q_INVOKABLE void getSignalConfig();
    Q_INVOKABLE void setSignalConfig(const QVariantMap &payload);
    Q_INVOKABLE void previewSignalImport(const QString &jsonText);
    Q_INVOKABLE void exportSignalConfig();
    Q_INVOKABLE void probeSignal(const QVariantMap &payload);
    Q_INVOKABLE void cancelSignalProbe();
    QVariantMap update() const { return updateInfo; }
    QString bridgeEpoch() const { return epoch; }
    bool updateEnabled() const { return !failed && !stopping && recycle == Recycle::None && child.state() == QProcess::Running; }
    bool updateHandoffCommitted() const { return handoffCommitted; }
    Q_INVOKABLE void setUpdateConfig(const QString &repo, const QString &token, bool clearToken);
    Q_INVOKABLE void setUpdateConfig(const QVariant &source, const QVariant &mirrorUrl,
                                     const QString &repo, const QString &token, bool clearToken);
    Q_INVOKABLE void setUpdateConfig(const QVariant &source, const QVariant &mirrorUrl,
                                     const QVariant &repo, const QString &token, bool clearToken,
                                     const QString &configRevision);
    Q_INVOKABLE QString updateMirrorHost(const QString &url) const;
    Q_INVOKABLE QString setUpdateAutomation(const QVariantMap &change);
    Q_INVOKABLE QString probeUpdateSources(bool manual);
    Q_INVOKABLE QString requestUpdateDownload(const QString &releaseId);
    Q_INVOKABLE QString requestUpdateCancel(const QString &downloadId);
    Q_INVOKABLE QString requestUpdatePreflight(const QString &releaseId);
    Q_INVOKABLE QString requestUpdateApply(const QString &releaseId, const QString &preflightId, bool allowDisconnect);
    Q_INVOKABLE bool openUpdateRelease();
    void notifySystemResume();
    Q_INVOKABLE void checkUpdate();
    Q_INVOKABLE void downloadUpdate();
    Q_INVOKABLE void cancelUpdate();
    Q_INVOKABLE void prepareUpdate();
    Q_INVOKABLE void applyUpdate(bool allowDisconnect = false);
    Q_INVOKABLE void setSuperScreenOnConnect(const QString &peerId, bool enabled);
    Q_INVOKABLE void setClipboardSync(const QString &id, bool enabled);
    Q_INVOKABLE void setFileTransfer(const QString &id, bool enabled);
    Q_INVOKABLE void sendFiles(const QString &id, const QStringList &paths, const QString &destDir);
    Q_INVOKABLE QStringList pickFiles();
    void setDialogOwner(QWindow *owner) { dialogOwner = owner; }
    void setForegroundGrant(std::function<void(quint32)> grant) { grantForeground = std::move(grant); }
    Q_INVOKABLE void cancelTransfer();
    Q_INVOKABLE void listLocalDir(const QString &path);
    Q_INVOKABLE void listRemoteDir(const QString &deviceId, const QString &path);
    Q_INVOKABLE void remoteMkdir(const QString &deviceId, const QString &path);
    Q_INVOKABLE void remoteRename(const QString &deviceId, const QString &path, const QString &destination,
                                  const QString &conflictPolicy);
    Q_INVOKABLE void remoteDelete(const QString &deviceId, const QString &path, bool recursive);
    Q_INVOKABLE void uploadFilesV2(const QString &deviceId, const QStringList &localPaths,
                                   const QString &remoteDir, const QString &conflictPolicy);
    Q_INVOKABLE void downloadFilesV2(const QString &deviceId, const QStringList &remotePaths,
                                     const QString &localDir, const QString &conflictPolicy);
    Q_INVOKABLE void fileManagerTaskAction(const QString &deviceId, const QString &transferId, const QString &action);
    Q_INVOKABLE void clearFileManagerTasks(const QString &deviceId);
    Q_INVOKABLE bool selectFileManager(const QString &deviceId);
    Q_INVOKABLE void setFileManagerOpen(bool open);
    void open(const QString &stateDir, quintptr hostWindow = 0);
    void shutdown();
    bool waitForShutdown(int timeoutMs = shutdownGraceMs);
    QVariantList devices() const { return rows; }
    QString host() const { return hostObservable() ? hostText : QString{}; }
    QString message() const { return statusText; }
    QString closeMode() const { return mode; }
    bool closeModeConfigured() const { return configured; }
    QVariantMap viewerShortcuts() const { return shortcuts_; }
    Q_INVOKABLE QVariantMap defaultViewerShortcuts() const;
    Q_INVOKABLE QString recordViewerChord(int key, int modifiers) const;
    Q_INVOKABLE void setViewerShortcuts(const QVariantMap &values);
    QString themeMode() const { return theme; }
    bool hostClipboardAllowed() const { return hostClipboardAllowed_; }
    QString audioOutputDeviceId() const { return outputId_; }
    bool audioOutputsSupported() const { return outputsSupported_; }
    QVariantList audioOutputs() const { return outputs_; }
    QString audioOutputError() const { return outputError_; }
    QVariantMap audioOutputState() const { return outputState_; }
    QVariantMap viewportState() const { return viewportState_; }
    QVariantMap legacyViewport() const;
    Q_INVOKABLE void setViewportPrefs(const QString &expectedRevision, const QVariantMap &patch);
    // Native only. No process handle or caller-supplied PID is passed through QML.
    std::shared_ptr<void> viewerServer(const QVariantMap &descriptor) const;
    int audioVolume() const { return volume_; }
    bool experimentalFeatures() const { return experimentalFeatures_; }
    bool hudVisible() const { return hudVisible_; }
    bool audioMuted() const { return muted; }
    QVariantMap hostAudio() const { return hostAudioInfo; }
    bool hostAudioPending() const { return audioApplySequence || audioStopControl; }
    bool hostAudioWritable() const;
    Q_INVOKABLE void queryHostAudio();
    Q_INVOKABLE void applyHostAudio(const QString &mode, int crossDeviceConsentVersion);
    Q_INVOKABLE void stopHostAudio();
    QString bridgeMode() const { return backendMode; }
    bool serviceStartFailed() const { return serviceStartFailed_; }
    bool controllerAvailable() const { return valid && updateEnabled(); }
    bool available() const { return controllerAvailable(); }
    bool hostObservable() const { return observable && updateEnabled(); }
    bool hostManageable() const { return manageable && updateEnabled(); }
    bool ownedHostAvailable() const { return backendMode == "resident" && hostManageable(); }
    bool preferencesAvailable() const { return prefsReady && updateEnabled(); }
    bool hideOnWindowClose() const { return preferencesAvailable() && configured && mode == "hide"; }
    bool busy() const;
    bool refreshing() const;
    QVariantList viewerSessions() const { return viewerRows; }
    bool hasActiveViewer() const;
    bool canDisconnect() const { return hostManageable() && disconnectAllowed; }
    bool canRevokeControl() const { return canDisconnect() && policy == "allowed"; }
    QString controlPolicy() const { return hostManageable() ? policy : QStringLiteral("unavailable"); }
    QString inboundStatus() const;
    Q_INVOKABLE void setControlPolicy(const QString &value);
    Q_INVOKABLE void setDefaultControlPolicy(const QString &value);
    Q_INVOKABLE void refresh();
    Q_INVOKABLE void startDevice(const QString &id, bool readOnly = false);
    Q_INVOKABLE void stopViewer();
    Q_INVOKABLE void stopViewerFor(const QString &deviceId);
    Q_INVOKABLE void setFocusedViewer(const QString &deviceId);
    QVariantMap remoteHostUpdate() const { return viewers.value(primaryViewer).update; }
    Q_INVOKABLE bool requestRemoteHostUpdate();
    bool requestViewerUpdate(const QString &session, qint64 generation);
    Q_INVOKABLE void revealDevice(const QString &id);
    Q_INVOKABLE void disconnectSession();
    Q_INVOKABLE void setMediaPrefs(QString deviceId, QVariantMap prefs);
    Q_INVOKABLE void listAudioOutputs();
    Q_INVOKABLE void setAudioOutput(const QString &deviceId);
    Q_INVOKABLE void setAudioVolume(int volume);
    Q_INVOKABLE void setExperimentalFeatures(bool enabled);
    Q_INVOKABLE void setHudVisible(bool visible);
    Q_INVOKABLE void setAudioMuted(bool muted);
    Q_INVOKABLE void setCloseMode(const QString &value);
    Q_INVOKABLE void setThemeMode(const QString &value);
    Q_INVOKABLE void setHostClipboardAllowed(bool enabled);
signals:
    void cacheActionFinished(bool ok, const QString &message);
    void firewallActionFinished(bool ok, const QString &message);
    void serviceActionFinished(bool ok, const QString &message);
    void peerActionFinished(const QString &op, bool ok, const QString &message);
    void hostAccessChanged();
    void groupVaultCreated(const QString &secretKey, const QString &vaultJson);
    void groupActionFinished(const QString &op, bool ok, const QString &message);
    void bridgeRestarted();
    void viewerSessionsChanged();
    void viewerSessionStarted(QVariantMap descriptor);
    void viewerSessionEndedFor(QString deviceId);
    void viewerSessionEnded();
    void remoteHostUpdateChanged();
    void viewerUpdateChanged(QString session, qint64 generation, QVariantMap status);
    void changed();
    void stateChanged();
    void hostAudioChanged();
    void signalImportPreviewed(bool ok, const QVariantMap &preview, const QString &error);
    void signalConfigExported(bool ok, const QString &jsonText, const QString &error);
    void signalOperationFailed(const QString &error);
    void preferenceFinished(const QString &op, bool ok);
    void devicesChanged();
    void assistStateChanged();
    void fileManagerDirReady(QVariantMap listing);
    void fileManagerOpFinished(QString op, bool ok, QString message);
    void updatePreflightReady(QVariantMap preflight);
    void boundUpdatePreflightReady(QString requestId, QVariantMap preflight);
    void updateOperationReceipt(QVariantMap receipt);
    void updateLaunching();
    void shutdownComplete();
private:
    void action(QJsonObject req, bool requireInbound = false);
    QString submitUpdate(QJsonObject req);
    bool validUpdateRequest(const QJsonObject &req) const;
    void rejectUpdate(const QJsonObject &req, const QString &status);
    void resetUpdateSession(const QString &status);
    void dispatchNext();
    void flushUpdateControls();
    void fileManagerAction(QJsonObject req);
    void flushFileManagerQueue();
    void publishFileManagerResult(const QJsonObject &reply, const QString &finished);
    void updatePollInterval();
    bool allowed(const QJsonObject &req) const;
    void writeRequest(QJsonObject req);
    void readReply();
    bool applyReply(const QJsonObject &reply, bool committing, const QVariantMap &nextUpdate);
    bool applyAudioOutput(const QJsonObject &reply);
    void requestHostAudio(const QString &intent, int consent = 0);
    bool applyAppInfo(const QJsonObject &reply, const QVariantMap &nextUpdate);
    void fail(const QString &message);
    void recycleBridge();
    void ended(int code, QProcess::ExitStatus status);
    void forceStop();
    bool finishShutdown();
    QProcess child;
    std::shared_ptr<void> childProcess_;
    QVariantMap viewportState_;
    quintptr workbenchHwnd_ = 0;
    QPointer<QWindow> dialogOwner;
    std::function<void(quint32)> grantForeground;
    QTimer poll, deadline, reap;
    enum class Recycle { None, Closing, Starting };
    Recycle recycle = Recycle::None;
    bool startRequested = false, childStarted = false, failedToStart = false;
    bool childFinished = false, forced = false;
    QProcess::ExitStatus exitStatus = QProcess::CrashExit;
    int exitCode = -1;
    std::optional<bool> shutdownVerdict;
    QByteArray buffer;
    QString pending, pendingSession, pendingDevice;
    struct ViewerEntry {
        QString device, pipe, offer;
        bool ephemeral = false;
        qint64 generation = 0;
        QVariantMap update;
    };
    // Keys are local, single-use session IDs. Attachment tokens never enter the model.
    QHash<QString, ViewerEntry> viewers;
    QVariantList viewerRows;
    QString primaryViewer;
    bool supportsViewerSet = false;
    QQueue<QString> viewerStops;
    QQueue<QJsonObject> viewerStarts;
    std::optional<QString> viewerFocus;
    QString sessionForDevice(const QString &device) const;
    void enqueueStop(const QString &session);
    bool syncViewers(const QJsonObject &reply, const QSet<QString> &devices);
    void clearViewers();
    static void readViewerUpdate(ViewerEntry &entry, const QJsonObject &descriptor);
    QString configSecret; // only until the config reply has been filtered
    QJsonObject queued, deferredClose;
    // Only the identities and flags needed to correlate a reply survive a write.
    QJsonObject activeUpdate, automationSlot, cancelSlot, probeSlot;
    QString epoch, permitId;
    qint64 permitExpiryMs = 0;
    bool schemaOffered = false, resumePending = false, checkPending = false, flushing = false;
    bool negotiated() const { return updateInfo.value("updateNegotiated").toBool(); }
    bool queuedRequiresInbound = false;
    QVariantList rows;
    QVariantList controllerRows;
    QVariantMap inboundInfo, groupInfo;
    void setHostAccess(const QJsonObject &reply = {});
    QVariantMap transferInfo;
    QVariantMap fileManagerInfo;
    QQueue<QJsonObject> fileManagerQueue;
    QString fileManagerSession;
    bool fileManagerOpen = false;
    const QString version = QStringLiteral(LANDREMOTE_VERSION);
    QString commit = QStringLiteral(LANDREMOTE_COMMIT);
    bool installed = false, running = false;
    QJsonObject policyInfo;
    QVariantMap updateInfo;
    QVariantMap diagInfo;
    QVariantMap diagResult{{"lastExportPath", QString{}}, {"lastUploadRef", QString{}},
                           {"sizeBytes", 0}, {"message", QString{}}, {"error", QString{}}};
    bool getDiagPending = false;
    bool diagUploading = false;
    bool finishDiagUpload(const QJsonObject &reply);
    bool applyDiag(const QJsonObject &reply);
    QVariantMap cacheData, firewallData;
    bool cachePending = false, firewallPending = false;
    QVariantMap signalInfo, probeInfo;
    QVariantMap pairInfo;
    QVariantMap assistInfo;
    void setAssistState(const QJsonObject &state = {});
    QVariantMap readAssistClipboard(bool newOnly);
    QString lastSelfCopiedInvite_, lastSelfCopiedId_, lastSelfCopiedCode_, lastAppliedInvite_;
    bool cancelPairPending = false;
    QTimer probePoll;
    bool cancelProbePending = false, getSignalPending = false;
    void applySignal(const QJsonObject &reply);
    void signalFailure(const QString &op, const QString &error);
    bool handoffCommitted = false;
    QString outputId_, outputError_;
    bool outputsSupported_ = false, outputRefreshPending_ = false;
    QVariantList outputs_;
    QVariantMap outputState_;
    QVariantMap hostAudioInfo;
    quint64 audioSequence = 0, audioApplySequence = 0;
    bool audioReading = false;
    QPointer<QProcess> audioStopControl;
    QTimer audioFollowUp;
    int audioPollsRemaining = 0;
    int volume_ = 100;
    bool experimentalFeatures_ = false;
    bool hudVisible_ = true;
    bool hostClipboardAllowed_ = true;
    bool muted = false;
    QString hostText, statusText = tr("正在启动本地服务…"), mode = QStringLiteral("exit");
    QVariantMap shortcuts_;
    QString theme = QStringLiteral("light");
    bool configured = false, prefsReady = false;
    QString policy = QStringLiteral("unavailable");
    int timeout;
    bool valid = false, failed = false, stopping = false;
    QString backendMode;
    bool serviceStartFailed_ = false;
    bool disconnectAllowed = false, observable = false, manageable = false;
};
