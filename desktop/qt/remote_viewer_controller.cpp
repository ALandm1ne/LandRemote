#include "remote_viewer_controller.h"
#include "viewer_surface.h"
#include "frameless_win.h"
#include <QtQml/qqml.h>
#include "media_prefs.h"
#include <QDropEvent>
#include <QJsonArray>
#include <QFileInfo>
#include <QGuiApplication>
#include <QPlatformSurfaceEvent>
#include <QScreen>
#include <QScopedValueRollback>
#include <QSettings>
#include <d3d10.h>
#include <algorithm>
#include <limits>
#include <utility>

using namespace viewer;
using namespace landremote;
using render::ScaleMode;
using Microsoft::WRL::ComPtr;

namespace {
constexpr auto localCursorOverlayKey = "viewer/localCursorOverlay";
constexpr auto hudOpacityKey = "viewer/hudOpacity";
constexpr auto scaleModeKey = "viewer/scaleMode";
constexpr auto edgePanKey = "viewer/edgePanEnabled";
constexpr int sceneReplacementMs = 2000;

std::optional<ScaleMode> parseMode(const QString &mode)
{
    if (mode == "fit") return ScaleMode::Fit;
    if (mode == "actual_1to1") return ScaleMode::Actual1To1;
    if (mode == "fill") return ScaleMode::Fill;
    return {};
}

// The existing wheel zoom and zoom anchor operate on a scaled pixel grid.
// Convert that grid's snapped crop back to remote pixels before blit/hit test.
render::ViewportLayout zoomLayout(const decoder::ViewportRequest &request, double zoom)
{
    const auto frame = request.remote;
    const auto grid = QSize(qRound(frame.width() * zoom), qRound(frame.height() * zoom));
    auto layout = render::ComputeViewportLayout(grid.width(), grid.height(),
        request.canvas.width(), request.canvas.height(), request.dpr, ScaleMode::Actual1To1,
        request.pan, request.revision);
    if (layout.sourceRectPx.isEmpty()) return layout;
    const double x = double(frame.width()) / grid.width(), y = double(frame.height()) / grid.height();
    auto &s = layout.sourceRectPx;
    s.x *= x;
    s.y *= y;
    s.width = std::min(s.width * x, frame.width() - s.x);
    s.height = std::min(s.height * y, frame.height() - s.y);
    layout.clampedPanPx = {layout.clampedPanPx.x * x, layout.clampedPanPx.y * y};
    layout.maxPanPx = {layout.maxPanPx.x * x, layout.maxPanPx.y * y};
    layout.remoteWidthPx = frame.width();
    layout.remoteHeightPx = frame.height();
    layout.effectiveScale = zoom;
    layout.is1To1PixelExact = false;
    return layout;
}
}

void RemoteViewerController::registerTypes()
{
    static const int surface = qmlRegisterType<ViewerSurface>("LandRemote.Viewer",1,0,"D3D11SurfaceItem");
    static const int controller = qmlRegisterType<RemoteViewerController>("LandRemote.Viewer",1,0,"RemoteViewerController");
    Q_UNUSED(surface); Q_UNUSED(controller);
}

RemoteViewerController::RemoteViewerController(QObject *parent) : QObject(parent)
{
    const auto settings = RemoteViewerWin::viewerSettings();
    mode_ = parseMode(settings.value(scaleModeKey).toString()).value_or(ScaleMode::Fit);
    edgePanEnabled_ = settings.value(edgePanKey).toString() == "1";
    localCursorOverlay_ = settings.value(localCursorOverlayKey, false).toBool();
    bool ok = false;
    const double opacity = settings.value(hudOpacityKey).toDouble(&ok);
    if (ok && qIsFinite(opacity)) hudOpacity_ = std::clamp(opacity, 0.2, 1.0);
    media_ = media::defaults();
    media_["audioVolume"] = 100;
    media_["hudVisible"] = true;
    media_["hudExpanded"] = false;
    media_["hudPosX"] = -1;
    media_["hudPosY"] = -1;
    media_["notice"] = "";
    displayTimeout_.setSingleShot(true);
    displayTimeout_.setInterval(25000); // Release capture, switch topology, then await the host reply.
    connect(&displayTimeout_, &QTimer::timeout, this, &RemoteViewerController::displayTimedOut);
    clipboardSave_.setSingleShot(true);
    clipboardSave_.setInterval(5000);
    connect(&clipboardSave_, &QTimer::timeout, this, [this] {
        clipboardError_ = tr("未收到剪贴板设置确认，请重试。");
        emit changed();
    });
    resizeTimer_.setSingleShot(true);
    resizeTimer_.setInterval(16);
    connect(&resizeTimer_, &QTimer::timeout, this, &RemoteViewerController::publishViewport);
    heartbeat_.setInterval(190);
    heartbeat_.setTimerType(Qt::PreciseTimer);
    connect(&heartbeat_, &QTimer::timeout, this, [this] {
        if (!checkDecoderDevice()) return;
        updateInput();
        if (win_) win_->syncLocks();
        if (pipe_ && last_.seq && leaseActive_ && active()) pipe_->sendReceipt(last_,true,true);
    });
}

RemoteViewerController::~RemoteViewerController() { closeSession(); }

void RemoteViewerController::syncTheme()
{
    if (window_ && window_->handle() && QGuiApplication::platformName() == "windows")
        Frameless::applyTheme(reinterpret_cast<HWND>(window_->winId()), window_->property("darkChrome").toBool());
}

bool RemoteViewerController::eventFilter(QObject *watched, QEvent *event)
{
    if (watched == window_ && surface_ && event->type() == QEvent::Drop) {
        // DropArea rounds item coordinates to logical integers. Retain the
        // window event's precision across a fractional-DPI title bar.
        dropPoint_ = surface_->mapFromScene(static_cast<QDropEvent *>(event)->position());
        QMetaObject::invokeMethod(this, [this] { dropPoint_.reset(); }, Qt::QueuedConnection);
    }
    if (watched == window_ && event->type() == QEvent::PlatformSurface) {
        if (static_cast<QPlatformSurfaceEvent *>(event)->surfaceEventType() == QPlatformSurfaceEvent::SurfaceCreated) {
            Frameless::attach(window_);
            syncTheme();
        } else {
            Frameless::detach(window_);
        }
    }
    return QObject::eventFilter(watched, event);
}

