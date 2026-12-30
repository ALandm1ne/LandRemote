//go:build windows && cgo

#include "common.hpp"
#include "nvenc_probe.hpp"
#include "nvenc_av1_abi.hpp"
#include "gpu_encoder.hpp"
#include "nvenc_hdr_abi.hpp"
#include <dxgi.h>
#include <mferror.h>
#include <algorithm>
#include <memory>
#include <cstdlib>

namespace nv = nv11;
static HRESULT nvStatus(int status) {
    return status ? MAKE_HRESULT(SEVERITY_ERROR, FACILITY_ITF, 0x500 + status) : S_OK;
}

static HRESULT chooseDevice(ID3D11Device *shared, Ptr<ID3D11Device> &device, UINT flags) {
    if (shared) {
        Ptr<IDXGIDevice> dxgi;
        Ptr<IDXGIAdapter> adapter;
        DXGI_ADAPTER_DESC desc{};
        CHECK(shared->QueryInterface(IID_PPV_ARGS(dxgi.put())));
        CHECK(dxgi->GetAdapter(adapter.put()));
        CHECK(adapter->GetDesc(&desc));
        if (desc.VendorId != 0x10de) return DXGI_ERROR_UNSUPPORTED;
        shared->AddRef();
        device.p = shared;
        return S_OK;
    }
    Ptr<IDXGIFactory1> factory;
    CHECK(CreateDXGIFactory1(IID_PPV_ARGS(factory.put())));
    for (UINT i = 0;; ++i) {
        Ptr<IDXGIAdapter1> adapter;
        HRESULT hr = factory->EnumAdapters1(i, adapter.put());
        if (hr == DXGI_ERROR_NOT_FOUND) return DXGI_ERROR_UNSUPPORTED;
        CHECK(hr);
        DXGI_ADAPTER_DESC1 desc{};
        CHECK(adapter->GetDesc1(&desc));
        if (desc.VendorId == 0x10de)
            return D3D11CreateDevice(adapter.p, D3D_DRIVER_TYPE_UNKNOWN, nullptr, flags, nullptr, 0,
                                     D3D11_SDK_VERSION, device.put(), nullptr, nullptr);
    }
}

static void setRate(nv::RateControl &rc, UINT fps, UINT rate, UINT peak) {
    rc.average = rate;
    rc.peak = peak;
    rc.vbvSize = std::max(1u, rate / fps) * (rate >= 120000000 ? 1 : 5);
    rc.vbvDelay = rc.vbvSize;
}

struct LRNVEncoder {
    HMODULE dll = nullptr;
    nv::Functions fn{};
    void *session = nullptr, *bitstream = nullptr, *registered = nullptr;
    Ptr<ID3D11Device> device;
    Ptr<ID3D11DeviceContext> ctx;
    Ptr<ID3D11Texture2D> cached, upload;
    std::unique_ptr<nv12av1::Encoder> av1;
    nv::Init init{};
    nv::Config config{};
    uint8_t *packet = nullptr;
    size_t capacity = 0, bytes = 0;
    int64_t timestamp = 0;
    bool bgra = false;
    DXGI_FORMAT format() const { return bgra ? DXGI_FORMAT_B8G8R8A8_UNORM : DXGI_FORMAT_NV12; }

    ~LRNVEncoder() {
        if (registered) fn.unregisterResource(session, registered);
        if (bitstream) fn.destroyBitstream(session, bitstream);
        if (session) fn.destroy(session);
        if (dll) FreeLibrary(dll);
        free(packet);
    }

