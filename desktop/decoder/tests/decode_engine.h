#pragma once
// Test-only WDDM corroboration. Do not print PIDs, adapter LUIDs or counter
// instance names. This is a running-time delta, not a decoded-frame counter.
#include "fixture.h"
#include <dxgi1_2.h>
#include <pdh.h>
#include <pdhmsg.h>
#include <cwchar>
#include <string>
#include <stdexcept>
#include <string_view>

namespace proof {
class DecodeEngine {
public:
    explicit DecodeEngine(ID3D11Device *device) {
        ComPtr<IDXGIDevice> dxgi;
        ComPtr<IDXGIAdapter> adapter;
        DXGI_ADAPTER_DESC desc{};
        ok(device->QueryInterface(IID_PPV_ARGS(dxgi.GetAddressOf())), "DXGI identity");
        ok(dxgi->GetAdapter(adapter.GetAddressOf()), "get adapter");
        ok(adapter->GetDesc(&desc), "get adapter LUID for local counter filter");
        wchar_t id[96];
        swprintf(id, sizeof(id)/sizeof(*id), L"pid_%lu_luid_0x%08lx_0x%08lx_phys_",
                 GetCurrentProcessId(), static_cast<DWORD>(desc.AdapterLuid.HighPart), desc.AdapterLuid.LowPart);
        prefix_ = id;
        check(PdhOpenQueryW(nullptr, 0, &query_) == ERROR_SUCCESS, "open process decode-engine query");
        if (PdhAddEnglishCounterW(query_, L"\\GPU Engine(*)\\Running Time", 0, &counter_) != ERROR_SUCCESS) {
            PdhCloseQuery(query_);
            throw std::runtime_error("WDDM GPU Engine Running Time unavailable");
        }
    }
    ~DecodeEngine() { PdhCloseQuery(query_); }
    DecodeEngine(const DecodeEngine &) = delete;

    uint64_t ticks() const {
        check(PdhCollectQueryData(query_) == ERROR_SUCCESS, "collect WDDM engine counters");
        DWORD bytes = 0, count = 0;
        auto status = PdhGetRawCounterArrayW(counter_, &bytes, &count, nullptr);
        check(status == PDH_MORE_DATA, "size WDDM engine counters");
        std::vector<BYTE> buf(bytes);
        auto *items = reinterpret_cast<PDH_RAW_COUNTER_ITEM_W *>(buf.data());
        check(PdhGetRawCounterArrayW(counter_, &bytes, &count, items) == ERROR_SUCCESS, "read WDDM engine counters");
        uint64_t ticks = 0;
        const std::wstring suffix = L"_engtype_VideoDecode";
        for (DWORD i = 0; i < count; ++i) {
            const std::wstring_view name(items[i].szName);
            if (name.size() < prefix_.size() + suffix.size() ||
                _wcsnicmp(name.data(), prefix_.c_str(), prefix_.size()) != 0 ||
                _wcsicmp(name.data() + name.size() - suffix.size(), suffix.c_str()) != 0) continue;
            auto &v = items[i].RawValue;
            check((v.CStatus == PDH_CSTATUS_VALID_DATA || v.CStatus == PDH_CSTATUS_NEW_DATA) && v.FirstValue >= 0,
                  "invalid matching decode-engine counter");
            ticks += v.FirstValue;
        }
        return ticks;
    }
private:
    PDH_HQUERY query_{};
    PDH_HCOUNTER counter_{};
    std::wstring prefix_;
};
} // namespace proof