void RemoteViewerController::open(QQuickWindow *w, render::D3D11SurfaceItem *surface, QVariantMap descriptor)
{
    if (window_ || !w || !surface) return;
    hudVisible_ = true;
    hudVisibleInitialized_ = false;
    window_ = w;
    surface_ = surface;
    requestedReadOnly_ = descriptor.value("readOnly").toBool();
    pipeV2_ = QJsonValue::fromVariant(descriptor.value("pipeVersions")).toArray().contains(2);
    if (pipeV2_) media::mergeVideoPrefs(media_, {});
    audioOutputControls_ = QJsonValue::fromVariant(descriptor.value("audioOutputControls")).toBool();
    // The user can choose inherit/default before a device catalog is available.
    output_["supported"] = audioOutputControls_;
    clipboardControls_ = QJsonValue::fromVariant(descriptor.value("clipboardControls")).toBool();
    session_ = {{"phase","connecting"},{"readOnly",requestedReadOnly_}};
    // Query DeviceResource on the scene graph thread. Keep the device alive
    // across the queued handoff and throughout the decoder lifetime.
    sceneReady_ = connect(w,&QQuickWindow::sceneGraphInitialized,this,[this,w] {
        auto *ri = w->rendererInterface();
        if (ri->graphicsApi() != QSGRendererInterface::Direct3D11) {
            QMetaObject::invokeMethod(this, [this] {
                if (closing_) return;
                startPipe(); // A non-D3D scene can still reject a config explicitly.
                error_ = tr("无法初始化 D3D11 视频设备 (0x%1)").arg(quint32(E_NOINTERFACE),8,16,QChar('0'));
                emit changed();
            }, Qt::QueuedConnection);
            return;
        }
        ComPtr<ID3D11Device> device = static_cast<ID3D11Device *>(ri->getResource(w,QSGRendererInterface::DeviceResource));
        QMetaObject::invokeMethod(this,[this,device] { if (!closing_) installDecoder(device); },Qt::QueuedConnection);
    },Qt::DirectConnection);
    sceneLost_ = connect(w, &QQuickWindow::sceneGraphInvalidated, this,
                         &RemoteViewerController::sceneInvalidated, Qt::QueuedConnection);
    win_ = std::make_unique<RemoteViewerWin>(w, surface);
    w->installEventFilter(this);
    Frameless::attach(w);
    syncTheme();
    win_->setLocalCursorOverlay(localCursorOverlay_);
    win_->sizeToWorkArea();
    surface_->setActualSize(mode_ == ScaleMode::Actual1To1);
    refreshViewport();
    win_->key = [this](unsigned usage,bool down,int locks) {
        if (pipe_ && canCapture_) pipe_->send(Key,{{"usage",int(usage)},{"down",down},{"lockMask",locks},{"hasLockMask",true}});
    };
    win_->shortcutAction = [this](Shortcut cmd) {
        if (cmd == Shortcut::sas) sas();
        if (cmd == Shortcut::mute) setMuted(!session_["audioMuted"].toBool());
        if (cmd == Shortcut::fullscreen) QMetaObject::invokeMethod(this,&RemoteViewerController::toggleFullscreen,Qt::QueuedConnection);
    };
    connect(surface,&render::D3D11SurfaceItem::framePresented,this,&RemoteViewerController::presented);
    connect(surface,&render::D3D11SurfaceItem::viewportChanged,this,&RemoteViewerController::refreshViewport);
    connect(surface,&render::D3D11SurfaceItem::surfaceLost,this,&RemoteViewerController::hidden);
    connect(surface,&QQuickItem::activeFocusChanged,this,[this] {
        if (!surface_->hasActiveFocus()) clearInput();
        updateInput();
    });
    connect(w,&QWindow::activeChanged,this,[this] {
        if (!window_->isActive()) { pendingSas_ = false; clearInput(); }
        updateInput();
    });
    connect(w,&QWindow::visibilityChanged,this,[this] {
        if (!window_->isVisible() || window_->visibility() == QWindow::Minimized) hidden();
        else {
            if (sceneDeadline_) sceneDeadline_->setRemainingTime(sceneReplacementMs);
            refreshViewport();
        }
        updateInput();
    });
    connect(w,&QWindow::screenChanged,this,[this](QScreen *screen) {
        watchScreen(screen);
        refreshViewport();
        emit monitorChanged();
    });
    watchScreen(w->screen());
    pipe_ = std::make_unique<ViewerPipeClient>(
        [this](decoder::VideoAU au) {
            std::lock_guard lock(decoderMutex_);
            if (pipeV2_ && (!activeConfig_ || !activeConfig_->matches(au.configId, au.epoch))) return;
            if (decoder_) decoder_->submit(std::move(au));
        },
        [this](Message type,QJsonObject object) {
            if (type == SessionState && object["phase"] == "reconnecting") {
                std::lock_guard lock(decoderMutex_);
                if (decoder_) decoder_->reset();
            }
            QMetaObject::invokeMethod(this,[this,type,object] { if (!closing_) handle(type,object); },Qt::QueuedConnection);
        }, [this] {
            QMetaObject::invokeMethod(this,[this] {
                if (closing_) return;
                hidden();
                session_["controlAuthorized"] = false;
                session_["phase"] = "closed";
                clipboardSave_.stop();
                clipboardState_ = {};
                session_["audioAvailable"] = false;
                if (win_) win_->audioAvailable = false;
                resetDisplay();
                clearLiveStats();
                cursorInVideo_ = false;
                if (win_) win_->updateCursor({});
                error_ = tr("查看器管道已关闭");
                updateInput();
                emit changed();
            },Qt::QueuedConnection);
        });
    auto hello = win_->monitor();
    hello["version"] = pipeV2_ ? 2 : 1;
    hello["mediaControls"] = true;
    hello["appliedMedia"] = true;
    // Older bridges reject unknown Hello fields.
    if (audioOutputControls_) hello["audioOutputControls"] = true;
    if (clipboardControls_) hello["clipboardControls"] = true;
    hello["controllerRefreshHz"] = monitorRefreshHz_;
    hello["token"] = descriptor.value("token").toString();
    pipePath_ = descriptor.value("pipeName").toString();
    pendingHello_ = hello;
    // v2 probes Quick's actual device after sceneGraphInitialized.
    if (!pipeV2_ || w->rendererInterface()->graphicsApi() != QSGRendererInterface::Direct3D11)
        startPipe();
    heartbeat_.start();
    emit changed();
    emit monitorChanged();
}

void RemoteViewerController::startPipe(ComPtr<ID3D11Device> device)
{
    if (pendingHello_.isEmpty() || closing_) return;
    pipe_->start(pipePath_, std::exchange(pendingHello_, QJsonObject{}), std::move(device));
}

