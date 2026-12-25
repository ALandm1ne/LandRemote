//go:build windows && cgo

#include "common.hpp"
#include "capabilities.h"
#include "decode_surface.h"
#include "nvenc_probe.hpp"
#include <dxgi1_6.h>
#include <mfapi.h>
#include <mfidl.h>
#include <mftransform.h>
#include <cmath>
#include <cstdio>
// MinGW's UUID library omits some newer DXVA profiles.
#include <initguid.h>
#include <dxva.h>

namespace {
// One synchronous call, including teardown. A caller already in an STA
// retains its apartment. Do not use lr_start, which also changes process DPI.
struct Apartment {
    HRESULT hr = CoInitializeEx(nullptr, COINIT_MULTITHREADED);
    ~Apartment() { if (SUCCEEDED(hr)) CoUninitialize(); }
};

struct ProbeMF {
    // MFTEnum2 and MFT_ENUM_ADAPTER_LUID are missing in the pinned
    // MinGW headers. Resolve the optional adapter filter at runtime.
    using Enum2 = HRESULT (WINAPI *)(GUID, UINT32, const MFT_REGISTER_TYPE_INFO *, const MFT_REGISTER_TYPE_INFO *,
                                    IMFAttributes *, IMFActivate ***, UINT32 *);
    static constexpr GUID adapterLuid{0x1d39518c,0xe220,0x4da8,{0xa0,0x7f,0xba,0x17,0x25,0x52,0xd6,0xb1}};
    HMODULE module = LoadLibraryExW(L"mfplat.dll", nullptr, LOAD_LIBRARY_SEARCH_SYSTEM32);
    decltype(&MFShutdown) shutdown = nullptr;
    decltype(&MFTEnumEx) enumerate = nullptr;
    Enum2 enumerateAdapter = nullptr;
    ~ProbeMF() {
        if (shutdown) shutdown();
        if (module) FreeLibrary(module);
    }

    HRESULT startPlatform() {
        if (!module) return HRESULT_FROM_WIN32(ERROR_MOD_NOT_FOUND);
        auto start = reinterpret_cast<decltype(&MFStartup)>(GetProcAddress(module, "MFStartup"));
        auto stop = reinterpret_cast<decltype(&MFShutdown)>(GetProcAddress(module, "MFShutdown"));
        enumerate = reinterpret_cast<decltype(enumerate)>(GetProcAddress(module, "MFTEnumEx"));
        if (!start || !stop || !enumerate) return E_NOINTERFACE;
        CHECK(start(MF_VERSION, MFSTARTUP_FULL));
        shutdown = stop;
        return S_OK;
    }

    HRESULT probe(LRHardwareCaps &caps) {
        CHECK(startPlatform());

        HRESULT result = formats(nullptr, caps.mfEncode, caps.mfDecode);
        const GUID codecs[] = {MFVideoFormat_H264, MFVideoFormat_HEVC, MFVideoFormat_AV1};
        constexpr UINT32 anyDecoder = MFT_ENUM_FLAG_SYNCMFT | MFT_ENUM_FLAG_ASYNCMFT |
                                      MFT_ENUM_FLAG_HARDWARE | MFT_ENUM_FLAG_LOCALMFT;
        for (int i = 0; i < 3; ++i) {
            MFT_REGISTER_TYPE_INFO coded{MFMediaType_Video, codecs[i]};
            IMFActivate **list = nullptr;
            UINT32 count = 0;
            HRESULT hr = enumerate(MFT_CATEGORY_VIDEO_DECODER, anyDecoder, &coded, nullptr, &list, &count);
            if (list) {
                if (SUCCEEDED(hr) && count) caps.mfDecodeRegistered[i] = 1;
                for (UINT32 j = 0; j < count; ++j) list[j]->Release();
                CoTaskMemFree(list);
            }
        }
        enumerateAdapter = reinterpret_cast<Enum2>(GetProcAddress(module, "MFTEnum2"));
        auto create = reinterpret_cast<decltype(&MFCreateAttributes)>(GetProcAddress(module, "MFCreateAttributes"));
        if (!enumerateAdapter || !create) return result;
        Ptr<IMFAttributes> filter;
        CHECK(create(filter.put(), 1));
        for (UINT i = 0; i < caps.adapterCount; ++i) {
            auto &gpu = caps.adapters[i];
            gpu.mfStatus = filter->SetBlob(adapterLuid, reinterpret_cast<const BYTE *>(&gpu.luid), sizeof gpu.luid);
            if (FAILED(gpu.mfStatus)) continue;
            gpu.mfStatus = formats(filter.p, gpu.mfEncode, gpu.mfDecode);
            for (int j = 0; j < 3; ++j) {
                caps.mfEncode[j] |= gpu.mfEncode[j];
                caps.mfDecode[j] |= gpu.mfDecode[j];
            }
        }
        return result;
    }

