#pragma once

#include <landremote/render/hdr_presenter.h>

#include <d3dcompiler.h>
#include <cmath>
#include <cstring>
#include <limits>
#include <string>

namespace landremote::render::hdr {

using Microsoft::WRL::ComPtr;

// P010 -> one FP16 texel per visible luma sample (linear BT.2020 nits).
// Scale in linear light. The only RGBA8 input is the optional Quick overlay.
constexpr char shader[] = R"hlsl(
cbuffer Params : register(b0) {
    int4 aperture;
    float4 source;
    float4 dest;
    float whiteNits;
};
Texture2D<uint> planeY : register(t0);
Texture2D<uint2> planeUV : register(t1);
Texture2D<float4> linearVideo : register(t2);
Texture2D<float4> overlay : register(t3);
SamplerState linearClamp : register(s0);

float4 fullscreenVS(uint id : SV_VertexID) : SV_Position {
    return float4(id == 1 ? 3 : -1, id == 2 ? -3 : 1, 0, 1);
}

static const float m1 = 2610.0 / 16384.0, m2 = 2523.0 / 32.0;
static const float c1 = 3424.0 / 4096.0, c2 = 2413.0 / 128.0, c3 = 2392.0 / 128.0;
float3 decodePQ(float3 code) {
    float3 p = pow(saturate(code), 1.0 / m2);
    return 10000.0 * pow(max(p - c1, 0.0) / max(c2 - c3 * p, 1e-6), 1.0 / m1);
}
float3 encodePQ(float3 nits) {
    float3 p = pow(saturate(nits / 10000.0), m1);
    return pow((c1 + c2 * p) / (1.0 + c3 * p), m2);
}
float2 chroma(int2 i) {
    i = clamp(i, int2(0, 0), aperture.zw / 2 - 1);
    return float2(planeUV.Load(int3(aperture.xy / 2 + i, 0)) >> 6);
}
float4 unpack(float4 position : SV_Position) : SV_Target {
    int2 p = int2(position.xy);
    float y = (float(planeY.Load(int3(aperture.xy + p, 0)) >> 6) - 64.0) / 876.0;
    // Progressive 4:2:0 chroma centers at luma (2u, 2v + 0.5).
    float2 uv = (float2(p) - float2(0, 0.5)) * 0.5;
    int2 i = int2(floor(uv));
    float2 f = frac(uv);
    float2 cbcr = lerp(lerp(chroma(i), chroma(i + int2(1, 0)), f.x),
                       lerp(chroma(i + int2(0, 1)), chroma(i + 1), f.x), f.y);
    cbcr = (cbcr - 512.0) / 896.0;
    float r = y + 1.4746 * cbcr.y;
    float b = y + 1.8814 * cbcr.x;
    float g = (y - 0.2627 * r - 0.0593 * b) / 0.6780;
    return float4(decodePQ(float3(r, g, b)), 1);
}

float4 compose(float4 position : SV_Position) : SV_Target {
    float2 p = floor(position.xy) - dest.xy;
    float3 video = 0;
    if (all(p >= 0) && all(p < dest.zw)) {
        // Match ClientPxToRemotePx including the two end pixels.
        float2 q = source.xy + p * max(0, source.zw - 1) / max(1, dest.zw - 1);
        video = linearVideo.SampleLevel(linearClamp, (q + 0.5) / aperture.zw, 0).rgb;
    }
    float4 ui = overlay.Load(int3(int2(position.xy), 0));
    float3 s = saturate(ui.rgb / max(ui.a, 1e-5));
    float3 rgb = (s <= 0.04045) ? s / 12.92 : pow((s + 0.055) / 1.055, 2.4);
    const float3x3 to2020 = float3x3(0.627404, 0.329283, 0.043313,
                                     0.069097, 0.919540, 0.011362,
                                     0.016391, 0.088013, 0.895595);
    return float4(encodePQ(lerp(video, mul(to2020, rgb) * whiteNits, ui.a)), 1);
}
)hlsl";

