#include "remote_viewer_controller.h"
#include "bridge.h"
#include "viewer_shortcuts.h"
#include "viewer_surface.h"
#include "frameless_win.h"
#include <QtQml/qqml.h>
#include "media_prefs.h"
#include <QDropEvent>
#include <QKeyEvent>
#include <QJsonArray>
#include <QFileInfo>
#include <QGuiApplication>
#include <QPlatformSurfaceEvent>
#include <QScreen>
#include <QScopedValueRollback>
#include <QSettings>
#include <d3d10.h>
#include <xinput.h>
#include <algorithm>
#include <chrono>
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

qint64 gameClockMs()
{
    using namespace std::chrono;
    return duration_cast<milliseconds>(steady_clock::now().time_since_epoch()).count();
}

QJsonObject padReport(qint64 generation, bool connected, const XINPUT_GAMEPAD &pad = {})
{
    return {{"type","gamepad_state"}, {"generation",generation}, {"connected",connected},
            {"buttons",pad.wButtons}, {"lt",pad.bLeftTrigger}, {"rt",pad.bRightTrigger},
            {"lx",pad.sThumbLX}, {"ly",pad.sThumbLY}, {"rx",pad.sThumbRX}, {"ry",pad.sThumbRY}};
}

std::optional<ScaleMode> parseMode(const QString &mode)
{
    if (mode == "fit") return ScaleMode::Fit;
    if (mode == "actual_1to1") return ScaleMode::Actual1To1;
    if (mode == "fill") return ScaleMode::Fill;
    return {};
}

render::FPoint panDirection(Shortcut key)
{
    switch (key) {
    case Shortcut::panLeft: return {-1, 0};
    case Shortcut::panRight: return {1, 0};
    case Shortcut::panUp: return {0, -1};
    case Shortcut::panDown: return {0, 1};
    default: return {};
    }
}

Shortcut qtPanKey(int key)
{
    switch (key) {
    case Qt::Key_Left: return Shortcut::panLeft;
    case Qt::Key_Right: return Shortcut::panRight;
    case Qt::Key_Up: return Shortcut::panUp;
    case Qt::Key_Down: return Shortcut::panDown;
    case Qt::Key_Home: return Shortcut::panCenter;
    default: return Shortcut::none;
    }
}
}

struct RemoteViewerController::LocalGamepad {
    HMODULE module = nullptr;
    decltype(&XInputGetState) read = nullptr;
    decltype(&XInputSetState) write = nullptr;
    DWORD index = XUSER_MAX_COUNT;
    DWORD packet = 0;
    qint64 lastScan = 0, lastReport = 0, attachedAt = 0;
    bool attached = false;

    LocalGamepad()
    {
        for (auto dll : {L"xinput1_4.dll", L"xinput9_1_0.dll"}) {
            module = LoadLibraryExW(dll, nullptr, LOAD_LIBRARY_SEARCH_SYSTEM32);
            if (!module) continue;
            read = reinterpret_cast<decltype(read)>(GetProcAddress(module, "XInputGetState"));
            write = reinterpret_cast<decltype(write)>(GetProcAddress(module, "XInputSetState"));
            if (read) break;
            FreeLibrary(module);
            module = nullptr;
            write = nullptr;
        }
        if (write) timer = CreateThreadpoolTimer(expired, this, nullptr);
    }
    ~LocalGamepad()
    {
        stopRumble();
        if (timer) CloseThreadpoolTimer(timer);
        if (module) FreeLibrary(module);
    }

    // The stop deadline must survive a blocked GUI. Disarm and join the
    // callback before changing the selected XInput slot or motor history.
    PTP_TIMER timer = nullptr;
    qint64 started = 0, cooldown = 0;
    std::deque<std::pair<qint64,qint64>> runs;
    static void CALLBACK expired(PTP_CALLBACK_INSTANCE, void *context, PTP_TIMER)
    {
        static_cast<LocalGamepad *>(context)->zeroMotors();
    }
    void zeroMotors()
    {
        if (!started) return;
        XINPUT_VIBRATION zero{};
        write(index, &zero);
        const auto now = gameClockMs();
        runs.emplace_back(started, now);
        if (now - started >= 2000) cooldown = now + 5000;
        started = 0;
    }
    void cancelTimer()
    {
        SetThreadpoolTimer(timer, nullptr, 0, 0);
        WaitForThreadpoolTimerCallbacks(timer, TRUE);
    }
    void stopRumble()
    {
        if (!timer) return;
        cancelTimer();
        zeroMotors();
    }
    void rumble(WORD low, WORD high, qint64 until)
    {
        if (!attached || !timer) return;
        cancelTimer();
        const auto now = gameClockMs();
        while (!runs.empty() && runs.front().second <= now - 30000) runs.pop_front();
        qint64 budget = 5000;
        for (auto [start, end] : runs) budget -= end - std::max(start, now - 30000);
        const auto elapsed = started ? now - started : 0;
        const auto ms = std::min({until - now, 2000 - elapsed, budget - elapsed});
        if (ms <= 0 || now < cooldown || (!low && !high)) {
            if (elapsed >= budget) cooldown = now + 5000;
            zeroMotors();
            return;
        }
        XINPUT_VIBRATION speed{low,high};
        if (write(index, &speed) != ERROR_SUCCESS) {
            zeroMotors();
            return;
        }
        if (!started) started = now;
        LARGE_INTEGER due{};
        due.QuadPart = -ms * 10000;
        FILETIME timeout{due.LowPart, DWORD(due.HighPart)};
        SetThreadpoolTimer(timer, &timeout, 0, 0);
    }
};

void RemoteViewerController::registerTypes()
{
    static const int surface = qmlRegisterType<ViewerSurface>("LandRemote.Viewer",1,0,"D3D11SurfaceItem");
    static const int controller = qmlRegisterType<RemoteViewerController>("LandRemote.Viewer",1,0,"RemoteViewerController");
    Q_UNUSED(surface); Q_UNUSED(controller);
}

