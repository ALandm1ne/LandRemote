#include "nv12_presenter.h"
#include "remote_viewer_controller.h"
#include "viewer_surface.h"
#include <QGuiApplication>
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
        QQuickWindow::setGraphicsApi(QSGRendererInterface::Direct3D11);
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
        request.dpr = window.effectiveDevicePixelRatio();
        QCOMPARE(request.dpr, 1.25);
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
            QCOMPARE(item.feed()->submit(std::move(frame.texture), frame.meta, std::move(frame.lease)),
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
            QCOMPARE(presenter.prepare(source, controller.last_, frame), S_OK);
            QCOMPARE(item.feed()->submit(std::move(frame.texture), frame.meta, std::move(frame.lease)),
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
    }
};

QTEST_MAIN(ViewportSurfaceTest)
#include "viewport_surface_test.moc"
