#include "nv12_presenter.h"
#include "remote_viewer_controller.h"
#include "viewer_surface.h"
#include <QGuiApplication>
#include <QQmlApplicationEngine>
#include <QQuickGraphicsConfiguration>
#include <QQuickGraphicsDevice>
#include <QQuickRenderControl>
#include <QQuickRenderTarget>
#include <QQuickWindow>
#include <QSignalSpy>
#include <QTest>
#include <array>
#include <cstring>
#include <initializer_list>
#include <utility>
#include <vector>

using namespace landremote::decoder;
using namespace landremote::render;
using Microsoft::WRL::ComPtr;

class ViewportSurfaceTest : public QObject {
    Q_OBJECT
private slots:
    void initTestCase()
    {
        QCOMPARE(QGuiApplication::platformName(), QStringLiteral("offscreen"));
        if (QGuiApplication::arguments().contains("chromeEscAndVeil"))
            QQuickWindow::setGraphicsApi(QSGRendererInterface::Software);
        else
            QQuickWindow::setGraphicsApi(QSGRendererInterface::Direct3D11);
    }

    void workspaceBounds()
    {
        const QVector<QRect> areas{{-1920,-160,1920,1000}, {0,60,1600,840}, {1600,0,1280,720}};
        auto pick = [&](QRect bounds, int bench = 2, int viewer = 0, int primary = 1) {
            return RemoteViewerWin::selectWorkArea(areas, bounds, bench, viewer, primary);
        };
        QCOMPARE(pick({-1200,90,1560,650}), 0); // most pixels on the negative monitor
        QCOMPARE(pick({-190,70,1050,740}), 1);
        QCOMPARE(pick({-140,-120,410,160}), 0); // not the taskbar on monitor 1
        QCOMPARE(pick({3400,140,800,600}), 2);
        QCOMPARE(pick({-5000,-800,1200,400}), 0);
        QCOMPARE(pick({}), 2);
        QCOMPARE(pick({}, -1), 0);
        QCOMPARE(pick({}, -1, -1), 1);
        QCOMPARE(pick({}, 99, -1, -1), -1);
        for (qreal dpr : {1., 1.25, 1.5, 1.75, 2.}) {
            const auto restored = RemoteViewerWin::initialWindowBounds(
                areas[0], {}, {400,300}, 36, dpr, {-4000,-900,4,3});
            QCOMPARE(restored, QRect(-1920,-160,qRound(400*dpr),qRound(300*dpr)));
            const QRect tiny(-700,-380,320,225);
            QCOMPARE(RemoteViewerWin::initialWindowBounds(tiny, {}, {400,300}, 36, dpr), tiny);
            QCOMPARE(RemoteViewerWin::initialWindowBounds(areas[0], {}, {400,300}, 36, dpr),
                     QRect(-1728,-60,1536,800));
        }

        QQuickRenderControl control;
        QQuickWindow window(&control);
        ViewerSurface item(window.contentItem());
        RemoteViewerController c;
        c.window_ = &window;
        c.surface_ = &item;
        window.installEventFilter(&c);
        item.setSize({640,480});
        c.last_ = {0,0,1,false,640,480};
        item.framePresented(c.last_);
        c.refreshViewport();
        QVERIFY(c.normalized({100,100}));
        const auto prior = c.geometryRevision();
        window.setProperty("_lrWorkspacePending", true);
        QVERIFY(!c.normalized({100,100}) && c.safetyVeil());
        item.setPosition({0.25,35.5});
        window.setProperty("_lrWorkspacePending", false);
        QCOMPARE(c.viewport_.canvasOriginPx.x, .25);
        QCOMPARE(c.viewport_.canvasOriginPx.y, 35.5);
        QVERIFY(c.geometryRevision() > prior);
        QVERIFY(c.normalized({100,100}));
    }