    HRESULT formats(IMFAttributes *filter, uint32_t (&enc)[3], uint32_t (&dec)[3]) {
        // Probe pairs, never the Cartesian product of different transforms.
        // These are registrations. No transform is activated or configured.
        const GUID codecs[] = {MFVideoFormat_H264, MFVideoFormat_HEVC, MFVideoFormat_AV1};
        HRESULT result = S_OK;
        for (int i = 0; i < 3; ++i) {
            MFT_REGISTER_TYPE_INFO coded{MFMediaType_Video, codecs[i]};
            for (auto bit : {LR_CAP_420_8, LR_CAP_420_10}) {
                if (!i && bit == LR_CAP_420_10) continue;
                MFT_REGISTER_TYPE_INFO raw{MFMediaType_Video, bit == LR_CAP_420_8 ? MFVideoFormat_NV12 : MFVideoFormat_P010};
                for (bool encode : {true, false}) {
                    IMFActivate **list = nullptr;
                    UINT32 count = 0;
                    auto category = encode ? MFT_CATEGORY_VIDEO_ENCODER : MFT_CATEGORY_VIDEO_DECODER;
                    auto input = encode ? &raw : &coded, output = encode ? &coded : &raw;
                    constexpr UINT32 flags = MFT_ENUM_FLAG_HARDWARE | MFT_ENUM_FLAG_SORTANDFILTER;
                    HRESULT hr = filter ? enumerateAdapter(category, flags, input, output, filter, &list, &count)
                                        : enumerate(category, flags, input, output, &list, &count);
                    if (FAILED(hr)) result = hr;
                    if (list) {
                        if (SUCCEEDED(hr) && count) (encode ? enc : dec)[i] |= bit;
                        for (UINT32 j = 0; j < count; ++j) list[j]->Release();
                        CoTaskMemFree(list);
                    }
                }
            }
        }
        return result;
    }
};

// Opening even an uninitialized NVENC session on some drivers increases
// process handle usage after successful destruction. Cache only the format
// bits for a given adapter lifetime, never a DLL, device, or session. Serialize
// first use so concurrent negotiations cannot exhaust encoder sessions.
HRESULT nvencFormats(ID3D11Device *device, LRAdapterCaps &gpu) {
    struct Entry {
        uint64_t luid;
        uint32_t formats[3];
    };
    static Entry entries[LR_MAX_ADAPTERS]{};
    static unsigned used = 0, next = 0;
    static SRWLOCK lock = SRWLOCK_INIT;
    AcquireSRWLockExclusive(&lock);
    for (unsigned i = 0; i < used; ++i) {
        if (entries[i].luid == gpu.luid) {
            memcpy(gpu.nvenc, entries[i].formats, sizeof gpu.nvenc);
            ReleaseSRWLockExclusive(&lock);
            return S_OK;
        }
    }
    HRESULT hr = probeNvenc(device, gpu.nvenc);
    if (SUCCEEDED(hr)) {
        auto &entry = entries[next];
        entry.luid = gpu.luid;
        memcpy(entry.formats, gpu.nvenc, sizeof gpu.nvenc);
        next = (next + 1) % LR_MAX_ADAPTERS;
        if (used < LR_MAX_ADAPTERS) ++used;
    }
    ReleaseSRWLockExclusive(&lock);
    return hr;
}

// A synchronous MFT can use hardware DXVA even if no dedicated hardware
// decoder MFT is registered. Check the decoder profile and surface as a pair.
HRESULT probeVideo(IDXGIAdapter1 *adapter, LRAdapterCaps &caps) {
    Ptr<ID3D11Device> device;
    HRESULT hr = D3D11CreateDevice(adapter, D3D_DRIVER_TYPE_UNKNOWN, nullptr, D3D11_CREATE_DEVICE_VIDEO_SUPPORT,
                                    nullptr, 0, D3D11_SDK_VERSION, device.put(), nullptr, nullptr);
    if (FAILED(hr))
        CHECK(D3D11CreateDevice(adapter, D3D_DRIVER_TYPE_UNKNOWN, nullptr, 0, nullptr, 0,
                                D3D11_SDK_VERSION, device.put(), nullptr, nullptr));
    if (caps.vendorID == 0x10de)
        caps.nvencStatus = nvencFormats(device.p, caps);

    Ptr<ID3D11VideoDevice> video;
    CHECK(device->QueryInterface(IID_PPV_ARGS(video.put())));
    const UINT count = video->GetVideoDecoderProfileCount();
    for (UINT i = 0; i < count; i++) {
        GUID profile{};
        if (FAILED(video->GetVideoDecoderProfile(i, &profile))) continue;
        auto check = [&](int codec, DXGI_FORMAT format, uint32_t bit) {
            BOOL supported = FALSE;
            if (SUCCEEDED(video->CheckVideoDecoderFormat(&profile, format, &supported)) && supported)
                caps.dxva[codec] |= bit;
        };
        if (profile == DXVA_ModeH264_E || profile == DXVA_ModeH264_F)
            check(0, DXGI_FORMAT_NV12, LR_CAP_420_8);
        else if (profile == DXVA_ModeHEVC_VLD_Main)
            check(1, DXGI_FORMAT_NV12, LR_CAP_420_8);
        else if (profile == DXVA_ModeHEVC_VLD_Main10)
            check(1, DXGI_FORMAT_P010, LR_CAP_420_10);
        else if (profile == DXVA_ModeHEVC_VLD_Main_444)
            check(1, DXGI_FORMAT_AYUV, LR_CAP_444_8);
        else if (profile == DXVA_ModeAV1_VLD_Profile0) {
            check(2, DXGI_FORMAT_NV12, LR_CAP_420_8);
            check(2, DXGI_FORMAT_P010, LR_CAP_420_10);
        }
    }
    return S_OK;
}

const char *colorName(DXGI_COLOR_SPACE_TYPE space) {
    switch (space) {
    case DXGI_COLOR_SPACE_RGB_FULL_G22_NONE_P709:
    case DXGI_COLOR_SPACE_RGB_STUDIO_G22_NONE_P709:
    case DXGI_COLOR_SPACE_YCBCR_FULL_G22_LEFT_P709:
    case DXGI_COLOR_SPACE_YCBCR_STUDIO_G22_LEFT_P709: return "SDR_BT709";
    case DXGI_COLOR_SPACE_RGB_FULL_G10_NONE_P709: return "scRGB_LINEAR_BT709";
    case DXGI_COLOR_SPACE_RGB_FULL_G2084_NONE_P2020:
    case DXGI_COLOR_SPACE_RGB_STUDIO_G2084_NONE_P2020:
    case DXGI_COLOR_SPACE_YCBCR_STUDIO_G2084_LEFT_P2020:
    case DXGI_COLOR_SPACE_YCBCR_STUDIO_G2084_TOPLEFT_P2020: return "HDR10_PQ_BT2020";
    case DXGI_COLOR_SPACE_YCBCR_FULL_GHLG_TOPLEFT_P2020:
    case DXGI_COLOR_SPACE_YCBCR_STUDIO_GHLG_TOPLEFT_P2020: return "HLG_BT2020";
    case DXGI_COLOR_SPACE_RGB_FULL_G22_NONE_P2020:
    case DXGI_COLOR_SPACE_RGB_STUDIO_G22_NONE_P2020: return "SDR_BT2020";
    default: return "UNKNOWN";
    }
}

// Windows 11 can report HDR support even while the output is set to SDR.
// Older advanced-color flags also cover wide-gamut SDR, so don't infer HDR
// from them or from BitsPerColor. A topology race simply loses this hint.
struct ActivePaths {
    DISPLAYCONFIG_PATH_INFO paths[LR_MAX_OUTPUTS]{};
    UINT32 count = LR_MAX_OUTPUTS;
    ActivePaths() {
        DISPLAYCONFIG_MODE_INFO modes[LR_MAX_OUTPUTS * 2]{};
        UINT32 n = ARRAYSIZE(modes);
        if (QueryDisplayConfig(QDC_ONLY_ACTIVE_PATHS, &count, paths, &n, modes, nullptr) != ERROR_SUCCESS)
            count = 0;
    }
    void queryHDR(const WCHAR *name, LROutputCaps &out) const {
#if defined(NTDDI_WIN11_GA) && NTDDI_VERSION >= NTDDI_WIN11_GA
        for (UINT32 i = 0; i < count; i++) {
            const auto &src = paths[i].sourceInfo;
            DISPLAYCONFIG_SOURCE_DEVICE_NAME source{};
            source.header = {DISPLAYCONFIG_DEVICE_INFO_GET_SOURCE_NAME, sizeof(source), src.adapterId, src.id};
            if (DisplayConfigGetDeviceInfo(&source.header) || _wcsicmp(name, source.viewGdiDeviceName)) continue;
            const auto &dst = paths[i].targetInfo;
            DISPLAYCONFIG_GET_ADVANCED_COLOR_INFO_2 info{};
            info.header = {DISPLAYCONFIG_DEVICE_INFO_GET_ADVANCED_COLOR_INFO_2, sizeof(info), dst.adapterId, dst.id};
            if (!DisplayConfigGetDeviceInfo(&info.header)) {
                out.hdrCapabilityKnown = 1;
                if (info.highDynamicRangeSupported) out.hdrCapable = 1;
            }
        }
#endif
    }
};

HRESULT probeOutputs(IDXGIAdapter1 *adapter, const ActivePaths &paths, LRHardwareCaps &caps) {
    for (UINT j = 0;; ++j) {
        Ptr<IDXGIOutput> output;
        HRESULT hr = adapter->EnumOutputs(j, output.put());
        if (hr == DXGI_ERROR_NOT_FOUND) return S_OK;
        CHECK(hr);
        DXGI_OUTPUT_DESC desc{};
        CHECK(output->GetDesc(&desc));
        if (!desc.AttachedToDesktop) continue;
        if (caps.outputCount == LR_MAX_OUTPUTS) return HRESULT_FROM_WIN32(ERROR_MORE_DATA);
        auto &out = caps.outputs[caps.outputCount++];
        out.adapterIndex = caps.adapterCount - 1;
        out.primary = desc.Monitor && desc.Monitor == MonitorFromPoint({0, 0}, MONITOR_DEFAULTTOPRIMARY);
        // DesktopCoordinates can be scaled before the process sets DPI awareness.
        DEVMODEW mode{};
        mode.dmSize = sizeof mode;
        if (EnumDisplaySettingsW(desc.DeviceName, ENUM_CURRENT_SETTINGS, &mode)) {
            out.width = mode.dmPelsWidth;
            out.height = mode.dmPelsHeight;
        }
        paths.queryHDR(desc.DeviceName, out);
        Ptr<IDXGIOutput6> detailed;
        DXGI_OUTPUT_DESC1 color{};
        const char *space = "UNKNOWN";
        if (SUCCEEDED(output->QueryInterface(IID_PPV_ARGS(detailed.put()))) && SUCCEEDED(detailed->GetDesc1(&color))) {
            space = colorName(color.ColorSpace);
            out.bitsPerColor = color.BitsPerColor;
            if (!strcmp(space, "HDR10_PQ_BT2020") || !strcmp(space, "HLG_BT2020"))
                out.hdrCapable = out.hdrCapabilityKnown = 1;
            if (std::isfinite(color.MaxLuminance) && color.MaxLuminance >= 0) out.maxLuminance = color.MaxLuminance;
            if (std::isfinite(color.MinLuminance) && color.MinLuminance >= 0) out.minLuminance = color.MinLuminance;
        }
        snprintf(out.colorSpace, sizeof out.colorSpace, "%s", space);
    }
}

HRESULT probeAdapters(LRHardwareCaps &caps) {
    Ptr<IDXGIFactory1> factory;
    CHECK(CreateDXGIFactory1(IID_PPV_ARGS(factory.put())));
    ActivePaths paths;
    HRESULT result = S_OK;
    for (UINT i = 0;; ++i) {
        Ptr<IDXGIAdapter1> adapter;
        HRESULT hr = factory->EnumAdapters1(i, adapter.put());
        if (hr == DXGI_ERROR_NOT_FOUND) return result;
        CHECK(hr);
        DXGI_ADAPTER_DESC1 desc{};
        CHECK(adapter->GetDesc1(&desc));
        if (desc.Flags & DXGI_ADAPTER_FLAG_SOFTWARE) continue;
        if (caps.adapterCount == LR_MAX_ADAPTERS) return HRESULT_FROM_WIN32(ERROR_MORE_DATA);
        auto &gpu = caps.adapters[caps.adapterCount++];
        gpu.vendorID = desc.VendorId;
        gpu.luid = (uint64_t(uint32_t(desc.AdapterLuid.HighPart)) << 32) | desc.AdapterLuid.LowPart;
        WideCharToMultiByte(CP_UTF8, 0, desc.Description, -1, gpu.description, sizeof gpu.description, nullptr, nullptr);
        hr = probeOutputs(adapter.p, paths, caps);
        if (FAILED(hr)) result = hr;
        gpu.videoStatus = probeVideo(adapter.p, gpu);
    }
}
} // namespace

