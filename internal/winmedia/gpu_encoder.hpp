#pragma once
#include "common.hpp"
#include "color_pipeline.h"
#include <mferror.h>

// Called on the capture owner thread. The caller may recycle a borrowed
// P010 texture immediately after push returns. NVENC waits for completion,
// while an async MFT takes a private GPU copy owned by the input sample.
struct LRGPUEncoder {
    LRVideoSpecV1 spec{};
    Ptr<ID3D11Device> device;
    uint64_t generation = 0;
    bool stopped = false;
    HRESULT stopStatus = S_OK;
    static constexpr uint32_t maxAU = 4u << 20;

    LRGPUEncoder(ID3D11Device *d, const LRVideoSpecV1 &s) : spec(s) {
        d->AddRef();
        device.p = d;
    }
    virtual ~LRGPUEncoder() = default;
    virtual bool credit() = 0;
    virtual HRESULT push(ID3D11Texture2D *, int64_t, bool) = 0;
    virtual HRESULT pop(uint8_t *, uint32_t, uint32_t *, int64_t *) = 0;
    virtual HRESULT header(uint8_t *, uint32_t, uint32_t *) = 0;
    virtual HRESULT reconfigure(const LRRateSpecV1 &) { return E_NOTIMPL; }
    virtual HRESULT stop(uint32_t) { return S_OK; }

    static bool validRate(const LRRateSpecV1 &r) {
        return r.size >= sizeof(r) && r.version == 1 && !r.flags &&
            r.fps >= 15 && r.fps <= 60 && r.target_bps && r.target_bps <= 32000000 &&
            r.peak_bps >= r.target_bps && r.peak_bps <= 38000000 &&
            r.vbv_bits && r.vbv_bits <= 38000000 && r.initial_delay_bits == r.vbv_bits;
    }
    static HRESULT validate(void *d, const LRVideoSpecV1 *s, const LRRateSpecV1 *r, LRGPUEncoder **out) {
        if (!out) return E_POINTER;
        *out = nullptr;
        if (!d || !s || !r) return E_POINTER;
        if (s->size < sizeof(*s) || s->version != 1 || s->flags ||
            (s->codec != LR_VIDEO_CODEC_HEVC && s->codec != LR_VIDEO_CODEC_AV1) ||
            s->bit_depth != 10 || s->chroma != LR_CHROMA_420 || s->level != 51 ||
            s->pixel_format != LR_PIX_P010 || s->color_encoding != LR_ENCODING_PQ2020 ||
            s->width < 2 || s->height < 2 || s->width > 3840 || s->height > 2160 ||
            ((s->width | s->height) & 1) || !validRate(*r) || s->fps != r->fps) return E_INVALIDARG;
        return S_OK;
    }
};
