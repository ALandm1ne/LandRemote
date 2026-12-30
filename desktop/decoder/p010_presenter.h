#pragma once
#include "decode_surface.h"
#include <landremote/render/hdr_presenter.h>
#include <array>

namespace landremote::decoder {

// Decoder arrays cannot be sampled directly. The producer copies a single
// subresource into one of three GPU-only textures. A consumer keeps the
// shared frame alive through its final read on the same immediate context.
class P010Presenter final {
public:
    using Frame = std::shared_ptr<const render::HdrFrame>;
    P010Presenter(ID3D11Device *, std::shared_ptr<PixelBudget>);
    ~P010Presenter();
    HRESULT probe(bool toneMap);
    HRESULT copy(std::shared_ptr<SurfaceLease>, render::FrameMeta, render::HdrTicket, Frame &);
    HRESULT drawSDR(const Frame &, float whiteNits, ID3D11RenderTargetView *);
    HRESULT retire();
    bool pending() const;

private:
    template<typename T> using Com = Microsoft::WRL::ComPtr<T>;
    struct Planes {
        PixelReservation bytes;
        Com<ID3D11Texture2D> texture;
        Com<ID3D11ShaderResourceView> y, uv;
        UINT width{}, height{};
    };
    struct Slot {
        std::shared_ptr<Planes> planes;
        Com<ID3D11Query> copied, sampled;
        std::shared_ptr<SurfaceLease> source;
        std::weak_ptr<const render::HdrFrame> published;
        bool issued{};
    };
    HRESULT allocate(Slot &, UINT width, UINT height);
    HRESULT initializeShader();

    std::array<Slot, 3> pool_;
    Com<ID3D11Device> device_;
    Com<ID3D11DeviceContext> context_, commands_;
    std::shared_ptr<PixelBudget> budget_;
    Com<ID3D11VertexShader> vertex_;
    Com<ID3D11PixelShader> pixel_;
    Com<ID3D11Buffer> params_;
    float white_{}, shoulder_{};
};
} // namespace landremote::decoder