RemoteViewerController::RemoteViewerController(QObject *parent) : QObject(parent)
{
    shortcuts_ = defaultShortcuts();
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
    panTimer_.setInterval(16);
    panTimer_.setTimerType(Qt::PreciseTimer);
    connect(&panTimer_, &QTimer::timeout, this, &RemoteViewerController::panTick);
    resizeTimer_.setTimerType(Qt::PreciseTimer);
    resizeTimer_.setSingleShot(true);
    resizeTimer_.setInterval(16);
    connect(&resizeTimer_, &QTimer::timeout, this, &RemoteViewerController::publishViewport);
    mouseTimeout_.setSingleShot(true);
    mouseTimeout_.setInterval(2000);
    connect(&mouseTimeout_, &QTimer::timeout, this, &RemoteViewerController::releaseRelativeMouse);
    padPoll_.setTimerType(Qt::PreciseTimer);
    connect(&padPoll_, &QTimer::timeout, this, &RemoteViewerController::pollGamepad);
    heartbeat_.setInterval(190);
    heartbeat_.setTimerType(Qt::PreciseTimer);
    connect(&heartbeat_, &QTimer::timeout, this, [this] {
        if (!checkDecoderDevice()) return;
        updateInput();
        if (win_) win_->syncLocks();
        if (pipe_ && last_.seq && leaseActive_ && active() && !safetyVeil()) {
            pipe_->sendReceipt(last_,true,true,identity_);
        }
    });
}

RemoteViewerController::~RemoteViewerController() { closeSession(); }

void RemoteViewerController::setShortcuts(const QVariantMap &values)
{
    ShortcutMap next;
    const auto canonical = parseShortcuts(values, next) ? values : defaultShortcuts();
    if (shortcuts_ == canonical) return;
    shortcuts_ = canonical;
    bindings_ = next;
    if (win_) win_->setShortcuts(bindings_);
    emit shortcutsChanged();
}

void RemoteViewerController::syncTheme()
{
    if (window_ && window_->handle() && QGuiApplication::platformName() == "windows")
        Frameless::applyTheme(reinterpret_cast<HWND>(window_->winId()), window_->property("darkChrome").toBool());
}

