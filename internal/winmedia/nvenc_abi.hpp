//go:build windows && cgo

// Win64 subset of the public NVIDIA Video Codec SDK 11.1 C ABI.
// Unused fields are opaque storage. Preserve the complete preset, including
// fields outside this subset, when deriving both initial and live settings.
#pragma once
#include <stdint.h>
#include <stddef.h>
#include "media.h"
#ifdef __cplusplus
extern "C" {
#endif
int32_t lr_nvenc_push_bgra(LRNVEncoder *enc, const uint8_t *bgra, size_t length, int64_t ts, int key);
int32_t lr_nvenc_open(void *device, int w, int h, int fps, uint32_t rate, uint32_t peak, int level, LRNVEncoder **out);
void *lr_nvenc_device(LRNVEncoder *enc);
void lr_nvenc_close(LRNVEncoder *enc);
int32_t lr_nvenc_push(LRNVEncoder *enc, const uint8_t *nv, size_t length, int64_t ts, int key);
int32_t lr_nvenc_push_surface(LRNVEncoder *enc, void *texture, int64_t ts, int key);
int32_t lr_nvenc_pop(LRNVEncoder *enc, uint8_t *out, int capacity, int *length, int64_t *ts);
int32_t lr_nvenc_header(LRNVEncoder *enc, uint8_t *out, int capacity, int *length);
int32_t lr_nvenc_reconfigure(LRNVEncoder *enc, int fps, uint32_t rate, uint32_t peak);
#ifdef __cplusplus
}
#include <windows.h>