    void viewportPreferences()
    {
        RemoteViewerController c;
        c.viewportControls_ = true;
        QJsonObject global{{"scaleMode","fit"}, {"edgePanEnabled",true},
                           {"defaultWindowed",true}, {"rememberWindowBounds",true}};
        QJsonObject peer{{"edgePanEnabled",false}, {"scaleMode","fill"}, {"defaultWindowed",false}};
        auto effective = global;
        for (auto it = peer.constBegin(); it != peer.constEnd(); ++it) effective[it.key()] = it.value();
        QJsonObject state{{"global",global}, {"override",peer}, {"effective",effective},
                          {"revision","9007199254740999"}, {"result","ok"}};
        c.handle(viewer::ViewportState, state);
        QCOMPARE(c.scaleMode(), "fill");
        QVERIFY(!c.defaultWindowed_ && !c.edgePanEnabled() && c.rememberBounds_);
        QVERIFY(c.viewportSettings()["overridden"].toBool());
        c.resetViewportOverrides();
        QCOMPARE(c.scaleMode(), "fit");
        QVERIFY(c.defaultWindowed_ && c.edgePanEnabled());
        QCOMPARE(c.queuedViewportPatch_.size(), 5);
        QVERIFY(c.queuedViewportPatch_["edgePanEnabled"].isNull());
        c.setEdgePanEnabled(false);
        QCOMPARE(c.queuedViewportPatch_["edgePanEnabled"], QJsonValue(false));
        c.setScaleMode("fit"); // an explicit global-equivalent choice survives
        QCOMPARE(c.queuedViewportPatch_["scaleMode"].toString(), "fit");
        c.setRememberWindowBounds(false);
        QVERIFY(!c.rememberBounds_);

        c.sentViewportPatch_ = std::exchange(c.queuedViewportPatch_, {});
        c.setDefaultWindowed(false);
        global["scaleMode"] = "actual_1to1";
        state["global"] = global;
        state["revision"] = "9007199254741000";
        c.handle(viewer::ViewportState, state);
        QVERIFY(!c.sentViewportPatch_.isEmpty() && !c.queuedViewportPatch_.isEmpty());
        QCOMPARE(c.scaleMode(), "fit");
        state["result"] = "conflict";
        c.handle(viewer::ViewportState, state);
        QVERIFY(c.sentViewportPatch_.isEmpty() && c.queuedViewportPatch_.isEmpty());
        QVERIFY(!c.viewportError_.isEmpty() && c.rememberBounds_ && !c.defaultWindowed_);
        QCOMPARE(c.scaleMode(), "fill");
        c.mode_ = ScaleMode::Actual1To1;
        c.zoom_ = 1.25;
        c.setRememberWindowBounds(false);
        QCOMPARE(c.scaleMode(), "actual_1to1"); // a session zoom survives a bounds edit
        QVERIFY(c.manualZoom());
    }

    void negotiatedTelemetry()
    {
        RemoteViewerController controller;
        controller.pipeV2_ = true;
        controller.session_ = {{"phase","connected"}};
        auto &cfg = controller.activeConfig_.emplace();
        cfg.codec = "hevc";
        cfg.chroma = "4:4:4";
        cfg.epoch = 9007199254740999ULL;
        QJsonObject path{{"epoch","9007199254740999"},{"route","lan"},{"family","ipv4"},{"relayProtocol",""},
                         {"videoKbps",6500},{"rttKnown",true},{"rttMs",2.5},{"lossPct",QJsonValue::Null}};
        controller.handle(viewer::PathStats, path);
        controller.handle(viewer::Telemetry, {{"transport","UDP LAN"},{"fps",60}});
        path["epoch"] = "9007199254740998";
        path["rttMs"] = 51;
        controller.handle(viewer::PathStats, path);
        const auto stats = controller.telemetry();
        QCOMPARE(stats["codec"].toString(), "HEVC 4:4:4");
        QCOMPARE(stats["transport"].toString(), "UDP LAN");
        QCOMPARE(stats["family"].toString(), "ipv4");
        QCOMPARE(stats["rttMs"].toDouble(), 2.5);
        QCOMPARE(stats["bitrateKbps"].toInt(), 6500);
        QVERIFY(stats["lossPct"].isNull());
        controller.handle(viewer::SessionState, {{"phase","reconnecting"}});
        QVERIFY(!controller.telemetry().contains("route"));
        QVERIFY(!controller.activeConfig_);
    }

    void missingDevice()
    {
        RemoteViewerController controller;
        QSignalSpy closed(&controller, &RemoteViewerController::closeRequested);
        controller.installDecoder({});
        QCOMPARE(closed.count(), 1);
        QVERIFY(controller.closing_ && !controller.error().isEmpty());
    }

    void decoderTeardown_data()
    {
        QTest::addColumn<int>("code");
        QTest::newRow("removed") << int(DXGI_ERROR_DEVICE_REMOVED);
        QTest::newRow("reset") << int(DXGI_ERROR_DEVICE_RESET);
        QTest::newRow("retry-budget-exhausted") << int(E_FAIL);
    }

