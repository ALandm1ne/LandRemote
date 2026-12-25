#pragma once
#include "common.hpp"
#include <dxgi1_2.h>
#include <algorithm>
#include <memory>

// A missing or untrusted delta must never imply that the desktop is static.
inline LRFrameDamage fullDamage(int w, int h, bool overflow = false) {
    LRFrameDamage d{};
    d.metadataOverflowFallback = overflow;
    if (w > 0 && h > 0) {
        d.width = d.right = w;
        d.height = d.bottom = h;
        d.dirtyAreaPixels = d.frameAreaPixels = uint64_t(w) * h;
        d.dirtyCoverageMilli = 1000;
    }
    return d;
}

struct DamageScratch {
private:
    struct Edge { LONG x, top, bottom; int delta; };
    struct Interval { int cover, length; };
    // Fixed-capacity scratch vectors share a single lazy allocation. In the
    // no-exceptions build a failed allocation must leave capture operational.
    static constexpr UINT maxRects = LR_DAMAGE_MAX_BYTES / sizeof(RECT);
    struct Buffers {
        RECT dirty[maxRects];
        DXGI_OUTDUPL_MOVE_RECT moves[LR_DAMAGE_MAX_BYTES / sizeof(DXGI_OUTDUPL_MOVE_RECT)];
        Edge edges[2 * maxRects];
        LONG ys[2 * maxRects];
        Interval tree[4 * 2 * maxRects];

        // Sweep in x. Each node maintains the union length in [ys[lo], ys[hi])
        // for the active rectangles. An edge updates O(log n) nodes.
        void update(const Edge &e, int node, int lo, int hi) {
            auto &span = tree[node];
            if (e.top <= ys[lo] && e.bottom >= ys[hi]) {
                span.cover += e.delta;
            } else {
                int mid = (lo + hi) / 2;
                if (e.top < ys[mid]) update(e, node * 2, lo, mid);
                if (e.bottom > ys[mid]) update(e, node * 2 + 1, mid, hi);
            }
            if (span.cover) span.length = ys[hi] - ys[lo];
            else if (hi == lo + 1) span.length = 0;
            else span.length = tree[node * 2].length + tree[node * 2 + 1].length;
        }
        uint64_t unionArea(int n) {
            if (!n) return 0;
            if (n == 2) return uint64_t(edges[1].x - edges[0].x) * (edges[0].bottom - edges[0].top);
            std::sort(edges, edges + n, [](const Edge &a, const Edge &b) { return a.x < b.x; });
            std::sort(ys, ys + n);
            int intervals = int(std::unique(ys, ys + n) - ys) - 1;
            std::fill_n(tree, 4 * intervals, Interval{});
            uint64_t area = 0;
            LONG x = edges[0].x;
            for (int i = 0; i < n; ++i) {
                area += uint64_t(edges[i].x - x) * tree[1].length;
                update(edges[i], 1, 0, intervals);
                x = edges[i].x;
            }
            return area;
        }
    };
    std::unique_ptr<Buffers> buffers;
    bool ready() {
        if (!buffers) buffers.reset(new (std::nothrow) Buffers);
        return bool(buffers);
    }
    static uint32_t coverage(uint64_t area, uint64_t frame) {
        if (area <= UINT64_MAX / 1000) return uint32_t(area * 1000 / frame);
        // For synthetic dimensions near INT_MAX, compare against exact
        // ceil(frame * k / 1000) thresholds without overflowing uint64_t.
        uint32_t lo = 0, hi = 1000;
        while (lo < hi) {
            uint32_t k = (lo + hi + 1) / 2;
            if (area >= (frame / 1000) * k + ((frame % 1000) * k + 999) / 1000) lo = k;
            else hi = k - 1;
        }
        return lo;
    }

public:
    // Coordinates are half-open desktop pixels, before any video scaling.
    // Count only nonempty clipped records. Moves affect their destinations.
    LRFrameDamage compute(int w, int h, const RECT *dirty, UINT dirtyCount,
                          const DXGI_OUTDUPL_MOVE_RECT *moves, UINT moveCount) {
        if (uint64_t(dirtyCount) * sizeof(RECT) + uint64_t(moveCount) * sizeof(DXGI_OUTDUPL_MOVE_RECT) >
            LR_DAMAGE_MAX_BYTES) return fullDamage(w, h, true);
        if (w <= 0 || h <= 0 || (dirtyCount && !dirty) || (moveCount && !moves) || !ready())
            return fullDamage(w, h);
        LRFrameDamage d{};
        d.hasMetadata = 1;
        d.width = w;
        d.height = h;
        d.frameAreaPixels = uint64_t(w) * h;
        int n = 0;
        auto add = [&](RECT r, uint32_t &count) {
            r.left = std::max<LONG>(0, r.left);
            r.top = std::max<LONG>(0, r.top);
            r.right = std::min<LONG>(w, r.right);
            r.bottom = std::min<LONG>(h, r.bottom);
            if (r.left >= r.right || r.top >= r.bottom) return;
            ++count;
            d.left = n ? std::min<LONG>(d.left, r.left) : r.left;
            d.top = n ? std::min<LONG>(d.top, r.top) : r.top;
            d.right = std::max<LONG>(d.right, r.right);
            d.bottom = std::max<LONG>(d.bottom, r.bottom);
            buffers->edges[n] = {r.left, r.top, r.bottom, 1};
            buffers->ys[n++] = r.top;
            buffers->edges[n] = {r.right, r.top, r.bottom, -1};
            buffers->ys[n++] = r.bottom;
        };
        for (UINT i = 0; i < dirtyCount; ++i) add(dirty[i], d.dirtyRectCount);
        for (UINT i = 0; i < moveCount; ++i) add(moves[i].DestinationRect, d.moveRectCount);
        d.dirtyAreaPixels = buffers->unionArea(n);
        d.dirtyCoverageMilli = coverage(d.dirtyAreaPixels, d.frameAreaPixels);
        return d;
    }

    // Read while the frame is acquired. Incomplete metadata is a telemetry
    // fallback only. ReleaseFrame and capture recovery remain the caller's job.
    LRFrameDamage read(IDXGIOutputDuplication *dup, UINT metadataBytes, int w, int h, bool reset = false) {
        if (metadataBytes > LR_DAMAGE_MAX_BYTES) return fullDamage(w, h, true);
        if (reset || !metadataBytes || !dup || w <= 0 || h <= 0 || !ready()) return fullDamage(w, h);
        UINT moveBytes = 0, dirtyBytes = 0;
        HRESULT hr = dup->GetFrameMoveRects(sizeof buffers->moves, buffers->moves, &moveBytes);
        if (hr == DXGI_ERROR_MORE_DATA || moveBytes > sizeof buffers->moves)
            return fullDamage(w, h, true);
        if (hr != S_OK || moveBytes % sizeof(DXGI_OUTDUPL_MOVE_RECT)) return fullDamage(w, h);
        hr = dup->GetFrameDirtyRects(sizeof buffers->dirty, buffers->dirty, &dirtyBytes);
        if (hr == DXGI_ERROR_MORE_DATA || dirtyBytes > LR_DAMAGE_MAX_BYTES - moveBytes)
            return fullDamage(w, h, true);
        if (hr != S_OK || dirtyBytes % sizeof(RECT) || !(moveBytes + dirtyBytes) ||
            moveBytes + dirtyBytes > metadataBytes)
            return fullDamage(w, h);
        return compute(w, h, buffers->dirty, dirtyBytes / sizeof(RECT),
                       buffers->moves, moveBytes / sizeof(DXGI_OUTDUPL_MOVE_RECT));
    }
};