void RemoteViewerController::installDecoder(ComPtr<ID3D11Device> device)
{
    retireDecoder();
    const auto generation = decoderGeneration_;
    HRESULT hr = E_NOINTERFACE;
    ComPtr<ID3D10Multithread> mt;
    if (device) {
        hr = device->GetDeviceRemovedReason();
        if (SUCCEEDED(hr)) hr = device.As(&mt);
    }
    if (SUCCEEDED(hr)) {
        mt->SetMultithreadProtected(TRUE);
        sceneDeadline_.reset();
        error_.clear();
        resizeTimer_.stop();
        std::lock_guard lock(decoderMutex_);
        decoder_ = std::make_unique<decoder::RemoteVideoDecoder>(device.Get(), surface_->feed(), [this,generation] {
            QMetaObject::invokeMethod(this,[this,generation] {
                if (!closing_ && generation == decoderGeneration_ && pipe_) pipe_->send(KeyframeRequest);
            },Qt::QueuedConnection);
        }, [this,generation](HRESULT code, decoder::DecoderFailure failure) {
            QMetaObject::invokeMethod(this,[this,generation,code,failure] {
                decoderFailed(generation, code, failure);
            },Qt::QueuedConnection);
        });
        decoder_->setViewport(viewport_);
        decoder_->setFrameRate(decoderFrameRate());
        if (activeConfig_ && !decoder_->configure(*activeConfig_, nullptr)) hr = DXGI_ERROR_UNSUPPORTED;
    }
    if (FAILED(hr)) {
        decoderFailed(generation, hr, decoder::DecoderFailure::Terminal);
        return;
    }
    if (!pendingHello_.isEmpty()) startPipe(device);
    else if (pipe_) pipe_->send(KeyframeRequest);
    emit changed();
}

void RemoteViewerController::sceneInvalidated()
{
    if (closing_ || !checkDecoderDevice()) return;
    // Invalidation can overtake a worker error before DXGI exposes a removal
    // reason. Retire now and bound the wait for Quick to supply a new device.
    if (decoder_) sceneDeadline_.emplace(sceneReplacementMs);
    retireDecoder();
    if (surface_) (void)surface_->feed()->clear();
    hidden();
}

bool RemoteViewerController::checkDecoderDevice()
{
    HRESULT hr = S_OK;
    if (decoder_) {
        // A static desktop may have no MFT calls to observe a driver reset.
        hr = decoder_->deviceStatus();
    } else if (sceneDeadline_ && sceneDeadline_->hasExpired() && window_ &&
               window_->isVisible() && window_->visibility() != QWindow::Minimized) {
        hr = HRESULT_FROM_WIN32(ERROR_TIMEOUT);
    }
    if (SUCCEEDED(hr)) return true;
    decoderFailed(decoderGeneration_, hr, decoder::DecoderFailure::Terminal);
    return false;
}

void RemoteViewerController::decoderFailed(quint64 generation, HRESULT code, decoder::DecoderFailure failure)
{
    if (closing_ || generation != decoderGeneration_) return;
    error_ = tr("视频解码失败 (0x%1)").arg(quint32(code),8,16,QChar('0'));
    if (failure == decoder::DecoderFailure::Recovering) {
        emit changed();
        return;
    }
    // The D3D11 device belongs to Quick. End this session explicitly instead
    // of reopening an MFT against a device that cannot be used again.
    session_["controlAuthorized"] = false;
    session_["phase"] = "closed";
    closeSession();
    emit changed();
    emit closeRequested();
}

QString RemoteViewerController::scaleMode() const
{
    if (mode_ == ScaleMode::Actual1To1) return "actual_1to1";
    if (mode_ == ScaleMode::Fill) return "fill";
    return "fit";
}

void RemoteViewerController::setScaleMode(const QString &name)
{
    const auto next = parseMode(name);
    if (!next || closing_) return;
    RemoteViewerWin::viewerSettings().setValue(scaleModeKey, name);
    if (*next == mode_ && !manualZoom()) return;
    savedWindowedPan_.reset();
    mode_ = *next;
    fillPan_.reset();
    if (surface_) {
        QScopedValueRollback guard(changingViewport_, true);
        surface_->setActualSize(false);
        if (mode_ == ScaleMode::Actual1To1) surface_->setActualSize(true);
    }
    refreshViewport();
}

void RemoteViewerController::setEdgePanEnabled(bool enabled)
{
    if (edgePanEnabled_ == enabled) return;
    edgePanEnabled_ = enabled;
    RemoteViewerWin::viewerSettings().setValue(edgePanKey, int(enabled));
    emit viewportChanged();
}

void RemoteViewerController::refreshViewport()
{
    if (closing_ || changingViewport_) return;
    QScopedValueRollback guard(changingViewport_, true);
    decoder::ViewportRequest next;
    if (surface_) {
        const auto *surface = surface_.data();
        next.canvas = surface->physicalSize();
        next.dpr = window_ ? window_->effectiveDevicePixelRatio() : 1;
        next.remote = {surface->frameWidth(), surface->frameHeight()};
        // Read-only wheel zoom and the existing scrollbar API can also
        // enter/leave actual-size mode. A manual zoom is never persisted.
        if (surface->actualSize()) mode_ = ScaleMode::Actual1To1;
        else if (mode_ == ScaleMode::Actual1To1) mode_ = ScaleMode::Fit;
        if (mode_ != ScaleMode::Fill) fillPan_.reset();
        if (next.remote != viewport_.remote) {
            fillPan_.reset();
            if (surface->actualSize() && !next.remote.isEmpty())
                surface_->setScrollPosition((1 - surface->hScrollSize()) / 2, (1 - surface->vScrollSize()) / 2);
        }
        // Both the title bar and window state can resize the canvas. Keep
        // the original offset through intermediate clamps (including zero).
        if (savedWindowedPan_ && !next.remote.isEmpty()) {
            const auto &saved = *savedWindowedPan_;
            const bool scrolled = surface->actualSize() && viewport_.pan && next.remote == viewport_.remote &&
                next.canvas == viewport_.canvas && next.dpr == viewport_.dpr &&
                (surface->panX() != viewport_.pan->x || surface->panY() != viewport_.pan->y);
            if (scrolled || saved.remote != next.remote || saved.mode != mode_ || saved.zoom != surface->zoomFactor()) {
                savedWindowedPan_.reset();
            } else if (saved.restoring && !next.canvas.isEmpty()) {
                if (mode_ == ScaleMode::Actual1To1)
                    surface_->setScrollPosition(saved.pan.x / next.remote.width(), saved.pan.y / next.remote.height());
                else
                    fillPan_ = saved.pan;
                if (saved.canvas == next.canvas) savedWindowedPan_.reset();
            }
        }
        if (surface->actualSize() && !next.remote.isEmpty()) next.pan = render::FPoint{surface->panX(), surface->panY()};
        else if (mode_ == ScaleMode::Fill) next.pan = fillPan_;
    }
    next.mode = mode_;
    next.revision = geometryRevision() + 1;
    const double zoom = surface_ ? surface_->zoomFactor() : 1;
    const bool resized = next.canvas != viewport_.canvas || next.dpr != viewport_.dpr;
    const bool samePan = (!next.pan && !viewport_.pan) || (next.pan && viewport_.pan &&
        next.pan->x == viewport_.pan->x && next.pan->y == viewport_.pan->y);
    if (!resized && next.remote == viewport_.remote && next.mode == viewport_.mode && samePan && zoom == zoom_) return;
    zoom_ = zoom;
    if (manualZoom()) next.overrideLayout = zoomLayout(next, zoom);
    layout_ = next.layoutFor(next.remote);
    if (fillPan_) next.pan = fillPan_ = layout_.clampedPanPx;
    viewport_ = next;
    if (resized) {
        // Coalesce intermediate QML widths/heights without starving a live resize.
        if (!resizeTimer_.isActive()) resizeTimer_.start();
    } else {
        resizeTimer_.stop();
        publishViewport();
    }
    emit viewportChanged();
}

