#include "p010_presenter.h"
#include "tone_mapping.hpp"
#include "../render/hdr_compositor.hpp"

namespace landremote::decoder {
namespace {
#define LR_GPU(call) do { const HRESULT result = (call); if (FAILED(result)) return result; } while (false)
// Reuse the HDR compositor's PQ inverse, integer loads and chroma phase.
// Its Params cbuffer has an unused source.x in this 1:1 pass.
constexpr char sdrPass[] = R"hlsl(
float4 toneMap(float4 pos : SV_Position) : SV_Target {
    float3 nits = mul(to709, unpack(pos).rgb);
    return float4(mapSDR(nits, whiteNits, source.x), 1);
}
)hlsl";
struct alignas(16) Params {
    render::Rect aperture;
    float source[4], dest[4], white;
};
static_assert(sizeof(Params) == 64);
}

P010Presenter::P010Presenter(ID3D11Device *gpu, std::shared_ptr<PixelBudget> pixels)
    : device_(gpu), budget_(std::move(pixels))
{
    if (gpu) gpu->GetImmediateContext(&context_);
}

P010Presenter::~P010Presenter()
{
    // The MFT owns the source slots. Even after cancellation do not recycle
    // one while a copy is running. Published textures own separate storage.
    for (auto &slot : pool_) {
        if (!slot.source) continue;
        while (context_->GetData(slot.copied.Get(), nullptr, 0, 0) != S_OK &&
               SUCCEEDED(device_->GetDeviceRemovedReason())) Sleep(1);
    }
}

bool P010Presenter::pending() const
{
    for (const auto &slot : pool_) if (slot.source) return true;
    return false;
}

HRESULT P010Presenter::retire()
{
    if (!device_) return E_INVALIDARG;
    LR_GPU(device_->GetDeviceRemovedReason());
    for (auto &slot : pool_) {
        if (!slot.source) continue;
        const HRESULT hr = context_->GetData(slot.copied.Get(), nullptr, 0, 0);
        LR_GPU(hr);
        if (hr == S_OK) slot.source.reset();
    }
    return S_OK;
}

HRESULT P010Presenter::allocate(Slot &slot, UINT width, UINT height)
{
    if (slot.planes && slot.planes->width == width && slot.planes->height == height) return S_OK;
    slot = {};
    auto p = std::make_shared<Planes>();
    if (!p->bytes.reserve(budget_, uint64_t(width) * height * 3)) return E_OUTOFMEMORY;
    p->width = width;
    p->height = height;
    D3D11_TEXTURE2D_DESC desc{};
    desc.Width = width;
    desc.Height = height;
    desc.Format = DXGI_FORMAT_P010;
    desc.MipLevels = desc.ArraySize = desc.SampleDesc.Count = 1;
    desc.BindFlags = D3D11_BIND_SHADER_RESOURCE;
    LR_GPU(device_->CreateTexture2D(&desc, nullptr, &p->texture));
    D3D11_SHADER_RESOURCE_VIEW_DESC plane{};
    plane.ViewDimension = D3D11_SRV_DIMENSION_TEXTURE2D;
    plane.Texture2D.MipLevels = 1;
    plane.Format = DXGI_FORMAT_R16_UINT;
    LR_GPU(device_->CreateShaderResourceView(p->texture.Get(), &plane, &p->y));
    plane.Format = DXGI_FORMAT_R16G16_UINT;
    LR_GPU(device_->CreateShaderResourceView(p->texture.Get(), &plane, &p->uv));
    const D3D11_QUERY_DESC event{D3D11_QUERY_EVENT, 0};
    LR_GPU(device_->CreateQuery(&event, &slot.copied));
    LR_GPU(device_->CreateQuery(&event, &slot.sampled));
    slot.planes = std::move(p);
    return S_OK;
}

HRESULT P010Presenter::probe(bool toneMap)
{
    if (!device_ || device_->GetFeatureLevel() < D3D_FEATURE_LEVEL_11_0) return DXGI_ERROR_UNSUPPORTED;
    Slot test;
    LR_GPU(allocate(test, 128, 64));
    return toneMap ? initializeShader() : S_OK;
}

