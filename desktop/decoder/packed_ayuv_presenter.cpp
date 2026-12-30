#include "packed_ayuv_presenter.h"
#include "shaders/packed_ayuv_dxbc.h"
#include <d3d10.h>
#include <utility>

namespace landremote::decoder {
using Microsoft::WRL::ComPtr;
namespace {
#define LR_TRY(op) do { const HRESULT result = (op); if (FAILED(result)) return result; } while (false)
using Clock = std::chrono::steady_clock;
constexpr auto packed = DXGI_FORMAT_R8G8B8A8_UINT;
constexpr auto rgba = DXGI_FORMAT_R8G8B8A8_UNORM;
struct alignas(16) ConvertParams {
    int32_t k0[4], k1[4], crop[4];
    uint32_t flags[4];
};
static_assert(sizeof(ConvertParams) == 64);
}

PackedAyuvPresenter::PackedAyuvPresenter(ID3D11Device *device, std::shared_ptr<PixelBudget> budget)
    : budget_(std::move(budget)), device_(device) {}
PackedAyuvPresenter::~PackedAyuvPresenter() = default;

HRESULT PackedAyuvPresenter::probe()
{
    if (status_ == E_PENDING) {
        status_ = initialize();
        if (status_ == S_OK) status_ = smokeTest();
    }
    return status_;
}

HRESULT PackedAyuvPresenter::initialize()
{
    if (!device_ || !budget_) return E_INVALIDARG;
    LR_TRY(device_->GetDeviceRemovedReason());
    if (device_->GetFeatureLevel() < D3D_FEATURE_LEVEL_11_0 ||
        (device_->GetCreationFlags() & D3D11_CREATE_DEVICE_SINGLETHREADED))
        return DXGI_ERROR_UNSUPPORTED;
    ComPtr<IDXGIDevice> dxgi;
    ComPtr<IDXGIAdapter> adapter;
    ComPtr<IDXGIAdapter1> adapter1;
    DXGI_ADAPTER_DESC1 info{};
    LR_TRY(device_.As(&dxgi));
    LR_TRY(dxgi->GetAdapter(&adapter));
    LR_TRY(adapter.As(&adapter1));
    LR_TRY(adapter1->GetDesc1(&info));
    if (info.Flags & DXGI_ADAPTER_FLAG_SOFTWARE) return DXGI_ERROR_UNSUPPORTED;
    LR_TRY(device_.As(&guard_));
    if (!guard_->GetMultithreadProtected()) return DXGI_ERROR_UNSUPPORTED;

    const auto require = [&](DXGI_FORMAT format, UINT flags) -> HRESULT {
        UINT actual = 0;
        LR_TRY(device_->CheckFormatSupport(format, &actual));
        return (actual & flags) == flags ? S_OK : DXGI_ERROR_UNSUPPORTED;
    };
    LR_TRY(require(packed, D3D11_FORMAT_SUPPORT_TEXTURE2D | D3D11_FORMAT_SUPPORT_SHADER_LOAD));
    LR_TRY(require(rgba, D3D11_FORMAT_SUPPORT_TEXTURE2D | D3D11_FORMAT_SUPPORT_RENDER_TARGET |
                         D3D11_FORMAT_SUPPORT_SHADER_SAMPLE));
    device_->GetImmediateContext(&immediate_);
    LR_TRY(device_->CreateDeferredContext(0, &deferred_));
    LR_TRY(device_->CreateVertexShader(shaders::packedAyuvVS, sizeof(shaders::packedAyuvVS), nullptr, &vs_));
    LR_TRY(device_->CreatePixelShader(shaders::packedAyuvPS, sizeof(shaders::packedAyuvPS), nullptr, &ps_));
    D3D11_BUFFER_DESC buffer{};
    buffer.ByteWidth = sizeof(ConvertParams);
    buffer.BindFlags = D3D11_BIND_CONSTANT_BUFFER;
    LR_TRY(device_->CreateBuffer(&buffer, nullptr, &params_));
    D3D11_RASTERIZER_DESC raster{};
    raster.FillMode = D3D11_FILL_SOLID;
    raster.CullMode = D3D11_CULL_NONE;
    raster.DepthClipEnable = TRUE;
    LR_TRY(device_->CreateRasterizerState(&raster, &rasterizer_));
    D3D11_DEPTH_STENCIL_DESC depth{};
    depth.DepthFunc = D3D11_COMPARISON_ALWAYS;
    return device_->CreateDepthStencilState(&depth, &noDepth_);
}

// Run once at selection time. Only this probe waits for a draw. Normal
// publication uses poll() on subsequent worker turns.
HRESULT PackedAyuvPresenter::smokeTest()
{
    const uint8_t pixels[16] = {128,128,16,0, 128,128,235,0, 240,102,63,0, 118,240,32,0};
    std::shared_ptr<PackedAyuvInput> input;
    LR_TRY(upload({pixels, 8, 2, 2, 0, 0, 2, 2}, input));
    PixelReservation bytes;
    if (!bytes.reserve(budget_, 16)) return E_OUTOFMEMORY;
    D3D11_TEXTURE2D_DESC desc{};
    desc.Width = desc.Height = 2;
    desc.MipLevels = desc.ArraySize = desc.SampleDesc.Count = 1;
    desc.Format = rgba;
    desc.BindFlags = D3D11_BIND_RENDER_TARGET | D3D11_BIND_SHADER_RESOURCE;
    ComPtr<ID3D11Texture2D> target;
    ComPtr<ID3D11RenderTargetView> rtv;
    ComPtr<ID3D11Query> producer;
    D3D11_QUERY_DESC event{D3D11_QUERY_EVENT, 0};
    LR_TRY(device_->CreateTexture2D(&desc, nullptr, &target));
    LR_TRY(device_->CreateRenderTargetView(target.Get(), nullptr, &rtv));
    LR_TRY(device_->CreateQuery(&event, &producer));
    PackedDrawProof proof;
    LR_TRY(draw(*input, {0,0,2,2}, 2, 2, rtv.Get(), producer.Get(), proof, true));
    for (;;) {
        const HRESULT hr = poll(proof, producer.Get());
        if (hr != S_FALSE) return hr;
        Sleep(1);
    }
}

void PackedAyuvPresenter::releaseIdleUploads()
{
    for (auto &input : inputs_)
        if (input.use_count() == 1) input.reset();
}

HRESULT PackedAyuvPresenter::upload(const AyuvReadView &view, std::shared_ptr<PackedAyuvInput> &out)
{
    if (status_ != S_OK) return status_;
    if (out || !validAyuvView(view)) return E_INVALIDARG;
    LR_TRY(device_->GetDeviceRemovedReason());
    for (auto &slot : inputs_) {
        // Only the worker releases input leases. The pool owns one reference.
        if (slot && slot.use_count() != 1) continue;
        if (!slot || slot->width != view.width || slot->height != view.height) {
            slot.reset();
            auto next = std::make_shared<PackedAyuvInput>();
            const uint64_t bytes = uint64_t(view.width) * view.height * 4;
            if (!next->bytes.reserve(budget_, bytes)) {
                releaseIdleUploads();
                if (!next->bytes.reserve(budget_, bytes)) return E_OUTOFMEMORY;
            }
            D3D11_TEXTURE2D_DESC desc{};
            desc.Width = next->width = view.width;
            desc.Height = next->height = view.height;
            desc.MipLevels = desc.ArraySize = desc.SampleDesc.Count = 1;
            desc.Format = packed;
            desc.BindFlags = D3D11_BIND_SHADER_RESOURCE;
            LR_TRY(device_->CreateTexture2D(&desc, nullptr, &next->texture));
            LR_TRY(device_->CreateShaderResourceView(next->texture.Get(), nullptr, &next->srv));
            slot = std::move(next);
        }
        slot->matrix = view.matrix;
        slot->range = view.range;
        slot->bottomUp = view.pitch < 0;
        const UINT firstRow = view.top + (slot->bottomUp ? view.height - 1 : 0);
        const auto *first = view.scan0 + std::ptrdiff_t(firstRow) * view.pitch + 4 * view.left;
        immediate_->UpdateSubresource(slot->texture.Get(), 0, nullptr, first,
                                      UINT(slot->bottomUp ? -view.pitch : view.pitch), 0);
        LR_TRY(device_->GetDeviceRemovedReason());
        out = slot;
        return S_OK;
    }
    return DXGI_ERROR_WAS_STILL_DRAWING;
}

HRESULT PackedAyuvPresenter::draw(const PackedAyuvInput &input, RECT crop, UINT width, UINT height,
                                 ID3D11RenderTargetView *target, ID3D11Query *producer, PackedDrawProof &proof,
                                 bool probe)
{
    if (status_ != S_OK) return status_;
    if (!input.srv || !target || !producer || !width || !height || width > 8192 || height > 8192 ||
        uint64_t(width) * height > 3840 * 2160 || crop.left < 0 || crop.top < 0 ||
        crop.right <= crop.left || crop.bottom <= crop.top || UINT(crop.right) > input.width ||
        UINT(crop.bottom) > input.height) return E_INVALIDARG;
    LR_TRY(device_->GetDeviceRemovedReason());
    ComPtr<ID3D11Device> owner;
    input.srv->GetDevice(&owner);
    if (owner.Get() != device_.Get()) return E_INVALIDARG;
    if (!proof.coverage) {
        D3D11_QUERY_DESC coverage{D3D11_QUERY_OCCLUSION, 0};
        LR_TRY(device_->CreateQuery(&coverage, &proof.coverage));
    }
    const auto k = ayuvCoefficients(input.matrix, input.range);
    const int w = crop.right - crop.left, h = crop.bottom - crop.top;
    const ConvertParams constants{
        {k.ky, k.krv, k.kgu, k.kgv},
        {k.kbu, k.bias, int(input.width), int(input.height)},
        {int(crop.left), int(crop.top), w, h},
        {input.bottomUp, UINT(w) != width || UINT(h) != height, width, height}
    };
    // FinishCommandList(FALSE) restores this private context to defaults.
    // The immediate context may have unrelated Quick state and active queries.
    deferred_->UpdateSubresource(params_.Get(), 0, nullptr, &constants, 0, 0);
    deferred_->IASetPrimitiveTopology(D3D11_PRIMITIVE_TOPOLOGY_TRIANGLELIST);
    deferred_->VSSetShader(vs_.Get(), nullptr, 0);
    deferred_->PSSetShader(ps_.Get(), nullptr, 0);
    deferred_->PSSetShaderResources(0, 1, input.srv.GetAddressOf());
    deferred_->PSSetConstantBuffers(0, 1, params_.GetAddressOf());
    deferred_->RSSetState(rasterizer_.Get());
    D3D11_VIEWPORT viewport{0, 0, float(width), float(height), 0, 1};
    deferred_->RSSetViewports(1, &viewport);
    deferred_->OMSetDepthStencilState(noDepth_.Get(), 0);
    deferred_->OMSetRenderTargets(1, &target, nullptr);
    deferred_->Draw(3, 0);
    ComPtr<ID3D11CommandList> commands;
    LR_TRY(deferred_->FinishCommandList(FALSE, &commands));

    // An EVENT alone also completes if execution was rejected. The independent
    // occlusion query must prove that every pixel was drawn exactly once.
    D3D11_PRIMITIVE_TOPOLOGY before{}, after{};
    guard_->Enter();
    if (probe) immediate_->IAGetPrimitiveTopology(&before);
    immediate_->Begin(proof.coverage.Get());
    immediate_->ExecuteCommandList(commands.Get(), TRUE);
    immediate_->End(proof.coverage.Get());
    immediate_->End(producer);
    if (probe) immediate_->IAGetPrimitiveTopology(&after);
    guard_->Leave();
    if (probe && before != after) return DXGI_ERROR_UNSUPPORTED;
    proof.pixels = UINT64(width) * height;
    proof.deadline = Clock::now() + std::chrono::seconds(2);
    return S_OK;
}

HRESULT PackedAyuvPresenter::poll(const PackedDrawProof &proof, ID3D11Query *producer)
{
    if (status_ != S_OK) return status_;
    if (!proof.coverage || !producer || !proof.pixels) return E_INVALIDARG;
    LR_TRY(device_->GetDeviceRemovedReason());
    if (Clock::now() >= proof.deadline) return status_ = HRESULT_FROM_WIN32(ERROR_TIMEOUT);
    HRESULT hr = immediate_->GetData(producer, nullptr, 0, 0);
    if (hr != S_OK) return FAILED(hr) ? (status_ = hr) : hr;
    UINT64 covered = 0;
    hr = immediate_->GetData(proof.coverage.Get(), &covered, sizeof(covered), D3D11_ASYNC_GETDATA_DONOTFLUSH);
    if (hr != S_OK) return FAILED(hr) ? (status_ = hr) : hr;
    if (covered != proof.pixels) return status_ = DXGI_ERROR_UNSUPPORTED;
    return S_OK;
}
} // namespace landremote::decoder