extern "C" int32_t lr_probe_hardware(LRHardwareCaps *out) {
    if (!out) return E_POINTER;
    *out = {};
    Apartment apartment;
    if (apartment.hr != RPC_E_CHANGED_MODE) CHECK(apartment.hr);
    out->dxgiStatus = probeAdapters(*out);
    out->mfStatus = ProbeMF{}.probe(*out);
    return S_OK;
}

extern "C" int32_t lr_probe_decoder_caps(ID3D11Device *device, LRDecoderCaps *out) {
    if (!out) return E_POINTER;
    *out = {E_FAIL, E_FAIL};
    Apartment apartment;
    if (apartment.hr != RPC_E_CHANGED_MODE) CHECK(apartment.hr);
    // Balance only this probe's startup reference, after all decoder and
    // device references are released. Do not acquire lr_start's process lease.
    ProbeMF platform;
    CHECK(platform.startPlatform());
    Ptr<ID3D11Device> owned;
    if (!device) {
        CHECK(D3D11CreateDevice(nullptr, D3D_DRIVER_TYPE_HARDWARE, nullptr, D3D11_CREATE_DEVICE_VIDEO_SUPPORT,
                                nullptr, 0, D3D11_SDK_VERSION, owned.put(), nullptr, nullptr));
        device = owned.p;
    }
    auto probe = [&](int chroma) {
        LRCodec *decoder = nullptr;
        char name[640]{};
        HRESULT hr = lr_open_surface_decoder_ex(device, LR_VIDEO_CODEC_HEVC, chroma, &decoder, name, sizeof name);
        lr_free_codec(decoder);
        return hr;
    };
    out->nv12 = probe(LR_CHROMA_420);
    out->ayuv = probe(LR_CHROMA_444);
    return S_OK;
}
