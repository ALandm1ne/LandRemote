#include "nv12_presenter.h"
#include "packed_ayuv_presenter.h"
#include "quick_soft_output.h"
#include <d3d10.h>
#include <algorithm>
#include <array>
#include <cmath>
#include <cstdio>
#include <cstring>
#include <vector>

using namespace landremote::decoder;
using namespace landremote::render;
using Microsoft::WRL::ComPtr;

namespace {
#define CHECK(expr) do { if (!(expr)) { std::fprintf(stderr, "%d: %s\n", __LINE__, #expr); return false; } } while (false)
constexpr auto packed = DXGI_FORMAT_R8G8B8A8_UINT;

bool compare(ID3D11Device *device, ID3D11DeviceContext *context, const AyuvReadView &view,
             const Nv12Blit &plan, ID3D11Texture2D *texture)
{
    D3D11_TEXTURE2D_DESC desc{};
    texture->GetDesc(&desc);
    CHECK(desc.Format == DXGI_FORMAT_R8G8B8A8_UNORM && desc.Usage == D3D11_USAGE_DEFAULT);
    CHECK(desc.Width == UINT(plan.output.width()) && desc.Height == UINT(plan.output.height()));
    desc.Usage = D3D11_USAGE_STAGING;
    desc.BindFlags = 0;
    desc.CPUAccessFlags = D3D11_CPU_ACCESS_READ;
    ComPtr<ID3D11Texture2D> copy;
    CHECK(device->CreateTexture2D(&desc, nullptr, &copy) == S_OK);
    context->CopyResource(copy.Get(), texture);
    D3D11_MAPPED_SUBRESOURCE map{};
    CHECK(context->Map(copy.Get(), 0, D3D11_MAP_READ, 0, &map) == S_OK);
    std::vector<uint8_t> ref(view.width * view.height * 4);
    convertAyuvScalar(view, ref.data());
    const auto &crop = plan.sourceRectPx;
    for (UINT y = 0; y < desc.Height; ++y) {
        const auto *row = static_cast<const uint8_t *>(map.pData) + y * map.RowPitch;
        for (UINT x = 0; x < desc.Width; ++x) {
            // Also verify that Fit interpolates converted RGBA, with the
            // pixel-center mapping clamped to the visible crop.
            const double sx = std::clamp((x + .5) * crop.width / desc.Width - .5, 0., crop.width - 1.);
            const double sy = std::clamp((y + .5) * crop.height / desc.Height - .5, 0., crop.height - 1.);
            for (int c = 0; c < 4; ++c) {
                auto sample = [&](int u, int v) { return ref[4 * ((v + crop.y) * view.width + u + crop.x) + c]; };
                auto horizontal = [&](int v) {
                    return sample(int(sx), v) * (1 - (sx - int(sx))) +
                           sample(int(std::ceil(sx)), v) * (sx - int(sx));
                };
                const int expected = int(std::round(horizontal(int(sy)) * (1 - (sy - int(sy))) +
                                                    horizontal(int(std::ceil(sy))) * (sy - int(sy))));
                const int actual = row[x * 4 + c];
                if (std::abs(actual - expected) > (c == 3 ? 0 : 1)) {
                    std::fprintf(stderr, "matrix=%d range=%d pitch=%d (%u,%u)[%d] expected %d got %d\n",
                                 view.matrix, view.range, view.pitch, x, y, c, expected, actual);
                    context->Unmap(copy.Get(), 0);
                    return false;
                }
            }
        }
    }
    context->Unmap(copy.Get(), 0);
    return true;
}

bool draw(Nv12Presenter &presenter, const QuickSurface &input, ViewportRequest request, SurfaceFrame &out)
{
    FrameMeta meta{};
    meta.seq = 48;
    meta.epoch = 12;
    meta.configId = 7;
    presenter.setViewport(request);
    const auto deadline = std::chrono::steady_clock::now() + std::chrono::seconds(2);
    HRESULT hr;
    while ((hr = presenter.prepareQuick(input, meta, out)) == DXGI_ERROR_WAS_STILL_DRAWING) {
        CHECK(std::chrono::steady_clock::now() < deadline);
        Sleep(1);
    }
    CHECK(hr == S_FALSE);
    CHECK(!out.texture && !out.viewport && !out.lease && !out.meta.seq);
    CHECK(presenter.hasPendingBlits());
    CHECK(presenter.prepareQuick(input, meta, out) == DXGI_ERROR_WAS_STILL_DRAWING);
    auto next = request;
    ++next.revision;
    presenter.setViewport(next);
    while ((hr = presenter.pollProof(out)) == S_FALSE) Sleep(1);
    CHECK(hr == S_OK && out.texture && out.viewport && out.lease);
    CHECK(out.meta.seq == meta.seq && out.viewport->frame.mediaEpoch == meta.epoch);
    CHECK(request.matches(*out.viewport) && !next.matches(*out.viewport));
    if (request.pan) {
        // Older callers need not advance a revision on every pan.
        request.pan = FPoint{0, 0};
        CHECK(!request.matches(*out.viewport));
    }
    CHECK(!presenter.hasPendingBlits());
    return true;
}

bool capabilityLimits()
{
    // RT-T29. Neither a lower feature level nor a single-threaded device
    // can be made eligible merely by exposing a UINT texture format.
    for (const auto level : {D3D_FEATURE_LEVEL_10_0, D3D_FEATURE_LEVEL_11_0}) {
        ComPtr<ID3D11Device> device;
        const UINT flags = level == D3D_FEATURE_LEVEL_11_0 ? D3D11_CREATE_DEVICE_SINGLETHREADED : 0;
        if (SUCCEEDED(D3D11CreateDevice(nullptr, D3D_DRIVER_TYPE_HARDWARE, nullptr, flags, &level, 1,
                                        D3D11_SDK_VERSION, &device, nullptr, nullptr))) {
            Nv12Presenter presenter(device.Get());
            CHECK(presenter.checkConversion(packed) == DXGI_ERROR_UNSUPPORTED);
        }
    }
    return true;
}

bool run(ID3D11Device *device, ID3D11DeviceContext *context)
{
    auto budget = std::make_shared<PixelBudget>();
    Nv12Presenter presenter(device, budget);
    D3D11_VIEWPORT before{2, 7, 33, 47, 0, 1};
    context->RSSetViewports(1, &before);
    context->IASetPrimitiveTopology(D3D11_PRIMITIVE_TOPOLOGY_LINESTRIP);
    const HRESULT hr = presenter.checkConversion(packed);
    if (FAILED(hr)) std::fprintf(stderr, "Shader probe HRESULT 0x%08lx\n", hr);
    CHECK(hr == S_OK);
    constexpr int stride = 96;
    std::array<uint8_t, stride * 13> rows;
    for (size_t i = 0; i < rows.size(); ++i) rows[i] = uint8_t((i * 37) ^ (i / 3));
    AyuvReadView view;
    for (auto matrix : {LR_COLOR_MATRIX_BT709, LR_COLOR_MATRIX_BT601, LR_COLOR_MATRIX_BT2020}) {
        for (auto range : {LR_COLOR_RANGE_LIMITED, LR_COLOR_RANGE_FULL}) {
            for (int pitch : {stride, -stride}) {
                const AyuvLayout layout{19, 13, pitch, 3, 1, 13, 9, matrix, range};
                const auto *scan = rows.data() + (pitch < 0 ? stride * 12 : 0);
                CHECK(makeAyuvReadView(layout, scan, pitch, rows.data(), rows.size(), view));
                QuickSurface source;
                CHECK(presenter.uploadPacked(view, source) == S_OK);
                CHECK(source.encoding == SurfaceEncoding::PackedVuya8 && !source.surface);
                CHECK(source.packed && source.packed->bottomUp == (pitch < 0));
                D3D11_TEXTURE2D_DESC desc{};
                source.packed->texture->GetDesc(&desc);
                CHECK(desc.Format == packed && desc.Width == 13 && desc.Height == 9);
                CHECK(desc.Usage == D3D11_USAGE_DEFAULT && desc.BindFlags == D3D11_BIND_SHADER_RESOURCE);
                for (int mode : {0, 1, 2, 3}) {
                    ViewportRequest request;
                    if (mode == 1) request.canvas = {7, 5};
                    if (mode == 2) request.canvas = {27, 18};
                    if (mode == 3) {
                        request.canvas = {6, 4};
                        request.mode = ScaleMode::Actual1To1;
                        request.pan = FPoint{3, 1};
                    }
                    const auto plan = planSurfaceBlit(request, {13,9}, packed);
                    CHECK(plan && (mode != 3 || (plan->sourceRectPx.x == 3 && plan->sourceRectPx.y == 1)));
                    SurfaceFrame frame;
                    CHECK(draw(presenter, source, request, frame));
                    CHECK(compare(device, context, view, *plan, frame.texture.Get()));
                }
            }
        }
    }
    D3D11_VIEWPORT after{};
    UINT count = 1;
    context->RSGetViewports(&count, &after);
    D3D11_PRIMITIVE_TOPOLOGY topology;
    context->IAGetPrimitiveTopology(&topology);
    CHECK(count == 1 && !std::memcmp(&before, &after, sizeof(after)));
    CHECK(topology == D3D11_PRIMITIVE_TOPOLOGY_LINESTRIP);

    std::array<QuickSurface, 6> inputs;
    for (auto &input : inputs) CHECK(presenter.uploadPacked(view, input) == S_OK);
    QuickSurface extra;
    CHECK(presenter.uploadPacked(view, extra) == DXGI_ERROR_WAS_STILL_DRAWING);
    inputs[4] = {};
    CHECK(presenter.uploadPacked(view, extra) == S_OK);

    std::array<SurfaceFrame, 4> frames;
    for (auto &frame : frames) CHECK(draw(presenter, extra, {}, frame));
    SurfaceFrame output;
    CHECK(presenter.prepareQuick(extra, {}, output) == DXGI_ERROR_WAS_STILL_DRAWING);
    CHECK(!output.texture && !output.lease && !output.viewport);
    CHECK(budget->bytes() == (6 + 4) * 13 * 9 * 4);
    return true;
}

// RT-T31. A completed event with no covered pixels must disable this candidate.
bool skippedDraw(ID3D11Device *device, ID3D11DeviceContext *context)
{
    PackedAyuvPresenter presenter(device, std::make_shared<PixelBudget>());
    CHECK(presenter.probe() == S_OK);
    ComPtr<ID3D11Query> fence;
    PackedDrawProof proof;
    D3D11_QUERY_DESC event{D3D11_QUERY_EVENT, 0}, coverage{D3D11_QUERY_OCCLUSION, 0};
    CHECK(device->CreateQuery(&event, &fence) == S_OK);
    CHECK(device->CreateQuery(&coverage, &proof.coverage) == S_OK);
    context->Begin(proof.coverage.Get());
    context->End(proof.coverage.Get());
    context->End(fence.Get());
    proof.pixels = 1;
    proof.deadline = std::chrono::steady_clock::now() + std::chrono::seconds(2);
    HRESULT hr;
    while ((hr = presenter.poll(proof, fence.Get())) == S_FALSE) Sleep(1);
    CHECK(hr == DXGI_ERROR_UNSUPPORTED);
    CHECK(presenter.probe() == hr);
    return true;
}
}

int main()
{
    ComPtr<ID3D11Device> device;
    ComPtr<ID3D11DeviceContext> context;
    if (FAILED(D3D11CreateDevice(nullptr, D3D_DRIVER_TYPE_HARDWARE, nullptr, 0, nullptr, 0, D3D11_SDK_VERSION,
                                 &device, nullptr, &context)) || device->GetFeatureLevel() < D3D_FEATURE_LEVEL_11_0) {
        std::puts("No D3D11 FL11 hardware device");
        return 77;
    }
    ComPtr<ID3D10Multithread> guard;
    if (FAILED(device.As(&guard))) return 1;
    guard->SetMultithreadProtected(TRUE);
    return capabilityLimits() && run(device.Get(), context.Get()) && skippedDraw(device.Get(), context.Get()) ? 0 : 1;
}