    HRESULT open(ID3D11Device *shared, int codec, int chroma, UINT w, UINT h, UINT fps, UINT rate, UINT peak, UINT level) {
        CHECK(chooseDevice(shared, device, codec == LR_VIDEO_CODEC_AV1 ? D3D11_CREATE_DEVICE_VIDEO_SUPPORT : 0));
        device->GetImmediateContext(ctx.put());
        if (codec == LR_VIDEO_CODEC_AV1) {
            av1.reset(new(std::nothrow) nv12av1::Encoder);
            if (!av1) return E_OUTOFMEMORY;
            return av1->open(device.p, w, h, fps, rate, peak);
        }
        dll = LoadLibraryExW(L"nvEncodeAPI64.dll", nullptr, LOAD_LIBRARY_SEARCH_SYSTEM32);
        if (!dll) return DXGI_ERROR_UNSUPPORTED;
        auto maximum = reinterpret_cast<nv::Call<UINT *>>(GetProcAddress(dll, "NvEncodeAPIGetMaxSupportedVersion"));
        auto create = reinterpret_cast<nv::Call<nv::Functions *>>(GetProcAddress(dll, "NvEncodeAPICreateInstance"));
        UINT supported = 0;
        if (!maximum || !create || maximum(&supported) || supported < nv::minimumDriverAPI)
            return DXGI_ERROR_UNSUPPORTED;
        fn.version = nv::ver(2);
        CHECK(nvStatus(create(&fn)));
        nv::Open opening{};
        opening.version = nv::ver(1);
        opening.device = device.p; // Device type 0 is DirectX.
        opening.apiVersion = nv::api;
        int opened = fn.open(&opening, &session);
        // NV_ENC_ERR_NO_ENCODE_DEVICE and NV_ENC_ERR_UNSUPPORTED_DEVICE.
        if (opened == 1 || opened == 2) return DXGI_ERROR_UNSUPPORTED;
        CHECK(nvStatus(opened));

        nv::Preset preset{};
        preset.version = nv::ver(4, true);
        preset.config.version = nv::ver(7, true);
        const bool hevc = codec == LR_VIDEO_CODEC_HEVC;
        bgra = chroma == LR_CHROMA_444;
        init.codec = hevc ? nvprobe::hevc : nv::h264;
        CHECK(nvStatus(fn.preset(session, init.codec, nv::p1, nv::ultraLowLatency, &preset)));
        config = preset.config;
        config.gop = UINT32_MAX;
        config.intervalP = 1;
        if (hevc) {
            config.profile = bgra ? nvprobe::hevcFrext : nvprobe::hevcMain;
            auto &c = config.codec.hevc;
            // Auto level accounts for the actual pixel rate and peak bitrate.
            // H.264 level numbers cannot be used as HEVC general_level_idc.
            c.level = 0;
            c.tier = 1;
            c.idrPeriod = config.gop;
            c.maxNumRefFramesInDPB = 1;
            c.sliceMode = 3;
            c.sliceModeData = 1;
            c.flags &= ~(nv::hevcDisableSets | nv::hevcChromaMask | nv::hevcDepthMask);
            c.flags |= nv::hevcRepeatSets | ((bgra ? 3u : 1u) << nv::hevcChromaShift);
        } else {
            config.profile = nv::high;
            auto &c = config.codec.h264;
            c.idrPeriod = config.gop;
            c.maxRefs = 1;
            c.level = level;
            c.sliceMode = 3;
            c.slices = 1;
            c.flags = (c.flags & ~nv::disableSPSPPS) | nv::repeatSPSPPS;
        }
        auto &v = hevc ? config.codec.hevc.vui : config.codec.h264.vui;
        v.videoSignalPresent = v.colourPresent = v.primaries = v.transfer = v.matrix = 1;
        v.fullRange = 0;
        auto &rc = config.rc;
        rc.version = nv::ver(1);
        rc.mode = 1; // VBR
        rc.flags = (rc.flags & ~(nv::lookahead | nv::temporalAQ | nv::spatialAQ)) | nv::zeroReorder;
        rc.multiPass = rc.lookaheadDepth = 0;
        setRate(rc, fps, rate, peak);
        init.version = nv::ver(5, true);
        init.preset = nv::p1;
        init.tuning = nv::ultraLowLatency;
        init.width = init.darW = w;
        init.height = init.darH = h;
        init.fps = fps;
        init.denominator = init.ptd = 1;
        init.config = &config;
        CHECK(nvStatus(fn.initialize(session, &init)));
        nv::Bitstream buffer{};
        buffer.version = nv::ver(1);
        CHECK(nvStatus(fn.createBitstream(session, &buffer)));
        bitstream = buffer.buffer;
        return S_OK;
    }

    HRESULT registerTexture(ID3D11Texture2D *tex) {
        if (cached.p == tex) return S_OK;
        D3D11_TEXTURE2D_DESC desc{};
        Ptr<ID3D11Device> owner;
        tex->GetDesc(&desc);
        tex->GetDevice(owner.put());
        if (owner.p != device.p || desc.Format != format() || desc.Width != init.width ||
            desc.Height != init.height || desc.ArraySize != 1 || desc.MipLevels != 1) return E_INVALIDARG;
        if (registered) {
            CHECK(nvStatus(fn.unregisterResource(session, registered)));
            registered = nullptr;
            cached.reset();
        }
        nv::Register reg{};
        reg.version = nv::ver(3);
        reg.texture = tex;
        reg.width = desc.Width;
        reg.height = desc.Height;
        reg.format = bgra ? nv::argb : nv::nv12;
        CHECK(nvStatus(fn.registerResource(session, &reg)));
        registered = reg.registered;
        tex->AddRef();
        cached.p = tex;
        return S_OK;
    }

