#include "decode_engine.h"
#include <mfobjects.h>
#include <QCryptographicHash>
#include <QGuiApplication>
#include <QElapsedTimer>
#include <cstdio>
#include <stdexcept>
#include <tuple>

namespace {
using namespace proof;
void checkColorSpaces()
{
    using landremote::decoder::resolveSourceColorSpace;
    for (const auto &[matrix, limited, full] : {
             std::tuple{LR_COLOR_MATRIX_BT709, DXGI_COLOR_SPACE_YCBCR_STUDIO_G22_LEFT_P709, DXGI_COLOR_SPACE_YCBCR_FULL_G22_LEFT_P709},
             std::tuple{LR_COLOR_MATRIX_BT601, DXGI_COLOR_SPACE_YCBCR_STUDIO_G22_LEFT_P601, DXGI_COLOR_SPACE_YCBCR_FULL_G22_LEFT_P601},
             std::tuple{LR_COLOR_MATRIX_BT2020, DXGI_COLOR_SPACE_YCBCR_STUDIO_G22_LEFT_P2020, DXGI_COLOR_SPACE_YCBCR_FULL_G22_LEFT_P2020},
             std::tuple{LR_COLOR_MATRIX_UNKNOWN, DXGI_COLOR_SPACE_YCBCR_STUDIO_G22_LEFT_P709, DXGI_COLOR_SPACE_YCBCR_FULL_G22_LEFT_P709}}) {
        check(resolveSourceColorSpace(matrix, LR_COLOR_RANGE_LIMITED) == limited, "limited color mapping");
        check(resolveSourceColorSpace(matrix, LR_COLOR_RANGE_FULL) == full, "full color mapping");
        check(resolveSourceColorSpace(matrix, LR_COLOR_RANGE_UNKNOWN) == limited, "unspecified range");
    }
}
struct Runtime {
    Runtime() { ok(lr_start(), "start product MF runtime"); }
    ~Runtime() { lr_stop(); }
};
using Codec = std::unique_ptr<LRCodec, decltype(&lr_free_codec)>;

template <typename Pop> void replay(const Corpus &c, LRCodec *dec, Pop pop) {
    unsigned received = 0, pushed = 0;
    QElapsedTimer deadline;
    deadline.start();
    while (received < c.units.size()) {
        check(deadline.elapsed() < 15000, "timed out before all 60 frames");
        bool progressed = false;
        if (pushed < c.units.size()) {
            const auto &a = c.units[pushed];
            int32_t force = 0;
            const auto *bytes = reinterpret_cast<const uint8_t *>(c.bytes.constData() + a.start);
            HRESULT hr = lr_push(dec, bytes, a.size, a.time, pushed == 0, &force); // only IDR in pinned corpus
            if (hr != S_FALSE) { ok(hr, "lr_push"); ++pushed; progressed = true; }
        }
        HRESULT hr = pop(received);
        if (hr != S_FALSE) {
            ok(hr, "consume decoded frame");
            ++received;
        } else if (!progressed) {
            Sleep(1);
        }
    }
    check(pushed == c.units.size(), "unused AU");
}

// Only the comparator can upload decoded bytes. Its output then follows
// exactly the same video processor and Quick import as the lease route.
HRESULT queueByteFrame(LRCodec *codec, std::vector<uint8_t> &cpu, Device &d,
                       landremote::decoder::Nv12Presenter &presenter, landremote::render::D3D11SurfaceFeed &feed,
                       int64_t &time, unsigned &uploads) {
    int size = 0, w = 0, h = 0;
    HRESULT hr = lr_pop(codec, cpu.data(), int(cpu.size()), &size, &time, &w, &h);
    if (hr == S_FALSE || FAILED(hr)) return hr;
    check(hr == LR_DXGI_FRAME, "CPU comparator did not read a DXGI surface");
    check(size == LR_FRAME_BYTES && w == LR_FRAME_WIDTH && h == LR_FRAME_HEIGHT, "CPU comparator format");
    D3D11_SUBRESOURCE_DATA data{cpu.data(), UINT(w), UINT(size)};
    auto upload = d.texture(DXGI_FORMAT_NV12, w, h, false, &data);
    ++uploads;
    Texture2D rgba;
    ok(presenter.convert(upload.Get(), 0, {0, 0, w, h}, rgba), "convert uploaded NV12");
    check(feed.submit(std::move(rgba)) == landremote::render::SubmitResult::Queued, "queue comparator frame");
    return S_OK;
}

landremote::decoder::ViewportRequest viewportFor(const Scene &scene)
{
    const auto identity = scene.item.canvasIdentity();
    landremote::decoder::ViewportRequest request;
    request.windowGeneration = identity.windowGeneration;
    request.visibilityEpoch = identity.visibilityEpoch;
    request.canvasOriginPx = identity.canvasOriginPx;
    request.canvas = scene.item.physicalSize();
    request.dpr = scene.window.effectiveDevicePixelRatio();
    request.revision = scene.draws + 1;
    return request;
}

QByteArray run(const Corpus &c, Device &d, bool gpu) {
    Scene scene(d);
    auto feed = scene.item.feed();
    landremote::decoder::Nv12Presenter presenter(d.gpu.Get());
    presenter.setViewport(viewportFor(scene));
    LRCodec *raw = nullptr;
    char name[600]{};
    ok(lr_open_surface_decoder(d.gpu.Get(), &raw, name, sizeof(name)), "open strict decoder on Quick device");
    Codec dec(raw, lr_free_codec);
    DecodeEngine engine(d.gpu.Get());
    const auto before = engine.ticks();
    std::vector<uint8_t> cpu;
    if (!gpu) cpu.resize(LR_FRAME_BYTES);
    unsigned uploads = 0;
    QCryptographicHash markers(QCryptographicHash::Sha256);
    replay(c, dec.get(), [&](unsigned received) -> HRESULT {
        int64_t time = -1;
        HRESULT hr = gpu ? presenter.queueNext(dec.get(), *feed, time, {0, 0, received + 1})
                         : queueByteFrame(dec.get(), cpu, d, presenter, *feed, time, uploads);
        if (hr != S_OK) return hr;
        check(time == c.units[received].time, "output MF timestamp does not match the AU");
        const auto m = scene.renderAndRead(received);
        markers.addData(QByteArrayView(reinterpret_cast<const char *>(m.data()), m.size() * sizeof(m[0])));
        return S_OK;
    });
    auto after = engine.ticks();
    for (unsigned i = 0; after <= before && i < 20; ++i) { Sleep(100); after = engine.ticks(); }
    check(after > before, "no positive VideoDecode running-time delta for this process and adapter; hardware unproven");
    LRDecodeTransfers t{};
    lr_decode_transfers(dec.get(), &t);
    const auto stats = feed->stats();
    check(scene.markerCopies == 60 && scene.markerReads == 60 && scene.draws == 60 &&
          stats.submitted == 60 && stats.wrapped == 60 && !stats.superseded && !stats.rejected && presenter.blits() == 60,
          "offscreen render counts");
    const unsigned bytesFrames = gpu ? 0 : 60;
    check(t.staging_copies == bytesFrames && t.cpu_readbacks == bytesFrames && t.cpu_frames == bytesFrames &&
          uploads == bytesFrames && t.leased_frames == 60 - bytesFrames, "unexpected full-frame transfers or leases");
    auto hash = markers.result().toHex();
    std::printf("%s: %s; AU=%u marker_frames=0..59 marker_sha256=%s\n"
                "  leases=%llu nonzero_slices=%llu full_staging_copies=%llu full_cpu_readbacks=%llu byte_outputs=%llu "
                "full_cpu_uploads=%u gpu_video_blits=%llu app_copy_subresource_calls_incl_markers=%llu\n"
                "  qt_wrapped=%llu offscreen_draws=%u swapchain_presents=0(no_swapchain) marker_stripe_reads=%u "
                "process_adapter_VideoDecode_tick_delta=%llu\n",
                gpu ? "gpu-lease" : "cpu-bytes", name, unsigned(c.units.size()), hash.constData(), t.leased_frames,
                presenter.nonzeroDecoderSlices(), t.staging_copies, t.cpu_readbacks, t.cpu_frames, uploads,
                presenter.blits(), t.staging_copies + scene.markerCopies, stats.wrapped, scene.draws, scene.markerReads, after - before);
    return hash;
}

// Hold frame 0 while the other 59 decoded samples cycle through the pool.
// Converting only NOW catches a returned/reused pool slot. Cropping exactly
// the marker band also exercises a nonzero source rectangle on the real input.
void retainedLease(const Corpus &c, Device &d) {
    Scene scene(d);
    landremote::decoder::Nv12Presenter conv(d.gpu.Get());
    LRCodec *raw = nullptr;
    char name[600]{};
    ok(lr_open_surface_decoder(d.gpu.Get(), &raw, name, sizeof(name)), "open decoder for retained lease");
    Codec dec(raw, lr_free_codec);
    landremote::decoder::SurfaceLease held;
    replay(c, dec.get(), [&](unsigned index) -> HRESULT {
        landremote::decoder::SurfaceLease discard;
        auto &f = index == 0 ? held.frame : discard.frame;
        HRESULT hr = lr_pop_surface(dec.get(), &f);
        if (hr != S_OK) return hr;
        check(f.time_100ns == c.units[index].time && f.sample && f.texture, "invalid lease/time");
        check(lr_pop_surface(dec.get(), &held.frame) == E_INVALIDARG, "must not overwrite an outstanding lease");
        if (index != 0) check(f.texture != held.frame.texture || f.subresource != held.frame.subresource,
                              "decoder reused the held slot");
        return S_OK; // discard was never submitted to any GPU consumer
    });
    const auto &f = held.frame;
    auto retain = [&] {
        auto source = std::make_unique<landremote::decoder::SurfaceLease>();
        source->frame = f;
        source->frame.texture->AddRef();
        source->frame.sample->AddRef();
        return source;
    };
    // Hold the current generation in a live image node while changing the
    // aperture. Both shapes must sample frame zero at the same marker positions.
    auto pooled = [&](bool cropped) {
        auto source = retain();
        if (cropped) {
            source->frame.x += 24;
            source->frame.y += 24;
            source->frame.width = 960;
            source->frame.height = 32;
            scene.item.setPosition({24,24});
            scene.item.setSize({960,32});
        } else {
            scene.item.setPosition({0,0});
            scene.item.setSize({LR_FRAME_WIDTH,LR_FRAME_HEIGHT});
        }
        conv.setViewport(viewportFor(scene));
        ok(conv.present(std::move(source), *scene.item.feed(), {0, 0, 1}), "submit new RGBA generation");
        scene.renderAndRead(0);
    };
    pooled(false);
    // Rebuild the rate descriptor while the old output still belongs to the scene.
    conv.setFrameRate(240);
    pooled(false);
    pooled(true);
    pooled(false);

    for (const QSize canvas : {QSize(640, 360), QSize(641, 361)}) {
        scene.item.setSize(canvas);
        conv.setViewport(viewportFor(scene));
        ok(conv.present(retain(), *scene.item.feed(), {0, 0, 1}), "present scaled retained frame");
        QCoreApplication::sendPostedEvents(nullptr, QEvent::MetaCall);
        scene.control.polishItems();
        scene.control.beginFrame();
        scene.control.sync();
        scene.control.render();
        scene.control.endFrame();
        ++scene.draws;
        const auto fit = landremote::render::fitViewportPixels(canvas.width(), canvas.height(), f.width, f.height);
        const auto stats = scene.item.feed()->stats();
        check(stats.lastTextureWidth == fit.width && stats.lastTextureHeight == fit.height && stats.lastNearest,
              "VideoProcessor output must match the physical viewport");
        check(stats.lastSourceSize == QSize(f.width, f.height), "scaled frame lost decoded aperture dimensions");
    }

    Texture2D crop;
    // The target is still set; standalone conversion must keep the source aperture.
    ok(conv.convert(f.texture, f.subresource, {f.x+24, f.y+24, f.x+984, f.y+56}, crop), "convert retained marker band");
    conv.setTargetBounds(0, 0);
    lr_release_surface(&held.frame); // GPU conversion completed; RGBA no longer aliases NV12
    check(!held.frame.sample && !held.frame.texture, "release must clear lease");
    lr_release_surface(&held.frame);
    scene.item.setPosition({24, 24});
    scene.item.setSize({960, 32});
    check(scene.item.feed()->submit(std::move(crop)) == landremote::render::SubmitResult::Queued, "queue cropped texture");
    scene.renderAndRead(0);
    check(scene.item.feed()->stats().lastNearest, "standalone crop must keep its native size");
    LRDecodeTransfers t{};
    lr_decode_transfers(dec.get(), &t);
    check(t.leased_frames == 60 && !t.cpu_frames && !t.staging_copies && !t.cpu_readbacks, "lease transfer counts");
    std::puts("PASS: retained frame 0 still reads 0 after 59 later frames; nonzero crop, no slot overwrite, explicit release");
}

void rejects(const Corpus &c, Device &d) {
    QByteArray altered = c.bytes;
    altered.back() ^= 1;
    bool refused = false;
    try { verify(altered); } catch (const std::runtime_error &) { refused = true; }
    check(refused, "modified bytes must not reach MF");
    LRCodec *raw = nullptr;
    char name[600]{};
    ComPtr<ID3D11Device> warp;
    ok(D3D11CreateDevice(nullptr, D3D_DRIVER_TYPE_WARP, nullptr, 0, nullptr, 0, D3D11_SDK_VERSION,
                         warp.GetAddressOf(), nullptr, nullptr), "create negative WARP device");
    check(FAILED(lr_open_surface_decoder(warp.Get(), &raw, name, sizeof(name))) && !raw, "WARP should not open strict decoder");
    int32_t fallback;
    uint32_t limit;
    ok(lr_codec(0, 0, 0, LR_FPS, 0, 0, 0, 0, &raw, name, sizeof(name), &fallback, &limit), "open forced software decoder");
    Codec software(raw, lr_free_codec);
    std::vector<uint8_t> cpu(LR_FRAME_BYTES);
    replay(c, software.get(), [&](unsigned index) -> HRESULT {
        landremote::decoder::SurfaceLease lease;
        check(FAILED(lr_pop_surface(software.get(), &lease.frame)) && !lease.frame.sample && !lease.frame.texture,
              "refuse software codec even as it yields real CPU pictures");
        int n, w, h;
        int64_t time;
        HRESULT hr = lr_pop(software.get(), cpu.data(), int(cpu.size()), &n, &time, &w, &h);
        if (hr != S_FALSE) {
            ok(hr, "forced software byte output");
            check(n == LR_FRAME_BYTES && w == LR_FRAME_WIDTH && h == LR_FRAME_HEIGHT && time == c.units[index].time,
                  "software byte frame format/time");
        }
        return hr;
    });
    LRDecodeTransfers t{};
    lr_decode_transfers(software.get(), &t);
    check(t.cpu_frames == 60 && !t.cpu_readbacks && !t.leased_frames, "never count CPU-resident frames as a hardware lease");
    landremote::decoder::Nv12Presenter conv(d.gpu.Get());
    Device foreign;
    auto src = foreign.texture(DXGI_FORMAT_NV12, 32, 32);
    Texture2D output;
    check(FAILED(conv.convert(src.Get(), 0, {0, 0, 32, 32}, output)) && !output, "reject a second device on the same adapter");
    src = d.texture(DXGI_FORMAT_NV12, 32, 32);
    check(FAILED(conv.convert(src.Get(), 1, {0, 0, 32, 32}, output)) &&
          FAILED(conv.convert(src.Get(), 0, {1, 0, 31, 32}, output)) && !conv.blits() && !output, "reject bad slice/aperture");
    std::puts("PASS: modified corpus, WARP, software codec, foreign device, bad slice and odd aperture refused");
}
} // namespace

