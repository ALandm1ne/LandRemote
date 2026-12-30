// Test the real worker, packed GPU path and feed even on PCs without the
// optional HEVC extension. The only synthetic boundary is the MFT API.
#include "remote_video_decoder.h"
#ifdef LANDREMOTE_HDR_SELFTEST
#include "hdr_fixture.hpp"
#endif
#include <QCoreApplication>
#include <d3d10.h>
#include <mferror.h>
#include <array>
#include <atomic>
#include <cstdio>
#include <cstdlib>

using namespace landremote::decoder;
using namespace landremote::render;
using Microsoft::WRL::ComPtr;
using namespace std::chrono_literals;

namespace landremote::render {
class SurfaceFeedTestAccess {
public:
    static auto open(QQuickItem &receiver) {
        return std::shared_ptr<D3D11SurfaceFeed>(new D3D11SurfaceFeed(&receiver));
    }
    static auto take(D3D11SurfaceFeed &feed) { return feed.take(); }
};
}

struct LRCodec {
    std::deque<int64_t> pts;
    unsigned events = 0;
#ifdef LANDREMOTE_HDR_SELFTEST
    ComPtr<ID3D11Texture2D> p010;
#endif
};
#ifdef LANDREMOTE_HDR_SELFTEST
// This executable supplies the entire codec ABI, including the opaque
// sample. The companion pump test covers real MF sample ownership.
struct IMFSample {};
#endif
static std::atomic<bool> bufferOutputs{false};

int32_t lr_start() { return S_OK; }
void lr_stop() {}
void lr_free_codec(LRCodec *codec) { delete codec; }
int lr_has_input_credit(LRCodec *) { return 1; }
int32_t lr_pop_surface(LRCodec *, LRDecodedSurface *) { return MF_E_NO_MORE_TYPES; }
void lr_release_surface(LRDecodedSurface *frame) {
#ifdef LANDREMOTE_HDR_SELFTEST
    if (frame->sample && frame->texture && !frame->upload) {
        delete frame->sample;
        frame->texture->Release();
        *frame = {};
    }
#endif
    if (frame->sample || frame->texture || frame->upload) std::abort();
}
HRESULT openQuickSurfaceDecoderEx(ID3D11Device *, int, int, LRCodec **, char *, int) { return E_UNEXPECTED; }
HRESULT pushQuickSample(LRCodec *codec, const uint8_t *, int, int64_t pts, bool, int)
{
    if (!bufferOutputs && !codec->pts.empty()) return LR_NOT_ACCEPTING;
    codec->pts.push_back(pts);
    return S_OK;
}