HRESULT P010Presenter::copy(std::shared_ptr<SurfaceLease> source, render::FrameMeta meta,
                            render::HdrTicket ticket, Frame &out)
{
    if (!source || out || !device_) return E_INVALIDARG;
    const auto &f = source->frame;
    if (!f.texture || f.upload || f.matrix != LR_COLOR_MATRIX_BT2020 || f.range != LR_COLOR_RANGE_LIMITED ||
        f.width < 2 || f.height < 2 || f.width > 3840 || f.height > 2160 || f.x < 0 || f.y < 0 ||
        !meta.configId || !meta.epoch || !meta.seq || meta.receivedNs <= 0 || meta.captureNs ||
        ticket.configId != meta.configId || ticket.epoch != meta.epoch || !ticket.decoderGeneration)
        return E_INVALIDARG;
    D3D11_TEXTURE2D_DESC d{};
    Com<ID3D11Device> owner;
    f.texture->GetDevice(&owner);
    f.texture->GetDesc(&d);
    if (owner.Get() != device_.Get() || d.Format != DXGI_FORMAT_P010 || d.SampleDesc.Count != 1 ||
        d.SampleDesc.Quality || d.MipLevels != 1 || d.Usage != D3D11_USAGE_DEFAULT || d.CPUAccessFlags ||
        f.subresource >= d.ArraySize || d.Width > 4096 || d.Height > 2304 ||
        ((d.Width | d.Height | f.x | f.y | f.width | f.height) & 1) ||
        UINT(f.x) + f.width > d.Width || UINT(f.y) + f.height > d.Height) return E_INVALIDARG;
    LR_GPU(retire());
    for (auto &slot : pool_) {
        if (slot.source || !slot.published.expired()) continue;
        if (slot.planes) {
            // No consumer can submit another read after the shared frame
            // expires. Signal on the producer thread, outside controller locks.
            if (!slot.issued) {
                context_->End(slot.sampled.Get());
                slot.issued = true;
            }
            const HRESULT hr = context_->GetData(slot.sampled.Get(), nullptr, 0, 0);
            LR_GPU(hr);
            if (hr != S_OK) continue;
        }
        LR_GPU(allocate(slot, d.Width, d.Height));
        struct Published {
            render::HdrFrame frame;
            std::shared_ptr<Planes> planes;
        };
        meta.width = f.width;
        meta.height = f.height;
        auto picture = std::make_shared<Published>();
        picture->planes = slot.planes;
        picture->frame = {ticket, meta, {f.x, f.y, f.width, f.height}, slot.planes->texture};
        context_->CopySubresourceRegion(slot.planes->texture.Get(), 0, 0, 0, 0, f.texture, f.subresource, nullptr);
        context_->End(slot.copied.Get());
        slot.source = std::move(source);
        slot.issued = false;
        LR_GPU(device_->GetDeviceRemovedReason());
        out = Frame(picture, &picture->frame);
        slot.published = out;
        return S_OK;
    }
    return DXGI_ERROR_WAS_STILL_DRAWING;
}

HRESULT P010Presenter::initializeShader()
{
    if (params_) return S_OK;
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
    std::string source = std::string(render::hdr::shader) + lrcolor::toneMappingShader + sdrPass;
    Com<ID3DBlob> code;
    auto build = [&](const char *entry, const char *profile) {
        return compile(source.data(), source.size(), nullptr, nullptr, nullptr, entry, profile,
                       D3DCOMPILE_ENABLE_STRICTNESS, 0, &code, nullptr);
    };
    LR_GPU(device_->CreateDeferredContext(0, &commands_));
    LR_GPU(build("fullscreenVS", "vs_5_0"));
    LR_GPU(device_->CreateVertexShader(code->GetBufferPointer(), code->GetBufferSize(), nullptr, &vertex_));
    LR_GPU(build("toneMap", "ps_5_0"));
    LR_GPU(device_->CreatePixelShader(code->GetBufferPointer(), code->GetBufferSize(), nullptr, &pixel_));
    D3D11_BUFFER_DESC desc{};
    desc.ByteWidth = sizeof(Params);
    desc.BindFlags = D3D11_BIND_CONSTANT_BUFFER;
    return device_->CreateBuffer(&desc, nullptr, &params_);
}

HRESULT P010Presenter::drawSDR(const Frame &frame, float whiteNits, ID3D11RenderTargetView *target)
{
    if (!frame || !target || !(whiteNits >= 40 && whiteNits <= 1000)) return E_INVALIDARG;
    const Planes *planes = nullptr;
    for (const auto &slot : pool_)
        if (slot.published.lock() == frame) planes = slot.planes.get();
    if (!planes) return E_INVALIDARG;
    LR_GPU(initializeShader());
    if (white_ != whiteNits) {
        white_ = whiteNits;
        shoulder_ = lrcolor::shoulderParameter(white_);
    }
    const Params p{frame->aperture, {shoulder_}, {}, white_};
    auto *c = commands_.Get();
    c->UpdateSubresource(params_.Get(), 0, nullptr, &p, 0, 0);
    const D3D11_VIEWPORT viewport{0, 0, float(frame->meta.width), float(frame->meta.height), 0, 1};
    c->RSSetViewports(1, &viewport);
    c->OMSetRenderTargets(1, &target, nullptr);
    c->IASetPrimitiveTopology(D3D11_PRIMITIVE_TOPOLOGY_TRIANGLELIST);
    c->VSSetShader(vertex_.Get(), nullptr, 0);
    c->PSSetShader(pixel_.Get(), nullptr, 0);
    c->PSSetConstantBuffers(0, 1, params_.GetAddressOf());
    ID3D11ShaderResourceView *views[] = {planes->y.Get(), planes->uv.Get()};
    c->PSSetShaderResources(0, 2, views);
    c->Draw(3, 0);
    Com<ID3D11CommandList> list;
    LR_GPU(c->FinishCommandList(FALSE, &list));
    context_->ExecuteCommandList(list.Get(), TRUE);
    return device_->GetDeviceRemovedReason();
}
#undef LR_GPU
} // namespace landremote::decoder