void RemoteViewerController::publishViewport()
{
    if (viewport_.canvas.isEmpty()) return;
    std::lock_guard lock(decoderMutex_);
    if (decoder_) decoder_->setViewport(viewport_);
}

QPointF RemoteViewerController::scrollSize() const
{
    if (layout_.sourceRectPx.isEmpty()) return {1, 1};
    return {layout_.sourceRectPx.width / layout_.remoteWidthPx,
            layout_.sourceRectPx.height / layout_.remoteHeightPx};
}

QPointF RemoteViewerController::scrollPosition() const
{
    if (!pannable()) return {};
    return {layout_.clampedPanPx.x / layout_.remoteWidthPx,
            layout_.clampedPanPx.y / layout_.remoteHeightPx};
}

void RemoteViewerController::setScrollPosition(double x, double y)
{
    if (!qIsFinite(x) || !qIsFinite(y) || !pannable()) return;
    setPan({x * layout_.remoteWidthPx, y * layout_.remoteHeightPx});
}

void RemoteViewerController::setPan(render::FPoint pan)
{
    if (!surface_ || !pannable() || changingViewport_) return;
    savedWindowedPan_.reset();
    if (mode_ == ScaleMode::Actual1To1) {
        surface_->setScrollPosition(pan.x / layout_.remoteWidthPx, pan.y / layout_.remoteHeightPx);
    } else if (mode_ == ScaleMode::Fill) {
        fillPan_ = pan;
        refreshViewport();
    }
}

void RemoteViewerController::resetPan()
{
    savedWindowedPan_.reset();
    if (mode_ == ScaleMode::Fill) {
        fillPan_.reset();
        refreshViewport();
    } else {
        setPan({layout_.maxPanPx.x / 2, layout_.maxPanPx.y / 2});
    }
}

void RemoteViewerController::panByDelta(double dx, double dy)
{
    if (!pannable() || !qIsFinite(dx) || !qIsFinite(dy)) return;
    const auto delta = render::LogicalToPhysicalPx(layout_, {dx, dy});
    setPan(render::DragPanStep(layout_, delta.x, delta.y));
}

bool RemoteViewerController::edgePanStep(QPointF point)
{
    if (!edgePanEnabled_ || !pannable() || localUi_ || !last_.seq || closing_ ||
        !qIsFinite(point.x()) || !qIsFinite(point.y())) return false;
    const auto p = render::LogicalToPhysicalPx(layout_, {point.x(), point.y()});
    const auto pan = render::EdgeFollowPanStep(layout_, p.x, p.y, 40 * layout_.devicePixelRatio, 24);
    if (pan.x == layout_.clampedPanPx.x && pan.y == layout_.clampedPanPx.y) return false;
    setPan(pan);
    return true;
}

void RemoteViewerController::zoomAt(double factor, QPointF anchor)
{
    if (!surface_ || !qIsFinite(factor)) return;
    if (mode_ != ScaleMode::Fill) {
        surface_->zoomAt(factor, anchor);
        return;
    }
    // The base item's zoom anchor knows Fit and actual size. Fill exposes
    // a different subregion, so start from the normalized point on screen.
    const auto hit = normalized(anchor);
    if (!hit) return;
    {
        QScopedValueRollback guard(changingViewport_, true);
        surface_->zoomAt(factor, anchor);
        surface_->setScrollPosition(hit->x() - anchor.x() / surface_->contentWidth(),
                                    hit->y() - anchor.y() / surface_->contentHeight());
    }
    refreshViewport();
}

void RemoteViewerController::retireDecoder()
{
    ++decoderGeneration_;
    std::unique_ptr<decoder::RemoteVideoDecoder> old;
    {
        std::lock_guard lock(decoderMutex_);
        old = std::move(decoder_);
    }
}

QVariantMap RemoteViewerController::monitor() const { return win_ ? win_->monitor().toVariantMap() : QVariantMap{}; }

void RemoteViewerController::watchScreen(QScreen *screen)
{
    disconnect(refreshChanged_);
    if (closing_) return;
    const auto refresh = [this] {
        if (win_) setMonitorRefreshHz(win_->monitor().value("controllerRefreshHz").toInt());
    };
    if (screen) refreshChanged_ = connect(screen, &QScreen::refreshRateChanged, this, refresh);
    refresh();
}

void RemoteViewerController::setMonitorRefreshHz(int hz)
{
    if (monitorRefreshHz_ == hz) return;
    monitorRefreshHz_ = hz;
    if (pipe_ && !closing_ && session_["phase"] != "closed")
        pipe_->send(MonitorMetrics, {{"controllerRefreshHz", hz}});
    updateDecoderFrameRate();
    emit monitorChanged();
}

int RemoteViewerController::decoderFrameRate() const
{
    const int applied = telemetry_.value("effectiveFpsCap").toInt();
    if (applied > 0) return applied;
    const int requested = media_.value("fpsCap").toInt();
    if (requested > 0) return requested;
    return monitorRefreshHz_ > 0 ? monitorRefreshHz_ : LR_FPS;
}

void RemoteViewerController::updateDecoderFrameRate()
{
    std::lock_guard lock(decoderMutex_);
    if (decoder_) decoder_->setFrameRate(decoderFrameRate());
}
bool RemoteViewerController::active() const
{
    return !closing_ && !localUi_ && win_ && win_->foreground() && window_ && window_->isActive()
        && surface_ && surface_->hasActiveFocus() && window_->isExposed();
}
bool RemoteViewerController::control() const
{
    return session_["phase"] == "connected" && session_["controlAuthorized"].toBool() && !session_["readOnly"].toBool();
}

