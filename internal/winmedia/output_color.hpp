#pragma once
#include "common.hpp"
#include "color_pipeline.h"
#include <dxgi1_6.h>

// Optional owner-thread cache for direct capture. A current DXGI description
// can confirm unchanged SDR without rebuilding DisplayConfig every 250 ms.
struct LROutputWatcher {
    Ptr<IDXGIFactory1> factory;
    Ptr<IDXGIOutput6> output;
    bool stale() const { return factory.p && !factory->IsCurrent(); }
    bool unchanged(HMONITOR monitor, const LROutputColor &target) const;
};

// A successful query describes the output signal even when cloning prevents
// identification of a unique target. Check TARGET_UNAMBIGUOUS separately.
HRESULT lrQueryOutputColor(HMONITOR monitor, LROutputColor &out, LROutputWatcher *watcher = nullptr);
void lrDescribeOutput(const DXGI_OUTPUT_DESC1 &desc, uint64_t luid, LROutputColor &out);
