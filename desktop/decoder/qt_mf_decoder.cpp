// The shared MFT implementation is built once for Qt. Keep all Qt, SIMD and
// shader dependencies outside it, including for the Zig/cgo build.
#include "remote_video_decoder.h"
#include "quick_soft_output.h"
#include "ayuv_avx2.h"
#include <QJsonObject>
#undef NOMINMAX
#include "mf_windows.cpp"

namespace {
using namespace landremote::decoder;
constexpr GUID hevc444SupportGuid{0xcbf29d55,0x3659,0x4864,{0x86,0x2e,0xd1,0xca,0x86,0x87,0xfd,0x21}};
enum class DecodeMode { Unsupported, Hardware, Software };

HRESULT checkDevice(ID3D11Device *device)
{
    if (!device) return E_INVALIDARG;
    if (device->GetCreationFlags() & D3D11_CREATE_DEVICE_SINGLETHREADED) return DXGI_ERROR_UNSUPPORTED;
    Ptr<IDXGIDevice> dxgi;
    Ptr<IDXGIAdapter> adapter;
    Ptr<IDXGIAdapter1> adapter1;
    DXGI_ADAPTER_DESC1 info{};
    CHECK(device->QueryInterface(__uuidof(IDXGIDevice), dxgi.out()));
    CHECK(dxgi->GetAdapter(adapter.put()));
    CHECK(adapter->QueryInterface(__uuidof(IDXGIAdapter1), adapter1.out()));
    CHECK(adapter1->GetDesc1(&info));
    if (info.Flags & DXGI_ADAPTER_FLAG_SOFTWARE) return DXGI_ERROR_UNSUPPORTED;
    return device->GetDeviceRemovedReason();
}

// Hello, config and reopen all use an actual MFT on the Quick device.
// The initial type can be provisional until the stream supplies its SPS.
HRESULT openSelected(ID3D11Device *device, int codec, int chroma, const DecodeLimits &limits,
                     const std::shared_ptr<PixelBudget> &budget, bool softwareOnly,
                     LRCodec **out, char *name, int capacity, QuickOutput &output)
{
    if (!out || *out || !name || capacity < 1 ||
        (softwareOnly && (codec != LR_VIDEO_CODEC_HEVC || chroma != LR_CHROMA_444))) return E_INVALIDARG;
    CHECK(checkDevice(device));
    if (limits.hdr) {
        const auto &spec = *limits.hdr;
        if (softwareOnly || spec.codec != UINT(codec) || spec.chroma != UINT(chroma)) return E_INVALIDARG;
        LRCodec *raw = nullptr;
        CHECK(lr_open_surface_decoder_v2(device, &spec, &raw, name, capacity));
        std::unique_ptr<LRCodec, decltype(&lr_free_codec)> owner(raw, lr_free_codec);
        if (!owner || !lr_codec_is_hardware(raw)) return DXGI_ERROR_UNSUPPORTED;
        CHECK(setDecodeLimits(raw, limits.maxWidth, limits.maxHeight, limits.maxAU, budget));
        output = {};
        output.path = DecodePath::HardwareP010;
        output.popP010 = lr_pop_surface_v2;
        *out = owner.release();
        return S_OK;
    }
    DecodeCapabilities caps;
    caps.deviceGeneration = quickDeviceGeneration(device);
    if (!caps.deviceGeneration) return E_FAIL;
    const auto options = decodeOptions();
    DecoderTuningV1 tuning;
    tuning.workerThreads = options.workerThreads;
    Nv12Presenter presenter(device, budget);
    for (;;) {
        int32_t fallback = 0;
        uint32_t limit = 0;
        LRCodec *raw = nullptr;
        CHECK(openCodec(0, 0, 0, LR_FPS, 0, 0, 0, !softwareOnly, &raw, name, capacity,
                        &fallback, &limit, device, true, codec, chroma, tuning));
        std::unique_ptr<LRCodec, decltype(&lr_free_codec)> owner(raw, lr_free_codec);
        if (!owner) return E_UNEXPECTED;
        CHECK(setDecodeLimits(raw, limits.maxWidth, limits.maxHeight, limits.maxAU, budget));
        const bool hardware = lr_codec_is_hardware(raw);
        if (chroma == LR_CHROMA_420) {
            CHECK(presenter.checkConversion(DXGI_FORMAT_NV12));
            caps.h264Nv12 = codec == LR_VIDEO_CODEC_H264;
            caps.hevcNv12 = codec == LR_VIDEO_CODEC_HEVC;
            caps.av1Nv12 = codec == LR_VIDEO_CODEC_AV1;
        } else if (hardware) {
            caps.hevc444Dxva = true;
            caps.ayuvVP = SUCCEEDED(presenter.checkConversion(DXGI_FORMAT_AYUV));
        } else {
            caps.hevc444Software = true;
            if (options.packedPS && !packedDisabled(device)) {
                const HRESULT probe = presenter.checkConversion(DXGI_FORMAT_R8G8B8A8_UINT);
                caps.packedPS = probe == S_OK;
                if (!caps.packedPS) disablePacked(device);
            }
            if (!caps.packedPS) {
                CHECK(device->GetDeviceRemovedReason());
                caps.rgbaVP = SUCCEEDED(presenter.checkConversion(DXGI_FORMAT_R8G8B8A8_UNORM));
                caps.avx2 = options.avx2 && ayuvAvx2Available();
            }
        }
        output = {};
        output.path = selectQuickDecodePath(caps, codec, chroma, 8, hardware, options);
        if (output.path != DecodePath::Unsupported) {
            if (!hardware) {
                output.pop = popQuickSoftwarePicture;
                output.materialize = materializeQuickPicture;
            }
            *out = owner.release();
            return S_OK;
        }
        CHECK(device->GetDeviceRemovedReason());
        if (!hardware || softwareOnly || chroma != LR_CHROMA_444) return DXGI_ERROR_UNSUPPORTED;
        softwareOnly = true; // a DXVA profile alone does not prove AYUV VP support
    }
}
}