namespace {
constexpr int width = 13, height = 9;
constexpr uint64_t bytes = width * height * 4;
std::atomic<bool> uploadBlocked{true};
std::atomic<int> retries{}, uploads{}, opens{}, errors{}, requests{}, recoveries{};

PumpStatus pop(LRCodec *codec, QuickSoftPicture &picture)
{
    if (codec->pts.empty() || bufferOutputs) return {PumpResult::NeedInput, S_FALSE};
    // Neither a type change nor an event may consume a pending PTS.
    if (++codec->events == 1) return {PumpResult::FormatChanged, S_FALSE};
    if (codec->events == 2) return {PumpResult::EventOnly, S_FALSE};
    picture.pts100ns = codec->pts.front();
    picture.layout = {width, height, width * 4, 0, 0, width, height, LR_COLOR_MATRIX_BT709, LR_COLOR_RANGE_LIMITED};
    picture.storage = SoftOutputStorage::CallerProvided;
    codec->pts.pop_front();
    return {PumpResult::Picture, S_OK};
}

HRESULT materialize(LRCodec *, const QuickSoftPicture &picture, DecodePath path, Nv12Presenter &presenter,
                    QuickSurface &output)
{
    if (path != DecodePath::SoftwarePackedPS) return E_UNEXPECTED;
    if (uploadBlocked) {
        ++retries;
        return DXGI_ERROR_WAS_STILL_DRAWING;
    }
    std::array<uint8_t, bytes> pixels{};
    for (size_t i = 0; i < bytes; i += 4) {
        pixels[i] = pixels[i + 1] = 128;
        pixels[i + 2] = uint8_t(16 + (picture.pts100ns / 1000) % 220);
    }
    AyuvReadView view;
    if (!makeAyuvReadView(picture.layout, pixels.data(), width * 4, pixels.data(), bytes, view))
        return E_INVALIDARG;
    const auto hr = presenter.uploadPacked(view, output);
    if (hr == S_OK) ++uploads;
    return hr;
}

HRESULT openSoftware(ID3D11Device *, int codec, int chroma, const DecodeLimits &,
                     const std::shared_ptr<PixelBudget> &, bool softwareOnly, LRCodec **out, QuickOutput &output)
{
    if (codec != LR_VIDEO_CODEC_HEVC || chroma != LR_CHROMA_444) return E_INVALIDARG;
    *out = new LRCodec;
    // The second config opens a provisional DXVA decoder that cannot
    // negotiate AYUV after the first SPS. Recovery must require software.
    if (++opens > 1 && !softwareOnly) output = {DecodePath::HardwareVP};
    else output = {DecodePath::SoftwarePackedPS, pop, materialize};
    return S_OK;
}

template<class Predicate>
bool until(Predicate ready)
{
    const auto deadline = std::chrono::steady_clock::now() + 4s;
    while (!ready()) {
        if (errors || std::chrono::steady_clock::now() >= deadline) return false;
        Sleep(1);
    }
    return true;
}

#define CHECK(expr) do { if (!(expr)) { std::fprintf(stderr, "%d: %s\n", __LINE__, #expr); return false; } } while (false)

#ifdef LANDREMOTE_HDR_SELFTEST
std::atomic<bool> failP010{};
HRESULT openP010(ID3D11Device *gpu, int codec, int chroma, const DecodeLimits &limits,
                 const std::shared_ptr<PixelBudget> &, bool software, LRCodec **out, QuickOutput &output)
{
    if (software || codec != LR_VIDEO_CODEC_HEVC || chroma != LR_CHROMA_420 || !limits.hdr ||
        limits.hdr->bit_depth != 10 || limits.hdr->pixel_format != LR_PIX_P010) return E_INVALIDARG;
    auto owner = std::make_unique<LRCodec>();
    D3D11_TEXTURE2D_DESC d{};
    d.Width = d.Height = 64;
    d.ArraySize = d.MipLevels = d.SampleDesc.Count = 1;
    d.Format = DXGI_FORMAT_P010;
    std::array<uint16_t, 64 * 64 * 3 / 2> image{};
    image.fill(512 << 6);
    const D3D11_SUBRESOURCE_DATA initial{image.data(), 128, 0};
    const HRESULT hr = gpu->CreateTexture2D(&d, &initial, &owner->p010);
    if (FAILED(hr)) return hr;
    output.path = DecodePath::HardwareP010;
    output.popP010 = [](LRCodec *c, LRDecodedSurface *lease, LRDecodedColorV1 *color) -> int32_t {
        if (c->pts.empty()) return S_FALSE;
        if (failP010.exchange(false)) return MF_E_INVALIDMEDIATYPE;
        *color = {sizeof(*color), 1, LR_PIX_P010, 10, 9, 16, 9, 1, 1};
        c->p010->AddRef();
        *lease = {new IMFSample, c->p010.Get(), 0, 0, 0, 64, 64, c->pts.front(),
                  LR_COLOR_MATRIX_BT2020, LR_COLOR_RANGE_LIMITED};
        c->pts.pop_front();
        return S_OK;
    };
    ++opens;
    *out = owner.release();
    return S_OK;
}

bool runP010(ID3D11Device *device)
{
    QQuickItem receiver;
    auto feed = SurfaceFeedTestAccess::open(receiver);
    RemoteVideoDecoder worker(device, feed, [] { ++requests; }, [](HRESULT hr, DecoderFailure failure) {
        if (hr == MF_E_INVALIDMEDIATYPE && failure == DecoderFailure::Recovering) ++recoveries;
        else ++errors;
    },
                              std::make_shared<DecoderClock>(), openP010);
    VideoStreamConfig cfg;
    cfg.configId = 3; cfg.epoch = 7; cfg.maxAU = 4096;
    cfg.codec = "hevc"; cfg.profile = "main10"; cfg.level = 51; cfg.tier = "main";
    cfg.framing = "annexb"; cfg.chroma = "4:2:0"; cfg.bitDepth = 10;
    cfg.primaries = "bt2020"; cfg.transfer = "pq"; cfg.matrix = "bt2020nc"; cfg.range = "limited";
    cfg.hdrOutput = true;
    ConfigureTicket ticket;
    CHECK(worker.configureAsync(cfg, &ticket).get().path == DecodePath::HardwareP010);
    CHECK(worker.activeDecoderMode().isEmpty());
    VideoAU au{hdrUnit(), {}, true, cfg.configId, cfg.epoch, LR_VIDEO_CODEC_HEVC};
    au.meta.receivedNs = 1;
    au.meta.seq = 1;
    au.hdrTicket = {cfg.epoch, ticket.decoderGeneration, 2, 3, 4, cfg.configId};
    CHECK(!worker.submit(au)); // restart must be verified
    au.strictRestart = true;
    std::array<P010Presenter::Frame, 3> held;
    for (auto &frame : held) {
        CHECK(worker.submit(au));
        CHECK(until([&] { return bool(frame = worker.takeHdrFrame()); }));
        CHECK(frame->p010 && frame->meta.seq == au.meta.seq && frame->ticket.layoutRevision == 4);
        ++au.meta.seq;
    }
    CHECK(worker.submit(au));
    Sleep(30);
    CHECK(!worker.takeHdrFrame() && !feed->stats().submitted);
    held[1].reset();
    CHECK(until([&] { return bool(held[1] = worker.takeHdrFrame()); }));
    CHECK(held[1]->meta.seq == 4 && worker.activeDecoderMode() == "hardware");
    held = {};
    ++au.meta.seq;
    CHECK(worker.submit(au));
    CHECK(until([&] { return worker.metrics().outcomes[size_t(FrameOutcome::HandedToFeed)] == 5; }));
    failP010 = true;
    ++au.meta.seq;
    CHECK(worker.submit(au));
    CHECK(until([] { return requests == 1 && recoveries == 1; }));
    CHECK(!worker.takeHdrFrame() && worker.activeDecoderMode().isEmpty() && !worker.submit(au));
    CHECK(worker.configureAsync(cfg, &ticket).get().ok);
    CHECK(opens == 2 && ticket.decoderGeneration != au.hdrTicket.decoderGeneration && !worker.submit(au));
    au.hdrTicket.decoderGeneration = ticket.decoderGeneration;
    CHECK(worker.submit(au));
    CHECK(until([&] { return worker.metrics().outcomes[size_t(FrameOutcome::HandedToFeed)] == 6; }));
    ViewportRequest hidden;
    ++hidden.visibilityEpoch;
    worker.setViewport(hidden);
    CHECK(!worker.takeHdrFrame());
    cfg.hdrOutput = false;
    ++cfg.configId;
#if LANDREMOTE_ENABLE_DECODE_GUARD
    cfg.guard = DecodeGuard{{3840, 2160, cfg.maxAU}, 4, 5};
    CHECK(worker.configureAsync(cfg).get().ok);
    auto guarded = au;
    guarded.configId = cfg.configId;
    guarded.recoveryId = 5;
    guarded.strictRestart = false;
    CHECK(!worker.submit(guarded)); // even an in-band restart needs a guard proof
    cfg.guard.reset();
#endif
    CHECK(worker.configureAsync(cfg).get().path == DecodePath::HardwareP010);
    CHECK(!worker.takeHdrFrame() && !worker.submit(au));
    au.configId = cfg.configId;
    au.hdrTicket = {};
    au.strictRestart = false; // VideoAU2 has only an IDR hint
    au.bytes = QByteArray::fromHex("0000012601af0ee0");
    CHECK(!worker.submit(au)); // missing VPS/SPS/PPS
    au.bytes = hdrUnit();
    au.bytes.replace(QByteArray::fromHex("0000012601"), QByteArray::fromHex("0000012a01"));
    CHECK(!worker.submit(au)); // CRA
    au.bytes = hdrUnit();
    CHECK(worker.submit(au));
    CHECK(until([&] { return feed->stats().submitted == 1; }));
    auto sdr = SurfaceFeedTestAccess::take(*feed);
    CHECK(sdr && sdr->texture && sdr->lease && sdr->meta.seq == au.meta.seq && !worker.takeHdrFrame());
    D3D11_TEXTURE2D_DESC d{};
    sdr->texture->GetDesc(&d);
    CHECK(d.Format == DXGI_FORMAT_R8G8B8A8_UNORM && d.Width == 64 && d.Height == 64);
    ++au.meta.seq;
    CHECK(worker.submit(au));
    CHECK(until([&] { return feed->stats().submitted == 2; }));
    failP010 = true;
    ++au.meta.seq;
    CHECK(worker.submit(au));
    CHECK(until([] { return requests == 2 && recoveries == 2; }));
    const auto cleared = SurfaceFeedTestAccess::take(*feed);
    CHECK((!cleared || !cleared->texture) && !worker.submit(au));
    CHECK(!errors && !worker.metrics().logicalUploadBytes);
    return true;
}
#endif

bool run(ID3D11Device *device)
{
    QQuickItem receiver;
    auto feed = SurfaceFeedTestAccess::open(receiver);
    RemoteVideoDecoder worker(device, feed, [] { ++requests; }, [](HRESULT hr, DecoderFailure reason) {
        if (reason == DecoderFailure::Recovering && hr == MF_E_NO_MORE_TYPES) {
            ++recoveries;
            return;
        }
        std::fprintf(stderr, "worker error 0x%08lx\n", hr);
        ++errors;
    }, std::make_shared<DecoderClock>(), openSoftware);
    VideoStreamConfig cfg;
    cfg.configId = 12; cfg.epoch = 15; cfg.codec = "hevc"; cfg.profile = "main_444";
    cfg.framing = "annexb"; cfg.chroma = "4:4:4"; cfg.bitDepth = 8; cfg.maxAU = 4096;
    auto configured = worker.configureAsync(cfg);
    CHECK(configured.wait_for(5s) == std::future_status::ready);
    const auto result = configured.get();
    CHECK(result.ok && result.path == DecodePath::SoftwarePackedPS);
    const auto submit = [&](int seq) {
        VideoAU au{QByteArray(1, char(seq)), {}, seq == 1, cfg.configId, cfg.epoch, LR_VIDEO_CODEC_HEVC};
        au.meta.seq = seq;
        au.meta.receivedNs = 1000000000LL + seq * 16666667LL;
        return worker.submit(std::move(au));
    };

    // RT-T33. The output consumed its sole PTS. Upload retries and proof
    // completion must both wake independently of any further AU.
    std::array<std::optional<SurfaceFrame>, 4> held;
    for (int i = 1; i <= 4; ++i) {
        CHECK(submit(i));
        if (i == 1) {
            CHECK(until([] { return retries >= 3; }));
            CHECK(!feed->stats().submitted && !uploads);
            uploadBlocked = false;
        }
        CHECK(until([&] { return feed->stats().submitted == uint64_t(i); }));
        auto &frame = held[i - 1];
        frame = SurfaceFeedTestAccess::take(*feed);
        CHECK(frame && frame->texture && frame->lease && frame->viewport);
        CHECK(frame->meta.seq == uint64_t(i) && frame->meta.configId == cfg.configId);
        CHECK(frame->meta.receivedNs == 1000000000LL + i * 16666667LL);
    }

    // Hold all output slots after the next upload, then release one without
    // touching the worker. It must repaint the same input without re-uploading.
    CHECK(submit(5));
    CHECK(until([] { return uploads == 5; }));
    Sleep(30);
    CHECK(feed->stats().submitted == 4);
    held[1].reset();
    CHECK(until([&] { return feed->stats().submitted == 5; }));
    auto last = SurfaceFeedTestAccess::take(*feed);
    CHECK(last && last->meta.seq == 5 && last->meta.epoch == cfg.epoch);
    CHECK(until([&] { return worker.metrics().outcomes[size_t(FrameOutcome::HandedToFeed)] == 5; }));
    auto window = worker.metrics();
    CHECK(window.accepted == 5 && window.decoded == 5 && !window.inFlight && window.conserved());
    CHECK(window.logicalUploadBytes == bytes * 5 && !window.cpuConvertBytes);

    held = {};
    ViewportRequest view;
    view.revision = 2;
    view.canvas = {7, 5};
    worker.setViewport(view);
    CHECK(until([&] { return feed->stats().submitted == 6; }));
    auto repaint = SurfaceFeedTestAccess::take(*feed);
    CHECK(repaint && repaint->meta.seq == 5 && repaint->viewport && view.matches(*repaint->viewport));
    CHECK(uploads == 5 && opens == 1 && !errors && !requests);
    CHECK(worker.metrics().outcomes[size_t(FrameOutcome::HandedToFeed)] == 5);
#if LANDREMOTE_ENABLE_DECODE_GUARD
    cfg.guard = DecodeGuard{{width, height, 64}, 9, 3};
    ConfigureTicket ticket;
    auto hardware = worker.configureAsync(cfg, &ticket);
    CHECK(hardware.wait_for(5s) == std::future_status::ready);
    CHECK(hardware.get().path == DecodePath::HardwareVP);
    CHECK(ticket.connectionGeneration == 9 && ticket.recoveryId == 3 && ticket.deviceGeneration);
    CHECK(ticket.decoderGeneration > result.ticket.decoderGeneration);
    VideoAU restart{QByteArray(1, 'x'), {}, true, cfg.configId, cfg.epoch, LR_VIDEO_CODEC_HEVC};
    restart.meta.seq = 6;
    restart.recoveryId = 3;
    CHECK(!worker.submit(restart));
    restart.strictRestart = true;
    restart.bytes.resize(65);
    CHECK(!worker.submit(restart));
    restart.bytes.resize(1);
    CHECK(worker.submit(restart));
    CHECK(until([] { return requests == 1 && recoveries == 1; }));
    CHECK(!worker.submit(restart));
    cfg.guard->recoveryId = 4;
    auto software = worker.configureAsync(cfg);
    CHECK(software.wait_for(5s) == std::future_status::ready);
    CHECK(software.get().path == DecodePath::SoftwarePackedPS);
    CHECK(!worker.submit(restart));
    restart.recoveryId = 4;
    CHECK(worker.submit(restart));
    CHECK(until([&] { return worker.metrics().outcomes[size_t(FrameOutcome::HandedToFeed)] == 6; }));
    auto recovered = SurfaceFeedTestAccess::take(*feed);
    CHECK(recovered && recovered->meta.seq == 6 && opens == 3 && uploads == 6 && !errors);
    const auto final = worker.metrics();
    CHECK(final.conserved() && !final.inFlight && final.accepted == 7 && final.decoded == 6);
    CHECK(final.outcomes[size_t(FrameOutcome::DroppedForReferenceRecovery)] == 1);
    if (decodeOptions().coalesce) {
        // Simulate a burst of MFT output after four accepted AUs. All four
        // timestamps must be consumed, but only the last picture needs upload.
        bufferOutputs = true;
        restart.idr = restart.strictRestart = false;
        for (int i = 7; i <= 10; ++i) {
            restart.meta.seq = i;
            CHECK(worker.submit(restart));
        }
        CHECK(until([&] { return worker.metrics().accepted == 11; }));
        Sleep(100); // above softAge, well below the no-output deadline
        bufferOutputs = false;
        CHECK(until([&] { return !worker.metrics().inFlight; }));
        auto newest = SurfaceFeedTestAccess::take(*feed);
        CHECK(newest && newest->meta.seq == 10);
        const auto caughtUp = worker.metrics();
        CHECK(caughtUp.conserved() && caughtUp.decoded == 10 && uploads == 7);
        CHECK(caughtUp.outcomes[size_t(FrameOutcome::CoalescedBeforeUpload)] == 3);
        CHECK(!errors && requests == 1);
    }
#endif
    return true;
}
}

int main(int argc, char **argv)
{
    QCoreApplication app(argc, argv);
    ComPtr<ID3D11Device> device;
    if (FAILED(D3D11CreateDevice(nullptr, D3D_DRIVER_TYPE_HARDWARE, nullptr, 0, nullptr, 0,
                                 D3D11_SDK_VERSION, &device, nullptr, nullptr)) ||
        device->GetFeatureLevel() < D3D_FEATURE_LEVEL_11_0) return 77;
    ComPtr<ID3D10Multithread> guard;
    if (FAILED(device.As(&guard))) return 1;
    guard->SetMultithreadProtected(TRUE);
#ifdef LANDREMOTE_HDR_SELFTEST
    if (argc == 2 && !strcmp(argv[1], "p010")) {
        UINT support = 0;
        if (FAILED(device->CheckFormatSupport(DXGI_FORMAT_P010, &support)) ||
            !(support & D3D11_FORMAT_SUPPORT_TEXTURE2D)) return 77;
        return runP010(device.Get()) ? 0 : 1;
    }
#endif
    return run(device.Get()) ? 0 : 1;
}
