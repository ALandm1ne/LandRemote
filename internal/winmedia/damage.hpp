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

struct RefreshPlan {
    static constexpr int capacity = 4;
    RECT rects[capacity]{};
    int count = 0;
    bool partial = false;
};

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
    int refreshCount = 0, refreshWidth = 0, refreshHeight = 0;

    static uint64_t area(RECT r) {
        return uint64_t(r.right - r.left) * (r.bottom - r.top);
    }
    static RECT bounds(RECT a, RECT b) {
        return {std::min(a.left, b.left), std::min(a.top, b.top),
                std::max(a.right, b.right), std::max(a.bottom, b.bottom)};
    }

    // Always collapse touching pairs first, including new intersections
    // caused by a merge, before choosing the cheapest disjoint pair.
    // Only disjoint pairs compete on extra pixels, so the cost cannot wrap.
    static void compact(RECT *rects, int &n, int limit) {
        while (n > 1) {
            int first = -1, second = -1;
            uint64_t best = UINT64_MAX;
            bool touching = false;
            for (int i = 0; i < n && !touching; ++i) {
                for (int j = i + 1; j < n; ++j) {
                    RECT a = rects[i], b = rects[j];
                    if (a.left <= b.right && b.left <= a.right && a.top <= b.bottom && b.top <= a.bottom) {
                        first = i;
                        second = j;
                        touching = true;
                        break;
                    }
                    if (n <= limit) continue;
                    uint64_t extra = area(bounds(a, b)) - area(a) - area(b);
                    if (extra < best) {
                        first = i;
                        second = j;
                        best = extra;
                    }
                }
            }
            if (first < 0) break;
            rects[first] = bounds(rects[first], rects[second]);
            rects[second] = rects[--n];
        }
    }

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
    RefreshPlan planRefresh(int w, int h, int limit = 4, uint32_t maxCoverageMilli = 350) const {
        RefreshPlan plan;
        w &= ~1;
        h &= ~1;
        if (!refreshCount || !buffers || limit <= 0 || w <= 0 || h <= 0 ||
            w != refreshWidth || h != refreshHeight) return plan;
        limit = std::min(limit, RefreshPlan::capacity);
        // Batch before merging so a later rectangle can bridge earlier ones.
        // Bound the pair search even for a 64 KiB list of isolated pixels.
        constexpr int batch = 16;
        RECT targets[batch];
        for (int i = 0; i < refreshCount; ++i) {
            RECT r = buffers->dirty[i];
            r.left &= ~1;
            r.top &= ~1;
            // Clamp before rounding up to avoid overflowing LONG_MAX.
            r.right = (std::min<LONG>(w, r.right) + 1) & ~1;
            r.bottom = (std::min<LONG>(h, r.bottom) + 1) & ~1;
            if (r.left >= r.right || r.top >= r.bottom) continue;
            targets[plan.count++] = r;
            if (plan.count == batch) compact(targets, plan.count, limit);
        }
        compact(targets, plan.count, limit);
        uint64_t pixels = 0;
        for (int i = 0; i < plan.count; ++i) {
            plan.rects[i] = targets[i];
            pixels += area(targets[i]);
        }
        // Enforce the exact area limit even when telemetry rounds down.
        const uint64_t frame = uint64_t(w) * h;
        const uint64_t milli = std::min<uint32_t>(maxCoverageMilli, 1000);
        plan.partial = plan.count > 0 && pixels <= (frame / 1000) * milli + (frame % 1000) * milli / 1000;
        return plan;
    }

    // Coordinates are half-open desktop pixels, before any video scaling.
    // Count only nonempty clipped records. Moves affect their destinations.
    LRFrameDamage compute(int w, int h, const RECT *dirty, UINT dirtyCount,
                          const DXGI_OUTDUPL_MOVE_RECT *moves, UINT moveCount) {
        refreshCount = 0;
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
            // Compact in place behind the read cursor. The combined byte cap
            // guarantees space for all move destinations after the dirty list.
            buffers->dirty[n / 2] = r;
            buffers->edges[n] = {r.left, r.top, r.bottom, 1};
            buffers->ys[n++] = r.top;
            buffers->edges[n] = {r.right, r.top, r.bottom, -1};
            buffers->ys[n++] = r.bottom;
        };
        for (UINT i = 0; i < dirtyCount; ++i) add(dirty[i], d.dirtyRectCount);
        for (UINT i = 0; i < moveCount; ++i) add(moves[i].DestinationRect, d.moveRectCount);
        d.dirtyAreaPixels = buffers->unionArea(n);
        d.dirtyCoverageMilli = coverage(d.dirtyAreaPixels, d.frameAreaPixels);
        refreshWidth = w & ~1;
        refreshHeight = h & ~1;
        refreshCount = n / 2;
        return d;
    }

    // Read while the frame is acquired. Incomplete metadata invalidates any
    // previous plan. ReleaseFrame and capture recovery remain the caller's job.
    LRFrameDamage read(IDXGIOutputDuplication *dup, UINT metadataBytes, int w, int h,
                       bool reset = false, HRESULT *status = nullptr) {
        refreshCount = 0;
        if (status) *status = S_OK;
        if (metadataBytes > LR_DAMAGE_MAX_BYTES) return fullDamage(w, h, true);
        if (reset || !metadataBytes || !dup || w <= 0 || h <= 0 || !ready()) return fullDamage(w, h);
        UINT moveBytes = 0, dirtyBytes = 0;
        HRESULT hr = dup->GetFrameMoveRects(sizeof buffers->moves, buffers->moves, &moveBytes);
        if (status) *status = hr;
        if (hr == DXGI_ERROR_MORE_DATA || moveBytes > sizeof buffers->moves)
            return fullDamage(w, h, true);
        if (hr != S_OK || moveBytes % sizeof(DXGI_OUTDUPL_MOVE_RECT)) return fullDamage(w, h);
        hr = dup->GetFrameDirtyRects(sizeof buffers->dirty, buffers->dirty, &dirtyBytes);
        if (status) *status = hr;
        if (hr == DXGI_ERROR_MORE_DATA || dirtyBytes > LR_DAMAGE_MAX_BYTES - moveBytes)
            return fullDamage(w, h, true);
        if (hr != S_OK || dirtyBytes % sizeof(RECT) || !(moveBytes + dirtyBytes) ||
            moveBytes + dirtyBytes > metadataBytes)
            return fullDamage(w, h);
        const UINT dirtyCount = dirtyBytes / sizeof(RECT);
        const UINT moveCount = moveBytes / sizeof(DXGI_OUTDUPL_MOVE_RECT);
        auto d = compute(w, h, buffers->dirty, dirtyCount, buffers->moves, moveCount);
        // A real present with empty, inverted or wholly off-screen records
        // cannot justify a partial update or a static GPU pacing decision.
        if (d.dirtyRectCount != dirtyCount || d.moveRectCount != moveCount) {
            refreshCount = 0;
            return fullDamage(w, h);
        }
        return d;
    }
};
