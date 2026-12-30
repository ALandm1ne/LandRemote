#pragma once
#include "decode_surface.h"
#include <d3d11.h>
#include <wrl/client.h>
#include <array>
#include <chrono>

struct ID3D10Multithread;

namespace landremote::decoder {

// A worker-owned upload, leased through the last draw that reads its SRV.
// Never enters LRDecodedSurface or the scene graph.
struct PackedAyuvInput {
    PixelReservation bytes;
    Microsoft::WRL::ComPtr<ID3D11Texture2D> texture;
    Microsoft::WRL::ComPtr<ID3D11ShaderResourceView> srv;
    UINT width = 0, height = 0;
    LRColorMatrix matrix{};
    LRColorRange range{};
    bool bottomUp = false;
};

struct PackedDrawProof {
    Microsoft::WRL::ComPtr<ID3D11Query> coverage;
    UINT64 pixels = 0;
    std::chrono::steady_clock::time_point deadline;
};

// Conversion only. Nv12Presenter shares its four output slots, producer
// fences and Quick sampling leases across the video processor and shader.
class PackedAyuvPresenter final {
public:
    PackedAyuvPresenter(ID3D11Device *, std::shared_ptr<PixelBudget>);
    ~PackedAyuvPresenter();
    HRESULT probe();
    HRESULT upload(const AyuvReadView &, std::shared_ptr<PackedAyuvInput> &);
    HRESULT draw(const PackedAyuvInput &, RECT crop, UINT width, UINT height,
                 ID3D11RenderTargetView *, ID3D11Query *producer, PackedDrawProof &, bool probe = false);
    void releaseIdleUploads();
    // S_OK only after the full draw and its producer fence. S_FALSE is pending.
    HRESULT poll(const PackedDrawProof &, ID3D11Query *producer);

private:
    HRESULT initialize();
    HRESULT smokeTest();
    HRESULT status_ = E_PENDING;
    std::shared_ptr<PixelBudget> budget_;
    Microsoft::WRL::ComPtr<ID3D11Device> device_;
    Microsoft::WRL::ComPtr<ID3D10Multithread> guard_;
    Microsoft::WRL::ComPtr<ID3D11DeviceContext> immediate_, deferred_;
    Microsoft::WRL::ComPtr<ID3D11VertexShader> vs_;
    Microsoft::WRL::ComPtr<ID3D11PixelShader> ps_;
    Microsoft::WRL::ComPtr<ID3D11Buffer> params_;
    Microsoft::WRL::ComPtr<ID3D11RasterizerState> rasterizer_;
    Microsoft::WRL::ComPtr<ID3D11DepthStencilState> noDepth_;
    std::array<std::shared_ptr<PackedAyuvInput>, 6> inputs_{};
};

} // namespace landremote::decoder
