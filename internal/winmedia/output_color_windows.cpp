//go:build windows && cgo

#include "output_color.hpp"
#include <cmath>
#include <memory>
#include <utility>

extern "C" const char *lr_output_space_name(uint32_t space) {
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
    case DXGI_COLOR_SPACE_RGB_STUDIO_G22_NONE_P2020:
    case DXGI_COLOR_SPACE_YCBCR_STUDIO_G22_LEFT_P2020:
    case DXGI_COLOR_SPACE_YCBCR_FULL_G22_LEFT_P2020:
    case DXGI_COLOR_SPACE_YCBCR_STUDIO_G22_TOPLEFT_P2020: return "SDR_BT2020";
    default: return "UNKNOWN";
    }
}

namespace {
uint64_t luidValue(LUID id) {
    return (uint64_t(uint32_t(id.HighPart)) << 32) | id.LowPart;
}

// Topology can change between sizing and enumeration. A missing, cloned
// or cross-adapter target cannot supply a trustworthy white level.
bool findTarget(const WCHAR *name, uint64_t luid, DISPLAYCONFIG_PATH_INFO &match) {
    constexpr UINT32 flags = QDC_ONLY_ACTIVE_PATHS;
    for (int attempt = 0; attempt < 3; ++attempt) {
        UINT32 n = 0, m = 0;
        LONG result = GetDisplayConfigBufferSizes(flags, &n, &m);
        if (result == ERROR_INSUFFICIENT_BUFFER) continue;
        if (result || !n || n > 256 || !m || m > 1024) return false;
        std::unique_ptr<DISPLAYCONFIG_PATH_INFO[]> paths(new (std::nothrow) DISPLAYCONFIG_PATH_INFO[n]);
        std::unique_ptr<DISPLAYCONFIG_MODE_INFO[]> modes(new (std::nothrow) DISPLAYCONFIG_MODE_INFO[m]);
        if (!paths || !modes) return false;
        result = QueryDisplayConfig(flags, &n, paths.get(), &m, modes.get(), nullptr);
        if (result == ERROR_INSUFFICIENT_BUFFER) continue;
        if (result) return false;
        bool found = false;
        for (UINT32 i = 0; i < n; ++i) {
            const auto &src = paths[i].sourceInfo;
            if (luidValue(src.adapterId) != luid) continue;
            DISPLAYCONFIG_SOURCE_DEVICE_NAME source{};
            source.header = {DISPLAYCONFIG_DEVICE_INFO_GET_SOURCE_NAME, sizeof(source), src.adapterId, src.id};
            if (DisplayConfigGetDeviceInfo(&source.header)) return false;
            if (_wcsicmp(name, source.viewGdiDeviceName)) continue;
            if (found || luidValue(paths[i].targetInfo.adapterId) != luid) return false;
            match = paths[i];
            found = true;
        }
        return found;
    }
    return false;
}

float luminance(float value) {
    return std::isfinite(value) && value >= 0 ? value : 0;
}
} // namespace