    HRESULT copyPacket() {
        nv::Lock lock{};
        lock.version = nv::ver(1);
        lock.buffer = bitstream;
        CHECK(nvStatus(fn.lock(session, &lock)));
        HRESULT hr = lock.bytes ? S_OK : E_UNEXPECTED;
        if (lock.bytes > capacity) {
            auto *next = static_cast<uint8_t *>(realloc(packet, lock.bytes));
            if (!next) hr = E_OUTOFMEMORY;
            else { packet = next; capacity = lock.bytes; }
        }
        if (SUCCEEDED(hr) && lock.bytes) {
            memcpy(packet, lock.data, lock.bytes);
            bytes = lock.bytes;
            timestamp = lock.timestamp;
        }
        CHECK(nvStatus(fn.unlock(session, bitstream)));
        return hr;
    }

    HRESULT push(ID3D11Texture2D *tex, int64_t ts, bool key) {
        if (bytes) return LR_NOT_ACCEPTING;
        if (av1) return av1->push(tex, ts, key, {packet, capacity, bytes, timestamp});
        CHECK(registerTexture(tex));
        nv::Map map{};
        map.version = nv::ver(4);
        map.registered = registered;
        CHECK(nvStatus(fn.map(session, &map)));
        nv::Picture pic{};
        pic.version = nv::ver(4, true);
        pic.width = init.width;
        pic.height = init.height;
        pic.flags = key ? nv::forceIDR | nv::outputSPSPPS : 0;
        pic.timestamp = ts;
        pic.input = map.mapped;
        pic.output = bitstream;
        pic.format = map.format;
        pic.pictureStruct = 1; // Progressive frame.
        HRESULT hr = nvStatus(fn.encode(session, &pic));
        if (SUCCEEDED(hr)) hr = copyPacket();
        CHECK(nvStatus(fn.unmap(session, map.mapped)));
        return hr;
    }
};

extern "C" int32_t lr_nvenc_open(void *device, int w, int h, int fps, uint32_t rate, uint32_t peak,
                                 int level, LRNVEncoder **out) {
    return lr_nvenc_open_ex(device, LR_VIDEO_CODEC_H264, LR_CHROMA_420, w, h, fps, rate, peak, level, out);
}
extern "C" int32_t lr_nvenc_open_ex(void *device, int codec, int chroma, int w, int h, int fps,
                                    uint32_t rate, uint32_t peak, int level, LRNVEncoder **out) {
    if (!out) return E_POINTER;
    *out = nullptr;
    if ((codec != LR_VIDEO_CODEC_H264 && codec != LR_VIDEO_CODEC_HEVC && codec != LR_VIDEO_CODEC_AV1) ||
        (chroma != LR_CHROMA_420 && !(codec == LR_VIDEO_CODEC_HEVC && chroma == LR_CHROMA_444)))
        return E_INVALIDARG;
    if (sizeof(void *) != 8) return DXGI_ERROR_UNSUPPORTED;
    if (!frameBytes(w,h) || fps <= 0 || !rate || peak < rate) return E_INVALIDARG;
    std::unique_ptr<LRNVEncoder> e(new(std::nothrow) LRNVEncoder);
    if (!e) return E_OUTOFMEMORY;
    CHECK(e->open(static_cast<ID3D11Device *>(device), codec, chroma, w, h, fps, rate, peak, level));
    *out = e.release();
    return S_OK;
}
extern "C" void lr_nvenc_close(LRNVEncoder *e) { delete e; }
extern "C" void *lr_nvenc_device(LRNVEncoder *e) { return e ? e->device.p : nullptr; }

