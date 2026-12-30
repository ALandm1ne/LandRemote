#include "remote_video_decoder.h"
#include "hevc_hdr_restart.hpp"
#include "hdr_fixture.hpp"
#include <QCoreApplication>
#include <QElapsedTimer>
#include <mferror.h>
#include <array>
#include <cmath>
#include <cstdio>
#include <vector>

using Microsoft::WRL::ComPtr;
using namespace landremote::decoder;
using namespace landremote::render;

namespace landremote::render {
class SurfaceFeedTestAccess {
public:
    static auto closedFeed() { return std::shared_ptr<D3D11SurfaceFeed>(new D3D11SurfaceFeed(nullptr)); }
};
}

namespace {
#define REQUIRE(test) do { if (!(test)) { std::fprintf(stderr, "line %d: %s\n", __LINE__, #test); return 1; } } while (false)
#define OK(call) do { const HRESULT hr_ = (call); if (hr_ != S_OK) { \
    std::fprintf(stderr, "line %d: %s = %08lx\n", __LINE__, #call, hr_); return 1; } } while (false)

VideoStreamConfig config(bool av1 = false)
{
    VideoStreamConfig cfg;
    cfg.configId = 7;
    cfg.epoch = 3;
    cfg.codec = av1 ? "av1" : "hevc";
    cfg.profile = av1 ? "main" : "main10";
    cfg.framing = av1 ? "obu-size" : "annexb";
    cfg.level = 51;
    cfg.tier = "main";
    cfg.bitDepth = 10;
    cfg.chroma = "4:2:0";
    cfg.primaries = "bt2020";
    cfg.transfer = "pq";
    cfg.range = "limited";
    cfg.matrix = "bt2020nc";
    cfg.maxAU = 4u << 20;
    return cfg;
}

int contract()
{
    REQUIRE(config().supported() && config(true).supported());
    auto invalid = config();
    invalid.bitDepth = 8;
    REQUIRE(!invalid.supported());
    invalid = config();
    invalid.transfer = "bt709";
    REQUIRE(!invalid.supported());
    invalid = config();
    invalid.chroma = "4:4:4";
    REQUIRE(!invalid.supported());
    invalid = config();
    invalid.visibleX = 1;
    REQUIRE(!invalid.supported());
    invalid = config();
    invalid.range = "full";
    REQUIRE(!invalid.supported());
    invalid = config(true);
    invalid.level = 62;
    REQUIRE(!invalid.supported());
    invalid = config();
    invalid.sdrWhiteNits = NAN;
    REQUIRE(!invalid.supported());
    LRDecodedSurface out{};
    out.width = 123;
    LRDecodedColorV1 color{sizeof(color), 1, LR_PIX_P010, 10};
    REQUIRE(lr_pop_surface_v2(nullptr, &out, &color) == E_POINTER);
    REQUIRE(!out.texture && !out.width && !color.bit_depth && !color.generation);
    const auto cfg = config();
    const auto au = hdrUnit();
    const auto sps = au.indexOf(QByteArray::fromHex("000000014201"));
    const auto pps = au.indexOf(QByteArray::fromHex("000000014401"));
    const auto idr = au.indexOf(QByteArray::fromHex("000000012601"));
    REQUIRE(sps > 0 && pps > sps && idr > pps);
    REQUIRE(hevc::hdrRestart(au, cfg));
    auto altered = au;
    altered[idr + 4] = char(20 << 1);
    REQUIRE(hevc::hdrRestart(altered, cfg));
    for (int kind : {0, 1, 16, 18, 21}) {
        altered[idr + 4] = char(kind << 1);
        REQUIRE(!hevc::hdrRestart(altered, cfg));
    }
    REQUIRE(!hevc::hdrRestart(au.mid(sps), cfg)); // VPS absent
    REQUIRE(!hevc::hdrRestart(au.left(sps) + au.mid(pps), cfg)); // SPS absent
    REQUIRE(!hevc::hdrRestart(au.left(pps) + au.mid(idr), cfg)); // PPS absent
    REQUIRE(!hevc::hdrRestart(au + au.mid(idr), cfg)); // two pictures
    for (int i = 0; i <= idr + 7; ++i) REQUIRE(!hevc::hdrRestart(au.left(i), cfg));
    for (auto index : {sps + 5, sps + 6, sps + 7, pps + 6, idr + 6}) {
        altered = au;
        altered[index] = 0; // temporal id, nesting, profile, PPS id or first slice flag
        REQUIRE(!hevc::hdrRestart(altered, cfg));
    }
    auto wrongSize = cfg;
    wrongSize.visibleW = wrongSize.codedW = 642;
    wrongSize.visibleH = wrongSize.codedH = 360;
    REQUIRE(!hevc::hdrRestart(au, wrongSize));
    REQUIRE(!hevc::hdrRestart(QByteArray::fromHex("0000014c0180").repeated(64) + au, cfg));
    REQUIRE(!hevc::hdrRestart(au + QByteArray::fromHex("00000304"), cfg));
    return 0;
}

int replay(ID3D11Device *device, bool av1)
{
    OK(lr_start());
    struct Stop { ~Stop() { lr_stop(); } } stop;
    auto cfg = config(av1);
    const LRVideoSpecV1 spec{sizeof(spec), 1, UINT(cfg.codecId()), LR_CHROMA_420, 10,
                             LR_PIX_P010, LR_ENCODING_PQ2020, 640, 360, 60, 51};
    char name[600]{};
    LRCodec *raw = nullptr;
    auto invalid = spec;
    invalid.pixel_format = LR_PIX_NV12;
    REQUIRE(lr_open_surface_decoder_v2(device, &invalid, &raw, name, sizeof(name)) == E_INVALIDARG && !raw);
    const HRESULT opened = lr_open_surface_decoder_v2(device, &spec, &raw, name, sizeof(name));
    std::unique_ptr<LRCodec, decltype(&lr_free_codec)> codec(raw, lr_free_codec);
    if (opened == MF_E_TOPO_CODEC_NOT_FOUND || opened == DXGI_ERROR_UNSUPPORTED) {
        std::fprintf(stderr, "No compatible 10-bit DXVA MFT on this device (%08lx)\n", opened);
        return 77;
    }
    OK(opened);
    REQUIRE(codec && lr_codec_is_hardware(raw));
    const auto bytes = hdrUnit(av1);
    {
        SurfaceLease frame;
        REQUIRE(lr_pop_surface(raw, &frame.frame) == MF_E_INVALIDREQUEST);
        LRDecodedColorV1 color{sizeof(color), 1};
        QElapsedTimer timer;
        timer.start();
        int sent = 0;
        while (timer.elapsed() < 5000 && !frame.frame.texture) {
            if (sent < 20) {
                int32_t force;
                const HRESULT hr = lr_push(raw, reinterpret_cast<const uint8_t *>(bytes.constData()),
                                           int(bytes.size()), sent * 166667LL, 1, &force);
                if (hr == S_OK) ++sent;
                else if (hr != LR_NO_CREDIT && hr != LR_NOT_ACCEPTING) OK(hr);
            }
            const HRESULT hr = lr_pop_surface_v2(raw, &frame.frame, &color);
            if (hr == S_FALSE) {
                REQUIRE(!frame.frame.texture && !color.generation);
                Sleep(1);
            } else OK(hr);
        }
        const auto &f = frame.frame;
        REQUIRE(f.texture && f.sample && !f.upload && f.width == 640 && f.height == 360 && !f.time_100ns);
        REQUIRE(color.generation && color.bit_depth == 10 && color.pixel_format == LR_PIX_P010 &&
                color.primaries == 9 && color.transfer == 16 && color.matrix == 9 && color.range == 1);
        D3D11_TEXTURE2D_DESC desc{};
        f.texture->GetDesc(&desc);
        REQUIRE(desc.Format == DXGI_FORMAT_P010 && (desc.BindFlags & D3D11_BIND_DECODER));
        REQUIRE(f.subresource < desc.ArraySize && desc.MipLevels == 1 && !desc.CPUAccessFlags);
        LRDecodeTransfers stats{};
        lr_decode_transfers(raw, &stats);
        REQUIRE(stats.leased_frames == 1 && !stats.staging_copies && !stats.cpu_readbacks &&
                !stats.cpu_frames && !stats.uploaded_frames);
    }
    codec.reset();
    cfg.hdrOutput = true;
    const auto feed = SurfaceFeedTestAccess::closedFeed();
    std::atomic<HRESULT> failure{S_OK};
    RemoteVideoDecoder decoder(device, feed, [] {}, [&](HRESULT hr, DecoderFailure) { failure = hr; });
    ConfigureTicket ticket;
    const auto configured = decoder.configureAsync(cfg, &ticket).get();
    OK(configured.hr);
    REQUIRE(configured.ok && configured.path == DecodePath::HardwareP010 && decoder.activeDecoderMode().isEmpty());
    for (int n = 1; n <= 12; ++n) {
        VideoAU au{bytes, {}, true, cfg.configId, cfg.epoch, uint8_t(cfg.codecId())};
        au.meta.seq = n;
        au.meta.receivedNs = n * 16666667LL;
        au.strictRestart = true;
        au.hdrTicket = {cfg.epoch, ticket.decoderGeneration + 1, 3, 4, 5, cfg.configId};
        REQUIRE(!decoder.submit(au));
        au.hdrTicket.decoderGeneration = ticket.decoderGeneration;
        REQUIRE(decoder.submit(std::move(au)));
    }
    QElapsedTimer timer;
    timer.start();
    P010Presenter::Frame picture;
    while (!picture && timer.elapsed() < 5000 && SUCCEEDED(failure.load())) {
        picture = decoder.takeHdrFrame();
        Sleep(1);
    }
    OK(failure.load());
    REQUIRE(picture && picture->p010 && picture->meta.width == 640 && picture->meta.height == 360);
    REQUIRE(picture->ticket.layoutRevision == 5 && picture->ticket.decoderGeneration == ticket.decoderGeneration);
    REQUIRE(decoder.activeDecoderMode() == "hardware" && !feed->stats().submitted);
    decoder.reset();
    REQUIRE(!decoder.takeHdrFrame());
    return 0;
}

int synthetic(ID3D11Device *device)
{
    Nv12Presenter presenter(device);
    OK(presenter.checkConversion(DXGI_FORMAT_P010));
    constexpr int w = 128, h = 80, originX = 8, originY = 4;
    D3D11_TEXTURE2D_DESC d{};
    d.Width = w;
    d.Height = h;
    d.Format = DXGI_FORMAT_P010;
    d.MipLevels = d.SampleDesc.Count = 1;
    d.ArraySize = 2;
    std::vector<uint16_t> zero(w * h * 3 / 2), data(zero);
    // Neutral PQ blocks at black, 80, 400, 1000, 4000 and 10000 nits.
    // The unused low bits must not change a reconstructed code.
    constexpr int codes[]{64, 490, 636, 723, 855, 940};
    for (int y = originY; y < originY + 64; ++y)
        for (int x = 0; x < 96; ++x)
            data[y * w + x + originX] = (codes[x / 16] << 6) | (x & 1 ? 63 : 0);
    std::fill(data.begin() + w * h, data.end(), uint16_t(512 << 6));
    const D3D11_SUBRESOURCE_DATA contents[]{{zero.data(), w * 2, 0}, {data.data(), w * 2, 0}};
    auto source = std::make_shared<SurfaceLease>();
    source->frame = {nullptr, nullptr, 1, originX, originY, 96, 64, 0, LR_COLOR_MATRIX_BT2020, LR_COLOR_RANGE_LIMITED};
    OK(device->CreateTexture2D(&d, contents, &source->frame.texture));
    FrameMeta meta{0, 1, 1, false, 0, 0, 7, 3};
    HdrTicket ticket{3, 2, 3, 4, 5, 7};
    std::array<P010Presenter::Frame, 3> held;
    auto &pool = presenter.p010();
    source->frame.subresource = 2;
    REQUIRE(pool.copy(source, meta, ticket, held[0]) == E_INVALIDARG);
    source->frame.subresource = 1;
    for (auto &frame : held) OK(pool.copy(source, meta, ticket, frame));
    P010Presenter::Frame extra;
    REQUIRE(pool.copy(source, meta, ticket, extra) == DXGI_ERROR_WAS_STILL_DRAWING);
    std::weak_ptr<SurfaceLease> lease = source;
    source.reset();
    REQUIRE(!lease.expired());
    const auto &frame = held[0];
    REQUIRE(frame->aperture.x == originX && frame->aperture.y == originY);
    frame->p010->GetDesc(&d);
    REQUIRE(d.Format == DXGI_FORMAT_P010 && d.ArraySize == 1 && d.Width == w && d.Height == h);
    REQUIRE(d.BindFlags == D3D11_BIND_SHADER_RESOURCE && !d.CPUAccessFlags);
    SurfaceFrame output;
    OK(presenter.prepareSDR(frame, 80, output));
    REQUIRE(output.lease && output.viewport && output.texture && output.meta.width == 96 && output.meta.height == 64);
    output.texture->GetDesc(&d);
    REQUIRE(d.Format == DXGI_FORMAT_R8G8B8A8_UNORM && d.Width == 96 && d.Height == 64);
    d.BindFlags = 0;
    d.Usage = D3D11_USAGE_STAGING;
    d.CPUAccessFlags = D3D11_CPU_ACCESS_READ;
    ComPtr<ID3D11Texture2D> staging;
    ComPtr<ID3D11DeviceContext> ctx;
    device->GetImmediateContext(&ctx);
    OK(device->CreateTexture2D(&d, nullptr, &staging));
    ctx->CopyResource(staging.Get(), output.texture.Get());
    D3D11_MAPPED_SUBRESOURCE map{};
    OK(ctx->Map(staging.Get(), 0, D3D11_MAP_READ, 0, &map));
    const auto *p = static_cast<const uint8_t *>(map.pData);
    std::array<int, 6> samples{};
    bool neutral = true;
    for (int i = 0; i < 6; ++i) {
        const auto *pixel = p + 32 * map.RowPitch + (16 * i + 8) * 4;
        samples[i] = pixel[0];
        neutral &= pixel[0] == pixel[1] && pixel[1] == pixel[2] && pixel[3] == 255 && pixel[0] == pixel[4];
        std::printf("Y=%d -> %d\n", codes[i], samples[i]);
    }
    ctx->Unmap(staging.Get(), 0);
    constexpr int expected[]{0, 215, 232, 239, 249, 255};
    REQUIRE(neutral);
    for (size_t i = 0; i < samples.size(); ++i) REQUIRE(std::abs(samples[i] - expected[i]) <= 1);
    OK(presenter.retireCompletedBlits());
    REQUIRE(lease.expired());
    return 0;
}
}

int main(int argc, char **argv)
{
    QCoreApplication app(argc, argv);
    REQUIRE(argc == 2);
    const QByteArray mode(argv[1]);
    if (mode == "config") return contract();
    const bool warp = mode == "warp";
    ComPtr<ID3D11Device> device;
    const HRESULT hr = D3D11CreateDevice(nullptr, warp ? D3D_DRIVER_TYPE_WARP : D3D_DRIVER_TYPE_HARDWARE,
        nullptr, warp ? 0 : D3D11_CREATE_DEVICE_VIDEO_SUPPORT, nullptr, 0, D3D11_SDK_VERSION,
        &device, nullptr, nullptr);
    if (FAILED(hr)) return 77;
    UINT support = 0;
    if (FAILED(device->CheckFormatSupport(DXGI_FORMAT_P010, &support)) ||
        !(support & D3D11_FORMAT_SUPPORT_TEXTURE2D)) return 77;
    if (mode == "hevc" || mode == "av1") return replay(device.Get(), mode == "av1");
    return synthetic(device.Get());
}
