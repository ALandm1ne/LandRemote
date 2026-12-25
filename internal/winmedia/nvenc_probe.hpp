#pragma once
#include "common.hpp"
#include "capabilities.h"
#include "nvenc_abi.hpp"

namespace nvprobe {
using nv11::U;
// Public nvEncodeAPI.h identifiers. API 12.0 adds AV1. Only the function
// list, Open and CapsParam layouts shared with 11.1 are used here.
constexpr GUID hevc{0x790cdc88,0x4522,0x4d7b,{0x94,0x25,0xbd,0xa9,0x97,0x5f,0x76,0x03}};
constexpr GUID av1{0x0a352289,0x0aa7,0x4759,{0x86,0x2d,0x5d,0x15,0xcd,0x16,0xd2,0x54}};
constexpr GUID h264High444{0x7ac663cb,0xa598,0x4960,{0xb8,0x44,0x33,0x9b,0x26,0x1a,0x7d,0x52}};
constexpr GUID hevcMain{0xb514c39a,0xb55b,0x40fa,{0x87,0x8f,0xf1,0x25,0x3b,0x4d,0xfd,0xec}};
constexpr GUID hevcMain10{0xfa4d2b6c,0x3a5b,0x411a,{0x80,0x18,0x0a,0x3f,0x5e,0x3c,0x9b,0xe5}};
constexpr GUID hevcFrext{0x51ec32b5,0x1b4c,0x453c,{0x9c,0xbd,0xb6,0x16,0xbd,0x62,0x13,0x41}};
constexpr GUID av1Main{0x5f2a39f5,0xf14e,0x4f95,{0x9a,0x9e,0xb7,0x6d,0x56,0x8f,0xcf,0x97}};
constexpr U supportYUV444 = 33, support10Bit = 39; // NV_ENC_CAPS
constexpr U yuv444 = 0x1000, p010 = 0x10000, ayuv = 0x04000000;

inline HRESULT status(int code) {
    return code ? MAKE_HRESULT(SEVERITY_ERROR, FACILITY_ITF, 0x500 + code) : S_OK;
}

// The three enumeration APIs use the same count-then-fill convention.
template<class T> struct List {
    T items[64]{};
    U used = 0;
    template<class Count, class Fill, class... Args>
    HRESULT read(Count count, Fill fill, Args... args) {
        U n = 0;
        CHECK(status(count(args..., &n)));
        if (n > ARRAYSIZE(items)) return HRESULT_FROM_WIN32(ERROR_INSUFFICIENT_BUFFER);
        if (!n) return S_OK;
        CHECK(status(fill(args..., items, n, &used)));
        return used <= n ? S_OK : E_UNEXPECTED;
    }
    bool has(const T &value) const {
        for (U i = 0; i < used; ++i)
            if (items[i] == value) return true;
        return false;
    }
};

struct Session {
    HMODULE dll = nullptr;
    nv11::Functions fn{};
    void *encoder = nullptr;
    U api = nv11::api;
    Session() = default;
    Session(const Session &) = delete;
    Session &operator=(const Session &) = delete;
    ~Session() {
        if (encoder) fn.destroy(encoder);
        if (dll) FreeLibrary(dll);
    }
    U version(U revision) const { return api | (revision << 16) | 0x70000000u; }

    HRESULT open(ID3D11Device *device) {
        if (!device) return E_POINTER;
        if (sizeof(void *) != 8) return DXGI_ERROR_UNSUPPORTED;
        dll = LoadLibraryExW(L"nvEncodeAPI64.dll", nullptr, LOAD_LIBRARY_SEARCH_SYSTEM32);
        if (!dll) return HRESULT_FROM_WIN32(GetLastError());
        auto maximum = reinterpret_cast<nv11::Call<U *>>(GetProcAddress(dll, "NvEncodeAPIGetMaxSupportedVersion"));
        auto create = reinterpret_cast<nv11::Call<nv11::Functions *>>(GetProcAddress(dll, "NvEncodeAPICreateInstance"));
        if (!maximum || !create) return E_NOINTERFACE;
        U supported = 0;
        CHECK(status(maximum(&supported)));
        if (supported < nv11::minimumDriverAPI) return DXGI_ERROR_UNSUPPORTED;
        if (supported >= 0xc0) api = 12;
        fn.version = version(2);
        CHECK(status(create(&fn)));
        if (!fn.open || !fn.destroy || !fn.codecCount || !fn.codecs || !fn.profileCount ||
            !fn.profiles || !fn.formatCount || !fn.formats || !fn.caps) return E_NOINTERFACE;
        nv11::Open params{};
        params.version = version(1);
        params.device = device;
        params.apiVersion = api;
        CHECK(status(fn.open(&params, &encoder)));
        return encoder ? S_OK : E_UNEXPECTED;
    }

    HRESULT query(GUID codec, U &result) const {
        List<GUID> profiles;
        List<U> inputs;
        CHECK(profiles.read(fn.profileCount, fn.profiles, encoder, codec));
        CHECK(inputs.read(fn.formatCount, fn.formats, encoder, codec));
        HRESULT hr = S_OK;
        auto supports = [&](U query) {
            nv11::CapsParam params{version(1), query, {}};
            int value = 0;
            int code = fn.caps(encoder, codec, &params, &value);
            if (code) hr = status(code);
            return !code && value == 1;
        };
        if (inputs.has(nv11::nv12) &&
            profiles.has(codec == hevc ? hevcMain : codec == av1 ? av1Main : nv11::high))
            result |= LR_CAP_420_8;
        if (codec != nv11::h264 && supports(support10Bit) && inputs.has(p010) &&
            profiles.has(codec == hevc ? hevcMain10 : av1Main))
            result |= LR_CAP_420_10;
        if (codec != av1 && supports(supportYUV444) && (inputs.has(yuv444) || inputs.has(ayuv)) &&
            profiles.has(codec == hevc ? hevcFrext : h264High444))
            result |= LR_CAP_444_8;
        return hr;
    }
};
} // namespace nvprobe

// Use a private session solely for queries. No initialization, resource
// registration or input submission touches an active streaming encoder.
inline HRESULT probeNvenc(ID3D11Device *device, uint32_t (&formats)[3]) {
    nvprobe::Session session;
    CHECK(session.open(device));
    nvprobe::List<GUID> codecs;
    CHECK(codecs.read(session.fn.codecCount, session.fn.codecs, session.encoder));
    const GUID requested[] = {nv11::h264, nvprobe::hevc, nvprobe::av1};
    HRESULT result = S_OK;
    for (size_t i = 0; i < ARRAYSIZE(requested); ++i) {
        if (!codecs.has(requested[i])) continue;
        HRESULT hr = session.query(requested[i], formats[i]);
        if (FAILED(hr)) result = hr;
    }
    return result;
}
