#pragma once
#include "media.h"
#include <d3d11.h>

namespace landremote::decoder {

enum class DecodePath : uint8_t {
    Unsupported, HardwareVP, SoftwareScalarVP, SoftwareAvx2VP, SoftwarePackedPS, HardwareP010
};
enum class SurfaceEncoding : uint8_t { Nv12, DxvaAyuv, Rgba8, PackedVuya8, P010 };

struct DecodeCapabilities {
    bool h264Nv12 = false, hevcNv12 = false, av1Nv12 = false;
    bool hevc444Dxva = false, hevc444Software = false;
    bool rgbaVP = false, ayuvVP = false, packedPS = false, avx2 = false;
    uint64_t deviceGeneration = 0;
};

struct DecodeOptions {
    bool avx2 = false, packedPS = false, coalesce = false;
    int workerThreads = 0;
};

DecodeOptions decodeOptions();
DecodePath selectQuickDecodePath(const DecodeCapabilities &, int codec, int chroma, int depth,
                                 bool hardware, const DecodeOptions &);
uint64_t quickDeviceGeneration(ID3D11Device *);
bool packedDisabled(ID3D11Device *);
void disablePacked(ID3D11Device *);

} // namespace landremote::decoder
