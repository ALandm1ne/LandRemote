// Win64 AV1 subset of NVIDIA Video Codec SDK 12.0 (nvEncodeAPI.h, n12.0.16.1).
// All unused preset and reconfiguration fields retain their original storage.
#pragma once
#include "common.hpp"
#include <stddef.h>

namespace nv12av1 {
using U = uint32_t;
constexpr U api = 12, minimumDriverAPI = 0xc0;
constexpr U ver(U revision, bool extended = false) {
    return api | (revision << 16) | 0x70000000u | (extended ? 0x80000000u : 0);
}
constexpr GUID av1{0x0a352289,0x0aa7,0x4759,{0x86,0x2d,0x5d,0x15,0xcd,0x16,0xd2,0x54}};
constexpr GUID mainProfile{0x5f2a39f5,0xf14e,0x4f95,{0x9a,0x9e,0xb7,0x6d,0x56,0x8f,0xcf,0x97}};
constexpr GUID p1{0xfc0a8d3e,0x45f8,0x4cf8,{0x80,0xc7,0x29,0x88,0x71,0x59,0x0e,0xbf}};
constexpr U ultraLowLatency = 3, vbr = 1, nv12 = 1, forceIDR = 2, outputSPSPPS = 4;
constexpr U av1AutoLevel = 24; // NV_ENC_LEVEL_AV1_AUTOSELECT. Index 0 means level 2.0.
constexpr U spatialAQ = 1u << 3, lookahead = 1u << 5, temporalAQ = 1u << 8, zeroReorder = 1u << 9;
constexpr U repeatSeqHdr = 1u << 5, chroma420 = 1u << 7;
struct RateControl {
    U version, mode, constQP[3], average, peak, vbvSize, vbvDelay, flags;
    U qpSettings[12];
    uint8_t quality, qualityLSB;
    uint16_t lookaheadDepth;
    U keyScaleAndOffsets, qpMap, multiPass, other[6];
};
struct AV1Config {
    U level, tier, minPartSize, maxPartSize, flags, idrPeriod;
    U intraRefreshPeriod, intraRefreshCount, maxRefs, tileColumns, tileRows;
    U *tileWidths, *tileHeights;
    U maxTemporalLayersMinus1, primaries, transfer, matrix, colorRange, chromaPosition, bFramesAsRef;
    void *filmGrain;
    U fwdRefs, bwdRefs, reserved[235];
    void *reservedPtrs[62];
};
struct Config {
    U version;
    GUID profile;
    U gop;
    int32_t intervalP;
    U monochrome, fieldMode, mvPrecision;
    RateControl rc;
    union { AV1Config av1; uint8_t storage[1792]; } codec;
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
    void *fence;
    U reserved[247];
    void *reservedPtrs[61];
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
    alignas(8) uint8_t codec[1552], extensions[1728];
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
template<class... Args> using Call = int (WINAPI *)(Args...);
struct Functions {
    U version, reserved;
    void *legacyOpen;
    Call<void *, U *> codecCount;
    void *profileEnumeration[2];
    Call<void *, GUID *, U, U *> codecs;
    void *formatsCapsPresets[6];
    Call<void *, Init *> initialize;
    void *inputBuffers[2];
    Call<void *, Bitstream *> createBitstream;
    Call<void *, void *> destroyBitstream;
    Call<void *, Picture *> encode;
    Call<void *, Lock *> lock;
    Call<void *, void *> unlock;
    void *inputStatsSequenceEvents[6];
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
static_assert(sizeof(RateControl) == 128 && offsetof(RateControl, average) == 20);
static_assert(offsetof(RateControl, flags) == 36 && offsetof(RateControl, lookaheadDepth) == 90);
static_assert(offsetof(RateControl, multiPass) == 100);
static_assert(sizeof(AV1Config) == 1552 && offsetof(AV1Config, tier) == 4);
static_assert(offsetof(AV1Config, flags) == 16 && offsetof(AV1Config, idrPeriod) == 20);
static_assert(offsetof(AV1Config, tileWidths) == 48 && offsetof(AV1Config, primaries) == 68);
static_assert(offsetof(AV1Config, transfer) == 72 && offsetof(AV1Config, matrix) == 76);
static_assert(offsetof(AV1Config, colorRange) == 80 && offsetof(AV1Config, filmGrain) == 96);
static_assert(sizeof(Config) == 3584 && offsetof(Config, profile) == 4);
static_assert(offsetof(Config, gop) == 20 && offsetof(Config, intervalP) == 24);
static_assert(offsetof(Config, rc) == 40 && offsetof(Config, codec) == 168);
static_assert(sizeof(Preset) == 5128 && offsetof(Preset, config) == 8);
static_assert(sizeof(Init) == 1808 && offsetof(Init, width) == 36);
static_assert(offsetof(Init, fps) == 52 && offsetof(Init, ptd) == 64);
static_assert(offsetof(Init, config) == 88 && offsetof(Init, tuning) == 136);
static_assert(sizeof(Reconfigure) == 1824 && offsetof(Reconfigure, init) == 8);
static_assert(offsetof(Reconfigure, flags) == 1816);
static_assert(sizeof(Open) == 1552 && offsetof(Open, device) == 8 && offsetof(Open, apiVersion) == 24);
static_assert(sizeof(Bitstream) == 776 && offsetof(Bitstream, buffer) == 16);
static_assert(sizeof(Register) == 1536 && offsetof(Register, texture) == 24);
static_assert(offsetof(Register, registered) == 32 && offsetof(Register, format) == 40);
static_assert(sizeof(Map) == 1544 && offsetof(Map, registered) == 16);
static_assert(offsetof(Map, mapped) == 24 && offsetof(Map, format) == 32);
static_assert(sizeof(Picture) == 3360 && offsetof(Picture, flags) == 16);
static_assert(offsetof(Picture, timestamp) == 24 && offsetof(Picture, input) == 40);
static_assert(offsetof(Picture, output) == 48 && offsetof(Picture, format) == 64);
static_assert(offsetof(Picture, pictureStruct) == 68 && offsetof(Picture, codec) == 80);
static_assert(sizeof(Lock) == 1544 && offsetof(Lock, buffer) == 8);
static_assert(offsetof(Lock, bytes) == 36 && offsetof(Lock, timestamp) == 40 && offsetof(Lock, data) == 56);
static_assert(sizeof(Functions) == 2552 && offsetof(Functions, initialize) == 96);
static_assert(offsetof(Functions, codecCount) == 16 && offsetof(Functions, codecs) == 40);
static_assert(offsetof(Functions, createBitstream) == 120 && offsetof(Functions, destroyBitstream) == 128);
static_assert(offsetof(Functions, encode) == 136 && offsetof(Functions, lock) == 144);
static_assert(offsetof(Functions, unlock) == 152 && offsetof(Functions, map) == 208);
static_assert(offsetof(Functions, unmap) == 216 && offsetof(Functions, destroy) == 224);
static_assert(offsetof(Functions, open) == 240 && offsetof(Functions, registerResource) == 248);
static_assert(offsetof(Functions, unregisterResource) == 256 && offsetof(Functions, reconfigure) == 264);
static_assert(offsetof(Functions, preset) == 320);
#endif

// The dispatch handle owns the D3D11 device, CPU upload texture and packet.
struct Output {
    uint8_t *&packet;
    size_t &capacity, &bytes;
    int64_t &timestamp;
};
class Encoder {
public:
    ~Encoder();
    HRESULT open(ID3D11Device *dev, U width, U height, U fps, U rate, U peak);
    HRESULT push(ID3D11Texture2D *tex, int64_t ts, bool key, Output out);
    HRESULT reconfigure(U fps, U rate, U peak);
    U width() const { return init.width; }
    U height() const { return init.height; }

private:
    HRESULT registerTexture(ID3D11Texture2D *tex);
    HRESULT copyPacket(Output out);
    ID3D11Device *device = nullptr;
    Ptr<ID3D11Texture2D> cached;
    HMODULE dll = nullptr;
    Functions fn{};
    void *session = nullptr, *bitstream = nullptr, *registered = nullptr;
    Init init{};
    Config config{};
};
} // namespace nv12av1