inline bool validLayout(const ViewportLayout &l, FPoint origin, UINT width, UINT height)
{
    auto within = [](FRect r, int w, int h) {
        return r.x >= 0 && r.y >= 0 && r.width > 0 && r.height > 0 &&
               r.x + r.width <= w + 1e-9 && r.y + r.height <= h + 1e-9;
    };
    const auto &dst = l.destRectPx;
    auto pixel = [](double x) { return std::isfinite(x) && x == std::floor(x); };
    return l.revision && l.remoteWidthPx > 0 && l.remoteWidthPx <= 3840 &&
        l.remoteHeightPx > 0 && l.remoteHeightPx <= 2160 && !(l.remoteWidthPx & 1) && !(l.remoteHeightPx & 1) &&
        std::isfinite(l.devicePixelRatio) && l.devicePixelRatio > 0 &&
        within(l.sourceRectPx, l.remoteWidthPx, l.remoteHeightPx) &&
        within(dst, l.canvasWidthPx, l.canvasHeightPx) &&
        pixel(dst.x) && pixel(dst.y) && pixel(dst.width) && pixel(dst.height) &&
        pixel(origin.x) && pixel(origin.y) && origin.x >= 0 && origin.y >= 0 &&
        origin.x + l.canvasWidthPx <= width && origin.y + l.canvasHeightPx <= height;
}

// Kept independent of DXGI so every machine can exercise late completions,
// including reentrant layout and visibility changes during Present.
struct Presentation {
    HdrTicket current;
    ViewportLayout layout;
    FPoint origin;
    bool acknowledged{};
    FrameMeta retained, pending;
    std::optional<PresentedFrame> shown;

    void retire()
    {
        const auto generation = current.outputGeneration;
        *this = {};
        current.outputGeneration = generation;
        current.visibilityGeneration = generation;
    }

    bool activate(std::uint64_t epoch, std::uint32_t configId, std::uint64_t decoderGeneration)
    {
        retire();
        if (!epoch || !configId || !decoderGeneration ||
            current.outputGeneration == (std::numeric_limits<std::uint64_t>::max)()) return false;
        ++current.outputGeneration;
        ++current.visibilityGeneration;
        current.epoch = epoch;
        current.configId = configId;
        current.decoderGeneration = decoderGeneration;
        return true;
    }

    bool matches(const HdrTicket &t) const
    {
        return current.epoch && t.epoch == current.epoch && t.configId == current.configId &&
               t.decoderGeneration == current.decoderGeneration && t.outputGeneration == current.outputGeneration &&
               t.visibilityGeneration == current.visibilityGeneration && t.layoutRevision == current.layoutRevision;
    }

    bool acknowledge(const HdrTicket &t)
    {
        if (acknowledged || !matches(t)) return false;
        acknowledged = true;
        return true;
    }

    bool setLayout(const ViewportLayout &next, FPoint offset, UINT width, UINT height, UINT dpi)
    {
        if (!current.epoch || next.revision <= current.layoutRevision ||
            !validLayout(next, offset, width, height) ||
            std::abs(next.devicePixelRatio * 96 - dpi) > 1e-4) return false;
        shown.reset();
        pending = {};
        current.layoutRevision = next.revision;
        layout = next;
        origin = offset;
        return true;
    }

    bool stage(const HdrFrame *frame)
    {
        if (!acknowledged || !current.layoutRevision || pending.seq) return false;
        const auto &m = frame ? frame->meta : retained;
        if (!m.seq || m.epoch != current.epoch || m.configId != current.configId ||
            m.width != layout.remoteWidthPx || m.height != layout.remoteHeightPx || m.captureNs || m.receivedNs <= 0)
            return false;
        if (frame && (!matches(frame->ticket) || m.seq <= retained.seq)) return false;
        pending = m;
        // A new draw can overwrite the linear image before Present returns.
        // Never pair it with an older receipt after reentrant invalidation.
        if (frame) retained = {};
        return true;
    }