bool RemoteViewerController::eventFilter(QObject *watched, QEvent *event)
{
    if (watched == window_ && event->type() == QEvent::DynamicPropertyChange &&
        static_cast<QDynamicPropertyChangeEvent *>(event)->propertyName() == "_lrWorkspacePending")
        workspaceChanged(window_->property("_lrWorkspacePending").toBool());
    if (watched == window_ && (event->type() == QEvent::KeyPress || event->type() == QEvent::KeyRelease)
        && (!win_ || !win_->capturing())) {
        auto *e = static_cast<QKeyEvent *>(event);
        const auto cmd = qtPanKey(e->key());
        const bool down = event->type() == QEvent::KeyPress;
        if (!down && (e->key() == Qt::Key_Control || e->key() == Qt::Key_Alt)) panKey(Shortcut::none, false);
        const auto mask = e->modifiers() & ~Qt::KeypadModifier;
        const bool altGr = (GetKeyState(VK_RMENU) & 0x8000) && !(GetKeyState(VK_LMENU) & 0x8000)
                           && !(GetKeyState(VK_RCONTROL) & 0x8000);
        // Before the first frame and in read-only sessions the hook is idle.
        // Resolve the same bindings before falling through to 1:1 panning.
        if (down && !altGr && win_) {
            const auto key = virtualKey(e->key());
            const auto mods = modifiers(mask);
            if (emergencyReleaseShortcut(key, mods)) {
                if (!e->isAutoRepeat()) clearInput();
                return true;
            }
            if (!localUi_ && relativeMouseShortcut(key, mods)) {
                if (!e->isAutoRepeat()) toggleRelativeMouse();
                return true;
            }
            const auto action = shortcut(key, mods, win_->audioAvailable, false, bindings_);
            // Returning to windowed mode can put the pointer over the
            // title bar. Fullscreen remains a window command in that case.
            if (localUi_ && (action != Shortcut::fullscreen || window_->property("popupActive").toBool()))
                return false;
            if (action != Shortcut::none) {
                if (!e->isAutoRepeat()) win_->shortcutAction(action);
                return true;
            }
            if (bindings_.mute.matches(key, mods)) return false;
        }
        if (!localUi_ && cmd != Shortcut::none && ((!down && heldPan_ == cmd) ||
            (mask == (Qt::ControlModifier | Qt::AltModifier) && !altGr))) {
            if (!e->isAutoRepeat()) panKey(cmd, down);
            return true;
        }
    }
    if (watched == window_ && (event->type() == QEvent::DragEnter || event->type() == QEvent::MouseButtonPress))
        stopPan();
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

void RemoteViewerController::workspaceChanged(bool pending)
{
    if (closing_ || !window_) return;
    workspacePending_ = pending;
    if (pending) {
        if (mouseMode_ != MouseMode::Off || gamepadEnabled_) clearInput();
        cancelDrop();
        stopPan();
    } else {
        if (win_) win_->clampWindowBounds();
        watchScreen(window_->screen());
        emit monitorChanged(); // realign the title before sampling the canvas origin
        refreshViewport();
    }
    emit viewportChanged();
}

QVariantMap RemoteViewerController::remoteHostUpdate() const
{
    auto result = remoteUpdate_;
    if (!result.isEmpty() && (!updateBridge_ || closing_ || !control() || generation_ != updateGeneration_))
        result["eligible"] = false;
    return result;
}

bool RemoteViewerController::requestRemoteHostUpdate()
{
    if (!remoteHostUpdate().value("eligible").toBool() || generation_ <= 0 || !pipe_ || !last_.seq
        || safetyVeil() || !window_ || !window_->isActive() || !window_->isExposed()) return false;
    setLocalUiActive(false);
    return active() && updateBridge_ && updateBridge_->requestViewerUpdate(viewerSessionId_, generation_);
}

bool RemoteViewerController::open(QQuickWindow *w, render::D3D11SurfaceItem *surface, QVariantMap descriptor)
{
    if (window_ || !w || !surface) return false;
    hudVisible_ = true;
    hudVisibleInitialized_ = false;
    window_ = w;
    surface_ = surface;
    requestedReadOnly_ = descriptor.value("readOnly").toBool();
    viewerSessionId_ = descriptor.value("sessionId").toString();
    updateBridge_ = qobject_cast<Bridge *>(descriptor.value("_viewerBridge").value<QObject *>());
    if (updateBridge_ && !viewerSessionId_.isEmpty()) {
        connect(updateBridge_, &Bridge::viewerUpdateChanged, this,
                [this](const QString &id, qint64 generation, const QVariantMap &status) {
            if (closing_ || viewerSessionId_ != id || generation < updateGeneration_) return;
            updateGeneration_ = generation;
            remoteUpdate_ = status;
            emit changed();
        });
    }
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
    win_->setShortcuts(bindings_);
    w->installEventFilter(this);
    Frameless::attach(w);
    syncTheme();
    win_->setLocalCursorOverlay(localCursorOverlay_);
    std::optional<QRect> saved;
    viewportControls_ = QJsonValue::fromVariant(descriptor.value("capabilities")).toObject()["viewportControls"].toBool();
    if (viewportControls_) {
        saved.emplace(); // An absent unified rectangle must not revive a stale INI hint.
        const auto state = QJsonValue::fromVariant(descriptor.value("viewportState")).toObject();
        if (validViewportState(state)) viewportState_ = state;
        applyViewportSettings();
        if (rememberBounds_) {
            const auto r = viewportState_["effective"].toObject()["savedWindowRect"].toObject();
            // A stale int32 origin plus a valid width can overflow QRect's
            // inclusive endpoints. Clip only the unrepresentable tail.
            const auto edge = [](int origin, int extent) {
                return int(std::min<qint64>(qint64(origin) + extent - 1, std::numeric_limits<int>::max()));
            };
            if (!r.isEmpty()) {
                const int x = r["x"].toInt(), y = r["y"].toInt();
                saved->setCoords(x, y, edge(x, r["width"].toInt()), edge(y, r["height"].toInt()));
            }
        }
        win_->boundsChanged = [this](QRect r) {
            if (rememberBounds_) editViewport({{"savedWindowRect", QJsonObject{
                {"x",r.x()}, {"y",r.y()}, {"width",r.width()}, {"height",r.height()}}}});
        };
    }
    const auto workbench = reinterpret_cast<HWND>(descriptor.value("_workbenchHwnd").toULongLong());
    const bool placed = win_->restoreWindowBounds(workbench, saved);
    surface_->setActualSize(mode_ == ScaleMode::Actual1To1);
    refreshViewport();
    win_->key = [this](unsigned usage,bool down,int locks) {
        if (pipe_ && canCapture_ && mouseMode_ != MouseMode::WaitingHost)
            pipe_->send(Key,{{"usage",int(usage)},{"down",down},{"lockMask",locks},{"hasLockMask",true}});
    };
    win_->captureLost = [this] { clearInput(); };
    win_->toggleRelative = [this] { toggleRelativeMouse(); };
    win_->relativeDelta = [this](int dx, int dy, int buttons, int wheelX, int wheelY) {
        if (!relativeMouseActive()) return;
        if (!pipe_ || !canCapture_ || !control() || !active() || safetyVeil() ||
            !pipe_->send(GamingInputBatch, {{"type","relative_mouse_delta"}, {"generation",generation_},
                {"dx",dx}, {"dy",dy}, {"buttons",buttons}, {"wheelX",wheelX}, {"wheelY",wheelY}}))
            clearInput();
    };
    win_->hitClientPixel = [this](QPointF p) {
        if (localUi_) return false;
        const auto v = inputViewport();
        return v && render::ClientPxToRemotePx(v->layout, p.x() - v->canvasOriginPx.x,
                                               p.y() - v->canvasOriginPx.y).insideVideo;
    };
    win_->panAction = [this](Shortcut cmd, bool down) { panKey(cmd, down); };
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
        if (win_ && window_->visibility() != QWindow::Windowed) win_->cancelTightening();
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
            const auto received = type == GamingInputState ? gameClockMs() : 0;
            if (type == SessionState && object["phase"] == "reconnecting") {
                std::lock_guard lock(decoderMutex_);
                if (decoder_) decoder_->reset();
            }
            QMetaObject::invokeMethod(this,[this,type,object,received] {
                if (!closing_) handle(type,object,received);
            },Qt::QueuedConnection);
        }, [this] {
            QMetaObject::invokeMethod(this,[this] {
                if (closing_) return;
                hidden();
                session_["controlAuthorized"] = false;
                session_["phase"] = "closed";
                resetGameCapabilities();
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
    pipe_->bindDescriptor(descriptor);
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
    return placed && !defaultWindowed_;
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
        inFlight_.reset();
        latestIntent_.reset();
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
    if (viewportControls_) editViewport({{"scaleMode", name}});
    else RemoteViewerWin::viewerSettings().setValue(scaleModeKey, name);
    applyScaleMode(*next);
}

void RemoteViewerController::applyScaleMode(ScaleMode next)
{
    if (next == mode_ && !manualZoom()) return;
    savedWindowedPan_.reset();
    stopPan();
    mode_ = next;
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
    if (viewportControls_) {
        editViewport({{"edgePanEnabled", enabled}});
        return;
    }
    if (edgePanEnabled_ == enabled) return;
    edgePanEnabled_ = enabled;
    if (!enabled) stopEdgePan();
    RemoteViewerWin::viewerSettings().setValue(edgePanKey, int(enabled));
    emit viewportChanged();
}

QVariantMap RemoteViewerController::viewportSettings() const
{
    return {{"supported",viewportControls_}, {"defaultWindowed",defaultWindowed_},
            {"rememberWindowBounds",rememberBounds_}, {"error",viewportError_},
            {"overridden",!viewportState_["override"].toObject().isEmpty() ||
                          !sentViewportPatch_.isEmpty() || !queuedViewportPatch_.isEmpty()}};
}

void RemoteViewerController::setDefaultWindowed(bool enabled)
{
    editViewport({{"defaultWindowed", enabled}});
}

void RemoteViewerController::setRememberWindowBounds(bool enabled)
{
    if (!enabled) queuedViewportPatch_.remove("savedWindowRect");
    editViewport({{"rememberWindowBounds", enabled}});
}

void RemoteViewerController::resetViewportOverrides()
{
    if (closing_ || !viewportControls_) return;
    if (win_) win_->setRememberBounds(false); // discard an older debounced drag
    editViewport({{"scaleMode",QJsonValue::Null}, {"edgePanEnabled",QJsonValue::Null},
                  {"defaultWindowed",QJsonValue::Null}, {"rememberWindowBounds",QJsonValue::Null},
                  {"savedWindowRect",QJsonValue::Null}});
}

void RemoteViewerController::editViewport(const QJsonObject &fields)
{
    if (closing_ || !viewportControls_) return;
    viewportError_.clear();
    // Null is internal shorthand for inheritance. Only resetFields crosses
    // the pipe. Keep explicit values even if they match the global setting.
    for (auto it = fields.begin(); it != fields.end(); ++it) queuedViewportPatch_[it.key()] = it.value();
    applyViewportSettings();
    sendViewportPatch();
}

void RemoteViewerController::applyViewportSettings()
{
    auto effective = viewportState_["effective"].toObject();
    const auto global = viewportState_["global"].toObject();
    for (const auto *patch : {&sentViewportPatch_, &queuedViewportPatch_}) {
        for (auto it = patch->begin(); it != patch->end(); ++it)
            effective[it.key()] = it.value().isNull() ? global.value(it.key()) : it.value();
    }
    const auto mode = parseMode(effective["scaleMode"].toString()).value_or(ScaleMode::Fit);
    // An acknowledgement or bounds-only update must preserve session zoom.
    if (preferredMode_ != mode) {
        preferredMode_ = mode;
        applyScaleMode(mode);
    }
    edgePanEnabled_ = effective["edgePanEnabled"].toBool();
    if (!edgePanEnabled_) stopEdgePan();
    defaultWindowed_ = effective["defaultWindowed"].toBool(true);
    rememberBounds_ = effective["rememberWindowBounds"].toBool(true);
    if (win_) win_->setRememberBounds(rememberBounds_);
    emit viewportSettingsChanged();
    emit viewportChanged();
}

void RemoteViewerController::sendViewportPatch()
{
    if (!pipe_ || !viewportReady_ || !sentViewportPatch_.isEmpty() || queuedViewportPatch_.isEmpty()) return;
    QJsonArray resets;
    QJsonObject patch;
    for (auto it = queuedViewportPatch_.constBegin(); it != queuedViewportPatch_.constEnd(); ++it) {
        if (it.value().isNull()) resets.append(it.key());
        else patch[it.key()] = it.value();
    }
    if (!resets.isEmpty()) patch["resetFields"] = resets;
    if (pipe_->send(SetViewportPrefs, {{"scope","peer"}, {"expectedRevision",viewportState_.value("revision")},
                                       {"patch",patch}})) {
        sentViewportPatch_ = std::exchange(queuedViewportPatch_, {});
    } else {
        viewportError_ = tr("未能保存本设备的窗口设置，请重试。");
        emit viewportSettingsChanged();
    }
}

void RemoteViewerController::receiveViewportState(const QJsonObject &state)
{
    if (!viewportControls_ || !validViewportState(state)) return;
    const auto result = state.value("result").toString();
    // Only the peer override changes on an acknowledged viewer write. A
    // global push may arrive while our own CAS result is still outstanding.
    if (result != "ok") {
        sentViewportPatch_ = {};
        queuedViewportPatch_ = {};
        viewportError_ = result == "conflict" ? tr("设置已更改，已加载最新值。请重新设置。")
                                             : tr("窗口设置未保存，请检查配置后重试。");
    } else if (state.value("global") == viewportState_.value("global")) {
        sentViewportPatch_ = {};
    }
    viewportReady_ = true;
    viewportState_ = state;
    applyViewportSettings();
    sendViewportPatch();
}

void RemoteViewerController::refreshViewport()
{
    if (closing_ || changingViewport_ || workspacePending_) return;
    QScopedValueRollback guard(changingViewport_, true);
    if (!surface_) return;
    decoder::ViewportRequest next;
    const auto id = surface_->canvasIdentity();
    next.windowGeneration = id.windowGeneration;
    next.visibilityEpoch = id.visibilityEpoch;
    next.canvasOriginPx = id.canvasOriginPx;
    next.sourceRevision = sourceRevision_;
    next.displayRevision = displayRevision_;
    next.canvas = surface_->physicalSize();
    next.dpr = window_ ? window_->effectiveDevicePixelRatio() : 1;
    next.remote = {surface_->frameWidth(), surface_->frameHeight()};
    next.zoom = surface_->zoomFactor();
    if (surface_->actualSize()) mode_ = ScaleMode::Actual1To1;
    else if (mode_ == ScaleMode::Actual1To1) mode_ = ScaleMode::Fit;
    next.mode = next.zoom == 1 ? mode_ : ScaleMode::Manual;

    const bool sourceChanged = next.sourceRevision != viewport_.sourceRevision ||
                               next.displayRevision != viewport_.displayRevision;
    const bool resized = next.canvas != viewport_.canvas || next.dpr != viewport_.dpr;
    const bool invalidated = sourceChanged || resized || next.windowGeneration != viewport_.windowGeneration ||
        next.visibilityEpoch != viewport_.visibilityEpoch || next.canvasOriginPx.x != viewport_.canvasOriginPx.x ||
        next.canvasOriginPx.y != viewport_.canvasOriginPx.y;
    const bool changedSize = next.remote != viewport_.remote;
    if (sourceChanged || mode_ != ScaleMode::Fill) fillPan_.reset();
    if (sourceChanged || changedSize) savedWindowedPan_.reset();

    if (!next.remote.isEmpty()) {
        const auto base = next.layoutFor(next.remote);
        const auto &s = base.sourceRectPx;
        const bool retain = !sourceChanged && next.mode == viewport_.mode && viewport_.normalizedCenter &&
                            (resized || (changedSize && decoder_));
        if (retain) {
            const auto c = *viewport_.normalizedCenter;
            next.pan = render::FPoint{c.x * next.remote.width() - s.width / 2, c.y * next.remote.height() - s.height / 2};
        } else if (!sourceChanged && !changedSize) {
            if (surface_->actualSize()) {
                const auto grid = QSize(qRound(next.remote.width() * next.zoom), qRound(next.remote.height() * next.zoom));
                next.pan = render::FPoint{surface_->panX() * next.remote.width() / std::max(1, grid.width()),
                                          surface_->panY() * next.remote.height() / std::max(1, grid.height())};
            } else if (mode_ == ScaleMode::Fill) next.pan = fillPan_;
        }
        if (savedWindowedPan_) {
            const auto &saved = *savedWindowedPan_;
            if (saved.remote != next.remote || saved.mode != mode_ || saved.zoom != next.zoom ||
                saved.sourceRevision != sourceRevision_ || saved.displayRevision != displayRevision_)
                savedWindowedPan_.reset();
            else if (saved.restoring) {
                next.pan = saved.pan;
                if (saved.canvas == next.canvas) savedWindowedPan_.reset();
            }
        }
    }
    auto computed = next.layoutFor(next.remote);
    if (!computed.sourceRectPx.isEmpty()) {
        const auto &s = computed.sourceRectPx;
        next.normalizedCenter = render::FPoint{(s.x + s.width / 2) / next.remote.width(),
                                               (s.y + s.height / 2) / next.remote.height()};
        desiredPan_ = computed.clampedPanPx;
        if (mode_ != ScaleMode::Fit) next.pan = desiredPan_;
        if (mode_ == ScaleMode::Fill) fillPan_ = next.pan;
        if (surface_->actualSize() && (resized || changedSize || sourceChanged || savedWindowedPan_))
            surface_->setScrollPosition(desiredPan_->x / next.remote.width(), desiredPan_->y / next.remote.height());
    } else {
        desiredPan_.reset();
    }
    const bool different = invalidated || changedSize || next.mode != viewport_.mode ||
                           next.zoom != zoom_ || !render::sameMapping(computed, layout_);
    // A draft does not consume additional revisions when it is overwritten.
    next.revision = layout_.revision + (different && (!decoder_ || !latestIntent_) ? 1 : 0);
    computed.revision = next.revision;
    zoom_ = next.zoom;
    layout_ = computed;
    viewport_ = next;
    if (!different) return;
    if (invalidated) inFlight_.reset(); // old canvas cannot generate a matching swap
    latestIntent_ = next;
    if (sourceChanged || !decoder_) publishViewport();
    else if (!resizeTimer_.isActive()) resizeTimer_.start();
    emit viewportChanged();
}

void RemoteViewerController::publishViewport()
{
    if (!latestIntent_ || latestIntent_->canvas.isEmpty() || inFlight_ || closing_) return;
    auto request = std::move(*latestIntent_);
    latestIntent_.reset();
    std::lock_guard lock(decoderMutex_);
    if (decoder_) {
        inFlight_ = request;
        decoder_->setViewport(std::move(request));
    }
}

void RemoteViewerController::acknowledgeViewport(const render::AppliedViewport &shown)
{
    if (!inFlight_) return;
    const auto &request = *inFlight_;
    if (request.revision == shown.layout.revision && request.windowGeneration == shown.windowGeneration &&
        request.visibilityEpoch == shown.visibilityEpoch && request.sourceRevision == shown.frame.sourceRevision &&
        request.displayRevision == shown.frame.displayRevision &&
        render::sameMapping(request.layoutFor({shown.frame.encodedWidth, shown.frame.encodedHeight}), shown.layout))
        inFlight_.reset();
}

render::ViewportLayout RemoteViewerController::visibleLayout() const
{
    if (!decoder_) return layout_;
    if (surface_) {
        if (const auto c = surface_->shownCommit()) return c->viewport.layout;
    }
    return {};
}

bool RemoteViewerController::safetyVeil() const
{
    return closing_ || transition_ || workspacePending_ || !last_.seq || !surface_ || (decoder_ && !surface_->shownCommit());
}

bool RemoteViewerController::is1To1PixelExact() const
{
    if (!decoder_) return layout_.is1To1PixelExact;
    const auto c = surface_ ? surface_->shownCommit() : nullptr;
    return c && !safetyVeil() && c->viewport.pixelExact;
}

QVariantMap RemoteViewerController::viewportInfo() const
{
    const auto c = surface_ ? surface_->shownCommit() : nullptr;
    const auto g = c ? c->viewport.frame : render::FrameGeometry{};
    const bool exact = is1To1PixelExact();
    return {{"sourceWidth",g.verifiedSource ? g.sourceWidth : 0}, {"sourceHeight",g.verifiedSource ? g.sourceHeight : 0},
            {"encodedWidth",c ? g.encodedWidth : last_.width}, {"encodedHeight",c ? g.encodedHeight : last_.height},
            {"canvasWidth",viewport_.canvas.width()}, {"canvasHeight",viewport_.canvas.height()},
            {"pixelExact",exact}, {"sourcePixelExact",exact && c && c->viewport.sourcePixelExact},
            {"scaled",g.verifiedSource && (g.sourceWidth > g.encodedWidth || g.sourceHeight > g.encodedHeight)},
            {"reason",safetyVeil() ? tr("等待画面") : tr("未验证物理像素对齐")}};
}

QPointF RemoteViewerController::scrollSize() const
{
    const auto l = visibleLayout();
    if (l.sourceRectPx.isEmpty()) return {1, 1};
    return {l.sourceRectPx.width / l.remoteWidthPx, l.sourceRectPx.height / l.remoteHeightPx};
}

QPointF RemoteViewerController::scrollPosition() const
{
    const auto l = visibleLayout();
    if (l.sourceRectPx.isEmpty()) return {};
    return {l.sourceRectPx.x / l.remoteWidthPx, l.sourceRectPx.y / l.remoteHeightPx};
}

void RemoteViewerController::setScrollPosition(double x, double y)
{
    if (!qIsFinite(x) || !qIsFinite(y) || !pannable()) return;
    setPan({x * layout_.remoteWidthPx, y * layout_.remoteHeightPx});
}

void RemoteViewerController::setPan(render::FPoint pan)
{
    if (!surface_ || !pannable() || changingViewport_) return;
    // An explicit fullscreen pan replaces the saved offset for this source.
    if (savedWindowedPan_ && window_ && window_->visibility() == QWindow::FullScreen)
        savedWindowedPan_->pan = pan;
    else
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
    return edgePanStep(point, 1. / 60);
}

bool RemoteViewerController::edgePanStep(QPointF point, double seconds)
{
    auto visible = visibleLayout();
    if (visible.destRectPx.isEmpty() || !desiredPan_) return false;
    visible.clampedPanPx = *desiredPan_;
    const auto p = render::LogicalToPhysicalPx(visible, {point.x(), point.y()});
    const auto pan = render::EdgeFollowPanStep(visible, p.x, p.y, 40 * visible.devicePixelRatio,
                                                1440 * std::clamp(seconds, 0., .033));
    if (pan.x == layout_.clampedPanPx.x && pan.y == layout_.clampedPanPx.y) return false;
    setPan(pan);
    return true;
}

void RemoteViewerController::stopEdgePan()
{
    edgePoint_.reset();
    if (heldPan_ == Shortcut::none) panTimer_.stop();
}

void RemoteViewerController::stopPan()
{
    heldPan_ = Shortcut::none;
    stopEdgePan();
    stationaryPointer_.reset();
}

void RemoteViewerController::edgePanAt(QPointF p)
{
    if (!edgePanEnabled_ || heldPan_ != Shortcut::none || !active() || safetyVeil() || dropSnapshot_ ||
        !qIsFinite(p.x()) || !qIsFinite(p.y())) return;
    edgePoint_ = p;
    if (!panTimer_.isActive()) {
        panClock_.start();
        panTimer_.start();
    }
}

void RemoteViewerController::panKey(Shortcut cmd, bool down)
{
    if (!down) {
        if (cmd == Shortcut::none || cmd == heldPan_) {
            heldPan_ = Shortcut::none;
            panTimer_.stop();
        }
        return;
    }
    if (!active() || safetyVeil() || dropSnapshot_ || !pannable() || !desiredPan_) return;
    stopEdgePan();
    if (cmd == Shortcut::panCenter) {
        heldPan_ = Shortcut::none;
        panTimer_.stop();
        resetPan();
        return;
    }
    const auto d = panDirection(cmd);
    heldPan_ = cmd;
    setPan({desiredPan_->x + d.x * 48, desiredPan_->y + d.y * 48});
    panClock_.start();
    panTimer_.start();
}

void RemoteViewerController::panTick()
{
    if (!active() || safetyVeil() || !pannable() || !desiredPan_ || dropSnapshot_) {
        stopPan();
        return;
    }
    const auto dt = std::clamp(panClock_.restart() / 1000., 0., .033);
    if (heldPan_ != Shortcut::none) {
        const auto d = panDirection(heldPan_);
        setPan({desiredPan_->x + d.x * 1440 * dt, desiredPan_->y + d.y * 1440 * dt});
    } else if (!edgePoint_ || !edgePanEnabled_ || !edgePanStep(*edgePoint_, dt)) {
        stopEdgePan();
    }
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

void RemoteViewerController::toggleRelativeMouse()
{
    if (mouseMode_ != MouseMode::Off) {
        releaseRelativeMouse();
        return;
    }
    if (!pipe_ || !control() || !relativeMouseSupported_ || !active() || safetyVeil()) return;
    stopPan();
    cancelDrop();
    stationaryPointer_.reset();
    mouseMode_ = MouseMode::WaitingFrame;
    mouseTimeout_.start();
    if (!canCapture_) pipe_->send(KeyframeRequest);
    updateGameInput();
}

void RemoteViewerController::releaseRelativeMouse()
{
    const auto old = std::exchange(mouseMode_, MouseMode::Off);
    if (old == MouseMode::Off) return;
    mouseTimeout_.stop();
    // Escape is local and unconditional, even when the pipe stops draining.
    if (win_) {
        win_->setRelativeMouse(false);
        if (old == MouseMode::WaitingHost && win_->capturing()) win_->releasePressedKeys();
    }
    if (pipe_ && old != MouseMode::WaitingFrame)
        pipe_->send(GamingModeRequest, {{"type","relative_mouse_mode"},{"generation",generation_},{"enabled",false}});
    if (old == MouseMode::Locked) emit changed();
}

void RemoteViewerController::setGamepadEnabled(bool enabled)
{
    if (enabled == gamepadEnabled_) return;
    if (enabled) {
        if (!pipe_ || !control() || !gamepadAvailable_ || !active() || safetyVeil()) return;
        if (!pad_) pad_ = std::make_unique<LocalGamepad>();
        if (!pad_->read) {
            gamepadReason_ = QStringLiteral("xinput_unavailable");
            emit changed();
            return;
        }
        gamepadEnabled_ = true;
        if (!canCapture_) pipe_->send(KeyframeRequest);
        updateGameInput();
    } else {
        gamepadEnabled_ = false;
        pauseGamepad();
        localGamepadCount_ = 0;
    }
    emit changed();
}

void RemoteViewerController::pauseGamepad()
{
    padPoll_.stop();
    if (!pad_) return;
    pad_->stopRumble();
    if (pad_->attached && pipe_) pipe_->send(GamingInputBatch, padReport(generation_,false));
    pad_->attached = false;
    pad_->index = XUSER_MAX_COUNT;
    pad_->lastScan = 0;
}

void RemoteViewerController::pollGamepad()
{
    if (!gamepadEnabled_ || !gamepadAvailable_ || !pad_ || !pipe_ || !canCapture_ ||
        !control() || !active() || safetyVeil()) {
        pauseGamepad();
        return;
    }
    auto &p = *pad_;
    const auto now = gameClockMs();
    XINPUT_STATE sample{};
    if (!p.lastScan || now - p.lastScan >= 500) {
        p.lastScan = now;
        int count = 0;
        bool found = false;
        for (DWORD i = 0; i < XUSER_MAX_COUNT; ++i) {
            XINPUT_STATE state{};
            if (p.read(i, &state) != ERROR_SUCCESS) continue;
            ++count;
            // The host exposes one logical X360 slot. Never reroute its
            // feedback to a different local device when a pad unplugs.
            if (p.index == XUSER_MAX_COUNT) p.index = i;
            if (i == p.index) {
                found = true;
                sample = state;
            }
        }
        if (localGamepadCount_ != count) {
            localGamepadCount_ = count;
            emit changed();
        }
        if (p.index == XUSER_MAX_COUNT) return;
        if (!found) {
            setGamepadEnabled(false);
            return;
        }
        padPoll_.setInterval(4);
    } else if (p.index == XUSER_MAX_COUNT) {
        return;
    } else if (p.read(p.index, &sample) != ERROR_SUCCESS) {
        setGamepadEnabled(false);
        return;
    }

    auto &s = sample.Gamepad;
    s.wButtons &= ~0x0c00; // XInput reserves Guide and the adjacent bit.
    if (!p.attached) {
        // Require actual release before the first neutral report. Use the
        // XInput resting tolerances only here, preserving later raw axes.
        if (s.wButtons || s.bLeftTrigger > XINPUT_GAMEPAD_TRIGGER_THRESHOLD ||
            s.bRightTrigger > XINPUT_GAMEPAD_TRIGGER_THRESHOLD ||
            qAbs(int(s.sThumbLX)) > XINPUT_GAMEPAD_LEFT_THUMB_DEADZONE ||
            qAbs(int(s.sThumbLY)) > XINPUT_GAMEPAD_LEFT_THUMB_DEADZONE ||
            qAbs(int(s.sThumbRX)) > XINPUT_GAMEPAD_RIGHT_THUMB_DEADZONE ||
            qAbs(int(s.sThumbRY)) > XINPUT_GAMEPAD_RIGHT_THUMB_DEADZONE) return;
        s = {};
    } else if (p.packet == sample.dwPacketNumber && now - p.lastReport < 36) return;
    if (!pipe_->send(GamingInputBatch, padReport(generation_,true,s))) {
        setGamepadEnabled(false);
        return;
    }
    if (!p.attached) p.attachedAt = now;
    p.packet = sample.dwPacketNumber;
    p.attached = true;
    p.lastReport = now;
}

void RemoteViewerController::updateGameInput()
{
    if (!pipe_ || !canCapture_ || !control() || !active() || safetyVeil()) return;
    // Closing the local control center invalidates the older presentation.
    // Wait for a fresh active receipt before making either request.
    if (mouseMode_ == MouseMode::WaitingFrame) {
        mouseRequestedAt_ = gameClockMs();
        if (pipe_->send(GamingModeRequest, {{"type","relative_mouse_mode"},{"generation",generation_},{"enabled",true}}))
            mouseMode_ = MouseMode::WaitingHost;
        else releaseRelativeMouse();
    }
    if (gamepadEnabled_ && gamepadAvailable_ && !padPoll_.isActive()) {
        padPoll_.start(500);
        pollGamepad();
    }
}

void RemoteViewerController::receiveGameState(const QJsonObject &state, qint64 receivedMs)
{
    if (!control() || generation_ <= 0 || state["generation"].toInteger() != generation_) return;
    if (state["type"] == "gamepad_rumble") {
        if (gamepadEnabled_ && gamepadAvailable_ && pad_ && canCapture_ && active() && !safetyVeil()
            && receivedMs >= pad_->attachedAt)
            pad_->rumble(WORD(state["low"].toInt()), WORD(state["high"].toInt()),
                         std::min(receivedMs + state["durationMs"].toInt(), pad_->lastReport + 150));
        return;
    }
    relativeMouseSupported_ = state["relativeMouseSupported"].toBool();
    gamepadAvailable_ = state["gamepadAvailable"].toBool();
    gamepadReason_ = state["gamepadReason"].toString();
    if (!gamepadAvailable_) setGamepadEnabled(false);
    if (mouseMode_ == MouseMode::WaitingHost && relativeMouseSupported_ && receivedMs < mouseRequestedAt_) {
        // This capability snapshot was queued before the latest user action.
        emit changed();
        return;
    }
    if (mouseMode_ == MouseMode::WaitingHost && state["relativeMouseActive"].toBool()) {
        if (relativeMouseSupported_ && canCapture_ && active() && !safetyVeil() && win_->setRelativeMouse(true)) {
            mouseTimeout_.stop();
            mouseMode_ = MouseMode::Locked;
        } else releaseRelativeMouse();
    } else if (!relativeMouseSupported_ || (!state["relativeMouseActive"].toBool() &&
               (mouseMode_ == MouseMode::WaitingHost || mouseMode_ == MouseMode::Locked))) {
        releaseRelativeMouse();
    }
    emit changed();
}

void RemoteViewerController::resetGameCapabilities()
{
    releaseRelativeMouse();
    setGamepadEnabled(false);
    gamepadAvailable_ = relativeMouseSupported_ = false;
    gamepadReason_.clear();
}

void RemoteViewerController::clearInput()
{
    stopPan();
    ++focusGeneration_;
    leaseActive_ = false;
    canCapture_ = false;
    if (win_) win_->setCapture(false);
    releaseRelativeMouse();
    if (localUi_ && control() && !closing_ && window_ && window_->isActive() && window_->isExposed())
        pauseGamepad();
    else
        setGamepadEnabled(false);
    if (pipe_) pipe_->sendClearInput();
}
void RemoteViewerController::hidden()
{
    if (pipe_ && last_.seq) pipe_->sendReceipt(last_,false,false,identity_);
    inFlight_.reset();
    latestIntent_.reset();
    cancelDrop();
    if (surface_) surface_->revokePresentation();
    last_ = {};
    if (win_) win_->setCanvasCursor(false);
    pendingSas_ = false;
    clearInput();
    if (!closing_ && surface_) refreshViewport();
    emit viewportChanged();
}

void RemoteViewerController::displayChanging()
{
    ++displayRevision_;
    transition_ = true;
    resultReceived_ = false;
    savedWindowedPan_.reset();
    hidden();
}

void RemoteViewerController::updateInput()
{
    const bool activeControl = control() && active();
    const bool enable = activeControl && leaseActive_ && !transition_;
    if (canCapture_ && !enable) clearInput();
    canCapture_ = enable;
    if (win_) {
        win_->setCapture(enable);
        win_->setCanvasCursor(activeControl && !safetyVeil());
    }
    if (mouseMode_ != MouseMode::Off || gamepadEnabled_) updateGameInput();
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
    const auto c = surface_ ? surface_->shownCommit() : nullptr;
    if (decoder_ && (!c || c->meta.seq != meta.seq || c->viewport.frame.sourceRevision != sourceRevision_ ||
                     c->viewport.frame.displayRevision != displayRevision_)) return;
    const auto revision = c ? c->viewport.layout.revision : geometryRevision();
    const bool sameFrame = meta.epoch == last_.epoch && meta.configId == last_.configId && meta.seq == last_.seq;
    if (meta.epoch == last_.epoch && meta.configId == last_.configId && meta.seq < last_.seq) return;
    if (c) acknowledgeViewport(c->viewport);
    if (sameFrame && identity_.geometryRevision == revision) {
        if (!resizeTimer_.isActive()) publishViewport();
        return;
    }
    if (transition_) {
        if (!resultReceived_ || (!expectedSize_.isEmpty() && expectedSize_ != QSize(meta.width,meta.height))) {
            publishViewport();
            return;
        }
        transition_ = false;
    }
    const bool mappingChanged = identity_.geometryRevision != revision;
    if (win_ && c && !workspacePending_) {
        const auto &v = c->viewport.frame.videoRectPx;
        win_->tightenWindowBounds({v.width, v.height});
    }
    // Preserve AU tags verbatim. The bridge deduplicates proof by sequence.
    last_ = meta;
    identity_ = {identity_.presentId + 1, sourceRevision_, displayRevision_, revision,
                 c ? c->viewport.windowGeneration : viewport_.windowGeneration,
                 c ? c->viewport.visibilityEpoch : viewport_.visibilityEpoch, focusGeneration_, meta.seq};
    if (!error_.isEmpty()) { error_.clear(); emit changed(); }
    leaseActive_ = active();
    pipe_->sendReceipt(meta,true,leaseActive_,identity_);
    updateInput();
    emit viewportChanged();
    if (mappingChanged && stationaryPointer_ && canCapture_) pointer("move", *stationaryPointer_);
    if (!resizeTimer_.isActive()) publishViewport();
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

void RemoteViewerController::handle(Message type,QJsonObject o, qint64 receivedMs)
{
    switch (type) {
    case GamingInputState:
        receiveGameState(o, receivedMs);
        return;
    case ViewportState:
        receiveViewportState(o);
        return;
    case SessionState:
        if (o["phase"] == "connected" && session_["phase"] != "connected") {
            if (generation_) {
                ++sourceRevision_;
                refreshViewport();
            }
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
            resetGameCapabilities();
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
    resetGameCapabilities(); // Release before waiting on viewport saves or decoder shutdown.
    if (window_ && win_) win_->saveWindowBounds();
    // Merge a final normal-rect edit with any changes made during an earlier
    // save, using its acknowledged revision. Never retry a conflicting edit.
    if (!forUpdate && pipe_ && !queuedViewportPatch_.isEmpty() && !sentViewportPatch_.isEmpty())
        receiveViewportState(pipe_->waitForViewportState());
    closing_ = true;
    displayTimeout_.stop();
    if (window_) {
        window_->removeEventFilter(this);
    }
    clipboardSave_.stop();
    resizeTimer_.stop();
    heartbeat_.stop();
    disconnect(sceneReady_); disconnect(sceneLost_);
    disconnect(refreshChanged_);
    if (forUpdate) {
        hidden();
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
        if (!win_ || !windowedPx_.isValid() || !win_->restoreWindowBounds(nullptr, windowedPx_))
            window_->setGeometry(windowed_);
        if (wasMaximized_) window_->showMaximized();
        if (savedWindowedPan_) {
            savedWindowedPan_->restoring = true;
            refreshViewport();
        }
    } else {
        savedWindowedPan_.reset();
        if (pannable() && (mode_ == ScaleMode::Actual1To1 || mode_ == ScaleMode::Fill))
            savedWindowedPan_ = WindowedPan{layout_.clampedPanPx, mode_, viewport_.remote, viewport_.canvas, zoom_, sourceRevision_, displayRevision_};
        wasMaximized_ = window_->visibility() == QWindow::Maximized;
        // Qt emulates maximization for frameless windows. Transition through
        // normal mode so fullscreen does not replace Qt's saved restore bounds.
        if (wasMaximized_) Frameless::restore(window_);
        windowed_ = window_->geometry();
        windowedPx_ = win_ ? win_->normalWindowBounds() : QRect{};
        if (!windowed_.isValid()) return;
        window_->showFullScreen();
    }
}

std::optional<render::AppliedViewport> RemoteViewerController::inputViewport() const
{
    if (!surface_ || !last_.seq || closing_ || transition_ || workspacePending_ || surface_->physicalSize() != viewport_.canvas ||
        (window_ && window_->effectiveDevicePixelRatio() != viewport_.dpr)) return {};
    if (!decoder_) { // synthetic software scene with no decoder
        auto v = surface_->canvasIdentity();
        v.layout = layout_;
        return v;
    }
    const auto c = surface_->shownCommit(true);
    if (!c || c->meta.epoch != last_.epoch || c->meta.configId != last_.configId ||
        c->meta.width != last_.width || c->meta.height != last_.height ||
        c->viewport.frame.sourceRevision != sourceRevision_ || c->viewport.frame.displayRevision != displayRevision_) return {};
    const auto &shown = c->viewport.layout;
    // During continuous pan, the displayed frame can trail the latest intent.
    // A reused revision must still describe exactly the submitted mapping.
    if (shown.revision == layout_.revision) {
        if (!render::sameMapping(shown, layout_)) return {};
    } else if (inFlight_ && inFlight_->revision == shown.revision) {
        if (!render::sameMapping(shown, inFlight_->layoutFor({last_.width, last_.height}))) return {};
    } else if (shown.revision != identity_.geometryRevision) return {};
    return c->viewport;
}

std::optional<QPointF> RemoteViewerController::normalized(QPointF point) const
{
    const auto v = inputViewport();
    return v ? mapPoint(v->layout, point) : std::nullopt;
}

std::optional<QPointF> RemoteViewerController::mapPoint(const render::ViewportLayout &layout, QPointF point) const
{
    if (!qIsFinite(point.x()) || !qIsFinite(point.y()) || !surface_->boundingRect().contains(point)) return {};
    const auto p = render::LogicalToPhysicalPx(layout, {point.x(), point.y()});
    const auto hit = render::ClientPxToRemoteNormalized(layout, p.x, p.y);
    if (!hit.insideVideo) return {};
    return QPointF(hit.normX, hit.normY);
}

void RemoteViewerController::pointer(QString kind,QPointF point,int button,bool down,int wheelX,int wheelY)
{
    if (!pipe_ || !active() || !canCapture_ || mouseMode_ != MouseMode::Off) return;
    if (kind == "move" && qIsFinite(point.x()) && qIsFinite(point.y())) stationaryPointer_ = point;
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

std::optional<DropSnapshot> RemoteViewerController::currentDrop() const
{
    if (mouseMode_ != MouseMode::Off) return {};
    const auto v = inputViewport();
    if (!v || !control()) return {};
    return DropSnapshot{*v, quint64(generation_), focusGeneration_};
}

QString RemoteViewerController::beginDrop()
{
    stopPan();
    dropSnapshot_ = currentDrop();
    return dropSnapshot_ ? QString::number(dropSnapshot_->target.layout.revision) : QString{};
}

bool RemoteViewerController::drop(const QList<QUrl> &urls, QPointF point)
{
    const auto frozen = std::exchange(dropSnapshot_, {});
    const auto now = currentDrop();
    if (!frozen || !now || !frozen->matches(*now)) return false;
    return sendDrop(urls, point, *now);
}

bool RemoteViewerController::drop(const QList<QUrl> &urls, QPointF point, quint64 eventRevision)
{
    const auto now = currentDrop();
    return now && now->target.layout.revision == eventRevision && sendDrop(urls, point, *now);
}

bool RemoteViewerController::sendDrop(const QList<QUrl> &urls, QPointF point, const DropSnapshot &snapshot)
{
    point = std::exchange(dropPoint_, std::nullopt).value_or(point);
    if (!pipe_ || urls.isEmpty() || urls.size() > 256) return false;
    QJsonArray paths;
    for (const auto &url : urls) {
        if (!url.isLocalFile() || !QFileInfo(url.toLocalFile()).isAbsolute()) return false;
        paths.append(url.toLocalFile());
    }
    QJsonObject o{{"paths",paths},{"generation",generation_}};
    auto p = mapPoint(snapshot.target.layout, point);
    if (p) { o["x"] = p->x(); o["y"] = p->y(); }
    return pipe_->send(FileDrop,o);
}
void RemoteViewerController::sas()
{
    if (!pipe_ || !control()) return;
    if (mouseMode_ != MouseMode::Off || gamepadEnabled_) clearInput();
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
    displayChanging();
    if (!pipe_->send(DisplayApply,payload)) { transition_ = false; return; }
    chosenPreference_ = chosen;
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
    displayChanging();
    if (!pipe_->send(SuperScreenSet,payload)) {
        transition_ = false;
        superScreenError_ = tr("显示操作未发送，请重试。");
        emit changed();
        return;
    }
    superScreenBusy_ = true;
    ++awaitingDisplayReceipt_;
    superScreenError_.clear();
    resultReceived_ = false;
    displayTimeout_.start();
    emit changed();
}

void RemoteViewerController::restoreDisplay()
{
    if (!pipe_ || !control() || superScreenBusy_) return;
    displayChanging();
    if (!pipe_->send(DisplayRestore,{{"resetPreference",false},{"generation",generation_}})) {
        transition_ = false;
        return;
    }
    ++awaitingDisplayReceipt_;
    outstandingDisplay_ = true;
    resultReceived_ = false;
    displayTimeout_.start();
}
