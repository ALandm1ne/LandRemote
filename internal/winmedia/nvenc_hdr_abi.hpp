#pragma once
// Win64 subset of nvEncodeAPI.h n13.0.19.0. Keep the SDK 11.1 HEVC
// and SDK 12.0 AV1 layouts isolated from the 13.0 bit-depth fields.
// Reuse only unchanged fixed-layout data and the common GUID constants.
#include "gpu_encoder.hpp"
#include "nvenc_av1_abi.hpp"
#include "nvenc_probe.hpp"

namespace nv13 {
using nv12av1::U;
using nv12av1::Open;
using nv12av1::RateControl;
using nv12av1::Bitstream;
using nv12av1::Map;
using nv12av1::Call;
using nv11::Sequence;
using nv11::CapsParam;
constexpr U api = 13, minimumDriverAPI = 0xd0;
constexpr U ver(U revision, bool extended = false) {
    return api | (revision << 16) | 0x70000000u | (extended ? 0x80000000u : 0);
}
constexpr U bitDepth10 = 10;
struct Vui {
    U overscan[2], videoSignalPresent, videoFormat, fullRange, colourPresent;
    U primaries, transfer, matrix, chromaPresent, chromaTop, chromaBottom, rest[16];
};
struct HEVCConfig {
    U level, tier, minCUSize, maxCUSize, flags, idrPeriod, refresh[2], maxRefs, ltrAndIds[4];
    U sliceMode, slices, maxTemporalLayersMinus1;
    Vui vui;
    U ltrTrust, bRefs, l0Refs, l1Refs, temporalFilter, deblock;
    U outputBitDepth, inputBitDepth, temporalLayers, views, reserved[266];
    void *reservedPtrs[64];
};
struct AV1Config {
    U level, tier, minPartSize, maxPartSize, flags, idrPeriod;
    U intraRefreshPeriod, intraRefreshCount, maxRefs, tileColumns, tileRows;
    U *tileWidths, *tileHeights;
    U maxTemporalLayersMinus1, primaries, transfer, matrix, colorRange, chromaPosition, bFramesAsRef;
    void *filmGrain;
    U fwdRefs, bwdRefs, outputBitDepth, inputBitDepth, temporalLayers, reserved[232];
    void *reservedPtrs[62];
};
struct Config {
    U version;
    GUID profile;
    U gop;
    int32_t intervalP;
    U monochrome, fieldMode, mvPrecision;
    RateControl rc;
    union { HEVCConfig hevc; AV1Config av1; } codec;
    U reserved[278];
    void *reservedPtrs[64];
};
struct Preset { U version, unused; Config config; U reserved[256]; void *reservedPtrs[64]; };
struct Init {
    U version;
    GUID codec, preset;
    U width, height, darW, darH, fps, denominator, async, ptd, flags, privateSize;
    void *privateData;
    Config *config;
    U maxWidth, maxHeight, meHints[8], tuning, bufferFormat, layers, stateBufferCount, outputStats, reserved[284];
    void *reservedPtrs[64];
};
struct Reconfigure { U version, unused; Init init; U flags, reserved; };
struct Register {
    U version, type, width, height, pitch, subresource;
    void *texture, *registered;
    U format, usage;
    void *fence;
    U chroma[2], chromaIn[2], reserved[244];
    void *reservedPtrs[61];
};
struct Picture {
    U version, width, height, pitch, flags, index;
    uint64_t timestamp, duration;
    void *input, *output, *event;
    U format, pictureStruct, type;
    alignas(8) uint8_t codec[1552], extensions[1736];
};
struct Lock {
    U version, flags;
    void *buffer, *sliceOffsets;
    U index, hwStatus, slices, bytes;
    uint64_t timestamp, duration;
    void *data;
    U statsAndReserved[236];
    void *reservedPtrs[63];
    U internal[8];
};
struct Functions {
    U version, reserved;
    void *legacyOpen;
    Call<void *, U *> codecCount;
    Call<void *, GUID, U *> profileCount;
    Call<void *, GUID, GUID *, U, U *> profiles;
    Call<void *, GUID *, U, U *> codecs;
    Call<void *, GUID, U *> formatCount;
    Call<void *, GUID, U *, U, U *> formats;
    Call<void *, GUID, CapsParam *, int *> caps;
    void *presetEnumeration[3];
    Call<void *, Init *> initialize;
    void *inputBuffers[2];
    Call<void *, Bitstream *> createBitstream;
    Call<void *, void *> destroyBitstream;
    Call<void *, Picture *> encode;
    Call<void *, Lock *> lock;
    Call<void *, void *> unlock;
    void *inputAndStats[3];
    Call<void *, Sequence *> sequence;
    void *events[2];
    Call<void *, Map *> map;
    Call<void *, void *> unmap;
    Call<void *> destroy;
    void *invalidate;
    Call<Open *, void **> open;
    Call<void *, Register *> registerResource;
    Call<void *, void *> unregisterResource;
    Call<void *, Reconfigure *> reconfigure;
    void *other[6];
    Call<void *, GUID, GUID, U, Preset *> preset;
    void *sequenceEx, *reservedPtrs[277];
};
#ifdef _WIN64
static_assert(sizeof(Vui) == 112 && offsetof(Vui, chromaPresent) == 36);
static_assert(sizeof(HEVCConfig) == 1792 && offsetof(HEVCConfig, flags) == 16);
static_assert(offsetof(HEVCConfig, vui) == 64 && offsetof(HEVCConfig, outputBitDepth) == 200);
static_assert(offsetof(HEVCConfig, inputBitDepth) == 204 && offsetof(HEVCConfig, temporalLayers) == 208);
static_assert(sizeof(AV1Config) == 1552 && offsetof(AV1Config, flags) == 16);
static_assert(offsetof(AV1Config, primaries) == 68 && offsetof(AV1Config, outputBitDepth) == 112);
static_assert(offsetof(AV1Config, inputBitDepth) == 116 && offsetof(AV1Config, temporalLayers) == 120);
static_assert(sizeof(Config) == 3584 && offsetof(Config, rc) == 40 && offsetof(Config, codec) == 168);
static_assert(sizeof(Preset) == 5128 && offsetof(Preset, config) == 8);
static_assert(sizeof(Init) == 1808 && offsetof(Init, config) == 88 && offsetof(Init, tuning) == 136);
static_assert(sizeof(Reconfigure) == 1824 && offsetof(Reconfigure, flags) == 1816);
static_assert(sizeof(Register) == 1536 && offsetof(Register, format) == 40);
static_assert(sizeof(Picture) == 3368 && offsetof(Picture, input) == 40 && offsetof(Picture, codec) == 80);
static_assert(sizeof(Lock) == 1544 && offsetof(Lock, data) == 56);
static_assert(sizeof(Functions) == 2552 && offsetof(Functions, initialize) == 96);
static_assert(offsetof(Functions, caps) == 64 && offsetof(Functions, sequence) == 184);
static_assert(offsetof(Functions, open) == 240 && offsetof(Functions, preset) == 320);
#endif

void configureAV1(Config &config);
HRESULT open(ID3D11Device *device, const LRVideoSpecV1 &spec, const LRRateSpecV1 &rate, LRGPUEncoder **out);
} // namespace nv13
