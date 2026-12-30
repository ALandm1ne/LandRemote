#include "nv12_presenter.h"
#include "packed_ayuv_presenter.h"
#include "quick_soft_output.h"
#include <d3d11_3.h>
#include <utility>
#include <algorithm>
#include <array>
#include <atomic>
#include <chrono>
#include <cmath>
#include <climits>

namespace landremote::decoder {
using Microsoft::WRL::ComPtr;
namespace {
#define LR_TRY(op) do { const HRESULT result = (op); if (FAILED(result)) return result; } while (false)
constexpr auto defaultColor = DXGI_COLOR_SPACE_YCBCR_STUDIO_G22_LEFT_P709;
constexpr auto dstColor = DXGI_COLOR_SPACE_RGB_FULL_G22_NONE_P709;
constexpr auto rgbaFormat = DXGI_FORMAT_R8G8B8A8_UNORM; // the existing Quick consumer's format
constexpr auto packedFormat = DXGI_FORMAT_R8G8B8A8_UINT;
constexpr HRESULT blitTimeout = HRESULT_FROM_WIN32(ERROR_TIMEOUT);

bool allowedOutput(UINT w, UINT h)
{
    return w && h && w <= 8192 && h <= 8192 && uint64_t(w) * h <= 3840 * 2160;
}

bool supportedInput(DXGI_FORMAT format)
{
    return format == DXGI_FORMAT_NV12 || format == DXGI_FORMAT_AYUV || format == rgbaFormat;
}
}

DXGI_COLOR_SPACE_TYPE resolveSourceColorSpace(int matrix, int range)
{
    const bool full = range == LR_COLOR_RANGE_FULL;
    switch (matrix) {
    case LR_COLOR_MATRIX_RGB:
        return dstColor;
    case LR_COLOR_MATRIX_BT601:
        return full ? DXGI_COLOR_SPACE_YCBCR_FULL_G22_LEFT_P601 : DXGI_COLOR_SPACE_YCBCR_STUDIO_G22_LEFT_P601;
    case LR_COLOR_MATRIX_BT2020:
        return full ? DXGI_COLOR_SPACE_YCBCR_FULL_G22_LEFT_P2020 : DXGI_COLOR_SPACE_YCBCR_STUDIO_G22_LEFT_P2020;
    default:
        return full ? DXGI_COLOR_SPACE_YCBCR_FULL_G22_LEFT_P709 : defaultColor;
    }
}

RECT Nv12Blit::inputRect(RECT aperture) const
{
    // Only the VP reads texture coordinates. Layout and sample never include
    // the decoder's coded padding or the MFT aperture origin.
    const LONG x = aperture.left + sourceRectPx.x, y = aperture.top + sourceRectPx.y;
    return {x, y, x + sourceRectPx.width, y + sourceRectPx.height};
}

void Nv12Blit::useFullAperture()
{
    const auto &layout = viewport.layout;
    sourceRectPx = {0, 0, layout.remoteWidthPx, layout.remoteHeightPx};
    output = {sourceRectPx.width, sourceRectPx.height};
    viewport.sampleRectPx = layout.sourceRectPx;
    viewport.nearest = layout.is1To1PixelExact;
}

std::optional<Nv12Blit> planNv12Blit(const ViewportRequest &request, QSize frame, DXGI_FORMAT format)
{
    return planSurfaceBlit(request, frame, format);
}

std::optional<Nv12Blit> planSurfaceBlit(const ViewportRequest &request, QSize frame, DXGI_FORMAT format)
{
    if (!supportedInput(format) && format != packedFormat) return {};
    const int alignment = format == DXGI_FORMAT_NV12 ? 2 : 1;
    if (frame.isEmpty() || frame.width() % alignment || frame.height() % alignment) return {};
    const auto layout = request.layoutFor(frame);
    const auto blit = render::ComputeBlitSource(layout, alignment);
    if (!blit) return {};
    Nv12Blit result;
    auto &viewport = result.viewport;
    auto &crop = result.sourceRectPx;
    auto &sample = viewport.sampleRectPx;
    auto &output = result.output;
    crop = blit->sourceRectPx;
    sample = blit->sampleRectPx;
    viewport.layout = layout;
    viewport.windowGeneration = request.windowGeneration;
    viewport.visibilityEpoch = request.visibilityEpoch;
    viewport.canvasOriginPx = request.canvasOriginPx;
    viewport.frame.sourceRevision = request.sourceRevision;
    viewport.frame.displayRevision = request.displayRevision;
    viewport.frame.encodedWidth = frame.width();
    viewport.frame.encodedHeight = frame.height();
    viewport.frame.videoRectPx = {0, 0, frame.width(), frame.height()};
    viewport.nearest = layout.is1To1PixelExact;
    if (layout.mode == render::ScaleMode::Fit) {
        const auto &source = layout.sourceRectPx;
        if (source.x != 0 || source.y != 0 || source.width != frame.width() ||
            source.height != frame.height()) return {};
        const auto &dest = layout.destRectPx;
        result.budgetLimited = dest.width > 8192 || dest.height > 8192 || dest.width * dest.height > 3840 * 2160;
        output = dest.width >= 2 && dest.height >= 2 && !result.budgetLimited
            ? QSize(int(dest.width), int(dest.height)) : frame;
        sample = {0, 0, double(output.width()), double(output.height())};
        viewport.nearest = sample.width == dest.width && sample.height == dest.height;
    } else {
        // Odd/even pan steps can change the enclosing width by one chroma
        // pair. Keep the processor and pool stable by including that pair on
        // the trailing edge when available. Never include decoder padding.
        auto extent = [alignment](double visible, int available) {
            if (alignment == 1) return int(std::min(double(available), std::ceil(visible) + 1));
            return int(std::min(double(available), 2 * std::ceil(visible / 2) + 2));
        };
        crop.width = extent(sample.width, frame.width() - crop.x);
        crop.height = extent(sample.height, frame.height() - crop.y);
        output = {crop.width, crop.height}; // 1:1 conversion, then exact Quick sampling
    }
    if (!allowedOutput(output.width(), output.height())) return {};
    return result;
}

struct Nv12Presenter::State {
    explicit State(ID3D11Device *gpu, std::shared_ptr<PixelBudget> pixels)
        : budget(pixels ? std::move(pixels) : std::make_shared<PixelBudget>()), device(gpu),
          shader(gpu, budget), p010(gpu, budget) {
        if (device) device->GetImmediateContext(&context);
    }
    struct SamplingFence {
        // Also pinned by ConsumerLease if the presenter is destroyed while
        // a queued or displayed frame still references this texture.
        PixelReservation bytes;
        render::Texture2D texture;
        ComPtr<ID3D11Device> device;
        ComPtr<ID3D11DeviceContext> context;
        ComPtr<ID3D11Query> query;
        std::atomic<bool> issued{false};
    };
    struct ConsumerLease {
        explicit ConsumerLease(std::shared_ptr<SamplingFence> f) : fence(std::move(f)) {}
        ~ConsumerLease() {
            if (FAILED(fence->device->GetDeviceRemovedReason())) return;
            fence->context->End(fence->query.Get());
            fence->issued.store(true, std::memory_order_release);
        }
        std::shared_ptr<SamplingFence> fence;
    };
    struct Slot {
        std::shared_ptr<SamplingFence> sampling;
        ComPtr<ID3D11VideoProcessorOutputView> output;
        ComPtr<ID3D11RenderTargetView> target;
        ComPtr<ID3D11Query> blit;
        std::shared_ptr<SurfaceLease> source;
        std::shared_ptr<PackedAyuvInput> packed;
        PackedDrawProof proof;
        UINT width = 0, height = 0;
        bool used = false, rejected = false;