    HRESULT complete(const HdrTicket &t, HRESULT result)
    {
        if (!matches(t) || !pending.seq) return S_FALSE;
        if (result != S_OK) {
            retire();
            return FAILED(result) ? result : S_FALSE;
        }
        retained = pending;
        pending = {};
        shown = PresentedFrame{retained, layout, t.outputGeneration, t.visibilityGeneration,
                               t.layoutRevision, origin};
        return S_OK;
    }
};

class Compositor {
public:
    HRESULT initialize(ID3D11Device *device, std::string *diagnostic = nullptr)
    {
        if (!device || device->GetFeatureLevel() < D3D_FEATURE_LEVEL_11_0 ||
            (device->GetCreationFlags() & D3D11_CREATE_DEVICE_SINGLETHREADED))
            return DXGI_ERROR_UNSUPPORTED;
        device_ = device;
        device->GetImmediateContext(&immediate_);
        HRESULT hr = device->CreateDeferredContext(0, &commands_);
        if (FAILED(hr)) return hr;

        // Delay-load only the OS compiler. No disk shader, includes or search path.
        struct Compiler {
            HMODULE dll = LoadLibraryExW(L"d3dcompiler_47.dll", nullptr, LOAD_LIBRARY_SEARCH_SYSTEM32);
            ~Compiler() { if (dll) FreeLibrary(dll); }
        } compiler;
        if (!compiler.dll) return HRESULT_FROM_WIN32(GetLastError());
        const auto address = GetProcAddress(compiler.dll, "D3DCompile");
        if (!address) return HRESULT_FROM_WIN32(ERROR_PROC_NOT_FOUND);
        decltype(&D3DCompile) compile{};
        static_assert(sizeof(compile) == sizeof(address));
        std::memcpy(&compile, &address, sizeof(compile));
        ComPtr<ID3DBlob> code, errors;
        auto build = [&](const char *entry, const char *profile) {
            const HRESULT result = compile(shader, sizeof(shader) - 1, nullptr, nullptr, nullptr, entry, profile,
                                           D3DCOMPILE_ENABLE_STRICTNESS, 0, &code, &errors);
            if (FAILED(result) && diagnostic && errors)
                diagnostic->assign(static_cast<const char *>(errors->GetBufferPointer()), errors->GetBufferSize());
            return result;
        };
        hr = build("fullscreenVS", "vs_5_0");
        if (FAILED(hr)) return hr;
        hr = device->CreateVertexShader(code->GetBufferPointer(), code->GetBufferSize(), nullptr, &vertex_);
        if (FAILED(hr)) return hr;
        auto pixel = [&](const char *entry, ComPtr<ID3D11PixelShader> &out) {
            HRESULT result = build(entry, "ps_5_0");
            if (FAILED(result)) return result;
            return device->CreatePixelShader(code->GetBufferPointer(), code->GetBufferSize(), nullptr, &out);
        };
        hr = pixel("unpack", unpack_);
        if (FAILED(hr)) return hr;
        hr = pixel("compose", compose_);
        if (FAILED(hr)) return hr;
        D3D11_BUFFER_DESC cb{};
        cb.ByteWidth = sizeof(Params);
        cb.BindFlags = D3D11_BIND_CONSTANT_BUFFER;
        hr = device->CreateBuffer(&cb, nullptr, &params_);
        if (FAILED(hr)) return hr;
        D3D11_SAMPLER_DESC sampler{};
        sampler.AddressU = sampler.AddressV = sampler.AddressW = D3D11_TEXTURE_ADDRESS_CLAMP;
        sampler.Filter = D3D11_FILTER_MIN_MAG_LINEAR_MIP_POINT;
        sampler.ComparisonFunc = D3D11_COMPARISON_NEVER;
        return device->CreateSamplerState(&sampler, &linear_);
    }

