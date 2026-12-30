//go:build windows && cgo

#include "nvenc_hdr_abi.hpp"
#include <memory>

namespace nv13 {
using nvprobe::status;

static void configureHEVC(Config &config) {
    config.profile = nvprobe::hevcMain10;
    auto &c = config.codec.hevc;
    c.level = 153; // general_level_idc 5.1
    c.tier = 0;
    c.flags = (1u << 7) | (1u << 9); // repeatSPSPPS, chromaFormatIDC 1
    c.idrPeriod = config.gop;
    c.maxRefs = 1;
    c.sliceMode = 3;
    c.slices = 1;
    c.maxTemporalLayersMinus1 = 0;
    c.temporalLayers = 1;
    c.outputBitDepth = c.inputBitDepth = bitDepth10;
    auto &v = c.vui;
    v.videoSignalPresent = v.colourPresent = v.chromaPresent = 1;
    v.videoFormat = 5; // unspecified
    v.primaries = v.matrix = 9;
    v.transfer = 16;
    v.fullRange = v.chromaTop = v.chromaBottom = 0;
}

static void setRate(RateControl &rc, const LRRateSpecV1 &rate) {
    rc.average = rate.target_bps;
    rc.peak = rate.peak_bps;
    rc.vbvSize = rate.vbv_bits;
    rc.vbvDelay = rate.initial_delay_bits;
}

struct Encoder final : LRGPUEncoder {
    using LRGPUEncoder::LRGPUEncoder;
    HMODULE dll = nullptr;
    Functions fn{};
    void *session = nullptr, *bitstream = nullptr;
    Init init{};
    Config config{};
    struct Slot {
        Ptr<ID3D11Texture2D> texture;
        void *registered = nullptr;
    } slots[3];
    U nextSlot = 0;
    // Synchronous output keeps the compressed bitstream locked only until
    // pop or teardown. A short pop buffer does not consume the pending AU.
    Lock pending{};

    ~Encoder() override {
        if (pending.data) fn.unlock(session, bitstream);
        for (auto &s : slots)
            if (s.registered) fn.unregisterResource(session, s.registered);
        if (bitstream) fn.destroyBitstream(session, bitstream);
        if (session) fn.destroy(session);
        if (dll) FreeLibrary(dll);
    }

    HRESULT initialize(const LRRateSpecV1 &rate) {
        dll = LoadLibraryExW(L"nvEncodeAPI64.dll", nullptr, LOAD_LIBRARY_SEARCH_SYSTEM32);
        if (!dll) return DXGI_ERROR_UNSUPPORTED;
        auto maximum = reinterpret_cast<Call<U *>>(GetProcAddress(dll, "NvEncodeAPIGetMaxSupportedVersion"));
        auto create = reinterpret_cast<Call<Functions *>>(GetProcAddress(dll, "NvEncodeAPICreateInstance"));
        U supported = 0;
        if (!maximum || !create || maximum(&supported) || supported < minimumDriverAPI)
            return DXGI_ERROR_UNSUPPORTED;
        fn.version = ver(2);
        CHECK(status(create(&fn)));
        if (!fn.open || !fn.destroy || !fn.codecCount || !fn.codecs || !fn.profileCount ||
            !fn.profiles || !fn.formatCount || !fn.formats || !fn.caps || !fn.preset ||
            !fn.initialize || !fn.reconfigure || !fn.registerResource || !fn.unregisterResource ||
            !fn.map || !fn.unmap || !fn.createBitstream || !fn.destroyBitstream ||
            !fn.encode || !fn.lock || !fn.unlock || !fn.sequence) return E_NOINTERFACE;

        Open params{};
        params.version = ver(1);
        params.device = device.p;
        params.apiVersion = api;
        CHECK(status(fn.open(&params, &session)));
        if (!session) return E_UNEXPECTED;
        const bool hevc = spec.codec == LR_VIDEO_CODEC_HEVC;
        init.codec = hevc ? nvprobe::hevc : nvprobe::av1;
        nvprobe::List<GUID> codecs, profiles;
        nvprobe::List<U> inputs;
        CHECK(codecs.read(fn.codecCount, fn.codecs, session));
        if (!codecs.has(init.codec)) return DXGI_ERROR_UNSUPPORTED;
        CHECK(profiles.read(fn.profileCount, fn.profiles, session, init.codec));
        CHECK(inputs.read(fn.formatCount, fn.formats, session, init.codec));
        CapsParam caps{ver(1), nvprobe::support10Bit, {}};
        int ten = 0;
        CHECK(status(fn.caps(session, init.codec, &caps, &ten)));
        if (!ten || !inputs.has(nvprobe::p010) || !profiles.has(hevc ? nvprobe::hevcMain10 : nvprobe::av1Main))
            return DXGI_ERROR_UNSUPPORTED;

        Preset preset{};
        preset.version = ver(5, true);
        preset.config.version = ver(9, true);
        init.version = ver(7, true);
        init.preset = nv12av1::p1;
        init.tuning = nv12av1::ultraLowLatency;
        CHECK(status(fn.preset(session, init.codec, init.preset, init.tuning, &preset)));
        config = preset.config;
        config.gop = UINT32_MAX;
        config.intervalP = 1;
        config.monochrome = 0;
        if (hevc) configureHEVC(config);
        else configureAV1(config);
        auto &rc = config.rc;
        rc.version = ver(1);
        rc.mode = nv12av1::vbr;
        rc.flags = (rc.flags & ~(nv12av1::lookahead | nv12av1::temporalAQ | nv12av1::spatialAQ)) |
                   nv12av1::zeroReorder;
        rc.multiPass = rc.lookaheadDepth = 0;
        setRate(rc, rate);
        init.width = init.darW = spec.width;
        init.height = init.darH = spec.height;
        init.fps = spec.fps;
        init.denominator = init.ptd = 1;
        init.config = &config;
        CHECK(status(fn.initialize(session, &init)));
        Bitstream b{};
        b.version = ver(1);
        CHECK(status(fn.createBitstream(session, &b)));
        bitstream = b.buffer;
        return bitstream ? S_OK : E_UNEXPECTED;
    }