void RemoteViewerController::clearInput()
{
    leaseActive_ = false;
    canCapture_ = false;
    if (win_) win_->setCapture(false);
    if (pipe_) pipe_->sendClearInput();
}
void RemoteViewerController::hidden()
{
    if (pipe_) pipe_->sendReceipt(last_,false,false);
    last_ = {};
    if (win_) win_->setCanvasCursor(false);
    pendingSas_ = false;
    clearInput();
}

void RemoteViewerController::updateInput()
{
    const bool activeControl = control() && active();
    const bool enable = activeControl && leaseActive_;
    if (canCapture_ && !enable) clearInput();
    canCapture_ = enable;
    if (win_) {
        win_->setCapture(enable);
        win_->setCanvasCursor(activeControl && last_.seq);
    }
}

void RemoteViewerController::setLocalUiActive(bool value)
{
    if (localUi_ == value) return;
    localUi_ = value;
    if (value) { clearInput(); emit monitorChanged(); }
    else if (surface_) surface_->forceActiveFocus();
    updateInput();
    emit localUiChanged();
}

void RemoteViewerController::setHudOpacity(double opacity)
{
    if (!qIsFinite(opacity)) return;
    opacity = std::clamp(opacity, 0.2, 1.0);
    if (hudOpacity_ == opacity) return;
    hudOpacity_ = opacity;
    RemoteViewerWin::viewerSettings().setValue(hudOpacityKey, opacity);
    emit changed();
}

void RemoteViewerController::setLocalCursorOverlay(bool enabled)
{
    if (localCursorOverlay_ == enabled) return;
    localCursorOverlay_ = enabled;
    RemoteViewerWin::viewerSettings().setValue(localCursorOverlayKey, enabled);
    if (win_) win_->setLocalCursorOverlay(enabled);
    emit changed();
}

void RemoteViewerController::presented(render::FrameMeta meta)
{
    if (closing_ || sceneDeadline_ || !pipe_ || !meta.seq || session_["phase"] != "connected" || !window_->isExposed()) return;
    if (pipeV2_ && (!activeConfig_ || !activeConfig_->matches(meta.configId, meta.epoch))) return;
    if (meta.seq <= last_.seq) return;
    if (!last_.seq && win_) win_->sizeToWorkArea({meta.width, meta.height});
    last_ = meta;
    if (!error_.isEmpty()) { error_.clear(); emit changed(); }
    if (transition_ && resultReceived_ && (expectedSize_.isEmpty() || expectedSize_ == QSize(meta.width,meta.height))) transition_ = false;
    leaseActive_ = active();
    pipe_->sendReceipt(meta,true,leaseActive_);
    updateInput();
    if (pendingSas_ && canCapture_) {
        pendingSas_ = false;
        if (!sasDeadline_.hasExpired()) pipe_->send(SendSAS);
    }
}

QVariantMap RemoteViewerController::telemetry() const
{
    auto stats = telemetry_.toVariantMap();
    if (!pipeV2_ || session_["phase"] != "connected") return stats;
    const QString codec = activeConfig_ ? activeConfig_->codec : media_["activeCodec"].toString();
    const QString chroma = activeConfig_ ? activeConfig_->chroma : media_["activeChroma"].toString();
    stats["activeCodec"] = codec;
    stats["activeChroma"] = chroma;
    // A decoder restart can change the execution mode without a new config.
    stats["decoderMode"] = activeConfig_ && decoder_ && !closing_ ? decoder_->activeDecoderMode() : QString{};
    stats["hevc444Support"] = hevc444Cap_;
    if (!codec.isEmpty()) {
        QString label = codec == "h264" ? QStringLiteral("H.264") : codec.toUpper();
        if (chroma == "4:4:4") label += " " + chroma;
        stats["codec"] = label;
    }
    if (!pathStats_.isEmpty()) {
        for (auto i = pathStats_.begin(); i != pathStats_.end(); ++i) stats[i.key()] = i.value().toVariant();
        stats["bitrateKbps"] = stats["videoKbps"];
        if (stats["transport"].toString().isEmpty()) {
            const auto route = stats["route"].toString().toLower();
            stats["transport"] = route == "ipv6" ? QStringLiteral("IPv6")
                : route == "mesh" ? QStringLiteral("Mesh") : route.toUpper();
        }
    }
    return stats;
}

void RemoteViewerController::clearLiveStats()
{
    if (pipeV2_) {
        std::lock_guard lock(decoderMutex_);
        activeConfig_.reset();
        pathStats_ = {};
        media_.remove("activeCodec");
        media_.remove("activeChroma");
    }
    telemetry_.remove("codec");
    for (auto key : {"fps","bitrateKbps","rttMs","effectiveFpsCap","maxFpsForRes","h264Level","monitorRefreshHz"})
        telemetry_[key] = 0;
    telemetry_["capturePath"] = "unknown";
    telemetry_["rttKnown"] = false;
    telemetry_["transport"] = "";
    updateDecoderFrameRate();
}

void RemoteViewerController::resetDisplay()
{
    displayTimeout_.stop();
    awaitingDisplayReceipt_ = 0;
    outstandingDisplay_ = false;
    superScreenBusy_ = transition_ = resultReceived_ = false;
    superScreenError_.clear();
    expectedSize_ = {};
    display_ = {};
    chosenPreference_ = {};
    dropPoint_.reset();
}

void RemoteViewerController::displayTimedOut()
{
    if (closing_ || (!superScreenBusy_ && !outstandingDisplay_)) return;
    displayTimeout_.stop();
    const auto message = tr("未收到显示操作回执，请确认当前显示状态后重试。");
    if (superScreenBusy_) superScreenError_ = message;
    superScreenBusy_ = transition_ = resultReceived_ = false;
    // Keep counting receipts in transit. A retry must see its own receipt
    // before it can consume a final result, even if this request timed out.
    outstandingDisplay_ = false;
    chosenPreference_ = display_["preference"].toObject();
    display_["result"] = QJsonObject{{"ok",false},{"error",message}};
    // Request a fresh picture and the latest host snapshot. Never retry a switch.
    if (pipe_) pipe_->send(KeyframeRequest, {{"refreshDisplay",true},{"generation",generation_}});
    emit changed();
}