    void decoderTeardown()
    {
        QFETCH(int, code);
        ComPtr<ID3D11Device> gpu;
        QCOMPARE(D3D11CreateDevice(nullptr, D3D_DRIVER_TYPE_HARDWARE, nullptr,
            D3D11_CREATE_DEVICE_BGRA_SUPPORT | D3D11_CREATE_DEVICE_VIDEO_SUPPORT,
            nullptr, 0, D3D11_SDK_VERSION, &gpu, nullptr, nullptr), S_OK);
        ViewerSurface item;
        RemoteViewerController controller;
        controller.surface_ = &item;
        controller.session_ = {{"phase","connected"},{"controlAuthorized",true}};
        QSignalSpy closed(&controller, &RemoteViewerController::closeRequested);
        auto post = [&](DecoderFailure failure) {
            const auto generation = controller.decoderGeneration_;
            QMetaObject::invokeMethod(&controller, [&,generation,failure] {
                controller.decoderFailed(generation, code, failure);
            }, Qt::QueuedConnection);
        };
        controller.installDecoder(gpu);
        QVERIFY(controller.decoder_);
        post(DecoderFailure::Terminal);
        controller.sceneInvalidated();
        QVERIFY(!controller.decoder_ && controller.sceneDeadline_);
        controller.installDecoder(gpu);
        QVERIFY(!controller.sceneDeadline_);
        QCoreApplication::sendPostedEvents(&controller, QEvent::MetaCall);
        QVERIFY(controller.decoder_ && controller.error().isEmpty());
        QCOMPARE(closed.count(), 0);
        post(DecoderFailure::Recovering);
        QCoreApplication::sendPostedEvents(&controller, QEvent::MetaCall);
        QVERIFY(!controller.error().isEmpty());
        QCOMPARE(closed.count(), 0);
        QVERIFY(controller.decoder_);

        controller.canCapture_ = controller.leaseActive_ = true;
        controller.last_.seq = 42;
        post(DecoderFailure::Terminal);
        post(DecoderFailure::Terminal);
        QCoreApplication::sendPostedEvents(&controller, QEvent::MetaCall);
        QCOMPARE(closed.count(), 1);
        QVERIFY(controller.closing_ && !controller.decoder_);
        QVERIFY(!controller.canCapture_ && !controller.leaseActive_ && !controller.last_.seq);
        QVERIFY(!controller.session()["controlAuthorized"].toBool());
        QCOMPARE(controller.session()["phase"].toString(), QStringLiteral("closed"));
        QVERIFY(controller.error().contains(QString::number(quint32(code), 16)));
    }

    void missingReplacement()
    {
        QQuickRenderControl control;
        QQuickWindow window(&control);
        RemoteViewerController controller;
        QSignalSpy closed(&controller, &RemoteViewerController::closeRequested);
        controller.window_ = &window;
        controller.sceneDeadline_.emplace(0);
        QVERIFY(controller.checkDecoderDevice()); // hidden windows may have no scene graph
        window.show();
        QVERIFY(!controller.checkDecoderDevice());
        QCOMPARE(closed.count(), 1);
        QVERIFY(controller.error().contains(QString::number(quint32(HRESULT_FROM_WIN32(ERROR_TIMEOUT)), 16)));
    }

    void lateSwap()
    {
        QQuickRenderControl control;
        QQuickWindow window(&control);
        auto *surface = new ViewerSurface(window.contentItem());
        const auto feed = surface->feed();
        window.frameSwapped();
        delete surface;
        window.frameSwapped();
        QCoreApplication::sendPostedEvents(nullptr, QEvent::MetaCall);
        QCOMPARE(feed->clear(), SubmitResult::Closed);

        PresentationState state;
        state.windowGeneration = 9;
        state.visibilityEpoch = 3;
        auto stage = [&](quint64 seq, int pan, quint64 windowGeneration, quint64 epoch) {
            PresentationCommit c;
            c.meta.seq = seq;
            c.viewport.windowGeneration = windowGeneration;
            c.viewport.visibilityEpoch = epoch;
            c.viewport.layout = ComputeViewportLayout(500, 500, 200, 100, 1., ScaleMode::Actual1To1,
                                                       FPoint{double(pan), 10});
            state.stage(std::make_shared<const PresentationCommit>(c));
        };
        stage(1, 1, 9, 3);
        state.swap();
        stage(2, 1, 9, 3);
        QVERIFY(state.snapshot(true)); // identical mapping remains interactive
        stage(2, 2, 9, 3);
        QVERIFY(!state.snapshot(true));
        QVERIFY(state.snapshot(false)); // no loss of the keyboard lease
        stage(2, 1, 9, 3);
        state.swap();
        QCOMPARE(state.snapshot(true)->meta.seq, 2u);
        state.clear();
        stage(3, 1, 9, 3); // late callback after hide
        state.swap();
        QVERIFY(!state.snapshot(true));
        stage(4, 1, 8, 4); // detached window
        state.swap();
        QVERIFY(!state.snapshot(true));
        QVERIFY(!state.vacant(3)); // a queued loss belongs to its original epoch
        const auto failed = state.clear(false);
        QVERIFY(state.vacant(failed));
        stage(5, 1, 9, 4);
        QVERIFY(!state.vacant(failed)); // do not revoke a replacement awaiting swap
        state.swap();
        QCOMPARE(state.snapshot(true)->meta.seq, 5u);

        ViewerSurface moved(window.contentItem());
        moved.revokePresentation();
        const auto old = moved.canvasIdentity();
        moved.setParentItem(nullptr);
        const auto next = moved.canvasIdentity();
        QVERIFY(next.windowGeneration > old.windowGeneration);
        QVERIFY(next.visibilityEpoch > old.visibilityEpoch);
    }

