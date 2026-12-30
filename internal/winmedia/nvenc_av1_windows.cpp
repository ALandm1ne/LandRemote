//go:build windows && cgo

#include "nvenc_av1_abi.hpp"
#include "nvenc_hdr_abi.hpp"
#include <algorithm>
#include <cstdlib>

namespace nv12av1 {
static HRESULT status(int code) {
    return code ? MAKE_HRESULT(SEVERITY_ERROR, FACILITY_ITF, 0x500 + code) : S_OK;
}

static void setRate(RateControl &rc, U fps, U rate, U peak) {
    rc.average = rate;
    rc.peak = peak;
    rc.vbvSize = std::max(1u, rate / fps) * (rate >= 120000000 ? 1 : 5);
    rc.vbvDelay = rc.vbvSize;
}

Encoder::~Encoder() {
    if (registered) fn.unregisterResource(session, registered);
    if (bitstream) fn.destroyBitstream(session, bitstream);
    if (session) fn.destroy(session);
    if (dll) FreeLibrary(dll);
}

HRESULT Encoder::open(ID3D11Device *dev, U w, U h, U fps, U rate, U peak) {
    device = dev;
    dll = LoadLibraryExW(L"nvEncodeAPI64.dll", nullptr, LOAD_LIBRARY_SEARCH_SYSTEM32);
    if (!dll) return DXGI_ERROR_UNSUPPORTED;
    auto maximum = reinterpret_cast<Call<U *>>(GetProcAddress(dll, "NvEncodeAPIGetMaxSupportedVersion"));
    auto create = reinterpret_cast<Call<Functions *>>(GetProcAddress(dll, "NvEncodeAPICreateInstance"));
    U supported = 0;
    if (!maximum || !create || maximum(&supported) || supported < minimumDriverAPI)
        return DXGI_ERROR_UNSUPPORTED;
    fn.version = ver(2);
    CHECK(status(create(&fn)));
    if (!fn.open || !fn.destroy || !fn.codecCount || !fn.codecs ||
        !fn.preset || !fn.initialize || !fn.reconfigure ||
        !fn.registerResource || !fn.unregisterResource || !fn.map || !fn.unmap ||
        !fn.createBitstream || !fn.destroyBitstream || !fn.encode || !fn.lock || !fn.unlock)
        return E_NOINTERFACE;

    Open opening{};
    opening.version = ver(1);
    opening.device = device; // Device type zero is DirectX.
    opening.apiVersion = api;
    int opened = fn.open(&opening, &session);
    if (opened == 1 || opened == 2) return DXGI_ERROR_UNSUPPORTED;
    CHECK(status(opened));
    if (!session) return E_UNEXPECTED;

    // A current driver can expose API 12 on GPUs without an AV1 encoder.
    GUID codecs[64]{};
    U count = 0, used = 0;
    CHECK(status(fn.codecCount(session, &count)));
    if (!count) return DXGI_ERROR_UNSUPPORTED;
    if (count > ARRAYSIZE(codecs)) return HRESULT_FROM_WIN32(ERROR_INSUFFICIENT_BUFFER);
    CHECK(status(fn.codecs(session, codecs, count, &used)));
    if (used > count) return E_UNEXPECTED;
    if (std::find(codecs, codecs + used, av1) == codecs + used) return DXGI_ERROR_UNSUPPORTED;

    Preset preset{};
    preset.version = ver(4, true);
    preset.config.version = ver(8, true);
    CHECK(status(fn.preset(session, av1, p1, ultraLowLatency, &preset)));
    config = preset.config;
    config.profile = mainProfile;
    config.gop = UINT32_MAX;
    config.intervalP = 1;
    config.monochrome = 0;
    auto &c = config.codec.av1;
    c.level = av1AutoLevel;
    c.tier = 0;
    c.idrPeriod = config.gop;
    // SDK 12 encodes each bit depth as depth minus eight. Clear both fields,
    // outputAnnexBFormat, disableSeqHdr and padding for in-band, sized OBUs.
    c.flags = repeatSeqHdr | chroma420;
    c.primaries = c.transfer = c.matrix = 1; // BT.709
    c.colorRange = 0;
    auto &rc = config.rc;
    rc.version = ver(1);
    rc.mode = vbr;
    rc.flags = (rc.flags & ~(lookahead | temporalAQ | spatialAQ)) | zeroReorder;
    rc.multiPass = rc.lookaheadDepth = 0;
    setRate(rc, fps, rate, peak);

    init.version = ver(5, true);
    init.codec = av1;
    init.preset = p1;
    init.tuning = ultraLowLatency;
    init.width = init.darW = w;
    init.height = init.darH = h;
    init.fps = fps;
    init.denominator = init.ptd = 1;
    init.config = &config;
    CHECK(status(fn.initialize(session, &init)));
    Bitstream buffer{};
    buffer.version = ver(1);
    CHECK(status(fn.createBitstream(session, &buffer)));
    bitstream = buffer.buffer;
    return bitstream ? S_OK : E_UNEXPECTED;
}

HRESULT Encoder::registerTexture(ID3D11Texture2D *tex) {
    if (cached.p == tex) return S_OK;
    D3D11_TEXTURE2D_DESC desc{};
    Ptr<ID3D11Device> owner;
    tex->GetDesc(&desc);
    tex->GetDevice(owner.put());
    if (owner.p != device || desc.Format != DXGI_FORMAT_NV12 || desc.Width != init.width ||
        desc.Height != init.height || desc.ArraySize != 1 || desc.MipLevels != 1 ||
        desc.SampleDesc.Count != 1) return E_INVALIDARG;
    if (registered) {
        CHECK(status(fn.unregisterResource(session, registered)));
        registered = nullptr;
        cached.reset();
    }
    Register reg{};
    reg.version = ver(4);
    reg.texture = tex;
    reg.width = desc.Width;
    reg.height = desc.Height;
    reg.format = nv12;
    CHECK(status(fn.registerResource(session, &reg)));
    if (!reg.registered) return E_UNEXPECTED;
    registered = reg.registered;
    tex->AddRef();
    cached.p = tex;
    return S_OK;
}

HRESULT Encoder::copyPacket(Output out) {
    Lock lock{};
    lock.version = ver(2);
    lock.buffer = bitstream;
    CHECK(status(fn.lock(session, &lock)));
    HRESULT hr = S_OK;
    if (!lock.data || !lock.bytes) hr = E_UNEXPECTED;
    else if (lock.bytes > 4 * 1024 * 1024) hr = HRESULT_FROM_WIN32(ERROR_FILE_TOO_LARGE);
    else if (lock.bytes > out.capacity) {
        auto *next = static_cast<uint8_t *>(realloc(out.packet, lock.bytes));
        if (!next) hr = E_OUTOFMEMORY;
        else { out.packet = next; out.capacity = lock.bytes; }
    }
    if (SUCCEEDED(hr)) memcpy(out.packet, lock.data, lock.bytes);
    CHECK(status(fn.unlock(session, bitstream)));
    if (SUCCEEDED(hr)) {
        out.bytes = lock.bytes;
        out.timestamp = lock.timestamp;
    }
    return hr;
}

HRESULT Encoder::push(ID3D11Texture2D *tex, int64_t ts, bool key, Output out) {
    CHECK(registerTexture(tex));
    Map map{};
    map.version = ver(4);
    map.registered = registered;
    CHECK(status(fn.map(session, &map)));
    Picture pic{};
    pic.version = ver(6, true);
    pic.width = pic.pitch = init.width;
    pic.height = init.height;
    pic.flags = key ? forceIDR | outputSPSPPS : 0;
    pic.timestamp = ts;
    pic.input = map.mapped;
    pic.output = bitstream;
    pic.format = map.format;
    pic.pictureStruct = 1; // Progressive frame.
    HRESULT hr = status(fn.encode(session, &pic));
    if (SUCCEEDED(hr)) hr = copyPacket(out);
    CHECK(status(fn.unmap(session, map.mapped)));
    return hr;
}

HRESULT Encoder::reconfigure(U fps, U rate, U peak) {
    Config next = config;
    setRate(next.rc, fps, rate, peak);
    Reconfigure change{};
    change.version = ver(1, true);
    change.init = init;
    change.init.config = &next;
    change.init.fps = fps;
    CHECK(status(fn.reconfigure(session, &change)));
    config = next;
    init.fps = fps;
    return S_OK;
}
} // namespace nv12av1

// SDK 13 uses explicit depths. The older adapter above retains its own
// bitfield layout, auto-level selection and SDR colorimetry.
void nv13::configureAV1(Config &config) {
    config.profile = nvprobe::av1Main;
    auto &c = config.codec.av1;
    c.level = 13; // AV1 seq_level_idx 5.1
    c.tier = 0;
    c.flags = nv12av1::repeatSeqHdr | nv12av1::chroma420;
    c.idrPeriod = config.gop;
    c.inputBitDepth = c.outputBitDepth = bitDepth10;
    c.maxTemporalLayersMinus1 = 0;
    c.temporalLayers = 1;
    c.primaries = c.matrix = 9;
    c.transfer = 16;
    c.colorRange = 0;
    c.chromaPosition = 1; // CSP_VERTICAL
}