void RemoteViewerController::handle(Message type,QJsonObject o)
{
    switch (type) {
    case SessionState:
        if (o["phase"] == "connected" && session_["phase"] != "connected") {
            ++generation_;
            // Hello already probed Quick's device on the pipe thread.
            if (pipeV2_ && decoder_) {
                const auto support = decoder_->hevc444Support();
                if (!support.isEmpty()) hevc444Cap_ = support;
            }
            if (win_) win_->refreshHook();
        }
        if (o["phase"] != "connected") o["audioAvailable"] = false;
        session_ = o;
        if (requestedReadOnly_) session_["readOnly"] = true;
        if (win_) win_->audioAvailable = session_["audioAvailable"].toBool();
        if (o["phase"] != "connected") {
            clearLiveStats();
            hidden();
            resetDisplay();
        }
        updateInput();
        if (!control()) {
            clipboardSave_.stop();
            clipboardState_ = {};
            clipboardError_.clear();
            cursorInVideo_ = false;
            if (win_) win_->updateCursor({});
        }
        if (o["phase"] == "closed") emit closeRequested();
        break;
    case VideoConfig: {
        const auto cfg = parseVideoConfig(o);
        if (!cfg || !pipeV2_ || !pipe_) return;
        // Revoke the previous presentation lease before publishing a new identity.
        if (last_.seq) hidden();
        pathStats_ = {};
        telemetry_.remove("codec");
        media_.remove("activeCodec");
        media_.remove("activeChroma");
        QString reason = "decoder_open_failed";
        {
            std::lock_guard lock(decoderMutex_);
            activeConfig_.reset();
        }
        // The GUI owns decoder lifetime. Leave the reader free to drop stale
        // AUs and interrupt configuration on reconnect while the worker opens.
        const bool ok = decoder_ && decoder_->configure(*cfg, &reason);
        std::lock_guard lock(decoderMutex_);
        if (pipe_->sendConfigAck(cfg->configId, cfg->epoch, ok, reason) && ok) {
            activeConfig_ = cfg;
            media_["activeCodec"] = cfg->codec;
            media_["activeChroma"] = cfg->chroma;
        }
        break;
    }
    case PathStats:
        if (!activeConfig_ || o["epoch"].toString().toULongLong() != activeConfig_->epoch) return;
        pathStats_ = o;
        break;
    case ClipboardState:
        if (!clipboardControls_) return;
        clipboardError_.clear();
        if (o.isEmpty()) {
            clipboardError_ = tr("剪贴板状态异常，请等待刷新。");
        } else {
            if (clipboardSave_.isActive() && o["enabled"].toBool() != clipboardEnabled())
                clipboardError_ = tr("剪贴板设置未保存，请重试。");
            clipboardEnabled_ = o["enabled"].toBool();
        }
        clipboardSave_.stop();
        clipboardState_ = control() ? o : QJsonObject{};
        break;
    case Cursor: {
        if (!control()) return;
        if (win_) win_->updateCursor(o);
        const bool inVideo = o["inVideo"].toBool();
        if (cursorInVideo_ == inVideo) return;
        cursorInVideo_ = inVideo;
        break;
    }
    case AudioOutputState:
        if (!audioOutputControls_ || closing_ || o["requestId"].toInteger(-1) != outputRequest_) return;
        // Compare the raw 64-bit wire number here. QML only sees an opaque decimal string.
        o["requestId"] = QString::number(outputRequest_);
        output_ = std::move(o);
        break;
    case MediaState: {
        if (!hudVisibleInitialized_ && o.contains("hudVisible")) {
            hudVisible_ = o.value("hudVisible").toBool(true);
            hudVisibleInitialized_ = true;
        }
        media_ = o;
        updateDecoderFrameRate();
        bool matched = true;
        for (auto it = pendingPrefs_.begin(); it != pendingPrefs_.end(); ++it)
            if (o.value(it.key()) != it.value()) matched = false;
        if (matched || !o["notice"].toString().isEmpty()) pendingPrefs_ = {};
        break;
    }
    case Telemetry:
        telemetry_ = o;
        for (auto key : {"effectiveFpsCap","maxFpsForRes","h264Level","monitorRefreshHz"})
            if (!o.contains(key)) telemetry_[key] = 0;
        if (!o.contains("capturePath")) telemetry_["capturePath"] = "unknown";
        if (session_["phase"] != "connected") clearLiveStats();
        else updateDecoderFrameRate();
        break;
    case ControlCommand:
        if (o["action"] == "reveal") emit revealRequested();
        if (o["action"] == "close") emit closeRequested();
        return;
    case DisplayState: {
        auto result = o.value("result").toObject();
        // Each command has one ordered, state-free receipt. Older replies
        // already in the Qt event queue precede the new receipt.
        if (!o.contains("state") && result.value("deferred").toBool() && result.value("ok").toBool()) {
            if (awaitingDisplayReceipt_) --awaitingDisplayReceipt_;
            return;
        }
        if (awaitingDisplayReceipt_) {
            o.remove("result");
            result = {};
        }
        const bool final = !result.isEmpty() && !result["deferred"].toBool();
        // Go emits this optional key (even false) only for a request-matched
        // switch reply. A preference echo or a topology change has no result.
        const bool switched = result.contains("superScreenChanged");
        if (final && switched && superScreenBusy_) {
            superScreenBusy_ = false;
            superScreenError_ = result["ok"].toBool() ? QString{} : result["error"].toString();
            expectedSize_ = {};
            resultReceived_ = true;
            if (!result["ok"].toBool()) transition_ = false;
            outstandingDisplay_ = false; // earlier edits are superseded by the switch
        } else if (final && !switched && outstandingDisplay_) {
            outstandingDisplay_ = false;
            if (!superScreenBusy_) {
                const auto state = o.value("state").toObject();
                const auto mode = state["currentMode"].toObject();
                expectedSize_ = {mode["width"].toInt(),mode["height"].toInt()};
                resultReceived_ = !state["pendingUnlock"].toBool();
                if (!result["ok"].toBool()) transition_ = false;
            }
        }
        if (!outstandingDisplay_) {
            chosenPreference_ = o["preference"].toObject();
            if (!superScreenBusy_) displayTimeout_.stop();
        }
        // A compact failure can omit the large state. Keep the last known
        // controls reachable until a new host snapshot arrives.
        if (!o.contains("state") && display_.contains("state")) o["state"] = display_.value("state");
        if (result.isEmpty() && display_.contains("result")) o["result"] = display_.value("result");
        display_ = o;
        break;
    }
    default: return;
    }
    emit changed();
}

void RemoteViewerController::closeSession(bool forUpdate)
{
    if (closing_) return;
    closing_ = true;
    displayTimeout_.stop();
    if (window_) {
        if (win_) win_->saveWindowBounds();
        window_->removeEventFilter(this);
    }
    clipboardSave_.stop();
    resizeTimer_.stop();
    heartbeat_.stop();
    disconnect(sceneReady_); disconnect(sceneLost_);
    disconnect(refreshChanged_);
    if (forUpdate) {
        // Go has already drained the session. Queue final input release without
        // waiting for acknowledgements from a pipe that may be closing. QML
        // defers window destruction, which joins the reader before the decoder.
        if (pipe_) {
            pipe_->send(ClearInput);
            pipe_->send(CloseSession);
        }
    } else {
        hidden();
        if (pipe_) pipe_->closeSession();
        pipe_.reset(); // join pipe callbacks before destroying their decoder
        retireDecoder();
    }
    win_.reset();
    // Keep non-client hit testing available through the final cursor release.
    if (window_) Frameless::detach(window_);
    if (cursorInVideo_ || clipboardControls_) {
        cursorInVideo_ = false;
        emit changed();
    }
}

