// Offscreen composition only: never opens a native window, captures a desktop,
// or forwards an input event. The test reads one probe pixel from the render
// target; production surface handoff does not need this readback.
#include <QCoreApplication>
#include <QFocusEvent>
#include <QGuiApplication>
#include <QKeyEvent>
#include <QQmlComponent>
#include <QQmlEngine>
#include <QQuickGraphicsConfiguration>
#include <QQuickItem>
#include <QQuickRenderControl>
#include <QQuickRenderTarget>
#include <QQuickWindow>
#include <QSGRendererInterface>
#include <QScopeGuard>
#include <array>
#include <cstdint>
#include <cstring>
#include <d3d11.h>
#include <dxgi.h>
#include <landremote/render/d3d11_surface_item.h>
#include <memory>
#include <wrl/client.h>

using Microsoft::WRL::ComPtr;
using Texture = ComPtr<ID3D11Texture2D>;

static const char *adapterKind(ID3D11Device *device)
{
    ComPtr<IDXGIDevice> dxgi;
    ComPtr<IDXGIAdapter> adapter;
    ComPtr<IDXGIAdapter1> adapter1;
    DXGI_ADAPTER_DESC1 info{};
    if (FAILED(device->QueryInterface(IID_PPV_ARGS(&dxgi))) || FAILED(dxgi->GetAdapter(&adapter)) ||
        FAILED(adapter.As(&adapter1)) || FAILED(adapter1->GetDesc1(&info)))
        return "unidentified";
    return info.Flags & DXGI_ADAPTER_FLAG_SOFTWARE ? "software" : "hardware";
}

static Texture texture(ID3D11Device *device, QSize size, UINT bind, const uint32_t *rgba = nullptr)
{
    D3D11_TEXTURE2D_DESC desc{};
    desc.Width = UINT(size.width());
    desc.Height = UINT(size.height());
    desc.MipLevels = desc.ArraySize = desc.SampleDesc.Count = 1;
    desc.Format = DXGI_FORMAT_R8G8B8A8_UNORM;
    desc.Usage = bind ? D3D11_USAGE_DEFAULT : D3D11_USAGE_STAGING;
    desc.BindFlags = bind;
    desc.CPUAccessFlags = bind ? 0 : D3D11_CPU_ACCESS_READ;
    D3D11_SUBRESOURCE_DATA init{};
    init.pSysMem = rgba;
    init.SysMemPitch = desc.Width * sizeof(uint32_t);
    Texture result;
    if (FAILED(device->CreateTexture2D(&desc, rgba ? &init : nullptr, &result)))
        return {};
    return result;
}

static bool probe(ID3D11DeviceContext *ctx, ID3D11Texture2D *target, ID3D11Texture2D *staging, uint32_t &rgba)
{
    D3D11_BOX corner{4, 4, 0, 5, 5, 1}; // outside the popup card but inside its scrim
    ctx->CopySubresourceRegion(staging, 0, 0, 0, 0, target, 0, &corner);
    D3D11_MAPPED_SUBRESOURCE mapped{};
    if (FAILED(ctx->Map(staging, 0, D3D11_MAP_READ, 0, &mapped)))
        return false;
    std::memcpy(&rgba, mapped.pData, sizeof(rgba));
    ctx->Unmap(staging, 0);
    return true;
}

static int fail(const char *why)
{
    qCritical().noquote() << why;
    return 1;
}

