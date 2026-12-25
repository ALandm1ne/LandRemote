#include "fixture.h"
#include <QCryptographicHash>
#include <QDir>
#include <QFile>
#include <QFileInfo>
#include <QQuickGraphicsConfiguration>
#include <QQuickGraphicsDevice>
#include <QQuickRenderTarget>
#include <QtEndian>
#include <cstdio>
#include <cstring>
#include <stdexcept>

namespace proof {
void check(bool value, const char *why) { if (!value) throw std::runtime_error(why); }
void ok(HRESULT hr, const char *op) {
    if (hr != S_OK) {
        std::fprintf(stderr, "%s: HRESULT=0x%08lx\n", op, static_cast<unsigned long>(hr));
        throw std::runtime_error(op);
    }
}

Corpus verify(QByteArray bytes) {
    // Pin bytes BEFORE parsing Annex B or starting Media Foundation. No generic
    // H.264 input, configurable trust hash, reread-after-check, or rerecord.
    check(QCryptographicHash::hash(bytes, QCryptographicHash::Sha256).toHex() == digest, "untrusted corpus (SHA-256)");
    check(bytes.startsWith("LRPAT01\n"), "corpus magic");
    int pos = 8;
    auto word = [&] {
        check(bytes.size() - pos >= 4, "short record");
        auto v = qFromLittleEndian<quint32>(bytes.constData() + pos);
        pos += 4;
        return v;
    };
    check(word() == 60, "AU count");
    Corpus c;
    uint32_t prev = 0;
    int64_t time = 0;
    while (c.units.size() < 60) {
        uint32_t stamp = word(), n = word();
        check(n && n <= 4*1024*1024 && bytes.size() - pos >= n, "invalid AU length");
        if (!c.units.empty()) {
            check(stamp > prev, "nonmonotonic pattern stamp");
            time += int64_t(stamp - prev) * 10000000 / 90000; // Sink's 100-ns timebase
        }
        c.units.push_back({pos, int(n), time});
        pos += int(n);
        prev = stamp;
    }
    check(pos == bytes.size(), "trailing data");
    c.bytes = std::move(bytes);
    return c;
}
Corpus load(const QString &path) {
    auto localDrive = [](const QString &p) {
        return p.size() >= 3 && p[1] == ':' && p[2] == '/' &&
               GetDriveTypeW(p.left(3).toStdWString().c_str()) == DRIVE_FIXED;
    };
    QFileInfo f(QDir::fromNativeSeparators(path));
    check(localDrive(f.absoluteFilePath()), "expected a local disk path, not a share or URL");
    const auto real = f.canonicalFilePath();
    check(localDrive(real) && f.isFile() && f.size() == 211612, "expected the local 211612-byte proof");
    QFile file(real);
    check(file.open(QIODevice::ReadOnly), "open corpus read-only");
    return verify(file.read(211613));
}

Device::Device() {
    ok(D3D11CreateDevice(nullptr, D3D_DRIVER_TYPE_HARDWARE, nullptr,
                         D3D11_CREATE_DEVICE_BGRA_SUPPORT | D3D11_CREATE_DEVICE_VIDEO_SUPPORT,
                         nullptr, 0, D3D11_SDK_VERSION, gpu.GetAddressOf(), nullptr, ctx.GetAddressOf()), "create hardware video device");
}
Texture2D Device::texture(DXGI_FORMAT format, UINT w, UINT h, bool staging, const D3D11_SUBRESOURCE_DATA *data) const {
    D3D11_TEXTURE2D_DESC t{};
    t.Format = format; t.Width = w; t.Height = h;
    t.MipLevels = t.ArraySize = t.SampleDesc.Count = 1;
    t.Usage = staging ? D3D11_USAGE_STAGING : D3D11_USAGE_DEFAULT;
    t.CPUAccessFlags = staging ? D3D11_CPU_ACCESS_READ : 0;
    t.BindFlags = staging ? 0 : D3D11_BIND_RENDER_TARGET;
    if (!staging && format == DXGI_FORMAT_R8G8B8A8_UNORM) t.BindFlags |= D3D11_BIND_SHADER_RESOURCE;
    Texture2D tex;
    ok(gpu->CreateTexture2D(&t, data, tex.GetAddressOf()), "create fixture texture");
    return tex;
}

constexpr auto rgba = DXGI_FORMAT_R8G8B8A8_UNORM;
constexpr int w = LR_FRAME_WIDTH, h = LR_FRAME_HEIGHT, span = 30 * 31 + 1;
Scene::Scene(Device &device) : d(device), output(d.texture(rgba, w, h)), stripe(d.texture(rgba, span, 1, true)),
    window(&control), item(window.contentItem()) {
    window.setGeometry(0, 0, w, h);
    window.setColor(Qt::black);
    item.setSize(QSizeF(w, h));
    QQuickGraphicsConfiguration config;
    config.setAutomaticPipelineCache(false);
    window.setGraphicsConfiguration(config);
    window.setGraphicsDevice(QQuickGraphicsDevice::fromDeviceAndContext(d.gpu.Get(), d.ctx.Get()));
    check(control.initialize(), "initialize offscreen render control");
    auto *ri = window.rendererInterface();
    check(ri->graphicsApi() == QSGRendererInterface::Direct3D11 &&
          ri->getResource(&window, QSGRendererInterface::DeviceResource) == d.gpu.Get(), "Quick didn't adopt decoder device");
    window.setRenderTarget(QQuickRenderTarget::fromD3D11Texture(output.Get(), rgba, QSize(w, h)));
}
Markers Scene::renderAndRead(unsigned frame) {
    QCoreApplication::sendPostedEvents(nullptr, QEvent::MetaCall);
    control.polishItems();
    control.beginFrame();
    control.sync();
    check(!window.rendererInterface()->getResource(&window, QSGRendererInterface::RhiSwapchainResource), "must not have a swapchain");
    control.render();
    control.endFrame();
    ++draws;
    check(!window.isVisible() && item.feed()->stats().wrapped == draws, "each hidden draw must wrap a new frame");
    // Read only the pattern's marker row in the final *Qt* target, never a
    // decoded texture. One 931x1 region, 32 RGBA probes, not a full-frame map.
    const D3D11_BOX box{36, 40, 0, 36 + span, 41, 1};
    d.ctx->CopySubresourceRegion(stripe.Get(), 0, 0, 0, 0, output.Get(), 0, &box);
    ++markerCopies;
    D3D11_MAPPED_SUBRESOURCE map{};
    ok(d.ctx->Map(stripe.Get(), 0, D3D11_MAP_READ, 0, &map), "map Qt marker stripe");
    Markers m{};
    for (unsigned i = 0; i < m.size(); ++i)
        std::memcpy(&m[i], static_cast<const uint8_t *>(map.pData) + i * 30 * 4, 4);
    d.ctx->Unmap(stripe.Get(), 0);
    ++markerReads;
    uint32_t counter = 0;
    for (unsigned i = 0; i < m.size(); ++i) {
        uint32_t r = m[i] & 255, g = (m[i] >> 8) & 255, b = (m[i] >> 16) & 255;
        check((m[i] >> 24) == 255 && ((r < 32 && g < 32 && b < 32) || (r > 224 && g > 224 && b > 224)), "invalid marker RGBA");
        if (r > 128) counter |= uint32_t(1) << i;
    }
    check(counter == (0xaf000000u | frame), "incorrect frame number in Qt output");
    return m;
}
} // namespace proof