    // Null frame redraws the last FP16 image. No decoder surface is retained.
    HRESULT draw(ID3D11Texture2D *target, const ViewportLayout &l, FPoint origin, float white,
                 const HdrFrame *frame, ID3D11Texture2D *ui, SamplingDone &done)
    {
        D3D11_TEXTURE2D_DESC out{};
        if (!device_ || !target || done || !(white >= 40 && white <= 1000)) return E_INVALIDARG;
        target->GetDesc(&out);
        if (out.Format != DXGI_FORMAT_R10G10B10A2_UNORM || out.SampleDesc.Count != 1 ||
            !validLayout(l, origin, out.Width, out.Height)) return E_INVALIDARG;
        ComPtr<ID3D11RenderTargetView> rtv;
        HRESULT hr = device_->CreateRenderTargetView(target, nullptr, &rtv);
        if (FAILED(hr)) return hr;
        ComPtr<ID3D11ShaderResourceView> y, uv, hud;
        if (ui) {
            D3D11_TEXTURE2D_DESC u{};
            ui->GetDesc(&u);
            if (!sampleable(ui, u) || u.Format != DXGI_FORMAT_R8G8B8A8_UNORM ||
                u.Width != out.Width || u.Height != out.Height) return E_INVALIDARG;
            hr = device_->CreateShaderResourceView(ui, nullptr, &hud);
            if (FAILED(hr)) return hr;
        }
        const int w = l.remoteWidthPx, h = l.remoteHeightPx;
        if (frame) {
            const Rect a = frame->aperture;
            if (!frame->p010 || a.x < 0 || a.y < 0 || ((a.x | a.y) & 1) || a.width != w || a.height != h ||
                frame->meta.width != w || frame->meta.height != h) return E_INVALIDARG;
            D3D11_TEXTURE2D_DESC t{};
            frame->p010->GetDesc(&t);
            if (!sampleable(frame->p010.Get(), t) || t.Format != DXGI_FORMAT_P010 ||
                UINT(a.x) + w > t.Width || UINT(a.y) + h > t.Height) return E_INVALIDARG;
            D3D11_SHADER_RESOURCE_VIEW_DESC plane{};
            plane.ViewDimension = D3D11_SRV_DIMENSION_TEXTURE2D;
            plane.Texture2D.MipLevels = 1;
            plane.Format = DXGI_FORMAT_R16_UINT;
            hr = device_->CreateShaderResourceView(frame->p010.Get(), &plane, &y);
            if (FAILED(hr)) return hr;
            plane.Format = DXGI_FORMAT_R16G16_UINT;
            hr = device_->CreateShaderResourceView(frame->p010.Get(), &plane, &uv);
            if (FAILED(hr)) return hr;
            hr = ensureLinear(w, h);
            if (FAILED(hr)) return hr;
        } else if (!video_ || width_ != w || height_ != h) {
            return E_UNEXPECTED;
        }
        ComPtr<ID3D11Query> completed;
        D3D11_QUERY_DESC event{D3D11_QUERY_EVENT, 0};
        hr = device_->CreateQuery(&event, &completed);
        if (FAILED(hr)) return hr;
        const auto &s = l.sourceRectPx, &dst = l.destRectPx;
        const Params p{frame ? frame->aperture : Rect{0, 0, w, h},
                       {float(s.x), float(s.y), float(s.width), float(s.height)},
                       {float(dst.x + origin.x), float(dst.y + origin.y), float(dst.width), float(dst.height)}, white};
        auto *c = commands_.Get();
        c->UpdateSubresource(params_.Get(), 0, nullptr, &p, 0, 0);
        c->IASetPrimitiveTopology(D3D11_PRIMITIVE_TOPOLOGY_TRIANGLELIST);
        c->VSSetShader(vertex_.Get(), nullptr, 0);
        c->PSSetConstantBuffers(0, 1, params_.GetAddressOf());
        c->PSSetSamplers(0, 1, linear_.GetAddressOf());
        auto pass = [c](ID3D11PixelShader *ps, UINT width, UINT height, ID3D11RenderTargetView *view,
                        UINT start, ID3D11ShaderResourceView *first, ID3D11ShaderResourceView *second) {
            D3D11_VIEWPORT viewport{0, 0, float(width), float(height), 0, 1};
            c->RSSetViewports(1, &viewport);
            c->OMSetRenderTargets(1, &view, nullptr);
            c->PSSetShader(ps, nullptr, 0);
            ID3D11ShaderResourceView *inputs[]{first, second};
            c->PSSetShaderResources(start, 2, inputs);
            c->Draw(3, 0);
            ID3D11ShaderResourceView *empty[2]{};
            c->PSSetShaderResources(start, 2, empty);
            c->OMSetRenderTargets(0, nullptr, nullptr);
        };
        if (frame) pass(unpack_.Get(), w, h, videoTarget_.Get(), 0, y.Get(), uv.Get());
        pass(compose_.Get(), out.Width, out.Height, rtv.Get(), 2, video_.Get(), hud.Get());
        ComPtr<ID3D11CommandList> list;
        hr = c->FinishCommandList(FALSE, &list);
        if (FAILED(hr)) return hr;
        // Restore the shared Quick context. Completion, not Present, releases
        // the producer's last GPU read dependency.
        immediate_->ExecuteCommandList(list.Get(), TRUE);
        immediate_->End(completed.Get());
        done = std::move(completed);
        return device_->GetDeviceRemovedReason();
    }