        bool inFlight() const { return source || packed; }
        void publish(const render::AppliedViewport &view, render::SurfaceFrame &out) {
            sampling->issued.store(false, std::memory_order_relaxed);
            out.lease = std::make_shared<ConsumerLease>(sampling);
            out.viewport = view;
            out.texture = sampling->texture;
            used = true;
        }
    };
    std::array<Slot, 4> pool;
    size_t nextSlot = 0;
    Slot *awaiting = nullptr;
    render::FrameMeta pendingMeta;
    render::AppliedViewport pendingViewport;
    using Clock = std::chrono::steady_clock;
    bool timedOut = false;
    HRESULT blitStatus(ID3D11Query *query, Clock::time_point deadline) {
        for (;;) {
            const HRESULT hr = context->GetData(query, nullptr, 0, 0);
            if (hr != S_FALSE) return hr;
            LR_TRY(device->GetDeviceRemovedReason());
            if (Clock::now() >= deadline) {
                timedOut = true;
                return blitTimeout;
            }
            Sleep(1);
        }
    }
    HRESULT retireSources(bool wait) {
        if (timedOut) return blitTimeout;
        const auto deadline = Clock::now() + std::chrono::seconds(2);
        for (auto &slot : pool) {
            if (!slot.inFlight()) continue;
            const HRESULT hr = context->GetData(slot.blit.Get(), nullptr, 0, 0);
            LR_TRY(hr);
            if (hr == S_OK) {
                slot.source.reset();
                slot.packed.reset();
            }
        }
        if (wait) for (auto &slot : pool) {
            if (!slot.inFlight()) continue;
            LR_TRY(blitStatus(slot.blit.Get(), deadline));
            slot.source.reset();
            slot.packed.reset();
        }
        return S_OK;
    }
    HRESULT acquire(UINT width, UINT height, Slot *&slot) {
        if (!allowedOutput(width, height)) return E_INVALIDARG;
        LR_TRY(device->GetDeviceRemovedReason());
        LR_TRY(retireSources(false));
        // The byte comparator supplies its own slot. All published frames
        // use the same pool even when switching between shader and VP.
        if (!slot) {
            for (size_t n = 0; n < pool.size(); ++n) {
                const auto index = (nextSlot + n) % pool.size();
                auto &candidate = pool[index];
                if (&candidate == awaiting || candidate.inFlight()) continue;
                if (candidate.used) {
                    if (!candidate.sampling->issued.load(std::memory_order_acquire)) continue;
                    const HRESULT ready = context->GetData(candidate.sampling->query.Get(), nullptr, 0, 0);
                    LR_TRY(ready);
                    if (ready != S_OK) continue;
                    candidate.used = false;
                }
                nextSlot = (index + 1) % pool.size();
                slot = &candidate;
                break;
            }
            if (!slot) return DXGI_ERROR_WAS_STILL_DRAWING;
        }
        if (!slot->rejected && width == slot->width && height == slot->height) return S_OK;
        *slot = {};
        Slot fresh;
        fresh.width = width;
        fresh.height = height;
        fresh.sampling = std::make_shared<SamplingFence>();
        auto &sampling = *fresh.sampling;
        const uint64_t bytes = uint64_t(width) * height * 4;
        if (!sampling.bytes.reserve(budget, bytes)) {
            shader.releaseIdleUploads();
            for (auto &old : pool) {
                if (&old == awaiting || old.inFlight()) continue;
                if (old.used && (!old.sampling->issued.load(std::memory_order_acquire) ||
                    context->GetData(old.sampling->query.Get(), nullptr, 0, 0) != S_OK)) continue;
                old = {};
            }
            if (!sampling.bytes.reserve(budget, bytes)) return E_OUTOFMEMORY;
        }
        sampling.device = device;
        sampling.context = context;
        D3D11_TEXTURE2D_DESC desc{};
        desc.Width = width;
        desc.Height = height;
        desc.Format = rgbaFormat;
        desc.ArraySize = desc.MipLevels = desc.SampleDesc.Count = 1;
        desc.BindFlags = D3D11_BIND_RENDER_TARGET | D3D11_BIND_SHADER_RESOURCE;
        LR_TRY(device->CreateTexture2D(&desc, nullptr, &sampling.texture));
        const D3D11_QUERY_DESC event{D3D11_QUERY_EVENT, 0};
        LR_TRY(device->CreateQuery(&event, &fresh.blit));
        LR_TRY(device->CreateQuery(&event, &sampling.query));
        *slot = std::move(fresh);
        return S_OK;
    }
    ~State() {
        // A timeout disqualifies this pool for reuse, but does not retire a
        // decoder surface. Drain it on the codec owner thread before the MFT
        // is closed. Device removal cancels outstanding GPU work.
        if (SUCCEEDED(retireSources(true))) return;
        for (auto &slot : pool) {
            if (!slot.inFlight()) continue;
            while (context->GetData(slot.blit.Get(), nullptr, 0, 0) != S_OK &&
                   SUCCEEDED(device->GetDeviceRemovedReason()))
                Sleep(1);
            slot.source.reset();
            slot.packed.reset();
        }
    }
    std::shared_ptr<PixelBudget> budget;
    ComPtr<ID3D11Device> device;
    ComPtr<ID3D11DeviceContext> context;
    PackedAyuvPresenter shader;
    P010Presenter p010;
    ComPtr<ID3D11VideoDevice> video;
    ComPtr<ID3D11VideoContext1> vc;
    ComPtr<ID3D11VideoProcessorEnumerator> formats;
    ComPtr<ID3D11VideoProcessor> processor;
    UINT srcW = 0, srcH = 0, dstW = 0, dstH = 0;