    void displayVeilAndPanKeys()
    {
        ViewerSurface item;
        RemoteViewerController c;
        c.surface_ = &item;
        c.last_ = {0, 0, 1, false, 1280, 720};
        c.heldPan_ = Shortcut::panRight;
        c.canCapture_ = c.leaseActive_ = true;
        c.panTimer_.start();
        c.displayChanging();
        QVERIFY(c.safetyVeil() && !c.canCapture_ && !c.leaseActive_ && !c.panTimer_.isActive());
        QVERIFY(!c.normalized({1, 1}) && c.heldPan_ == Shortcut::none);

        // A local chord must release both remote modifiers and never send
        // an arrow, including key repeat. AltGr stays remote.
        KeyboardRoute route;
        std::vector<int> remote;
        std::vector<Shortcut> actions;
        auto key = [&](UINT vk, bool down) {
            return route.route(true, 0, {vk, 0, false}, down,
                [&](PhysicalKey k, bool pressed) { remote.push_back(pressed ? int(k.vk) : -int(k.vk)); },
                [&](Shortcut action) { actions.push_back(action); }, true, false, false, true);
        };
        for (auto vk : {VK_LCONTROL, VK_LMENU, VK_LEFT, VK_LEFT}) QVERIFY(key(vk, true));
        for (auto vk : {VK_LEFT, VK_LCONTROL, VK_LMENU}) QVERIFY(key(vk, false));
        QCOMPARE(actions.size(), 1u);
        QCOMPARE(actions.front(), Shortcut::panLeft);
        QCOMPARE(remote, std::vector<int>({VK_LCONTROL,VK_LMENU,-VK_LCONTROL,-VK_LMENU}));
        for (auto vk : {VK_LCONTROL, VK_RMENU, VK_HOME}) QVERIFY(key(vk, true));
        QCOMPARE(actions.size(), 1u);
        QCOMPARE(remote.back(), VK_HOME);

        route.reset();
        remote.clear();
        route.bindings.fullscreen = {VK_LEFT, {true, true, false, false}};
        route.bindings.sas = {};
        for (auto vk : {VK_LCONTROL, VK_LMENU, VK_LEFT, VK_LEFT}) QVERIFY(key(vk, true));
        QCOMPARE(actions.back(), Shortcut::fullscreen);
        QCOMPARE(remote, std::vector<int>({VK_LCONTROL,VK_LMENU,-VK_LCONTROL,-VK_LMENU}));
        for (auto vk : {VK_LEFT, VK_LCONTROL, VK_LMENU}) QVERIFY(key(vk, false));
        QCOMPARE(remote.size(), 4u);
        for (auto vk : {VK_LCONTROL, VK_LMENU, VK_END}) QVERIFY(key(vk, true));
        QCOMPARE(remote.back(), VK_END);
        QVERIFY(key(VK_END, false));
        route.bindings.sas = {VK_DELETE, {true, true, false, false}};
        QVERIFY(!key(VK_DELETE, true));
        QCOMPARE(actions.size(), 2u);
        c.setShortcuts({{"fullscreen","Ctrl+Alt+Delete"},{"mute","disabled"},{"sas","disabled"}});
        QCOMPARE(c.shortcuts()["fullscreen"].toString(), "Ctrl+Alt+F");
        c.setShortcuts({{"fullscreen","Win+Home"},{"mute","Win+Home"},{"sas","disabled"}});
        QCOMPARE(c.shortcuts()["mute"].toString(), "Ctrl+Alt+M");
    }

    void fullscreenPan_data()
    {
        QTest::addColumn<bool>("fill");
        QTest::newRow("actual_1to1") << false;
        QTest::newRow("fill") << true;
    }