    void discard()
    {
        video_.Reset();
        videoTarget_.Reset();
        width_ = height_ = 0;
    }

private:
    struct alignas(16) Params {
        Rect aperture;
        float source[4], dest[4], white;
    };
    static_assert(sizeof(Params) == 64);
    bool sampleable(ID3D11Texture2D *texture, const D3D11_TEXTURE2D_DESC &t) const
    {
        ComPtr<ID3D11Device> owner;
        texture->GetDevice(&owner);
        return owner.Get() == device_.Get() && t.MipLevels == 1 && t.ArraySize == 1 &&
               t.SampleDesc.Count == 1 && !t.SampleDesc.Quality && !t.CPUAccessFlags && !t.MiscFlags &&
               (t.BindFlags & D3D11_BIND_SHADER_RESOURCE) && !(t.BindFlags & D3D11_BIND_DECODER);
    }
    HRESULT ensureLinear(int w, int h)
    {
        if (width_ == w && height_ == h) return S_OK;
        discard();
        D3D11_TEXTURE2D_DESC d{};
        d.Width = w;
        d.Height = h;
        d.Format = DXGI_FORMAT_R16G16B16A16_FLOAT;
        d.SampleDesc.Count = d.MipLevels = d.ArraySize = 1;
        d.BindFlags = D3D11_BIND_SHADER_RESOURCE | D3D11_BIND_RENDER_TARGET;
        ComPtr<ID3D11Texture2D> texture;
        HRESULT hr = device_->CreateTexture2D(&d, nullptr, &texture);
        if (FAILED(hr)) return hr;
        hr = device_->CreateRenderTargetView(texture.Get(), nullptr, &videoTarget_);
        if (FAILED(hr)) return hr;
        hr = device_->CreateShaderResourceView(texture.Get(), nullptr, &video_);
        if (FAILED(hr)) return hr;
        width_ = w;
        height_ = h;
        return S_OK;
    }

    int width_{}, height_{};
    ComPtr<ID3D11Device> device_;
    ComPtr<ID3D11DeviceContext> immediate_, commands_;
    ComPtr<ID3D11VertexShader> vertex_;
    ComPtr<ID3D11PixelShader> unpack_, compose_;
    ComPtr<ID3D11Buffer> params_;
    ComPtr<ID3D11SamplerState> linear_;
    ComPtr<ID3D11ShaderResourceView> video_;
    ComPtr<ID3D11RenderTargetView> videoTarget_;
};

} // namespace landremote::render::hdr
