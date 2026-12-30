// Build the product MFT implementation once. Its public surface entry point
// retains its original device creation flag contract for existing callers.
#include "remote_video_decoder.h"
#include <QJsonObject>
#include "mf_windows.cpp"

using landremote::decoder::Nv12Presenter;
using landremote::decoder::decodedSurfaceFormat;

namespace {
// Local to the exact Quick device probed on the pipe thread. Never expose
// this metadata in Hello or carry it over to a replacement D3D11 device.
constexpr GUID hevc444SupportGuid{0xcbf29d55,0x3659,0x4864,{0x86,0x2e,0xd1,0xca,0x86,0x87,0xfd,0x21}};
enum class DecodeMode { Unsupported, Hardware, Software };
}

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

// Qt owns the swap-chain device. Without the optional VIDEO_SUPPORT flag,
// require the requested hardware profile and output format in enableDXVA.
HRESULT openQuickSurfaceDecoderEx(ID3D11Device *device, int codec, int chroma, LRCodec **out, char *name, int capacity)
{
    if (!device || !out || *out || !name || capacity < 1) return E_INVALIDARG;
    if (device->GetCreationFlags() & D3D11_CREATE_DEVICE_SINGLETHREADED) return DXGI_ERROR_UNSUPPORTED;
    Ptr<IDXGIDevice> dxgi;
    Ptr<IDXGIAdapter> adapter;
    Ptr<IDXGIAdapter1> adapter1;
    DXGI_ADAPTER_DESC1 info{};
    CHECK(device->QueryInterface(__uuidof(IDXGIDevice),dxgi.out()));
    CHECK(dxgi->GetAdapter(adapter.put()));
    CHECK(adapter->QueryInterface(__uuidof(IDXGIAdapter1),adapter1.out()));
    CHECK(adapter1->GetDesc1(&info));
    if (info.Flags & DXGI_ADAPTER_FLAG_SOFTWARE) return DXGI_ERROR_UNSUPPORTED;
    int32_t fallback;
    uint32_t limit;
    CHECK(openCodec(0,0,0,LR_FPS,0,0,0,1,out,name,capacity,&fallback,&limit,device,true,codec,chroma));
    // DXVA profile support alone does not guarantee that the VP accepts
    // AYUV. Make the same selection for Hello, configure and recovery.
    if (chroma == LR_CHROMA_444 && lr_codec_is_hardware(*out) &&
        FAILED(Nv12Presenter(device).checkConversion(DXGI_FORMAT_AYUV))) {
        lr_free_codec(*out);
        *out = nullptr;
        CHECK(device->GetDeviceRemovedReason());
        return lr_open_software_hevc444_decoder(device, out, name, capacity);
    }
    return S_OK;
}

HRESULT openQuickSurfaceDecoder(ID3D11Device *device, LRCodec **out, char *name, int capacity)
{
    return openQuickSurfaceDecoderEx(device, LR_VIDEO_CODEC_H264, LR_CHROMA_420, out, name, capacity);
}

// Called before Hello on a dedicated thread. Check the selected decoder's
// actual presentation format, including RGBA uploads on software decode.
QJsonObject probeQuickDecodeCaps(ID3D11Device *device)
{
    bool hevcNv12 = false, av1Nv12 = false;
    DecodeMode mode = DecodeMode::Unsupported;
    if (device && SUCCEEDED(lr_start())) {
        auto probe = [device](int codec, int chroma) {
            LRCodec *raw = nullptr;
            char name[600]{};
            const HRESULT hr = openQuickSurfaceDecoderEx(device, codec, chroma, &raw, name, sizeof(name));
            std::unique_ptr<LRCodec, decltype(&lr_free_codec)> owner(raw, lr_free_codec);
            if (FAILED(hr) || !owner) return DecodeMode::Unsupported;
            const bool hardware = lr_codec_is_hardware(raw);
            // Hardware AYUV was checked while selecting the decoder.
            if (chroma == LR_CHROMA_444 && hardware) return DecodeMode::Hardware;
            if (FAILED(Nv12Presenter(device).checkConversion(decodedSurfaceFormat(chroma, hardware))))
                return DecodeMode::Unsupported;
            return hardware ? DecodeMode::Hardware : DecodeMode::Software;
        };
        hevcNv12 = probe(LR_VIDEO_CODEC_HEVC, LR_CHROMA_420) == DecodeMode::Hardware;
        mode = probe(LR_VIDEO_CODEC_HEVC, LR_CHROMA_444);
        av1Nv12 = probe(LR_VIDEO_CODEC_AV1, LR_CHROMA_420) == DecodeMode::Hardware;
        lr_stop();
    }
    if (device) device->SetPrivateData(hevc444SupportGuid, sizeof(mode), &mode);
    const bool ayuv = mode != DecodeMode::Unsupported;
    return {{"h264", QJsonObject{{"nv12", true}}},
            {"hevc", QJsonObject{{"nv12", hevcNv12}, {"yuv444", ayuv}}},
            {"av1", QJsonObject{{"nv12", av1Nv12}}}};
}

// The shared MFT input path derives sample duration from the codec's nominal rate.
HRESULT pushQuickSample(LRCodec *codec, const uint8_t *bytes, int size, int64_t pts, bool idr, int fps)
{
    codec->fps = fps;
    int32_t force = 0;
    return lr_push(codec, bytes, size, pts, idr, &force);
}