    void fullscreenPan()
    {
        QFETCH(bool, fill);
        QQuickRenderControl control;
        QQuickWindow window(&control);
        window.setGeometry(0, 0, 2560, 1540);
        window.showNormal();
        ViewerSurface item(window.contentItem());
        RemoteViewerController controller;
        controller.window_ = &window;
        controller.surface_ = &item;
        controller.mode_ = fill ? ScaleMode::Fill : ScaleMode::Actual1To1;
        item.setActualSize(!fill);
        connect(&item, &ViewerSurface::viewportChanged, &controller, &RemoteViewerController::refreshViewport);
        item.setSize({2560, 1483});
        controller.last_ = {0, 0, 1, false, 2560, 1600};
        item.framePresented(controller.last_);
        QCOMPARE(controller.viewportLayout().sourceRectPx.y, fill ? 58.5 : 59.);
        controller.setScrollPosition(0, 87. / 1600);
        for (int i = 0; i < 3; ++i) {
            controller.toggleFullscreen();
            QCOMPARE(window.visibility(), QWindow::FullScreen);
            item.setSize({2560, 1600});
            QCOMPARE(controller.viewportLayout().sourceRectPx.y, 0.);
            controller.toggleFullscreen();
            QCOMPARE(window.visibility(), QWindow::Windowed);
            item.setSize({2560, 1562}); // title bar before the final work area
            QCOMPARE(controller.viewportLayout().sourceRectPx.y, 38.);
            controller.publishViewport();
            item.setSize({2560, 1483});
            QCOMPARE(controller.viewportLayout().sourceRectPx.y, 87.);
            if (!fill) QCOMPARE(item.panY(), 87.);
            QCOMPARE(controller.normalized({0, 0}), std::optional<QPointF>(QPointF(0, 87. / 1599)));
        }
        controller.toggleFullscreen();
        item.setSize({2560, 1530});
        controller.setScrollPosition(0, 11. / 1600);
        controller.toggleFullscreen();
        item.setSize({2560, 1483});
        QCOMPARE(controller.viewportLayout().sourceRectPx.y, 11.);
        controller.toggleFullscreen();
        item.setSize({2560, 1600});
        controller.last_ = {0, 0, 2, false, 2560, 1800};
        item.framePresented(controller.last_);
        controller.toggleFullscreen();
        item.setSize({2560, 1483});
        QVERIFY(!controller.savedWindowedPan_);
        QVERIFY(controller.viewportLayout().sourceRectPx.y != 11.);
    }