bool RemoteViewerController::clipboardAvailable() const
{
    return clipboardControls_ && control() && !closing_ && !clipboardSave_.isActive()
        && clipboardState_["available"].toBool();
}

QString RemoteViewerController::clipboardReason() const
{
    if (!clipboardControls_ || closing_) return "unavailable";
    if (session_["phase"] == "reconnecting") return "reconnecting";
    if (session_["readOnly"].toBool()) return "readonly";
    return clipboardState_["reason"].toString("unavailable");
}

QString RemoteViewerController::clipboardStatusText() const
{
    const auto reason = clipboardReason();
    if (reason == "disabled_local") return tr("已关闭");
    if (reason == "disabled_remote") return tr("对方已关闭");
    if (reason == "host_policy_disabled") return tr("本机策略已禁用");
    if (reason == "secure_desktop") return tr("安全桌面已暂停");
    if (reason == "readonly") return tr("仅观看模式不可用");
    if (reason == "reconnecting") return tr("重连中");
    if (clipboardEffective()) return tr("已启用");
    return clipboardAvailable() && !clipboardEnabled_ ? tr("已关闭") : tr("不可用");
}

void RemoteViewerController::setClipboardSyncEnabled(bool enabled)
{
    if (!pipe_ || !clipboardAvailable() || enabled == clipboardEnabled_) return;
    clipboardError_.clear();
    // Only one edit can be pending. The next state is authoritative even on rejection.
    if (pipe_->send(SetClipboardSync, {{"enabled", enabled}})) clipboardSave_.start();
    else clipboardError_ = tr("剪贴板设置未发送，请重试。");
    emit changed();
}

void RemoteViewerController::toggleFullscreen()
{
    if (!window_) return;
    if (window_->visibility() == QWindow::FullScreen) {
        window_->showNormal();
        window_->setGeometry(windowed_);
        if (wasMaximized_) window_->showMaximized();
        if (savedWindowedPan_) {
            savedWindowedPan_->restoring = true;
            refreshViewport();
        }
    } else {
        savedWindowedPan_.reset();
        if (pannable() && (mode_ == ScaleMode::Actual1To1 || mode_ == ScaleMode::Fill))
            savedWindowedPan_ = WindowedPan{layout_.clampedPanPx, mode_, viewport_.remote, viewport_.canvas, zoom_};
        wasMaximized_ = window_->visibility() == QWindow::Maximized;
        // Qt emulates maximization for frameless windows. Transition through
        // normal mode so fullscreen does not replace Qt's saved restore bounds.
        if (wasMaximized_) Frameless::restore(window_);
        windowed_ = window_->geometry();
        window_->showFullScreen();
    }
}

std::optional<render::ViewportLayout> RemoteViewerController::inputLayout() const
{
    if (!surface_ || !last_.seq || closing_ || layout_.remoteWidthPx != last_.width ||
        layout_.remoteHeightPx != last_.height || surface_->physicalSize() != viewport_.canvas ||
        (window_ && window_->effectiveDevicePixelRatio() != viewport_.dpr)) return {};
    if (!decoder_) return layout_;
    const auto *view = qobject_cast<ViewerSurface *>(surface_.data());
    if (!view) return {};
    const auto shown = view->shownLayout();
    auto sameRect = [](render::FRect a, render::FRect b) {
        return a.x == b.x && a.y == b.y && a.width == b.width && a.height == b.height;
    };
    if (!shown || shown->revision != layout_.revision || shown->mode != layout_.mode ||
        shown->remoteWidthPx != last_.width || shown->remoteHeightPx != last_.height ||
        shown->devicePixelRatio != viewport_.dpr ||
        !sameRect(shown->sourceRectPx, layout_.sourceRectPx) ||
        !sameRect(shown->destRectPx, layout_.destRectPx)) return {};
    return shown;
}

std::optional<QPointF> RemoteViewerController::normalized(QPointF point) const
{
    const auto layout = inputLayout();
    if (!layout || !qIsFinite(point.x()) || !qIsFinite(point.y()) || !surface_->boundingRect().contains(point)) return {};
    auto p = render::LogicalToPhysicalPx(*layout, {point.x(), point.y()});
    // Undo floating-point noise at the last pixel of a fractional-DPI canvas.
    if (std::abs(p.x - std::round(p.x)) < 1e-9) p.x = std::round(p.x);
    if (std::abs(p.y - std::round(p.y)) < 1e-9) p.y = std::round(p.y);
    const auto hit = render::ClientPxToRemoteNormalized(*layout, p.x, p.y);
    if (!hit.insideVideo) return {};
    return QPointF(hit.normX, hit.normY);
}

void RemoteViewerController::pointer(QString kind,QPointF point,int button,bool down,int wheelX,int wheelY)
{
    if (!pipe_ || !active() || !canCapture_) return;
    auto p = normalized(point);
    if (!p) {
        if (kind == "button" && !down) clearInput();
        return;
    }
    QJsonObject o{{"kind",kind},{"x",p->x()},{"y",p->y()}};
    if (kind == "button") { o["button"] = button; o["down"] = down; }
    if (kind == "wheel") { o["wheelX"] = wheelX; o["wheelY"] = wheelY; }
    pipe_->send(Pointer,o);
}

bool RemoteViewerController::drop(const QList<QUrl> &urls, QPointF point, quint64 eventRevision)
{
    point = std::exchange(dropPoint_, std::nullopt).value_or(point);
    if (!pipe_ || !control() || closing_ || urls.isEmpty() || urls.size() > 256) return false;
    const auto shown = inputLayout();
    if ((decoder_ && !shown) || !render::ValidateDropGeometryRevision(geometryRevision(), eventRevision) ||
        (shown && !render::ValidateDropGeometryRevision(shown->revision, eventRevision))) return false;
    QJsonArray paths;
    for (const auto &url : urls) {
        if (!url.isLocalFile() || !QFileInfo(url.toLocalFile()).isAbsolute()) return false;
        paths.append(url.toLocalFile());
    }
    QJsonObject o{{"paths",paths},{"generation",generation_}};
    auto p = normalized(point);
    if (p && !transition_) { o["x"] = p->x(); o["y"] = p->y(); }
    return pipe_->send(FileDrop,o);
}
void RemoteViewerController::sas()
{
    if (!pipe_ || !control()) return;
    if (canCapture_ && active()) pipe_->send(SendSAS);
    else {
        pendingSas_ = true;
        sasDeadline_ = QDeadlineTimer(2000);
        pipe_->send(KeyframeRequest);
    }
}
void RemoteViewerController::setMuted(bool muted)
{
    if (pipe_ && session_["audioAvailable"].toBool()) pipe_->send(SetAudioMute,{{"muted",muted}});
}