static HRESULT uploadFrame(LRNVEncoder *e, const uint8_t *data, size_t length, int64_t ts, int key, bool bgra) {
    if (!e || !data || e->bgra != bgra) return E_INVALIDARG;
    const UINT width = e->av1 ? e->av1->width() : e->init.width;
    const UINT height = e->av1 ? e->av1->height() : e->init.height;
    const UINT pitch = width * (bgra ? 4 : 1);
    if (length != (bgra ? size_t(pitch) * height : frameBytes(width, height)))
        return E_INVALIDARG;
    if (e->bytes) return LR_NOT_ACCEPTING;
    if (!e->upload.p) {
        D3D11_TEXTURE2D_DESC desc{};
        desc.Width = width;
        desc.Height = height;
        desc.Format = e->format();
        desc.SampleDesc.Count = desc.MipLevels = desc.ArraySize = 1;
        desc.Usage = D3D11_USAGE_DEFAULT;
        CHECK(e->device->CreateTexture2D(&desc, nullptr, e->upload.put()));
    }
    e->ctx->UpdateSubresource(e->upload.p, 0, nullptr, data, pitch, 0);
    return e->push(e->upload.p, ts, key != 0);
}
extern "C" int32_t lr_nvenc_push(LRNVEncoder *e, const uint8_t *nv12, size_t length, int64_t ts, int key) {
    return uploadFrame(e, nv12, length, ts, key, false);
}
extern "C" int32_t lr_nvenc_push_bgra(LRNVEncoder *e, const uint8_t *bgra, size_t length, int64_t ts, int key) {
    return uploadFrame(e, bgra, length, ts, key, true);
}
extern "C" int32_t lr_nvenc_push_surface(LRNVEncoder *e, void *tex, int64_t ts, int key) {
    if (!e || !tex) return E_INVALIDARG;
    return e->push(static_cast<ID3D11Texture2D *>(tex), ts, key != 0);
}
extern "C" int32_t lr_nvenc_pop(LRNVEncoder *e, uint8_t *out, int capacity, int *length, int64_t *ts) {
    if (!e || !length || !ts || capacity < 0) return E_INVALIDARG;
    *length = static_cast<int>(e->bytes);
    *ts = e->timestamp;
    if (!e->bytes) return S_FALSE;
    if (size_t(capacity) < e->bytes) return MF_E_BUFFERTOOSMALL;
    if (!out) return E_POINTER;
    memcpy(out, e->packet, e->bytes);
    e->bytes = 0;
    return S_OK;
}
extern "C" int32_t lr_nvenc_header(LRNVEncoder *e, uint8_t *out, int capacity, int *length) {
    if (!e || !out || capacity <= 0 || !length) return E_INVALIDARG;
    if (e->av1) {
        *length = 0; // AV1 random access requires an in-band sequence header.
        return S_OK;
    }
    nv::Sequence seq{};
    seq.version = nv::ver(1);
    seq.data = out;
    seq.capacity = capacity;
    uint32_t bytes = 0;
    seq.bytes = &bytes;
    CHECK(nvStatus(e->fn.sequence(e->session, &seq)));
    *length = bytes;
    return S_OK;
}
extern "C" int32_t lr_nvenc_reconfigure(LRNVEncoder *e, int fps, uint32_t rate, uint32_t peak) {
    if (!e || fps <= 0 || !rate || peak < rate) return E_INVALIDARG;
    if (e->av1) return e->av1->reconfigure(fps, rate, peak);
    auto config = e->config;
    setRate(config.rc, fps, rate, peak);
    nv::Reconfigure change{};
    change.version = nv::ver(1, true);
    change.init = e->init;
    change.init.config = &config;
    change.init.fps = fps;
    CHECK(nvStatus(e->fn.reconfigure(e->session, &change)));
    e->config = config;
    e->init.fps = fps;
    return S_OK;
}

extern "C" int32_t lr_nvenc_open_v2(void *device, const LRVideoSpecV1 *spec, const LRRateSpecV1 *rate,
                                    LRGPUEncoder **out) {
    CHECK(LRGPUEncoder::validate(device, spec, rate, out));
    if (sizeof(void *) != 8) return DXGI_ERROR_UNSUPPORTED;
    Ptr<ID3D11Device> shared;
    CHECK(chooseDevice(static_cast<ID3D11Device *>(device), shared, 0));
    return nv13::open(shared.p, *spec, *rate, out);
}

extern "C" int lr_gpu_encoder_has_credit(LRGPUEncoder *e) {
    return e && !e->stopped && e->credit();
}

extern "C" int32_t lr_gpu_encoder_push(LRGPUEncoder *e, const LRGPUFrameV1 *f, int64_t ts, uint32_t key) {
    if (!e || !f) return E_POINTER;
    if (e->stopped) return MF_E_SHUTDOWN;
    if (f->size < sizeof(*f) || f->version != 1 || f->flags || !f->generation ||
        !f->texture || f->subresource || key > 1 || f->width != e->spec.width ||
        f->height != e->spec.height || f->pixel_format != LR_PIX_P010 ||
        f->encoding != LR_ENCODING_PQ2020) return E_INVALIDARG;
    if (e->generation && f->generation != e->generation) return LR_E_GENERATION_STALE;
    auto tex = static_cast<ID3D11Texture2D *>(f->texture);
    D3D11_TEXTURE2D_DESC desc{};
    Ptr<ID3D11Device> owner;
    tex->GetDesc(&desc);
    tex->GetDevice(owner.put());
    if (owner.p != e->device.p || desc.Format != DXGI_FORMAT_P010 ||
        desc.Width != f->width || desc.Height != f->height || desc.SampleDesc.Count != 1 ||
        desc.ArraySize != 1 || desc.MipLevels != 1 || desc.Usage != D3D11_USAGE_DEFAULT)
        return E_INVALIDARG;
    CHECK(owner->GetDeviceRemovedReason());
    HRESULT hr = e->push(tex, ts, key || !e->generation);
    if (hr == S_OK) e->generation = f->generation;
    return hr;
}