    void cropAndPan()
    {
        ComPtr<ID3D11Device> gpu;
        ComPtr<ID3D11DeviceContext> context;
        QCOMPARE(D3D11CreateDevice(nullptr, D3D_DRIVER_TYPE_HARDWARE, nullptr,
            D3D11_CREATE_DEVICE_BGRA_SUPPORT | D3D11_CREATE_DEVICE_VIDEO_SUPPORT,
            nullptr, 0, D3D11_SDK_VERSION, &gpu, nullptr, &context), S_OK);

        // Test-only synthetic NV12. Gray padding surrounds the white aperture.
        // A black corner starts at (57,47), with a one-pixel white stroke at x=60.
        constexpr int w = 352, h = 208, left = 16, top = 8;
        std::vector<BYTE> bytes(w * h * 3 / 2, 128);
        for (int y = 0; y < 192; ++y)
            for (int x = 0; x < 320; ++x)
                bytes[(top + y) * w + left + x] = x >= 57 && x != 60 && y >= 47 ? 16 : 235;
        D3D11_TEXTURE2D_DESC desc{};
        desc.MipLevels = desc.ArraySize = desc.SampleDesc.Count = 1;
        desc.Width = w; desc.Height = h;
        desc.Format = DXGI_FORMAT_NV12;
        desc.BindFlags = D3D11_BIND_RENDER_TARGET;
        D3D11_SUBRESOURCE_DATA init{bytes.data(), w, UINT(bytes.size())};
        Texture2D input, output, markers;
        QCOMPARE(gpu->CreateTexture2D(&desc, &init, &input), S_OK);
        auto source = std::make_shared<SurfaceLease>();
        source->frame = {nullptr, input.Detach(), 0, left, top, 320, 192, 0,
                         LR_COLOR_MATRIX_BT709, LR_COLOR_RANGE_LIMITED};
        Nv12Presenter presenter(gpu.Get());
        desc.Width = 300; desc.Height = 240;
        desc.Format = DXGI_FORMAT_R8G8B8A8_UNORM;
        desc.BindFlags = D3D11_BIND_RENDER_TARGET | D3D11_BIND_SHADER_RESOURCE;
        QCOMPARE(gpu->CreateTexture2D(&desc, nullptr, &output), S_OK);
        constexpr int maxProbes = 12;
        desc.Width = maxProbes; desc.Height = 1;
        desc.Usage = D3D11_USAGE_STAGING;
        desc.CPUAccessFlags = D3D11_CPU_ACCESS_READ;
        desc.BindFlags = 0;
        QCOMPARE(gpu->CreateTexture2D(&desc, nullptr, &markers), S_OK);

        QQuickRenderControl control;
        QQuickWindow window(&control);
        window.setGeometry(0, 0, 240, 192);
        window.setColor(Qt::black);
        QQuickGraphicsConfiguration config;
        config.setAutomaticPipelineCache(false);
        window.setGraphicsConfiguration(config);
        window.setGraphicsDevice(QQuickGraphicsDevice::fromDeviceAndContext(gpu.Get(), context.Get()));
        QVERIFY(control.initialize());
        QCOMPARE(window.rendererInterface()->graphicsApi(), QSGRendererInterface::Direct3D11);
        auto target = QQuickRenderTarget::fromD3D11Texture(output.Get(), desc.Format, {300, 240});
        target.setDevicePixelRatio(1.25);
        window.setRenderTarget(target);
        ViewerSurface item(window.contentItem());
        ViewportRequest request;
        const auto identity = item.canvasIdentity();
        request.windowGeneration = identity.windowGeneration;
        request.visibilityEpoch = identity.visibilityEpoch;
        request.dpr = window.effectiveDevicePixelRatio();
        QCOMPARE(request.dpr, 1.25);
        {
            Nv12Presenter pool(gpu.Get());
            pool.setViewport(request);
            std::array<SurfaceFrame, 4> loans;
            for (auto &frame : loans) QCOMPARE(pool.prepare(source, {0, 0, 1}, frame), S_OK);
            SurfaceFrame overflow;
            QCOMPARE(pool.prepare(source, {0, 0, 1}, overflow), DXGI_ERROR_WAS_STILL_DRAWING);
            QVERIFY(!overflow.texture && !overflow.lease);
            for (const auto &frame : loans) QVERIFY(frame.texture && frame.viewport && frame.lease);
        }
        struct Probe { UINT x, y; int gray; };
        auto draw = [&](ScaleMode mode, QSize canvas, FPoint pan, std::initializer_list<Probe> probes) {
            request.mode = mode;
            request.canvas = canvas;
            request.pan = pan;
            ++request.revision;
            item.setSize(QSizeF(canvas) / request.dpr);
            QCOMPARE(item.physicalSize(), canvas);
            presenter.setViewport(request);
            SurfaceFrame frame;
            QCOMPARE(presenter.prepare(source, {0, 0, 1}, frame), S_OK);
            QCOMPARE(item.feed()->submit(std::move(frame)),
                     SubmitResult::Queued);
            QCoreApplication::sendPostedEvents(nullptr, QEvent::MetaCall);
            control.polishItems();
            control.beginFrame();
            control.sync();
            control.render();
            control.endFrame();
            QVERIFY(!window.isVisible());
            QCOMPARE(item.feed()->stats().wrapped, request.revision);

            // Only this test reads back pixels. Copy isolated markers from the
            // final Qt target, never from either video texture.
            QVERIFY(probes.size() <= maxProbes);
            UINT i = 0;
            for (auto p : probes) {
                const D3D11_BOX box{p.x, p.y, 0, p.x + 1, p.y + 1, 1};
                context->CopySubresourceRegion(markers.Get(), 0, i++, 0, 0, output.Get(), 0, &box);
            }
            D3D11_MAPPED_SUBRESOURCE mapped{};
            QCOMPARE(context->Map(markers.Get(), 0, D3D11_MAP_READ, 0, &mapped), S_OK);
            std::array<BYTE, maxProbes * 4> pixels{};
            std::memcpy(pixels.data(), mapped.pData, probes.size() * 4);
            context->Unmap(markers.Get(), 0);
            i = 0;
            for (auto p : probes) {
                const auto *rgba = pixels.data() + 4 * i++;
                QCOMPARE(rgba[3], 255);
                for (int c = 0; c < 3; ++c) {
                    const auto detail = QStringLiteral("draw %1 at (%2,%3), channel %4: %5 expected %6")
                        .arg(request.revision).arg(p.x).arg(p.y).arg(c).arg(rgba[c]).arg(p.gray);
                    QVERIFY2(qAbs(int(rgba[c]) - p.gray) <= 6, qPrintable(detail));
                }
            }
        };
        // Same sequence and retained NV12, with odd and even crop origins.
        draw(ScaleMode::Actual1To1, {160,120}, {13,11},
             {{43,36,255}, {44,35,255}, {44,36,0}, {46,36,0}, {47,36,255}, {48,36,0}});
        draw(ScaleMode::Actual1To1, {160,120}, {14,12},
             {{42,35,255}, {43,34,255}, {43,35,0}, {45,35,0}, {46,35,255}, {47,35,0}});
        draw(ScaleMode::Actual1To1, {300,240}, {13,0},
             {{0,23,0}, {0,24,255}, {0,215,255}, {0,216,0}, {44,70,255}, {44,71,0}});
        draw(ScaleMode::Fit, {300,240}, {},
             {{10,29,0}, {10,30,255}, {10,209,255}, {10,210,0}});
        // At 1.25x Fill, x=54 samples remote x=57.1 (60% black, 40% white).
        draw(ScaleMode::Fill, {240,240}, {13.5,0},
             {{53,80,255}, {54,80,102}, {55,80,0}});
        QCOMPARE(presenter.blits(), 5u);

        // RenderControl doesn't own a swap chain. Deliver frameSwapped
        // explicitly, without pumping GUI events between swap and hit test.
        RemoteViewerController controller;
        controller.window_ = &window;
        controller.surface_ = &item;
        controller.last_ = {0, 0, 1, false, 320, 192};
        item.setActualSize(true);
        item.framePresented(controller.last_);
        connect(&item, &ViewerSurface::viewportChanged, &controller, &RemoteViewerController::refreshViewport);
        item.setSize(QSizeF(160,120) / request.dpr);
        controller.installDecoder(gpu);
        QVERIFY(controller.decoder_);
        auto sync = [&] {
            QCoreApplication::sendPostedEvents(&item, QEvent::MetaCall);
            control.polishItems();
            control.beginFrame();
            control.sync();
            control.render();
            control.endFrame();
        };
        auto reblit = [&](const ViewportRequest &viewport) {
            presenter.setViewport(viewport);
            SurfaceFrame frame;
            QDeadlineTimer deadline(2000);
            HRESULT prepared;
            do {
                prepared = presenter.prepare(source, controller.last_, frame);
                if (prepared != DXGI_ERROR_WAS_STILL_DRAWING) break;
                QThread::msleep(1);
            } while (!deadline.hasExpired());
            QCOMPARE(prepared, S_OK);
            QCOMPARE(item.feed()->submit(std::move(frame)),
                     SubmitResult::Queued);
            sync();
        };
        auto checkHit = [&](int x, int y, int remoteX, int remoteY) {
            const auto hit = controller.normalized(QPointF(x, y) / request.dpr);
            QVERIFY(hit);
            QCOMPARE(hit->x(), remoteX / 319.);
            QCOMPARE(hit->y(), remoteY / 191.);
        };
        controller.setScrollPosition(13. / 320, 11. / 192);
        const auto first = controller.viewport_;
        reblit(first);
        QVERIFY(!controller.normalized({0, 0}));
        window.frameSwapped();
        checkHit(44, 36, 57, 47);
        controller.setScrollPosition(14. / 320, 12. / 192);
        QVERIFY(!controller.normalized({0, 0})); // same canvas, stale crop
        reblit(controller.viewport_);
        QVERIFY(!controller.normalized({0, 0}));
        window.frameSwapped();
        checkHit(43, 35, 57, 47);

        item.setSize(QSizeF(300,240) / request.dpr);
        QVERIFY(!item.shownLayout());
        sync(); // retained old texture at the new canvas size
        window.frameSwapped();
        QVERIFY(!controller.normalized({14, 24}));
        // The old center (94,72) now clamps at the left and top edges.
        QCOMPARE(controller.viewportLayout().sourceRectPx.x, 0.);
        QCOMPARE(controller.viewportLayout().sourceRectPx.y, 0.);
        controller.setScrollPosition(14. / 320, 0);
        reblit(controller.viewport_);
        window.frameSwapped();
        QVERIFY(item.shownLayout());
        QCOMPARE(item.shownLayout()->revision, controller.geometryRevision());
        QCOMPARE(item.shownLayout()->canvasHeightPx, 240);
        QVERIFY(!controller.normalized(QPointF(0, 23) / request.dpr));
        checkHit(0, 24, 14, 0);
        checkHit(299, 215, 313, 191);
        QVERIFY(!controller.normalized(QPointF(0, 216) / request.dpr));

        // A -> B -> A before swap must publish A, not a queued B.
        auto other = controller.viewport_;
        other.pan = FPoint{3, 0};
        ++other.revision;
        reblit(other);
        QVERIFY(!controller.normalized(QPointF(0, 24) / request.dpr));
        reblit(controller.viewport_);
        window.frameSwapped();
        QCoreApplication::sendPostedEvents(&item, QEvent::MetaCall);
        checkHit(0, 24, 14, 0);
        other.revision = controller.geometryRevision(); // matching ID alone is insufficient
        reblit(other);
        window.frameSwapped();
        QVERIFY(!controller.normalized(QPointF(0, 24) / request.dpr));
        reblit(other);
        item.surfaceLost();
        window.frameSwapped();
        QVERIFY(!item.shownLayout());
        QVERIFY(!controller.normalized({14, 24}));

        // 30 seconds on a deterministic clock. Deliver 60 viewport intents
        // per second but only 30 real GPU blits and swaps of this single AU.
        controller.latestIntent_.reset();
        controller.inFlight_.reset();
        controller.resizeTimer_.stop();
        const auto before = presenter.blits();
        const bool realtime = qEnvironmentVariableIsSet("LANDREMOTE_REALTIME_PAN_TEST");
        QElapsedTimer cadence;
        cadence.start();
        for (int tick = 0; tick < 1800; ++tick) {
            if (realtime) {
                const auto wait = (tick + 1) * 1000 / 60 - cadence.elapsed();
                if (wait > 0) QThread::msleep(wait);
            }
            controller.setScrollPosition((tick % 20) / 320., 0);
            controller.publishViewport();
            QVERIFY(controller.inFlight_);
            if (!(tick % 2)) continue;
            QVERIFY(controller.latestIntent_);
            const auto sent = *controller.inFlight_;
            reblit(sent);
            window.frameSwapped();
            const auto c = item.shownCommit(true);
            QVERIFY(c && c->meta.seq == 1);
            QCOMPARE(c->viewport.layout.revision, sent.revision);
            checkHit(0, 24, (tick - 1) % 20, 0);
            controller.acknowledgeViewport(c->viewport);
            QVERIFY(!controller.inFlight_);
        }
        QCOMPARE(presenter.blits() - before, 900u);
        if (realtime) QVERIFY(cadence.elapsed() >= 29999);

        // Production imports without applied geometry must clear the node.
        QCOMPARE(item.feed()->submit(output, controller.last_), SubmitResult::Queued);
        sync();
        window.frameSwapped();
        QCOMPARE(item.feed()->stats().lastSync, SyncResult::UnsupportedLayout);
        QVERIFY(!item.shownLayout() && controller.safetyVeil());
    }

