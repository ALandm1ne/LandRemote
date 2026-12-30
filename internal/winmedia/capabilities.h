#pragma once
#include <stdint.h>
#ifdef __cplusplus
extern "C" {
#endif

// The codec arrays are indexed H.264, HEVC, AV1. Each bit describes a
// complete format in one direction, never a combination of separate flags.
enum { LR_CAP_420_8 = 1, LR_CAP_420_10 = 2, LR_CAP_444_8 = 4 };
enum { LR_MAX_ADAPTERS = 16, LR_MAX_OUTPUTS = 32 };
typedef struct {
    uint32_t adapterIndex, width, height, bitsPerColor;
    float minLuminance, maxLuminance, maxFullFrameLuminance, sdrWhiteNits;
    uint8_t primary, hdrCapable, hdrCapabilityKnown, hdrActive, whiteKnown, targetUnambiguous, wideColor;
    char colorSpace[32];
} LROutputCaps;
typedef struct {
    char description[512];
    uint32_t vendorID;
    uint64_t luid;
    uint32_t nvenc[3], dxva[3], mfEncode[3], mfDecode[3];
    int32_t videoStatus, nvencStatus, mfStatus;
} LRAdapterCaps;
typedef struct {
    LRAdapterCaps adapters[LR_MAX_ADAPTERS];
    LROutputCaps outputs[LR_MAX_OUTPUTS];
    uint32_t adapterCount, outputCount;
    uint32_t mfEncode[3], mfDecode[3];
    uint8_t mfDecodeRegistered[3];
    int32_t dxgiStatus, mfStatus;
} LRHardwareCaps;

// Results of opening the actual DXVA-backed MFT on a video device.
// NULL selects the default hardware adapter. No samples are submitted.
struct ID3D11Device;
typedef struct { int32_t nv12, ayuv, p010; } LRDecoderCaps;
int32_t lr_probe_decoder_caps(struct ID3D11Device *device, LRDecoderCaps *out);
int32_t lr_probe_hardware(LRHardwareCaps *out);

#ifdef __cplusplus
}
#endif