namespace landremote::decoder {
HRESULT openQuickDecoder(ID3D11Device *device, int codec, int chroma, const DecodeLimits &limits,
                         const std::shared_ptr<PixelBudget> &budget, bool softwareOnly, LRCodec **out, QuickOutput &output)
{
    char name[600]{};
    return openSelected(device, codec, chroma, limits, budget, softwareOnly, out, name, sizeof(name), output);
}

PumpStatus popQuickSoftwarePicture(LRCodec *codec, QuickSoftPicture &out)
{
    return popSoftwarePicture(codec, out);
}

HRESULT materializeQuickPicture(LRCodec *codec, const QuickSoftPicture &picture, DecodePath path,
                                Nv12Presenter &presenter, QuickSurface &out)
{
    if (out) return E_INVALIDARG;
    QuickSurface next;
    if (path == DecodePath::SoftwarePackedPS) {
        struct Upload { Nv12Presenter &presenter; QuickSurface &surface; uint64_t us = 0; } job{presenter, next};
        auto upload = [](void *opaque, const AyuvReadView &view) -> int32_t {
            auto &job = *static_cast<Upload *>(opaque);
            const auto start = std::chrono::steady_clock::now();
            const auto result = job.presenter.uploadPacked(view, job.surface);
            job.us = std::chrono::duration_cast<std::chrono::microseconds>(std::chrono::steady_clock::now() - start).count();
            return result;
        };
        CHECK(withLockedAyuv(picture, upload, &job));
        picture.uploadCpuUs = job.us;
    } else {
        if (path != DecodePath::SoftwareAvx2VP && path != DecodePath::SoftwareScalarVP) return E_INVALIDARG;
        next.encoding = SurfaceEncoding::Rgba8;
        next.surface = std::make_shared<SurfaceLease>();
        CHECK(uploadSoftwarePicture(codec, picture, &next.surface->frame,
              path == DecodePath::SoftwareAvx2VP ? convertAyuvDispatched : convertAyuvScalar));
    }
    if (!next) return E_UNEXPECTED;
    out = std::move(next);
    return S_OK;
}
} // namespace landremote::decoder

QString quickHevc444Support(ID3D11Device *device)
{
    DecodeMode mode{};
    UINT size = sizeof(mode);
    if (!device || FAILED(device->GetPrivateData(hevc444SupportGuid, &size, &mode)) || size != sizeof(mode))
        return {};
    if (mode == DecodeMode::Hardware) return QStringLiteral("hardware");
    if (mode == DecodeMode::Software) return QStringLiteral("software");
    return QStringLiteral("unsupported");
}

// Compatibility entry points always expose the ordinary DXVA / RGBA ABI.
HRESULT openQuickSurfaceDecoderEx(ID3D11Device *device, int codec, int chroma, LRCodec **out, char *name, int capacity)
{
    landremote::decoder::QuickOutput output;
    return openSelected(device, codec, chroma, {}, {}, false, out, name, capacity, output);
}

HRESULT openQuickSurfaceDecoder(ID3D11Device *device, LRCodec **out, char *name, int capacity)
{
    return openQuickSurfaceDecoderEx(device, LR_VIDEO_CODEC_H264, LR_CHROMA_420, out, name, capacity);
}

QJsonObject probeQuickDecodeCaps(ID3D11Device *device)
{
    // A non-D3D scene uses the legacy pipe baseline to reach ConfigAck
    // and reject video explicitly. A real device must pass both MFT and VP.
    bool h264Nv12 = !device, hevcNv12 = false, av1Nv12 = false;
    DecodeMode mode = DecodeMode::Unsupported;
    if (device && SUCCEEDED(lr_start())) {
        auto probe = [device](int codec, int chroma) {
            LRCodec *raw = nullptr;
            landremote::decoder::QuickOutput output;
            const HRESULT hr = landremote::decoder::openQuickDecoder(device, codec, chroma, {}, {}, false, &raw, output);
            std::unique_ptr<LRCodec, decltype(&lr_free_codec)> owner(raw, lr_free_codec);
            if (FAILED(hr) || !owner) return DecodeMode::Unsupported;
            return lr_codec_is_hardware(raw) ? DecodeMode::Hardware : DecodeMode::Software;
        };
        h264Nv12 = probe(LR_VIDEO_CODEC_H264, LR_CHROMA_420) == DecodeMode::Hardware;
        hevcNv12 = probe(LR_VIDEO_CODEC_HEVC, LR_CHROMA_420) == DecodeMode::Hardware;
        mode = probe(LR_VIDEO_CODEC_HEVC, LR_CHROMA_444);
        av1Nv12 = probe(LR_VIDEO_CODEC_AV1, LR_CHROMA_420) == DecodeMode::Hardware;
        lr_stop();
    }
    if (device) device->SetPrivateData(hevc444SupportGuid, sizeof(mode), &mode);
    return {{"h264", QJsonObject{{"nv12", h264Nv12}}},
            {"hevc", QJsonObject{{"nv12", hevcNv12}, {"yuv444", mode != DecodeMode::Unsupported}}},
            {"av1", QJsonObject{{"nv12", av1Nv12}}}};
}

HRESULT pushQuickSample(LRCodec *codec, const uint8_t *bytes, int size, int64_t pts, bool idr, int fps)
{
    codec->fps = fps;
    int32_t force = 0;
    return lr_push(codec, bytes, size, pts, idr, &force);
}