int main(int argc, char **argv)
{
    qputenv("QT_FORCE_STDERR_LOGGING", "1");
    qputenv("QML_DISABLE_DISK_CACHE", "1");
    QGuiApplication app(argc, argv);
    if (argc != 3)
        return fail("expected ViewerFixture.qml and render scale");
    const double scale = QByteArray(argv[2]).toDouble();
    if (scale != 1.0 && scale != 1.25)
        return fail("unsupported fixture scale");
    const QSize logical(480, 304), pixels = logical * scale;
    QQuickWindow::setGraphicsApi(QSGRendererInterface::Direct3D11);
    Texture target, staging;
    ComPtr<ID3D11DeviceContext> ctx;
    QQmlEngine engine;
    QQuickRenderControl render;
    QQuickWindow window(&render);
    window.setGeometry(QRect(QPoint(), logical));
    window.contentItem()->setSize(logical); // no native expose/resize event in this fixture
    QQuickGraphicsConfiguration config;
    config.setAutomaticPipelineCache(false);
    window.setGraphicsConfiguration(config);
    if (!render.initialize())
        return fail("Qt could not initialize the required D3D11 backend");
    auto teardown = qScopeGuard([&] {
        window.setRenderTarget({});
        render.invalidate();
    });
    auto *ri = window.rendererInterface();
    if (ri->graphicsApi() != QSGRendererInterface::Direct3D11)
        return fail("expected D3D11 backend");
    auto *device = static_cast<ID3D11Device *>(ri->getResource(&window, QSGRendererInterface::DeviceResource));
    if (!device)
        return fail("missing Qt D3D11 device");
    const auto adapter = QByteArray(adapterKind(device));
    if (adapter == "software") {
        qInfo("SKIP: composition requires hardware; surface.warp covers software emulation separately");
        return 77;
    }
    if (adapter != "hardware")
        return fail("could not verify the DXGI adapter for the composition test");
    device->GetImmediateContext(&ctx);
    target = texture(device, pixels, D3D11_BIND_RENDER_TARGET | D3D11_BIND_SHADER_RESOURCE);
    staging = texture(device, {1, 1}, 0);
    if (!target || !staging || !ctx)
        return fail("unable to create target/probe");
    auto rt = QQuickRenderTarget::fromD3D11Texture(target.Get(), pixels);
    rt.setDevicePixelRatio(scale);
    window.setRenderTarget(rt);

    QQmlComponent component(&engine, QUrl::fromLocalFile(QString::fromLocal8Bit(argv[1])));
    std::unique_ptr<QObject> root(component.beginCreate(engine.rootContext()));
    auto *scene = qobject_cast<QQuickItem *>(root.get());
    if (!scene) {
        qCritical() << component.errors();
        return 1;
    }
    scene->setParentItem(window.contentItem());
    scene->setSize(logical);
    component.completeCreate();
    if (component.isError()) {
        qCritical() << component.errors();
        return 1;
    }
    auto *sink = scene->findChild<QQuickItem *>("inputSink");
    auto *menu = scene->findChild<QObject *>("center");
    if (!sink || !menu)
        return fail("missing QML input sink or control center");
    auto *item = new landremote::render::D3D11SurfaceItem(sink); // production hardware-only policy
    item->setSize(logical);
    auto feed = item->feed();
    auto draw = [&] {
        QCoreApplication::processEvents();
        render.polishItems();
        render.beginFrame();
        render.sync();
        render.render();
        render.endFrame();
    };
    draw();
    auto sendFrame = [&](uint32_t color) {
        std::array<uint32_t, 4> rgba{color, color, color, color};
        auto t = texture(device, {2, 2}, D3D11_BIND_SHADER_RESOURCE, rgba.data());
        if (!t)
            return false;
        auto result = feed->submit(t);
        if (result != decltype(result)::Queued)
            return false;
        draw();
        return true;
    };
    auto sample = [&](uint32_t &color) { return probe(ctx.Get(), target.Get(), staging.Get(), color); };
    const uint32_t first = 0xff1852e4, second = 0xffc6aa25;
    uint32_t plain, masked, nextMasked, restored;
    if (!sendFrame(first) || !sample(plain) || plain != first)
        return fail("first GPU surface is not visible");
    const auto wraps = feed->stats().wrapped;
    if (!wraps)
        return fail("frame did not take the native surface path");
    QFocusEvent focus(QEvent::FocusIn, Qt::OtherFocusReason);
    QCoreApplication::sendEvent(&window, &focus);
    sink->forceActiveFocus();
    if (!QMetaObject::invokeMethod(menu, "open"))
        return fail("cannot open control center");
    draw();
    if (!menu->property("blocksRemoteInput").toBool() || !sample(masked) || masked == plain ||
        feed->stats().wrapped != wraps)
        return fail("popup did not compose over the existing GPU frame");
    auto key = [&](QEvent::Type type, int value) {
        QKeyEvent event(type, value, Qt::NoModifier);
        QCoreApplication::sendEvent(&window, &event);
    };
    key(QEvent::KeyPress, Qt::Key_F);
    key(QEvent::KeyRelease, Qt::Key_F);
    if (!sendFrame(second) || !sample(nextMasked) || nextMasked == masked || nextMasked == second ||
        feed->stats().wrapped != wraps + 1)
        return fail("video did not advance beneath the local menu");
    key(QEvent::KeyPress, Qt::Key_Escape);
    if (!menu->property("blocksRemoteInput").toBool())
        return fail("Escape release would leak through");
    key(QEvent::KeyRelease, Qt::Key_Escape);
    draw();
    if (menu->property("blocksRemoteInput").toBool() || window.activeFocusItem() != sink ||
        scene->property("presses").toInt() || scene->property("releases").toInt())
        return fail("local keys leaked or viewer focus was not restored");
    if (!sample(restored) || restored != second || feed->stats().wrapped != wraps + 1)
        return fail("closing the overlay lost or resubmitted the GPU frame");
    key(QEvent::KeyPress, Qt::Key_A);
    key(QEvent::KeyRelease, Qt::Key_A);
    if (scene->property("presses").toInt() != 1 || scene->property("releases").toInt() != 1)
        return fail("viewer input did not resume");
    qInfo() << "PASS: composed two synthetic D3D11 frames, menu owned its keys, viewer regained focus; scale" << scale
            << "adapter:" << adapter.constData();
    return 0;
}