extern "C" int32_t lr_gpu_encoder_pop(LRGPUEncoder *e, uint8_t *dst, uint32_t cap, uint32_t *n, int64_t *ts) {
    if (n) *n = 0;
    if (ts) *ts = 0;
    if (!e || !n || !ts || (!dst && cap)) return E_POINTER;
    return e->stopped ? MF_E_SHUTDOWN : e->pop(dst, cap, n, ts);
}

extern "C" int32_t lr_gpu_encoder_header(LRGPUEncoder *e, uint8_t *dst, uint32_t cap, uint32_t *n) {
    if (n) *n = 0;
    if (!e || !n || !dst || !cap) return E_POINTER;
    return e->stopped ? MF_E_SHUTDOWN : e->header(dst, cap, n);
}

extern "C" int32_t lr_gpu_encoder_reconfigure(LRGPUEncoder *e, const LRRateSpecV1 *rate) {
    if (!e || !rate) return E_POINTER;
    if (!LRGPUEncoder::validRate(*rate)) return E_INVALIDARG;
    return e->stopped ? MF_E_SHUTDOWN : e->reconfigure(*rate);
}

extern "C" int32_t lr_gpu_encoder_stop(LRGPUEncoder *e, uint32_t timeout) {
    if (!e) return E_POINTER;
    if (!e->stopped) {
        e->stopped = true;
        e->stopStatus = e->stop(timeout);
    }
    return e->stopStatus;
}

extern "C" void lr_gpu_encoder_free(LRGPUEncoder *e) {
    if (!e) return;
    // stop detaches any stalled MFT into the existing queue quarantine.
    // The dispatch handle itself is never borrowed by a callback.
    lr_gpu_encoder_stop(e, 2000);
    delete e;
}

#ifdef LANDREMOTE_OWN_WINDOW_TEST
extern "C" int32_t lr_test_p010_create(uint32_t w, uint32_t h, void **device, void **texture) {
    if (!device || !texture) return E_POINTER;
    *device = *texture = nullptr;
    if (w < 2 || h < 2 || w > 3840 || h > 2160 || ((w | h) & 1)) return E_INVALIDARG;
    Ptr<ID3D11Device> d;
    CHECK(D3D11CreateDevice(nullptr, D3D_DRIVER_TYPE_HARDWARE, nullptr, D3D11_CREATE_DEVICE_VIDEO_SUPPORT,
                            nullptr, 0, D3D11_SDK_VERSION, d.put(), nullptr, nullptr));
    const size_t luma = size_t(w) * h;
    std::unique_ptr<uint16_t[]> pattern(new(std::nothrow) uint16_t[luma * 3 / 2]);
    if (!pattern) return E_OUTOFMEMORY;
    for (uint32_t y = 0; y < h; ++y)
        for (uint32_t x = 0; x < w; ++x)
            pattern[y * w + x] = uint16_t((64 + x * 876 / (w - 1)) << 6);
    std::fill(pattern.get() + luma, pattern.get() + luma * 3 / 2, uint16_t(512 << 6));
    D3D11_TEXTURE2D_DESC desc{};
    desc.Width = w;
    desc.Height = h;
    desc.Format = DXGI_FORMAT_P010;
    desc.SampleDesc.Count = desc.MipLevels = desc.ArraySize = 1;
    desc.BindFlags = D3D11_BIND_UNORDERED_ACCESS; // same as the capture shader target
    desc.Usage = D3D11_USAGE_DEFAULT;
    D3D11_SUBRESOURCE_DATA data{pattern.get(), w * 2, 0};
    ID3D11Texture2D *tex = nullptr;
    CHECK(d->CreateTexture2D(&desc, &data, &tex));
    *device = d.p;
    d.p = nullptr;
    *texture = tex;
    return S_OK;
}
extern "C" void lr_test_p010_free(void *device, void *texture) {
    if (texture) static_cast<ID3D11Texture2D *>(texture)->Release();
    if (device) static_cast<ID3D11Device *>(device)->Release();
}
#endif
