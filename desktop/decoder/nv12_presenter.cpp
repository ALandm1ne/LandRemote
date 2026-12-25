#include "nv12_presenter.h"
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
constexpr HRESULT blitTimeout = HRESULT_FROM_WIN32(ERROR_TIMEOUT);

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

std::optional<Nv12Blit> planNv12Blit(const ViewportRequest &request, QSize frame, DXGI_FORMAT format)
{
    if (!supportedInput(format)) return {};
    const int alignment = format == DXGI_FORMAT_NV12 ? 2 : 1;
    if (frame.isEmpty() || frame.width() % alignment || frame.height() % alignment) return {};
    const auto layout = request.layoutFor(frame);
    const auto blit = render::ComputeBlitSource(layout, alignment);
    if (!blit) return {};
    auto crop = blit->sourceRectPx;
    auto sample = blit->sampleRectPx;
    QSize output;
    if (layout.mode == render::ScaleMode::Fit) {
        const auto &dest = layout.destRectPx;
        output = dest.width >= 2 && dest.height >= 2 && dest.width <= 8192 && dest.height <= 8192
            ? QSize(int(dest.width), int(dest.height)) : frame;
        sample = {0, 0, double(output.width()), double(output.height())};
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
    return Nv12Blit{crop, output, {layout, sample}};
}

struct Nv12Presenter::State {
    explicit State(ID3D11Device *gpu) : device(gpu) {}
    struct SamplingFence {
        ComPtr<ID3D11DeviceContext> context;
        ComPtr<ID3D11Query> query;
        std::atomic<bool> issued{false};
    };
    struct ConsumerLease {
        explicit ConsumerLease(std::shared_ptr<SamplingFence> f) : fence(std::move(f)) {}
        ~ConsumerLease() {
            fence->context->End(fence->query.Get());
            fence->issued.store(true, std::memory_order_release);
        }
        std::shared_ptr<SamplingFence> fence;
    };
    struct Slot {
        render::Texture2D texture;
        ComPtr<ID3D11VideoProcessorOutputView> output;
        ComPtr<ID3D11Query> blit;
        std::shared_ptr<SamplingFence> sampling;
        std::shared_ptr<SurfaceLease> source;
        bool used = false;
    };
    std::array<Slot, 4> pool;
    size_t nextSlot = 0;
    using Clock = std::chrono::steady_clock;
    bool timedOut = false;
    HRESULT blitStatus(ID3D11Query *query, bool wait) {
        const auto deadline = wait ? Clock::now() + std::chrono::seconds(2) : Clock::time_point{};
        for (;;) {
            const HRESULT hr = context->GetData(query, nullptr, 0, 0);
            if (!wait || hr != S_FALSE) return hr;
            LR_TRY(device->GetDeviceRemovedReason());
            if (Clock::now() >= deadline) {
                timedOut = true;
                return blitTimeout;
            }
            Sleep(1);
        }
    }
    HRESULT retireSources(bool wait) {
        for (auto &slot : pool) {
            if (!slot.source) continue;
            const HRESULT hr = blitStatus(slot.blit.Get(), wait);
            // Never recycle an unfinished slot. Recovery tears down this
            // pool and its decoder together on a failed wait.
            LR_TRY(hr);
            if (hr == S_OK) slot.source.reset();
        }
        return S_OK;
    }
    ~State() { if (!timedOut) retireSources(true); }
    ComPtr<ID3D11Device> device;
    ComPtr<ID3D11DeviceContext3> context;
    ComPtr<ID3D11VideoDevice> video;
    ComPtr<ID3D11VideoContext1> vc;
    ComPtr<ID3D11VideoProcessorEnumerator> formats;
    ComPtr<ID3D11VideoProcessor> processor;
    UINT srcW = 0, srcH = 0, dstW = 0, dstH = 0;

    UINT configuredRate = 0;
    DXGI_COLOR_SPACE_TYPE configuredColor = defaultColor;
    DXGI_FORMAT configuredFormat = DXGI_FORMAT_UNKNOWN;
    HRESULT configure(DXGI_FORMAT format, UINT sw, UINT sh, UINT dw, UINT dh, UINT fps, DXGI_COLOR_SPACE_TYPE requested) {
        if (processor && format == configuredFormat && sw == srcW && sh == srcH && dw == dstW && dh == dstH &&
            fps == configuredRate && requested == configuredColor) return S_OK;
        LR_TRY(retireSources(true));
        pool = {}; // outstanding nodes retain their own texture, never reused by the new generation
        processor.Reset();
        ComPtr<ID3D11DeviceContext> immediate;
        device->GetImmediateContext(immediate.GetAddressOf());
        LR_TRY(immediate.As(&context));
        LR_TRY(immediate.As(&vc));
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
        auto srcColor = requested;
        LR_TRY(colors->CheckVideoProcessorFormatConversion(format, srcColor, rgbaFormat, dstColor, &supported));
        if (!supported && format != rgbaFormat && srcColor != defaultColor) {
            srcColor = defaultColor;
            LR_TRY(colors->CheckVideoProcessorFormatConversion(format, srcColor, rgbaFormat, dstColor, &supported));
        }
        if (!supported) return DXGI_ERROR_UNSUPPORTED;
        LR_TRY(video->CreateVideoProcessor(formats.Get(), 0, processor.GetAddressOf()));
        vc->VideoProcessorSetOutputAlphaFillMode(processor.Get(), D3D11_VIDEO_PROCESSOR_ALPHA_FILL_MODE_OPAQUE, 0);
        vc->VideoProcessorSetStreamFrameFormat(processor.Get(), 0, d.InputFrameFormat);
        vc->VideoProcessorSetStreamAutoProcessingMode(processor.Get(), 0, FALSE);
        vc->VideoProcessorSetStreamColorSpace1(processor.Get(), 0, srcColor);
        vc->VideoProcessorSetOutputColorSpace1(processor.Get(), dstColor);
        srcW = sw; srcH = sh; dstW = dw; dstH = dh;
        configuredRate = fps;
        configuredFormat = format;
        configuredColor = requested;
        return S_OK;
    }
};

Nv12Presenter::Nv12Presenter(ID3D11Device *device) : state_(std::make_unique<State>(device)) {}
Nv12Presenter::~Nv12Presenter() = default;

HRESULT Nv12Presenter::checkConversion(DXGI_FORMAT format)
{
    if (!state_->device || !supportedInput(format)) return E_INVALIDARG;
    return state_->configure(format, 1280, 720, 1280, 720, frameRate_, format == rgbaFormat ? dstColor : defaultColor);
}

HRESULT Nv12Presenter::retireCompletedBlits() { return state_->retireSources(false); }

void Nv12Presenter::setTargetBounds(UINT width, UINT height)
{
    viewport_ = {};
    viewport_.canvas = QSize(int(width), int(height));
}

HRESULT Nv12Presenter::blit(ID3D11Texture2D *tex, UINT slice, RECT rect, DXGI_COLOR_SPACE_TYPE color, render::Texture2D &rgba,
                            std::shared_ptr<SurfaceLease> source, std::shared_ptr<void> &lease)
{
    auto &s = *state_;
    if (!tex || !s.device || rgba) return E_INVALIDARG;
    ComPtr<ID3D11Device> owner;
    tex->GetDevice(owner.GetAddressOf());
    if (owner.Get() != s.device.Get()) return E_INVALIDARG; // same adapter isn't sufficient
    D3D11_TEXTURE2D_DESC src{};
    tex->GetDesc(&src);
    if (!supportedInput(src.Format) || src.MipLevels != 1 || slice >= src.ArraySize || src.SampleDesc.Count != 1 ||
        rect.left < 0 || rect.top < 0 || rect.right <= rect.left || rect.bottom <= rect.top ||
        UINT(rect.right) > src.Width || UINT(rect.bottom) > src.Height ||
        (src.Format == DXGI_FORMAT_NV12 && ((rect.left | rect.right | rect.top | rect.bottom) & 1))) return E_INVALIDARG;
    const UINT srcVisW = UINT(rect.right - rect.left), srcVisH = UINT(rect.bottom - rect.top);
    UINT dstW = srcVisW, dstH = srcVisH;
    const RECT aperture = rect;
    TextureViewport viewport;
    if (source) {
        const auto plan = planNv12Blit(viewport_, QSize(int(srcVisW), int(srcVisH)), src.Format);
        if (!plan) return E_INVALIDARG;
        const auto &crop = plan->sourceRectPx;
        rect = {aperture.left + crop.x, aperture.top + crop.y,
                aperture.left + crop.x + crop.width, aperture.top + crop.y + crop.height};
        dstW = UINT(plan->output.width());
        dstH = UINT(plan->output.height());
        viewport = plan->viewport;
    }
    // The software decoder has already applied the source matrix and range.
    if (src.Format == rgbaFormat) color = dstColor;
    const HRESULT cfg = s.configure(src.Format, src.Width, src.Height, dstW, dstH, frameRate_, color);
    if (cfg == blitTimeout) return cfg; // A different output size cannot fix a stalled fence.
    if (FAILED(cfg) && (dstW != srcVisW || dstH != srcVisH)) {
        LR_TRY(s.device->GetDeviceRemovedReason());
        // A device may decline a particular output size. A full-aperture
        // 1:1 GPU conversion still lets Quick sample the identical crop.
        rect = aperture;
        viewport.sampleRectPx = viewport.layout.sourceRectPx;
        dstW = srcVisW;
        dstH = srcVisH;
        LR_TRY(s.configure(src.Format, src.Width, src.Height, dstW, dstH, frameRate_, color));
    } else {
        LR_TRY(cfg);
    }
    const RECT dest{0, 0, LONG(dstW), LONG(dstH)};
    D3D11_VIDEO_PROCESSOR_INPUT_VIEW_DESC input{};
    input.ViewDimension = D3D11_VPIV_DIMENSION_TEXTURE2D;
    input.Texture2D.ArraySlice = slice;
    ComPtr<ID3D11VideoProcessorInputView> iv;
    LR_TRY(s.video->CreateVideoProcessorInputView(tex, s.formats.Get(), &input, iv.GetAddressOf()));

    D3D11_TEXTURE2D_DESC dst{};
    dst.Width = dstW; dst.Height = dstH;
    dst.Format = rgbaFormat;
    dst.ArraySize = dst.MipLevels = dst.SampleDesc.Count = 1;
    dst.BindFlags = D3D11_BIND_RENDER_TARGET | D3D11_BIND_SHADER_RESOURCE;
    LR_TRY(s.retireSources(false));
    // The byte comparator returns an independently owned texture to its caller.
    State::Slot standalone;
    auto *slot = &standalone;
    if (source) {
        slot = nullptr;
        for (size_t n = 0; n < s.pool.size(); ++n) {
            const auto index = (s.nextSlot+n) % s.pool.size();
            auto &candidate = s.pool[index];
            if (candidate.source) continue;
            if (candidate.used) {
                // All draws referencing this slot have been submitted on the same
                // immediate context before the scene graph releases its lease.
                if (!candidate.sampling->issued.load(std::memory_order_acquire)) continue;
                HRESULT ready = s.context->GetData(candidate.sampling->query.Get(), nullptr, 0, 0);
                LR_TRY(ready);
                if (ready != S_OK) continue;
            }
            s.nextSlot = (index+1) % s.pool.size();
            slot = &candidate;
            break;
        }
        if (!slot) return DXGI_ERROR_WAS_STILL_DRAWING;
    }
    if (!slot->texture) {
        State::Slot fresh;
        LR_TRY(s.device->CreateTexture2D(&dst, nullptr, fresh.texture.GetAddressOf()));
        D3D11_VIDEO_PROCESSOR_OUTPUT_VIEW_DESC output{};
        output.ViewDimension = D3D11_VPOV_DIMENSION_TEXTURE2D;
        LR_TRY(s.video->CreateVideoProcessorOutputView(fresh.texture.Get(), s.formats.Get(),
                                                      &output, fresh.output.GetAddressOf()));
        D3D11_QUERY_DESC event{D3D11_QUERY_EVENT, 0};
        LR_TRY(s.device->CreateQuery(&event, fresh.blit.GetAddressOf()));
        fresh.sampling = std::make_shared<State::SamplingFence>();
        fresh.sampling->context = s.context;
        LR_TRY(s.device->CreateQuery(&event, fresh.sampling->query.GetAddressOf()));
        *slot = std::move(fresh);
    }
    if (source)
        LR_TRY(slot->texture->SetPrivateData(viewportGuid, sizeof(viewport), &viewport));
    s.vc->VideoProcessorSetStreamSourceRect(s.processor.Get(), 0, TRUE, &rect);
    s.vc->VideoProcessorSetStreamDestRect(s.processor.Get(), 0, TRUE, &dest);
    s.vc->VideoProcessorSetOutputTargetRect(s.processor.Get(), TRUE, &dest);
    D3D11_VIDEO_PROCESSOR_STREAM stream{};
    stream.Enable = TRUE;
    stream.pInputSurface = iv.Get();
    LR_TRY(s.vc->VideoProcessorBlt(s.processor.Get(), slot->output.Get(), 0, 1, &stream));
    ++blits_;
    s.context->End(slot->blit.Get());
    if (source) {
        slot->source = std::move(source);
        slot->sampling->issued.store(false, std::memory_order_relaxed);
        lease = std::make_shared<State::ConsumerLease>(slot->sampling);
        slot->used = true;
    } else {
        LR_TRY(s.blitStatus(slot->blit.Get(), true));
    }
    rgba = slot->texture;
    return S_OK;
}

HRESULT Nv12Presenter::convert(ID3D11Texture2D *tex, UINT slice, RECT rect, render::Texture2D &rgba)
{
    std::shared_ptr<void> lease;
    return blit(tex, slice, rect, defaultColor, rgba, {}, lease);
}

HRESULT Nv12Presenter::prepare(std::shared_ptr<SurfaceLease> source, render::FrameMeta meta,
                              render::SurfaceFrame &out)
{
    if (!source) return E_INVALIDARG;
    const auto &f = source->frame;
    if (f.width <= 0 || f.height <= 0 || f.x < 0 || f.y < 0 ||
        f.x > INT_MAX - f.width || f.y > INT_MAX - f.height) return E_INVALIDARG;
    LR_TRY(blit(f.texture, f.subresource, {f.x, f.y, f.x+f.width, f.y+f.height},
                resolveSourceColorSpace(f.matrix, f.range), out.texture, source, out.lease));
    if (f.subresource) ++nonzeroSlices_;
    meta.width = f.width;
    meta.height = f.height;
    out.meta = meta;
    return S_OK;
}

HRESULT Nv12Presenter::present(std::unique_ptr<SurfaceLease> source, render::D3D11SurfaceFeed &feed,
                               render::FrameMeta meta)
{
    render::SurfaceFrame frame;
    LR_TRY(prepare(std::move(source), meta, frame));
    return feed.submit(std::move(frame.texture), frame.meta, std::move(frame.lease)) == render::SubmitResult::Queued
        ? S_OK : HRESULT_FROM_WIN32(ERROR_OPERATION_ABORTED);
}

HRESULT Nv12Presenter::queueNext(LRCodec *codec, render::D3D11SurfaceFeed &feed, int64_t &time100ns)
{
    auto source = std::make_unique<SurfaceLease>();
    HRESULT hr = lr_pop_surface(codec, &source->frame);
    if (hr == S_OK) {
        time100ns = source->frame.time_100ns;
        hr = present(std::move(source), feed, {});
    }
    if (FAILED(hr)) (void)feed.clear();
    return hr;
}
} // namespace landremote::decoder