    HRESULT registration(ID3D11Texture2D *tex, void **resource) {
        for (auto &s : slots) {
            if (s.texture.p == tex) {
                *resource = s.registered;
                return S_OK;
            }
        }
        // LockBitstream completes before unmap, so all three registration
        // slots are idle on entry. Retain them across rotating capture frames.
        auto &s = slots[nextSlot];
        if (s.registered) {
            CHECK(status(fn.unregisterResource(session, s.registered)));
            s.registered = nullptr;
            s.texture.reset();
        }
        Register reg{};
        reg.version = ver(5);
        reg.texture = tex;
        reg.width = spec.width;
        reg.height = spec.height;
        reg.format = nvprobe::p010;
        CHECK(status(fn.registerResource(session, &reg)));
        if (!reg.registered) return E_UNEXPECTED;
        *resource = s.registered = reg.registered;
        tex->AddRef();
        s.texture.p = tex;
        nextSlot = (nextSlot + 1) % ARRAYSIZE(slots);
        return S_OK;
    }

    bool credit() override { return !pending.data; }
    HRESULT push(ID3D11Texture2D *tex, int64_t ts, bool key) override {
        if (!credit()) return S_FALSE;
        Map map{};
        map.version = ver(4);
        CHECK(registration(tex, &map.registered));
        CHECK(status(fn.map(session, &map)));
        if (!map.mapped) return E_UNEXPECTED;
        Picture pic{};
        pic.version = ver(7, true);
        pic.width = spec.width;
        pic.height = spec.height;
        pic.pitch = spec.width * 2;
        pic.flags = key ? nv12av1::forceIDR | nv12av1::outputSPSPPS : 0;
        pic.timestamp = ts;
        pic.duration = 10000000 / spec.fps;
        pic.input = map.mapped;
        pic.output = bitstream;
        pic.format = map.format;
        pic.pictureStruct = 1;
        HRESULT hr = map.format == nvprobe::p010 ? status(fn.encode(session, &pic)) : LR_E_COLOR_INVALID;
        if (hr == S_OK) {
            Lock lock{};
            lock.version = ver(2, true);
            lock.buffer = bitstream;
            hr = status(fn.lock(session, &lock));
            if (hr == S_OK) {
                if (lock.data && lock.bytes && lock.bytes <= maxAU) pending = lock;
                else {
                    fn.unlock(session, bitstream);
                    hr = lock.bytes > maxAU ? HRESULT_FROM_WIN32(ERROR_FILE_TOO_LARGE) : E_UNEXPECTED;
                }
            }
        }
        CHECK(status(fn.unmap(session, map.mapped)));
        return hr;
    }

    HRESULT pop(uint8_t *dst, U cap, U *n, int64_t *ts) override {
        if (!pending.data) return S_FALSE;
        *n = pending.bytes;
        if (*n > cap) return MF_E_BUFFERTOOSMALL;
        memcpy(dst, pending.data, *n);
        *ts = pending.timestamp;
        pending = {};
        return status(fn.unlock(session, bitstream));
    }

    HRESULT header(uint8_t *dst, U cap, U *n) override {
        if (spec.codec == LR_VIDEO_CODEC_AV1) return S_OK; // in-band OBUs
        Sequence seq{};
        seq.version = ver(1);
        seq.data = dst;
        seq.capacity = cap;
        seq.bytes = n;
        return status(fn.sequence(session, &seq));
    }

    HRESULT reconfigure(const LRRateSpecV1 &rate) override {
        Config next = config;
        setRate(next.rc, rate);
        Reconfigure change{};
        change.version = ver(2, true);
        change.init = init;
        change.init.config = &next;
        change.init.fps = rate.fps;
        // Some SDK 13 drivers accept the fixed 5.1 level at initialization
        // but reject it during AV1 reconfigure. Reopen in that case. Using
        // AUTO here can silently change seq_level_idx on the next keyframe.
        const int code = fn.reconfigure(session, &change);
        if (spec.codec == LR_VIDEO_CODEC_AV1 && code == 8) return E_NOTIMPL; // INVALID_PARAM
        CHECK(status(code));
        config = next;
        spec.fps = init.fps = rate.fps;
        return S_OK;
    }
};

HRESULT open(ID3D11Device *device, const LRVideoSpecV1 &spec, const LRRateSpecV1 &rate, LRGPUEncoder **out) {
    std::unique_ptr<Encoder> e(new(std::nothrow) Encoder(device, spec));
    if (!e) return E_OUTOFMEMORY;
    CHECK(e->initialize(rate));
    *out = e.release();
    return S_OK;
}
} // namespace nv13