void RemoteViewerController::applyMediaPrefs(QVariantMap change)
{
    if (!pipe_) return;
    const auto &base = pendingPrefs_.isEmpty() ? media_ : pendingPrefs_;
    auto prefs = media::defaults();
    if (pipeV2_) media::mergeVideoPrefs(prefs, base);
    for (auto it = prefs.begin(); it != prefs.end(); ++it)
        it.value() = change.contains(it.key()) ? QJsonValue::fromVariant(change.value(it.key())) : base.value(it.key());
    const auto rate = prefs.value("bitrateMbps");
    if (rate.isDouble())
        prefs["bitrateMbps"] = std::clamp(rate.toDouble(), 0., double(media::kMaxUserBitrateMbps));
    if (!media::validPrefs(prefs) || (pipeV2_ && !media::validVideoPrefs(prefs))) return;
    for (auto it = prefs.begin(); it != prefs.end(); ++it) media_[it.key()] = it.value();
    pendingPrefs_ = prefs;
    if (!change.contains("videoCodec") && !change.contains("chroma444")) {
        // Go shows a next-connection notice only for format edits.
        prefs.remove("videoCodec");
        prefs.remove("chroma444");
    }
    pipe_->send(SetMediaPrefs, prefs);
    emit changed();
}

void RemoteViewerController::listAudioOutputs()
{
    if (pipe_ && audioOutputControls_ && !closing_) pipe_->send(ListAudioOutputs, {});
}

void RemoteViewerController::setAudioOutput(const QVariant &deviceId)
{
    if (!pipe_ || !audioOutputControls_ || closing_) return;
    const auto id = QJsonValue::fromVariant(deviceId);
    if (!id.isNull() && !media::validOutputId(id)) return;
    if (outputRequest_ == std::numeric_limits<qint64>::max()
        || !pipe_->send(SetAudioOutput, {{"audioOutputDeviceId", id}, {"requestId", outputRequest_ + 1}})) {
        output_["status"] = "failed";
        output_["error"] = tr("未能发送播放设备切换请求，请重试");
        emit changed();
        return;
    }
    ++outputRequest_;
    output_["requestId"] = QString::number(outputRequest_);
    output_["override"] = !id.isNull();
    output_["overrideDeviceId"] = id.toString();
    // Inheritance is resolved by Go. Do not show the previous device as playing
    // while the new choice is still pending, even if enumeration is blocked.
    output_["effectiveRequestedId"] = id.isNull() ? QJsonValue::Undefined : id;
    output_["activeId"] = "";
    output_["activeName"] = "";
    output_["status"] = "switching";
    output_["error"] = "";
    emit changed();
}

void RemoteViewerController::setAudioVolume(int volume)
{
    volume = std::clamp(volume, 0, 100);
    media_["audioVolume"] = volume;
    if (pipe_) pipe_->send(SetAudioVolume, {{"volume",volume}});
    emit changed();
}

void RemoteViewerController::setHudVisible(bool visible)
{
    hudVisible_ = visible;
    hudVisibleInitialized_ = true;
    emit changed();
}

void RemoteViewerController::setHudPrefs(bool, bool expanded, double posX, double posY)
{
    if (!media::validPosition(posX) || !media::validPosition(posY)) return;
    media_["hudExpanded"] = expanded;
    media_["hudPosX"] = posX;
    media_["hudPosY"] = posY;
    if (pipe_) pipe_->send(SetHudPrefs, {{"visible",hudVisible_},{"expanded",expanded},{"posX",posX},{"posY",posY}});
    emit changed();
}

QJsonObject RemoteViewerController::displayPayload(QJsonObject pref,QJsonObject change,QJsonObject monitor)
{
    if (change.contains("resolutionMode"))
        for (auto key : {"customWidth","customHeight","refreshHz"}) pref.remove(key);
    if (change.contains("dpiMode")) {
        pref.remove("dpiByResolution");
        pref.remove("customDpiPercent");
    }
    for (auto i=change.begin(); i!=change.end(); ++i) pref[i.key()] = i.value();
    pref.remove("restoreOnDisconnect");
    if (!pref.contains("dpiMode")) pref["dpiMode"] = "keep";
    if (!pref.contains("resolutionMode")) pref["resolutionMode"] = "keep";
    for (auto i=monitor.begin(); i!=monitor.end(); ++i) pref[i.key()] = i.value();
    pref["savePreference"] = true;
    return pref;
}
void RemoteViewerController::applyDisplay(QVariantMap change)
{
    if (!pipe_ || !control() || superScreenBusy_) return;
    auto chosen = displayPayload(chosenPreference_,QJsonObject::fromVariantMap(change),{});
    chosen.remove("savePreference");
    auto payload = displayPayload(chosen,{},win_->monitor());
    payload["savePreference"] = !superScreenActive();
    payload["generation"] = generation_;
    if (!pipe_->send(DisplayApply,payload)) return;
    chosenPreference_ = chosen;
    transition_ = true;
    ++awaitingDisplayReceipt_;
    outstandingDisplay_ = true;
    resultReceived_ = false;
    displayTimeout_.start();
}
void RemoteViewerController::setSuperScreen(bool enabled)
{
    if (!pipe_ || !control() || superScreenBusy_) return;
    auto payload = win_->monitor();
    payload["enabled"] = enabled;
    payload["generation"] = generation_;
    if (!pipe_->send(SuperScreenSet,payload)) {
        superScreenError_ = tr("显示操作未发送，请重试。");
        emit changed();
        return;
    }
    superScreenBusy_ = true;
    ++awaitingDisplayReceipt_;
    superScreenError_.clear();
    transition_ = true;
    resultReceived_ = false;
    displayTimeout_.start();
    emit changed();
}

void RemoteViewerController::restoreDisplay()
{
    if (!pipe_ || !control() || superScreenBusy_) return;
    if (!pipe_->send(DisplayRestore,{{"resetPreference",false},{"generation",generation_}})) return;
    transition_ = true;
    ++awaitingDisplayReceipt_;
    outstandingDisplay_ = true;
    resultReceived_ = false;
    displayTimeout_.start();
}