void lrDescribeOutput(const DXGI_OUTPUT_DESC1 &desc, uint64_t luid, LROutputColor &out) {
    out = {};
    out.adapterLuid = luid;
    out.colorSpace = desc.ColorSpace;
    out.rotation = desc.Rotation;
    auto &info = out.info;
    info.size = sizeof(info);
    info.version = 1;
    info.bits_per_color = desc.BitsPerColor;
    info.min_nits = luminance(desc.MinLuminance);
    info.max_nits = luminance(desc.MaxLuminance);
    info.max_full_frame_nits = luminance(desc.MaxFullFrameLuminance);
    info.sdr_white_nits = 80;
    const char *space = lr_output_space_name(out.colorSpace);
    if (!strcmp(space, "HDR10_PQ_BT2020")) {
        info.encoding = LR_ENCODING_PQ2020;
        info.flags = LR_COLOR_HDR_ACTIVE | LR_COLOR_HDR_CAPABLE;
        out.hdrCapabilityKnown = 1;
    } else if (!strcmp(space, "SDR_BT709")) {
        info.encoding = LR_ENCODING_SDR709;
    } else if (!strcmp(space, "scRGB_LINEAR_BT709")) {
        info.encoding = LR_ENCODING_SCRGB709;
    } else if (!strcmp(space, "HLG_BT2020")) {
        info.flags = LR_COLOR_HDR_CAPABLE;
        out.hdrCapabilityKnown = 1;
    }
    if (info.encoding) info.flags |= LR_COLOR_ENCODING_VERIFIED;
    out.wideColor = strstr(space, "BT2020") != nullptr;
    DISPLAYCONFIG_PATH_INFO path{};
    if (!findTarget(desc.DeviceName, luid, path)) return;
    info.flags |= LR_COLOR_TARGET_UNAMBIGUOUS;
    out.sourceId = path.sourceInfo.id;
    const auto &dst = path.targetInfo;
    out.targetId = dst.id;
    DISPLAYCONFIG_SDR_WHITE_LEVEL white{};
    white.header = {DISPLAYCONFIG_DEVICE_INFO_GET_SDR_WHITE_LEVEL, sizeof(white), dst.adapterId, dst.id};
    if (!DisplayConfigGetDeviceInfo(&white.header) && white.SDRWhiteLevel >= 500 && white.SDRWhiteLevel <= 12500) {
        info.sdr_white_nits = 80.0f * white.SDRWhiteLevel / 1000.0f;
        info.flags |= LR_COLOR_WHITE_KNOWN;
    }
#if defined(NTDDI_WIN11_GA) && NTDDI_VERSION >= NTDDI_WIN11_GA
    DISPLAYCONFIG_GET_ADVANCED_COLOR_INFO_2 advanced{};
    advanced.header = {DISPLAYCONFIG_DEVICE_INFO_GET_ADVANCED_COLOR_INFO_2, sizeof(advanced), dst.adapterId, dst.id};
    if (!DisplayConfigGetDeviceInfo(&advanced.header)) {
        out.hdrCapabilityKnown = 1;
        if (advanced.highDynamicRangeSupported) info.flags |= LR_COLOR_HDR_CAPABLE;
        if (advanced.activeColorMode == DISPLAYCONFIG_ADVANCED_COLOR_MODE_WCG) out.wideColor = 1;
        if (advanced.activeColorMode != DISPLAYCONFIG_ADVANCED_COLOR_MODE_HDR)
            info.flags &= ~LR_COLOR_HDR_ACTIVE;
    }
#endif
}

bool LROutputWatcher::unchanged(HMONITOR monitor, const LROutputColor &target) const {
    DXGI_OUTPUT_DESC1 desc{};
    return output.p && factory.p && output->GetDesc1(&desc) == S_OK && desc.AttachedToDesktop &&
           desc.Monitor == monitor && desc.ColorSpace == target.colorSpace &&
           desc.Rotation == target.rotation && desc.BitsPerColor == target.info.bits_per_color &&
           factory->IsCurrent();
}

HRESULT lrQueryOutputColor(HMONITOR monitor, LROutputColor &out, LROutputWatcher *watcher) {
    out = {};
    if (!monitor) return E_INVALIDARG;
    for (int attempt = 0; attempt < 3; ++attempt) {
        Ptr<IDXGIFactory1> factory;
        CHECK(CreateDXGIFactory1(IID_PPV_ARGS(factory.put())));
        for (UINT i = 0; ; ++i) {
            Ptr<IDXGIAdapter1> adapter;
            HRESULT hr = factory->EnumAdapters1(i, adapter.put());
            if (hr == DXGI_ERROR_NOT_FOUND) break;
            CHECK(hr);
            for (UINT j = 0; ; ++j) {
                Ptr<IDXGIOutput> output;
                hr = adapter->EnumOutputs(j, output.put());
                if (hr == DXGI_ERROR_NOT_FOUND) break;
                CHECK(hr);
                DXGI_OUTPUT_DESC base{};
                CHECK(output->GetDesc(&base));
                if (base.Monitor != monitor || !base.AttachedToDesktop) continue;
                Ptr<IDXGIOutput6> detailed;
                CHECK(output->QueryInterface(IID_PPV_ARGS(detailed.put())));
                DXGI_OUTPUT_DESC1 desc{};
                CHECK(detailed->GetDesc1(&desc));
                if (!desc.AttachedToDesktop || desc.Monitor != monitor) return LR_E_TARGET_CHANGED;
                DXGI_ADAPTER_DESC1 gpu{};
                CHECK(adapter->GetDesc1(&gpu));
                lrDescribeOutput(desc, luidValue(gpu.AdapterLuid), out);
                if (factory->IsCurrent()) {
                    if (watcher) {
                        std::swap(watcher->factory.p, factory.p);
                        std::swap(watcher->output.p, detailed.p);
                    }
                    return S_OK;
                }
                out = {};
                break;
            }
        }
        if (factory->IsCurrent()) return DXGI_ERROR_NOT_FOUND;
    }
    return LR_E_TARGET_CHANGED;
}

extern "C" int32_t lr_query_output_color(uintptr_t monitor, LROutputColor *out) {
    if (!out) return E_POINTER;
    HMONITOR target = monitor ? reinterpret_cast<HMONITOR>(monitor)
                              : MonitorFromPoint({0, 0}, MONITOR_DEFAULTTOPRIMARY);
    return lrQueryOutputColor(target, *out);
}