namespace nv11 {
using U = uint32_t;
constexpr U api = 11 | (1u << 24), minimumDriverAPI = 0xb1;
constexpr U ver(U revision, bool extended = false) {
    return api | (revision << 16) | 0x70000000u | (extended ? 0x80000000u : 0);
}
constexpr GUID h264{0x6bc82762,0x4e63,0x4ca4,{0xaa,0x85,0x1e,0x50,0xf3,0x21,0xf6,0xbf}};
constexpr GUID high{0xe7cbc309,0x4f7a,0x4b89,{0xaf,0x2a,0xd5,0x37,0xc9,0x2b,0xe3,0x10}};
constexpr GUID p1{0xfc0a8d3e,0x45f8,0x4cf8,{0x80,0xc7,0x29,0x88,0x71,0x59,0x0e,0xbf}};
constexpr U ultraLowLatency = 3, nv12 = 1, forceIDR = 2, outputSPSPPS = 4;
struct RateControl {
    U version, mode, constQP[3], average, peak, vbvSize, vbvDelay, flags;
    U qpSettings[12];
    uint8_t quality, qualityLSB;
    uint16_t lookaheadDepth;
    U keyScaleAndPadding, qpMap, multiPass, unused[6];
};
constexpr U spatialAQ = 1u << 3, lookahead = 1u << 5, temporalAQ = 1u << 8, zeroReorder = 1u << 9;
struct Vui {
    U overscan[2], videoSignalPresent, videoFormat, fullRange, colourPresent;
    U primaries, transfer, matrix, remaining[19];
};
struct alignas(8) H264Config {
    U flags, level, idrPeriod, codingTools[12], maxRefs, sliceMode, slices;
    Vui vui;
    U other[274];
    void *reserved[64];
};
constexpr U disableSPSPPS = 1u << 7, repeatSPSPPS = 1u << 12;
struct alignas(8) HEVCConfig {
    U level, tier, minCUSize, maxCUSize, flags, idrPeriod, intraRefreshPeriod, intraRefreshCnt;
    U maxNumRefFramesInDPB, ltrNumFrames, vpsId, spsId, ppsId, sliceMode, sliceModeData, maxTemporalLayersMinus1;
    Vui vui;
    U other[276];
    void *reserved[64];
};
constexpr U argb = 0x01000000, hevcDisableSets = 1u << 6, hevcRepeatSets = 1u << 7;
constexpr U hevcChromaShift = 9, hevcChromaMask = 3u << hevcChromaShift, hevcDepthMask = 7u << 11;
struct Config {
    U version;
    GUID profile;
    U gop, intervalP, monochrome, fieldMode, mvPrecision;
    RateControl rc;
    union { H264Config h264; HEVCConfig hevc; } codec;
    U reserved[278];
    void *reservedPtrs[64];
};
struct Preset { U version; Config config; U reserved[255]; void *reservedPtrs[64]; };
struct Init {
    U version;
    GUID codec, preset;
    U width, height, darW, darH, fps, denominator, async, ptd, flags, privateSize;
    void *privateData;
    Config *config;
    U maxWidth, maxHeight, meHints[8], tuning, bufferFormat, reserved[287];
    void *reservedPtrs[64];
};
struct Reconfigure { U version; Init init; U flags; };
struct Open {
    U version, type;
    void *device, *unused;
    U apiVersion, reserved[253];
    void *reservedPtrs[64];
};
struct Bitstream {
    U version, unused[3];
    void *buffer, *unusedPtr;
    U reserved[58];
    void *reservedPtrs[64];
};
struct Register {
    U version, type, width, height, pitch, subresource;
    void *texture, *registered;
    U format, usage;
    void *fences[2];
    U reserved[247];
    void *reservedPtrs[60];
};
struct Map {
    U version, unused;
    void *unusedPtr, *registered, *mapped;
    U format, reserved[251];
    void *reservedPtrs[63];
};
struct Picture {
    U version, width, height, pitch, flags, index;
    uint64_t timestamp, duration;
    void *input, *output, *event;
    U format, pictureStruct, type;
    alignas(8) uint8_t codecAndExtensions[3264];
};
struct Lock {
    U version, flags;
    void *buffer, *sliceOffsets;
    U index, hwStatus, slices, bytes;
    uint64_t timestamp, duration;
    void *data;
    U statsAndReserved[242];
    void *reservedPtrs[64];
};
struct Sequence {
    U version, capacity, spsId, ppsId;
    void *data;
    U *bytes, reserved[250];
    void *reservedPtrs[64];
};
struct CapsParam {
    U version, query, reserved[62];
};
template<class... Args> using Call = int (WINAPI *)(Args...);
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
static_assert(sizeof(void *) == 8);
static_assert(sizeof(RateControl) == 128 && offsetof(RateControl, multiPass) == 100);
static_assert(sizeof(H264Config) == 1792 && offsetof(H264Config, vui) == 72);
static_assert(sizeof(HEVCConfig) == 1792);
static_assert(offsetof(HEVCConfig, level) == 0);
static_assert(offsetof(HEVCConfig, tier) == 4);
static_assert(offsetof(HEVCConfig, minCUSize) == 8);
static_assert(offsetof(HEVCConfig, maxCUSize) == 12);
static_assert(offsetof(HEVCConfig, flags) == 16);
static_assert(offsetof(HEVCConfig, idrPeriod) == 20);
static_assert(offsetof(HEVCConfig, intraRefreshPeriod) == 24);
static_assert(offsetof(HEVCConfig, intraRefreshCnt) == 28);
static_assert(offsetof(HEVCConfig, maxNumRefFramesInDPB) == 32);
static_assert(offsetof(HEVCConfig, ltrNumFrames) == 36);
static_assert(offsetof(HEVCConfig, vpsId) == 40);
static_assert(offsetof(HEVCConfig, spsId) == 44);
static_assert(offsetof(HEVCConfig, ppsId) == 48);
static_assert(offsetof(HEVCConfig, sliceMode) == 52);
static_assert(offsetof(HEVCConfig, sliceModeData) == 56);
static_assert(offsetof(HEVCConfig, maxTemporalLayersMinus1) == 60);
static_assert(offsetof(HEVCConfig, vui) == 64);
static_assert(sizeof(Config) == 3584 && offsetof(Config, codec) == 168);
static_assert(sizeof(Preset) == 5128 && offsetof(Preset, config) == 8);
static_assert(sizeof(Init) == 1808 && offsetof(Init, tuning) == 136);
static_assert(sizeof(Reconfigure) == 1824 && offsetof(Reconfigure, flags) == 1816);
static_assert(sizeof(Open) == 1552 && sizeof(Bitstream) == 776);
static_assert(sizeof(Register) == 1536 && sizeof(Map) == 1544);
static_assert(sizeof(Picture) == 3344 && offsetof(Picture, input) == 40);
static_assert(sizeof(Lock) == 1544 && offsetof(Lock, data) == 56);
static_assert(sizeof(Sequence) == 1544 && sizeof(Functions) == 2552);
static_assert(sizeof(CapsParam) == 256 && offsetof(Functions, codecCount) == 16);
static_assert(offsetof(Functions, codecs) == 40 && offsetof(Functions, caps) == 64);
static_assert(offsetof(Functions, initialize) == 96 && offsetof(Functions, destroy) == 224);
static_assert(offsetof(Functions, open) == 240 && offsetof(Functions, preset) == 320);
#endif
}
#endif