    UINT configuredRate = 0;
    DXGI_COLOR_SPACE_TYPE requestedColor = defaultColor, configuredColor = defaultColor;
    DXGI_FORMAT configuredFormat = DXGI_FORMAT_UNKNOWN;
    HRESULT configure(DXGI_FORMAT format, UINT sw, UINT sh, UINT dw, UINT dh, UINT fps, DXGI_COLOR_SPACE_TYPE requested) {
        if (timedOut) return blitTimeout;
        if (!allowedOutput(dw, dh)) return E_INVALIDARG;
        LR_TRY(device->GetDeviceRemovedReason());
        if (processor && format == configuredFormat && sw == srcW && sh == srcH && dw == dstW && dh == dstH &&
            fps == configuredRate && requested == requestedColor && configuredColor == requested) return S_OK;
        LR_TRY(retireSources(true));
        // Size/rate changes need a new output view, but do not create four
        // extra slots. Keep each old texture and its sampling fence until
        // the scene graph and GPU have both released it.
        for (auto &slot : pool) slot.output.Reset();
        processor.Reset();
        LR_TRY(context.As(&vc));
        LR_TRY(device.As(&video));
        D3D11_VIDEO_PROCESSOR_CONTENT_DESC d{};
        d.InputFrameFormat = D3D11_VIDEO_FRAME_FORMAT_PROGRESSIVE;
        d.InputFrameRate = d.OutputFrameRate = {fps, 1};
        d.InputWidth = sw; d.InputHeight = sh;
        d.OutputWidth = dw; d.OutputHeight = dh;
        d.Usage = D3D11_VIDEO_USAGE_PLAYBACK_NORMAL;
        LR_TRY(video->CreateVideoProcessorEnumerator(&d, formats.ReleaseAndGetAddressOf()));
        if (format == DXGI_FORMAT_AYUV || format == rgbaFormat) {
            UINT flags = 0;
            LR_TRY(formats->CheckVideoProcessorFormat(format, &flags));
            if (!(flags & D3D11_VIDEO_PROCESSOR_FORMAT_SUPPORT_INPUT)) return DXGI_ERROR_UNSUPPORTED;
        }
        ComPtr<ID3D11VideoProcessorEnumerator1> colors;
        LR_TRY(formats.As(&colors));
        BOOL supported = FALSE;
        LR_TRY(colors->CheckVideoProcessorFormatConversion(format, requested, rgbaFormat, dstColor, &supported));
        if (!supported) return DXGI_ERROR_UNSUPPORTED;
        LR_TRY(video->CreateVideoProcessor(formats.Get(), 0, processor.GetAddressOf()));
        vc->VideoProcessorSetOutputAlphaFillMode(processor.Get(), D3D11_VIDEO_PROCESSOR_ALPHA_FILL_MODE_OPAQUE, 0);
        vc->VideoProcessorSetStreamFrameFormat(processor.Get(), 0, d.InputFrameFormat);
        vc->VideoProcessorSetStreamAutoProcessingMode(processor.Get(), 0, FALSE);
        vc->VideoProcessorSetStreamColorSpace1(processor.Get(), 0, requested);
        vc->VideoProcessorSetOutputColorSpace1(processor.Get(), dstColor);
        requestedColor = requested;
        DXGI_COLOR_SPACE_TYPE actualOutput = DXGI_COLOR_SPACE_CUSTOM;
        configuredColor = DXGI_COLOR_SPACE_CUSTOM;
        vc->VideoProcessorGetStreamColorSpace1(processor.Get(), 0, &configuredColor);
        vc->VideoProcessorGetOutputColorSpace1(processor.Get(), &actualOutput);
        if (configuredColor != requestedColor || actualOutput != dstColor) {
            processor.Reset();
            return DXGI_ERROR_UNSUPPORTED;
        }
        srcW = sw; srcH = sh; dstW = dw; dstH = dh;
        configuredRate = fps;
        configuredFormat = format;
        return S_OK;
    }
};

Nv12Presenter::Nv12Presenter(ID3D11Device *device, std::shared_ptr<PixelBudget> budget)
    : state_(std::make_unique<State>(device, std::move(budget))) {}
Nv12Presenter::~Nv12Presenter() = default;

HRESULT Nv12Presenter::checkConversion(DXGI_FORMAT format)
{
    if (format == DXGI_FORMAT_P010) return state_->p010.probe(true);
    if (format == packedFormat) return state_->shader.probe();
    if (!state_->device || !supportedInput(format)) return E_INVALIDARG;
    return state_->configure(format, 1280, 720, 1280, 720, frameRate_, format == rgbaFormat ? dstColor : defaultColor);
}

P010Presenter &Nv12Presenter::p010() { return state_->p010; }

HRESULT Nv12Presenter::retireCompletedBlits()
{
    if (state_->p010.pending()) LR_TRY(state_->p010.retire());
    return state_->retireSources(false);
}

bool Nv12Presenter::hasPendingBlits() const
{
    const auto &s = *state_;
    return s.awaiting || s.p010.pending() ||
           std::any_of(s.pool.begin(), s.pool.end(), [](const auto &slot) { return slot.inFlight(); });
}

HRESULT Nv12Presenter::prepareSDR(const P010Presenter::Frame &frame, float whiteNits, render::SurfaceFrame &out)
{
    if (!frame || out.texture || out.viewport || out.lease) return E_INVALIDARG;
    // Convert every visible sample once. Quick samples only the requested
    // aperture-relative crop. No PQ data ever enters the legacy G22 VP.
    const auto &meta = frame->meta;
    auto plan = planSurfaceBlit(viewport_, {meta.width, meta.height}, DXGI_FORMAT_NV12);
    if (!plan) return E_INVALIDARG;
    plan->useFullAperture();
    auto &s = *state_;
    State::Slot *slot = nullptr;
    LR_TRY(s.acquire(meta.width, meta.height, slot));
    if (!slot->target)
        LR_TRY(s.device->CreateRenderTargetView(slot->sampling->texture.Get(), nullptr, &slot->target));
    LR_TRY(s.p010.drawSDR(frame, whiteNits, slot->target.Get()));
    ++blits_;
    budgetLimited_ = plan->budgetLimited;
    plan->viewport.frame.mediaEpoch = meta.epoch;
    plan->viewport.frame.configId = meta.configId;
    slot->publish(plan->viewport, out);
    out.meta = meta;
    return S_OK;
}

HRESULT Nv12Presenter::uploadPacked(const AyuvReadView &view, QuickSurface &out)
{
    if (out) return E_INVALIDARG;
    LR_TRY(state_->shader.upload(view, out.packed));
    out.encoding = SurfaceEncoding::PackedVuya8;
    return S_OK;
}

HRESULT Nv12Presenter::prepareQuick(const QuickSurface &source, render::FrameMeta meta, render::SurfaceFrame &out)
{
    auto &s = *state_;
    if (s.awaiting) return DXGI_ERROR_WAS_STILL_DRAWING;
    if (source.p010 || source.encoding == SurfaceEncoding::P010) return E_INVALIDARG;
    if (source.encoding != SurfaceEncoding::PackedVuya8) {
        if (source.packed) return E_INVALIDARG;
        return prepare(source.surface, meta, out);
    }
    if (!source.packed || source.surface || out.lease || out.texture || out.viewport ||
        (meta.configId == 0) != (meta.epoch == 0)) return E_INVALIDARG;
    const auto &input = *source.packed;
    const auto plan = planSurfaceBlit(viewport_, QSize(int(input.width), int(input.height)), packedFormat);
    if (!plan) return E_INVALIDARG;
    const UINT w = plan->output.width(), h = plan->output.height();
    State::Slot *slot = nullptr;
    LR_TRY(s.acquire(w, h, slot));
    if (!slot->target)
        LR_TRY(s.device->CreateRenderTargetView(slot->sampling->texture.Get(), nullptr, &slot->target));
    // The upload has already removed the coded aperture.
    LR_TRY(s.shader.draw(input, plan->inputRect({}), w, h, slot->target.Get(), slot->blit.Get(), slot->proof));
    budgetLimited_ = plan->budgetLimited;
    ++blits_;
    slot->packed = source.packed;
    s.awaiting = slot;
    meta.width = input.width;
    meta.height = input.height;
    s.pendingMeta = meta;
    s.pendingViewport = plan->viewport;
    s.pendingViewport.frame.mediaEpoch = meta.epoch;
    s.pendingViewport.frame.configId = meta.configId;
    return S_FALSE;
}

HRESULT Nv12Presenter::pollProof(render::SurfaceFrame &out)
{
    auto &s = *state_;
    if (!s.awaiting || out.lease || out.texture || out.viewport) return E_INVALIDARG;
    auto &slot = *s.awaiting;
    const HRESULT hr = s.shader.poll(slot.proof, slot.blit.Get());
    if (hr == S_FALSE) return hr;
    s.awaiting = nullptr;
    // Failed proofs never receive a consumer lease or a fabricated sampling
    // fence. The producer fence still governs retiring that input.
    slot.rejected = FAILED(hr);
    LR_TRY(hr);
    slot.packed.reset();
    slot.publish(s.pendingViewport, out);
    out.meta = s.pendingMeta;
    return S_OK;
}

void Nv12Presenter::setTargetBounds(UINT width, UINT height)
{
    viewport_ = {};
    viewport_.canvas = QSize(int(width), int(height));
}

HRESULT Nv12Presenter::blit(ID3D11Texture2D *tex, UINT slice, RECT aperture, DXGI_COLOR_SPACE_TYPE color,
                            std::shared_ptr<SurfaceLease> source, render::SurfaceFrame &out)
{
    auto &s = *state_;
    if (!tex || !s.device || out.texture || out.lease || out.viewport) return E_INVALIDARG;
    ComPtr<ID3D11Device> owner;
    tex->GetDevice(owner.GetAddressOf());
    if (owner.Get() != s.device.Get()) return E_INVALIDARG; // same adapter isn't sufficient
    D3D11_TEXTURE2D_DESC src{};
    tex->GetDesc(&src);
    if (!supportedInput(src.Format) || src.MipLevels != 1 || !src.ArraySize || slice >= src.ArraySize ||
        src.SampleDesc.Count != 1 || aperture.left < 0 || aperture.top < 0 ||
        aperture.right <= aperture.left || aperture.bottom <= aperture.top ||
        UINT(aperture.right) > src.Width || UINT(aperture.bottom) > src.Height ||
        (src.Format == DXGI_FORMAT_NV12 && ((src.Width | src.Height | aperture.left | aperture.right |
                                            aperture.top | aperture.bottom) & 1))) return E_INVALIDARG;
    const QSize visible(int(aperture.right - aperture.left), int(aperture.bottom - aperture.top));
    Nv12Blit plan;
    if (source) {
        const auto requested = planNv12Blit(viewport_, visible, src.Format);
        if (!requested) return E_INVALIDARG;
        plan = *requested;
    } else {
        plan.sourceRectPx = {0, 0, visible.width(), visible.height()};
        plan.output = visible;
    }
    // The software decoder has already applied the source matrix and range.
    if (src.Format == rgbaFormat) color = dstColor;
    const HRESULT hr = blitOnce(tex, src, slice, aperture, color, plan, source, out);
    if (SUCCEEDED(hr) || hr == blitTimeout || hr == DXGI_ERROR_WAS_STILL_DRAWING ||
        !source || plan.output == visible) return hr;
    // Drivers may accept the processor format but reject an output view or
    // the actual sub-rectangle at Blt time. Retry once without VP scaling.
    LR_TRY(s.device->GetDeviceRemovedReason());
    plan.useFullAperture();
    return blitOnce(tex, src, slice, aperture, color, plan, std::move(source), out);
}

HRESULT Nv12Presenter::blitOnce(ID3D11Texture2D *tex, const D3D11_TEXTURE2D_DESC &src, UINT slice,
                                RECT aperture, DXGI_COLOR_SPACE_TYPE color, const Nv12Blit &plan,
                                std::shared_ptr<SurfaceLease> source, render::SurfaceFrame &out)
{
    auto &s = *state_;
    const RECT rect = plan.inputRect(aperture);
    const UINT dstW = UINT(plan.output.width()), dstH = UINT(plan.output.height());
    LR_TRY(s.configure(src.Format, src.Width, src.Height, dstW, dstH, frameRate_, color));
    const RECT dest{0, 0, LONG(dstW), LONG(dstH)};
    D3D11_VIDEO_PROCESSOR_INPUT_VIEW_DESC input{};
    input.ViewDimension = D3D11_VPIV_DIMENSION_TEXTURE2D;
    input.Texture2D.ArraySlice = slice;
    ComPtr<ID3D11VideoProcessorInputView> iv;
    LR_TRY(s.video->CreateVideoProcessorInputView(tex, s.formats.Get(), &input, iv.GetAddressOf()));

    State::Slot standalone;
    State::Slot *slot = source ? nullptr : &standalone;
    LR_TRY(s.acquire(dstW, dstH, slot));
    if (!slot->output) {
        D3D11_VIDEO_PROCESSOR_OUTPUT_VIEW_DESC output{};
        output.ViewDimension = D3D11_VPOV_DIMENSION_TEXTURE2D;
        LR_TRY(s.video->CreateVideoProcessorOutputView(slot->sampling->texture.Get(), s.formats.Get(),
                                                      &output, &slot->output));
    }
    s.vc->VideoProcessorSetStreamSourceRect(s.processor.Get(), 0, TRUE, &rect);
    s.vc->VideoProcessorSetStreamDestRect(s.processor.Get(), 0, TRUE, &dest);
    s.vc->VideoProcessorSetOutputTargetRect(s.processor.Get(), TRUE, &dest);
    D3D11_VIDEO_PROCESSOR_STREAM stream{};
    stream.Enable = TRUE;
    stream.pInputSurface = iv.Get();
    LR_TRY(s.vc->VideoProcessorBlt(s.processor.Get(), slot->output.Get(), 0, 1, &stream));
    budgetLimited_ = plan.budgetLimited;
    ++blits_;
    s.context->End(slot->blit.Get());
    if (source) {
        slot->source = std::move(source);
        slot->publish(plan.viewport, out);
    } else {
        LR_TRY(s.blitStatus(slot->blit.Get(), State::Clock::now() + std::chrono::seconds(2)));
        out.texture = slot->sampling->texture;
    }
    return S_OK;
}

HRESULT Nv12Presenter::convert(ID3D11Texture2D *tex, UINT slice, RECT rect, render::Texture2D &rgba)
{
    if (rgba) return E_INVALIDARG;
    render::SurfaceFrame out;
    LR_TRY(blit(tex, slice, rect, defaultColor, {}, out));
    rgba = std::move(out.texture);
    return S_OK;
}

HRESULT Nv12Presenter::prepare(std::shared_ptr<SurfaceLease> source, render::FrameMeta meta,
                              render::SurfaceFrame &out)
{
    if (!source) return E_INVALIDARG;
    const auto &f = source->frame;
    if ((meta.configId == 0) != (meta.epoch == 0) ||
        f.matrix < LR_COLOR_MATRIX_UNKNOWN || f.matrix > LR_COLOR_MATRIX_RGB ||
        f.range < LR_COLOR_RANGE_UNKNOWN || f.range > LR_COLOR_RANGE_FULL ||
        f.width <= 0 || f.height <= 0 || f.x < 0 || f.y < 0 ||
        f.x > INT_MAX - f.width || f.y > INT_MAX - f.height) return E_INVALIDARG;
    LR_TRY(blit(f.texture, f.subresource, {f.x, f.y, f.x+f.width, f.y+f.height},
                resolveSourceColorSpace(f.matrix, f.range), source, out));
    if (f.subresource) ++nonzeroSlices_;
    meta.width = f.width;
    meta.height = f.height;
    out.meta = meta;
    out.viewport->frame.mediaEpoch = meta.epoch;
    out.viewport->frame.configId = meta.configId;
#ifdef LANDREMOTE_RECOVERY_TEST_METADATA
    const TextureViewport probe{out.viewport->layout, out.viewport->sampleRectPx};
    LR_TRY(out.texture->SetPrivateData(viewportGuid, sizeof(probe), &probe));
#endif
    return S_OK;
}

HRESULT Nv12Presenter::present(std::unique_ptr<SurfaceLease> source, render::D3D11SurfaceFeed &feed,
                               render::FrameMeta meta)
{
    render::SurfaceFrame frame;
    LR_TRY(prepare(std::move(source), meta, frame));
    return feed.submit(std::move(frame)) == render::SubmitResult::Queued
        ? S_OK : HRESULT_FROM_WIN32(ERROR_OPERATION_ABORTED);
}

HRESULT Nv12Presenter::queueNext(LRCodec *codec, render::D3D11SurfaceFeed &feed, int64_t &time100ns,
                                 render::FrameMeta meta)
{
    auto source = std::make_unique<SurfaceLease>();
    HRESULT hr = lr_pop_surface(codec, &source->frame);
    if (hr == S_OK) {
        time100ns = source->frame.time_100ns;
        hr = present(std::move(source), feed, meta);
    }
    if (FAILED(hr)) (void)feed.clear();
    return hr;
}
} // namespace landremote::decoder
