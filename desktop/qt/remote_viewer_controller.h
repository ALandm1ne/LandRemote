#pragma once
#include "viewer_pipe_client.h"
#include "remote_viewer_win.h"
#include "drop_snapshot.h"
#include <QElapsedTimer>
#include <QPointer>
#include <QDeadlineTimer>
#include <QTimer>
#include <QUrl>

namespace media {
// The desktop bridge and viewer pipe publish the same render-route fields.
bool validAudioRoute(const QJsonObject &route);
}

class Bridge;

class RemoteViewerController : public QObject {
    Q_OBJECT
    Q_PROPERTY(QVariantMap shortcuts READ shortcuts WRITE setShortcuts NOTIFY shortcutsChanged)
    Q_PROPERTY(QVariantMap session READ session NOTIFY changed)
    Q_PROPERTY(QVariantMap remoteHostUpdate READ remoteHostUpdate NOTIFY changed)
    Q_PROPERTY(QVariantMap display READ display NOTIFY changed)
    Q_PROPERTY(bool superScreenSupported READ superScreenSupported NOTIFY changed)
    Q_PROPERTY(bool superScreenActive READ superScreenActive NOTIFY changed)
    Q_PROPERTY(bool superScreenBusy READ superScreenBusy NOTIFY changed)
    Q_PROPERTY(QString superScreenError READ superScreenError NOTIFY changed)
    Q_PROPERTY(bool clipboardControlsSupported READ clipboardControlsSupported NOTIFY changed)
    Q_PROPERTY(bool clipboardEnabled READ clipboardEnabled NOTIFY changed)
    Q_PROPERTY(bool clipboardEffective READ clipboardEffective NOTIFY changed)
    Q_PROPERTY(bool clipboardAvailable READ clipboardAvailable NOTIFY changed)
    Q_PROPERTY(QString clipboardReason READ clipboardReason NOTIFY changed)
    Q_PROPERTY(QString clipboardStatusText READ clipboardStatusText NOTIFY changed)
    Q_PROPERTY(QString clipboardError READ clipboardError NOTIFY changed)
    Q_PROPERTY(bool audioOutputControlsSupported READ audioOutputControlsSupported NOTIFY changed)
    Q_PROPERTY(QVariantMap audioOutputState READ audioOutputState NOTIFY changed)
    Q_PROPERTY(QVariantMap media READ media NOTIFY changed)
    Q_PROPERTY(bool hudVisible READ hudVisible NOTIFY changed)
    Q_PROPERTY(double hudOpacity READ hudOpacity WRITE setHudOpacity NOTIFY changed)
    Q_PROPERTY(QVariantMap telemetry READ telemetry NOTIFY changed)
    Q_PROPERTY(QVariantMap monitor READ monitor NOTIFY monitorChanged)
    Q_PROPERTY(int monitorRefreshHz READ monitorRefreshHz NOTIFY monitorChanged)
    Q_PROPERTY(QString error READ error NOTIFY changed)
    Q_PROPERTY(bool localUiActive READ localUiActive WRITE setLocalUiActive NOTIFY localUiChanged)
    Q_PROPERTY(bool localCursorOverlay READ localCursorOverlay WRITE setLocalCursorOverlay NOTIFY changed)
    Q_PROPERTY(bool cursorInVideo READ cursorInVideo NOTIFY changed)
    Q_PROPERTY(bool relativeMouseSupported READ relativeMouseSupported NOTIFY changed)
    Q_PROPERTY(bool relativeMouseActive READ relativeMouseActive NOTIFY changed)
    Q_PROPERTY(bool gamepadAvailable READ gamepadAvailable NOTIFY changed)
    Q_PROPERTY(QString gamepadReason READ gamepadReason NOTIFY changed)
    Q_PROPERTY(bool gamepadEnabled READ gamepadEnabled WRITE setGamepadEnabled NOTIFY changed)
    Q_PROPERTY(int localGamepadCount READ localGamepadCount NOTIFY changed)
    Q_PROPERTY(QString scaleMode READ scaleMode WRITE setScaleMode NOTIFY viewportChanged)
    Q_PROPERTY(bool edgePanEnabled READ edgePanEnabled WRITE setEdgePanEnabled NOTIFY viewportChanged)
    Q_PROPERTY(bool pannable READ pannable NOTIFY viewportChanged)
    Q_PROPERTY(bool manualZoom READ manualZoom NOTIFY viewportChanged)
    Q_PROPERTY(double effectiveScale READ effectiveScale NOTIFY viewportChanged)
    Q_PROPERTY(bool is1To1PixelExact READ is1To1PixelExact NOTIFY viewportChanged)
    Q_PROPERTY(bool safetyVeil READ safetyVeil NOTIFY viewportChanged)
    Q_PROPERTY(QVariantMap viewportInfo READ viewportInfo NOTIFY viewportChanged)
    Q_PROPERTY(QVariantMap viewportSettings READ viewportSettings NOTIFY viewportSettingsChanged)
    Q_PROPERTY(qreal windowDpr READ windowDpr NOTIFY monitorChanged)
    Q_PROPERTY(QPointF scrollSize READ scrollSize NOTIFY viewportChanged)
    Q_PROPERTY(QPointF scrollPosition READ scrollPosition NOTIFY viewportChanged)
public:
    explicit RemoteViewerController(QObject *parent = nullptr);
    ~RemoteViewerController();
    QVariantMap shortcuts() const { return shortcuts_; }
    void setShortcuts(const QVariantMap &values);
    static void registerTypes();
    Q_INVOKABLE bool open(QQuickWindow *window, landremote::render::D3D11SurfaceItem *surface, QVariantMap descriptor);
    Q_INVOKABLE void closeSession(bool forUpdate = false);
    Q_INVOKABLE bool requestRemoteHostUpdate();
    QVariantMap remoteHostUpdate() const;
    Q_INVOKABLE void toggleFullscreen();
    Q_INVOKABLE void syncTheme();
    Q_INVOKABLE void pointer(QString kind, QPointF point, int button=0, bool down=false, int wheelX=0, int wheelY=0);
    bool drop(const QList<QUrl> &urls, QPointF point, quint64 eventRevision);
    Q_INVOKABLE QString beginDrop();
    Q_INVOKABLE void cancelDrop() { dropSnapshot_.reset(); }
    Q_INVOKABLE bool drop(const QList<QUrl> &urls, QPointF point);
    Q_INVOKABLE void edgePanAt(QPointF point);
    Q_INVOKABLE void stopEdgePan();
    Q_INVOKABLE void pointerExited() { stationaryPointer_.reset(); stopEdgePan(); }
    bool safetyVeil() const;
    QVariantMap viewportInfo() const;
    QVariantMap viewportSettings() const;
    qreal windowDpr() const { return window_ ? window_->effectiveDevicePixelRatio() : 1; }
    Q_INVOKABLE void setDefaultWindowed(bool enabled);
    Q_INVOKABLE void setRememberWindowBounds(bool enabled);
    Q_INVOKABLE void resetViewportOverrides();
    QString scaleMode() const;
    void setScaleMode(const QString &mode);
    bool edgePanEnabled() const { return edgePanEnabled_; }
    void setEdgePanEnabled(bool enabled);
    bool pannable() const { return layout_.isPannableX || layout_.isPannableY; }
    bool manualZoom() const { return zoom_ != 1; }
    double effectiveScale() const { return layout_.effectiveScale; }
    bool is1To1PixelExact() const;
    quint64 geometryRevision() const { return layout_.revision; }
    const auto &viewportLayout() const { return layout_; }
    QPointF scrollSize() const;
    QPointF scrollPosition() const;
    Q_INVOKABLE void setScrollPosition(double x, double y);
    Q_INVOKABLE void resetPan();
    Q_INVOKABLE void panByDelta(double dx, double dy);
    Q_INVOKABLE void zoomAt(double factor, QPointF anchor);
    Q_INVOKABLE bool edgePanStep(QPointF point);
    Q_INVOKABLE void setMuted(bool muted);
    Q_INVOKABLE void applyMediaPrefs(QVariantMap change);
    bool audioOutputControlsSupported() const { return audioOutputControls_; }
    QVariantMap audioOutputState() const { return output_.toVariantMap(); }
    Q_INVOKABLE void listAudioOutputs();
    Q_INVOKABLE void setAudioOutput(const QVariant &deviceId);
    Q_INVOKABLE void setAudioVolume(int volume);
    Q_INVOKABLE void setHudPrefs(bool visible, bool expanded, double posX, double posY);
    Q_INVOKABLE void setHudVisible(bool visible);
    bool hudVisible() const { return hudVisible_; }
    double hudOpacity() const { return hudOpacity_; }
    void setHudOpacity(double opacity);
    QVariantMap media() const { return media_.toVariantMap(); }
    Q_INVOKABLE void sas();
    Q_INVOKABLE void applyDisplay(QVariantMap change);
    Q_INVOKABLE void restoreDisplay();
    Q_INVOKABLE void setSuperScreen(bool enabled);
    Q_INVOKABLE void setClipboardSyncEnabled(bool enabled);
    bool clipboardControlsSupported() const { return clipboardControls_; }
    bool clipboardEnabled() const { return clipboardSave_.isActive() ? !clipboardEnabled_ : clipboardEnabled_; }
    bool clipboardEffective() const { return control() && !closing_ && clipboardState_["effective"].toBool(); }
    bool clipboardAvailable() const;
    QString clipboardReason() const;
    QString clipboardStatusText() const;
    QString clipboardError() const { return clipboardError_; }
    bool superScreenSupported() const { return display_["state"].toObject()["superScreenSupported"].toBool(); }
    bool superScreenActive() const { return display_["state"].toObject()["superScreenActive"].toBool(); }
    bool superScreenBusy() const { return superScreenBusy_; }
    QString superScreenError() const { return superScreenBusy_ || !superScreenError_.isEmpty() ? superScreenError_ : display_["state"].toObject()["superScreenError"].toString(); }
    QVariantMap session() const { return session_.toVariantMap(); }
    QVariantMap display() const { return display_.toVariantMap(); }
    QVariantMap telemetry() const;
    QVariantMap monitor() const;
    int monitorRefreshHz() const { return monitorRefreshHz_; }
    QString error() const { return error_; }
    bool localUiActive() const { return localUi_; }
    void setLocalUiActive(bool active);
    bool localCursorOverlay() const { return localCursorOverlay_; }
    void setLocalCursorOverlay(bool enabled);
    bool cursorInVideo() const { return cursorInVideo_; }
    bool relativeMouseSupported() const { return relativeMouseSupported_; }
    bool relativeMouseActive() const { return mouseMode_ == MouseMode::Locked; }
    bool gamepadAvailable() const { return gamepadAvailable_; }
    QString gamepadReason() const { return gamepadReason_; }
    bool gamepadEnabled() const { return gamepadEnabled_; }
    int localGamepadCount() const { return localGamepadCount_; }
    Q_INVOKABLE void toggleRelativeMouse();
    Q_INVOKABLE void setGamepadEnabled(bool enabled);
    static QJsonObject displayPayload(QJsonObject preference, QJsonObject change, QJsonObject monitor);
    std::optional<QPointF> normalized(QPointF point) const;
signals:
    void changed();
    void viewportChanged();
    void viewportSettingsChanged();
    void monitorChanged();
    void shortcutsChanged();
    void localUiChanged();
    void closeRequested();
    void revealRequested();
private slots:
    void setMonitorRefreshHz(int hz);
    void displayTimedOut();
private:
    friend class ViewportSurfaceTest;
    friend class ViewerPipeTest;
    bool eventFilter(QObject *watched, QEvent *event) override;
    void workspaceChanged(bool pending);
    void applyScaleMode(landremote::render::ScaleMode mode);
    void receiveViewportState(const QJsonObject &state);
    void editViewport(const QJsonObject &fields);
    void applyViewportSettings();
    void sendViewportPatch();
    bool workspacePending_ = false;
    bool viewportControls_ = false, viewportReady_ = false;
    bool defaultWindowed_ = true, rememberBounds_ = true;
    std::optional<landremote::render::ScaleMode> preferredMode_;
    QJsonObject viewportState_, sentViewportPatch_, queuedViewportPatch_;
    QString viewportError_;
    void watchScreen(QScreen *screen);
    int decoderFrameRate() const;
    void updateDecoderFrameRate();
    void handle(viewer::Message type, QJsonObject object, qint64 receivedMs = 0);
    void presented(landremote::render::FrameMeta meta);
    void clearLiveStats();
    void resetDisplay();
    void updateInput();
    void clearInput();
    void updateGameInput();
    void releaseRelativeMouse();
    void pauseGamepad();
    void pollGamepad();
    void receiveGameState(const QJsonObject &state, qint64 receivedMs);
    void resetGameCapabilities();
    enum class MouseMode { Off, WaitingFrame, WaitingHost, Locked };
    MouseMode mouseMode_ = MouseMode::Off;
    qint64 mouseRequestedAt_ = 0;
    bool relativeMouseSupported_ = false;
    bool gamepadAvailable_ = false, gamepadEnabled_ = false;
    QString gamepadReason_;
    int localGamepadCount_ = 0;
    QTimer mouseTimeout_, padPoll_;
    struct LocalGamepad;
    std::unique_ptr<LocalGamepad> pad_;
    void hidden();
    void displayChanging();
    void panKey(Shortcut cmd, bool down);
    void panTick();
    void stopPan();
    bool edgePanStep(QPointF point, double seconds);
    landremote::render::ViewportLayout visibleLayout() const;
    std::optional<viewer::DropSnapshot> currentDrop() const;
    std::optional<viewer::DropSnapshot> dropSnapshot_;
    viewer::PresentationIdentity identity_;
    quint64 sourceRevision_ = 1, displayRevision_ = 1, focusGeneration_ = 1;
    QTimer panTimer_;
    QElapsedTimer panClock_;
    Shortcut heldPan_ = Shortcut::none;
    std::optional<QPointF> edgePoint_, stationaryPointer_;
    std::optional<landremote::decoder::ViewportRequest> inFlight_, latestIntent_;
    std::optional<landremote::render::FPoint> desiredPan_;
    bool active() const;
    bool control() const;
    QPointer<QQuickWindow> window_;
    QPointer<landremote::render::D3D11SurfaceItem> surface_;
    std::optional<QPointF> dropPoint_;
    QVariantMap shortcuts_;
    ShortcutMap bindings_;
    std::unique_ptr<RemoteViewerWin> win_;
    void installDecoder(Microsoft::WRL::ComPtr<ID3D11Device> device);
    void startPipe(Microsoft::WRL::ComPtr<ID3D11Device> device = {});
    void retireDecoder();
    void sceneInvalidated();
    bool checkDecoderDevice();
    void decoderFailed(quint64 generation, HRESULT code, landremote::decoder::DecoderFailure failure);
    void refreshViewport();
    void publishViewport();
    void acknowledgeViewport(const landremote::render::AppliedViewport &shown);
    void setPan(landremote::render::FPoint pan);
    std::optional<landremote::render::AppliedViewport> inputViewport() const;
    std::optional<QPointF> mapPoint(const landremote::render::ViewportLayout &layout, QPointF point) const;
    bool sendDrop(const QList<QUrl> &urls, QPointF point, const viewer::DropSnapshot &target);
    std::mutex decoderMutex_;
    quint64 decoderGeneration_ = 0; // GUI thread, including delivery of queued worker callbacks
    std::optional<QDeadlineTimer> sceneDeadline_;
    QMetaObject::Connection sceneReady_, sceneLost_;
    QMetaObject::Connection refreshChanged_;
    int monitorRefreshHz_ = 0;
    std::unique_ptr<landremote::decoder::RemoteVideoDecoder> decoder_;
    std::unique_ptr<viewer::ViewerPipeClient> pipe_;
    bool pipeV2_ = false;
    QString hevc444Cap_ = QStringLiteral("unsupported");
    QString pipePath_;
    QJsonObject pendingHello_, pathStats_;
    // Written on the GUI thread under decoderMutex_, read by the pipe reader.
    std::optional<landremote::decoder::VideoStreamConfig> activeConfig_;
    landremote::render::FrameMeta last_;
    QJsonObject pendingPrefs_; // Latest full edit until Go echoes it or reports a failure.
    QJsonObject media_, session_, display_, telemetry_, chosenPreference_;
    QPointer<Bridge> updateBridge_;
    QString viewerSessionId_;
    qint64 updateGeneration_ = 0;
    QVariantMap remoteUpdate_;
    QString error_;
    QRect windowed_, windowedPx_;
    bool wasMaximized_ = false;
    struct WindowedPan {
        landremote::render::FPoint pan;
        landremote::render::ScaleMode mode;
        QSize remote, canvas;
        double zoom;
        quint64 sourceRevision, displayRevision;
        bool restoring = false;
    };
    std::optional<WindowedPan> savedWindowedPan_;
    QTimer heartbeat_;
    QTimer resizeTimer_;
    landremote::decoder::ViewportRequest viewport_;
    landremote::render::ViewportLayout layout_;
    landremote::render::ScaleMode mode_ = landremote::render::ScaleMode::Fit;
    std::optional<landremote::render::FPoint> fillPan_;
    double zoom_ = 1;
    bool edgePanEnabled_ = false, changingViewport_ = false;
    QDeadlineTimer sasDeadline_;
    QSize expectedSize_;
    bool requestedReadOnly_ = true;
    bool hudVisible_ = true;
    double hudOpacity_ = 0.75;
    bool hudVisibleInitialized_ = false;
    bool localCursorOverlay_ = false;
    bool cursorInVideo_ = false;
    bool localUi_ = false, canCapture_ = false, leaseActive_ = false, pendingSas_ = false;
    // Count connected transitions, not decoder restarts or repeated snapshots.
    qint64 generation_ = 0;
    QTimer displayTimeout_;
    int awaitingDisplayReceipt_ = 0;
    bool outstandingDisplay_ = false;
    bool superScreenBusy_ = false;
    QString superScreenError_;
    QJsonObject output_;
    qint64 outputRequest_ = 0;
    bool audioOutputControls_ = false;
    bool clipboardControls_ = false, clipboardEnabled_ = false;
    QJsonObject clipboardState_;
    QTimer clipboardSave_;
    QString clipboardError_;
    bool transition_ = false, resultReceived_ = false, closing_ = false;
};