int main(int argc, char **argv) {
    std::setvbuf(stdout, nullptr, _IONBF, 0);
    qputenv("QT_QPA_PLATFORM", "offscreen");
    qputenv("QT_QUICK_BACKEND", "rhi");
    qputenv("QT_SCALE_FACTOR", "1");
    QGuiApplication app(argc, argv);
    QQuickWindow::setGraphicsApi(QSGRendererInterface::Direct3D11);
    try {
        const auto args = app.arguments();
        checkColorSpaces();
        proof::check(args.size() == 3 && (args[1] == "compare" || args[1] == "reject" || args[1] == "lease"), "usage: landremote_decoder_replay compare|lease|reject pattern-60.lrp");
        const auto corpus = proof::load(args[2]);
        std::printf("Qt=%s offscreen corpus_sha256=%s\n", qVersion(), proof::digest);
        Runtime runtime;
        proof::Device device;
        if (args[1] == "lease") { retainedLease(corpus, device); return 0; }
        if (args[1] == "reject") { rejects(corpus, device); return 0; }
        // GPU first: no preceding byte decode can explain its process-local engine activity.
        auto gpu = run(corpus, device, true);
        auto cpu = run(corpus, device, false);
        proof::check(cpu == gpu, "A/B rendered marker bytes differ");
        std::puts("PASS: 60 AUs, times and Qt marker pixels match; same input and same D3D11 device");
    } catch (const std::exception &e) {
        std::fprintf(stderr, "FAIL: %s\n", e.what());
        return 1;
    }
    return 0;
}