    void chromeEscAndVeil()
    {
        RemoteViewerController::registerTypes();
        QQmlApplicationEngine engine;
        engine.setInitialProperties({{"descriptor", QVariantMap{}}});
        engine.load(QUrl("qrc:/desktop/ui/RemoteViewerWindow.qml"));
        auto *w = qobject_cast<QQuickWindow *>(engine.rootObjects().value(0));
        QVERIFY(w);
        auto *c = w->findChild<RemoteViewerController *>();
        auto *item = w->findChild<ViewerSurface *>();
        auto *veil = w->findChild<QQuickItem *>("safetyVeil");
        auto *menu = w->findChild<QObject *>("quickSettingsMenu");
        QVERIFY(c && item && veil && menu);
        c->window_ = w;
        c->surface_ = item;
        w->show();
        w->requestActivate();
        QTRY_VERIFY(w->isExposed());
        QVERIFY(veil->isVisible());
        QCOMPARE(veil->opacity(), 1.);
        QCOMPARE(veil->property("color").value<QColor>().alpha(), 255);
        c->last_ = {0,0,1,false,1280,720};
        c->viewportChanged();
        QVERIFY(!veil->isVisible());
        QVERIFY(QMetaObject::invokeMethod(menu, "open"));
        QTRY_VERIFY(c->localUiActive());
        auto *remember = w->findChild<QQuickItem *>("viewerRememberBounds");
        auto *inherit = w->findChild<QQuickItem *>("viewerInheritViewport");
        auto *details = w->findChild<QObject *>("viewportMenu");
        auto *link = w->findChild<QQuickItem *>("viewportButton");
        QVERIFY(details && link && link->isVisible());
        QVERIFY(remember && inherit && !remember->isVisible() && !inherit->isVisible());
        QVERIFY(QMetaObject::invokeMethod(link, "click"));
        QTRY_VERIFY(details->property("opened").toBool() && !menu->property("visible").toBool());
        QVERIFY(c->localUiActive() && !remember->isVisible() && !inherit->isVisible());
        const QJsonObject prefs{{"scaleMode","fit"}, {"edgePanEnabled",false},
                                {"defaultWindowed",true}, {"rememberWindowBounds",true}};
        c->viewportControls_ = true;
        c->handle(viewer::ViewportState, {{"global",prefs}, {"override",QJsonObject{}}, {"effective",prefs},
                                          {"revision","1"}, {"result","ok"}});
        QTRY_VERIFY(remember->isVisible() && remember->property("checked").toBool());
        QVERIFY(!inherit->isEnabled());
        QVERIFY(QMetaObject::invokeMethod(remember, "click"));
        QTRY_VERIFY(!c->rememberBounds_ && inherit->isEnabled());
        QVERIFY(QMetaObject::invokeMethod(inherit, "click"));
        QTRY_VERIFY(c->rememberBounds_ && remember->property("checked").toBool());
        QTest::keyClick(w, Qt::Key_Escape);
        QTRY_VERIFY(!details->property("visible").toBool() && !menu->property("visible").toBool());
        QTRY_VERIFY(item->hasActiveFocus());
        c->displayChanging();
        QVERIFY(veil->isVisible());
        QCOMPARE(veil->opacity(), 1.);
    }
};

QTEST_MAIN(ViewportSurfaceTest)
#include "viewport_surface_test.moc"
