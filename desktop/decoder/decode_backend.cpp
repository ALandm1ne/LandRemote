#include "decode_backend.h"
#include <atomic>
#include <mutex>

namespace landremote::decoder {
namespace {
// Lifetime and failures are scoped to the actual Quick device, including when
// two windows use the same adapter. No process-global failure by vendor ID.
constexpr GUID generationKey{0xe601924b,0x9053,0x40a3,{0x9b,0x2a,0x65,0x8a,0x27,0x54,0x5c,0x1f}};
constexpr GUID packedFailedKey{0x209ac1e0,0x9404,0x4e03,{0xb4,0x13,0x48,0xed,0x97,0x42,0xd5,0x81}};

bool enabled(const wchar_t *name)
{
    wchar_t value[2]{};
    return GetEnvironmentVariableW(name, value, 2) != 1 || value[0] != L'0';
}
}

DecodeOptions decodeOptions()
{
    DecodeOptions options;
#if LANDREMOTE_ENABLE_DECODE_GUARD
    options.avx2 = LANDREMOTE_ENABLE_AYUV_AVX2 && enabled(L"LANDREMOTE_ENABLE_AYUV_AVX2");
    options.packedPS = LANDREMOTE_ENABLE_PACKED_AYUV_PS && enabled(L"LANDREMOTE_ENABLE_PACKED_AYUV_PS");
    options.coalesce = LANDREMOTE_ENABLE_DECODE_COALESCE && enabled(L"LANDREMOTE_ENABLE_DECODE_COALESCE");
    wchar_t count[2]{};
    if (GetEnvironmentVariableW(L"LANDREMOTE_HEVC444_THREADS", count, 2) == 1) {
        switch (count[0]) {
        case L'1': case L'2': case L'4': case L'6': case L'8':
            options.workerThreads = count[0] - L'0';
        }
    }
#endif
    return options;
}

DecodePath selectQuickDecodePath(const DecodeCapabilities &caps, int codec, int chroma, int depth,
                                 bool hardware, const DecodeOptions &options)
{
    if (depth != 8) return DecodePath::Unsupported;
    if (chroma == LR_CHROMA_420) {
        const bool nv12 = (codec == LR_VIDEO_CODEC_H264 && caps.h264Nv12) ||
                          (codec == LR_VIDEO_CODEC_HEVC && caps.hevcNv12) ||
                          (codec == LR_VIDEO_CODEC_AV1 && caps.av1Nv12);
        return hardware && nv12 ? DecodePath::HardwareVP : DecodePath::Unsupported;
    }
    if (codec != LR_VIDEO_CODEC_HEVC || chroma != LR_CHROMA_444) return DecodePath::Unsupported;
    if (hardware)
        return caps.hevc444Dxva && caps.ayuvVP ? DecodePath::HardwareVP : DecodePath::Unsupported;
    if (!caps.hevc444Software) return DecodePath::Unsupported;
    if (options.packedPS && caps.packedPS) return DecodePath::SoftwarePackedPS;
    if (!caps.rgbaVP) return DecodePath::Unsupported;
    return options.avx2 && caps.avx2 ? DecodePath::SoftwareAvx2VP : DecodePath::SoftwareScalarVP;
}

uint64_t quickDeviceGeneration(ID3D11Device *device)
{
    if (!device) return 0;
    static std::mutex mutex;
    static uint64_t next = 0;
    std::lock_guard lock(mutex);
    uint64_t id = 0;
    UINT size = sizeof(id);
    if (SUCCEEDED(device->GetPrivateData(generationKey, &size, &id)) && size == sizeof(id)) return id;
    if (next == UINT64_MAX) return 0;
    id = ++next;
    return SUCCEEDED(device->SetPrivateData(generationKey, sizeof(id), &id)) ? id : 0;
}

bool packedDisabled(ID3D11Device *device)
{
    BOOL failed = FALSE;
    UINT size = sizeof(failed);
    return !device || (SUCCEEDED(device->GetPrivateData(packedFailedKey, &size, &failed)) && failed);
}

void disablePacked(ID3D11Device *device)
{
    const BOOL failed = TRUE;
    if (device) device->SetPrivateData(packedFailedKey, sizeof(failed), &failed);
}

} // namespace landremote::decoder
