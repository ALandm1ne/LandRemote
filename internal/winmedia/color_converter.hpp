#pragma once
#include "video_processor.hpp"
#include "color_pipeline.h"
#include "color_shader.hpp"
#include "tone_mapping.hpp"
#include <d3dcompiler.h>
#include <cstring>

namespace lrcolor {
// One converter per direct capture. The owner serializes conversion and
// encoder input copies on the same device's immediate context.
class Converter {
    struct Params {
        int sw, sh, w, h;
        int x, y, dw, dh;
        UINT pq, hdr;
        float white, shoulder;
    } params{};
    static_assert(sizeof(Params) == 48);
    Ptr<ID3D11ComputeShader> convert, subsample;
    Ptr<ID3D11Texture2D> raw, output, staging;
    Ptr<ID3D11UnorderedAccessView> y, uv, chromaOut;
    Ptr<ID3D11ShaderResourceView> desktop, chroma;
    Ptr<ID3D11Buffer> constants;
    Ptr<ID3D11DeviceContext> ctx;
    Ptr<ID3D11Device> dev;

    HRESULT compileKernels() {
        struct Compiler {
            HMODULE module = LoadLibraryExW(L"d3dcompiler_47.dll", nullptr, LOAD_LIBRARY_SEARCH_SYSTEM32);
            ~Compiler() { if (module) FreeLibrary(module); }
        } compiler;
        if (!compiler.module) return HRESULT_FROM_WIN32(GetLastError());
        const auto entry = GetProcAddress(compiler.module, "D3DCompile");
        if (!entry) return HRESULT_FROM_WIN32(ERROR_PROC_NOT_FOUND);
        decltype(&D3DCompile) compile{};
        static_assert(sizeof(compile) == sizeof(entry));
        std::memcpy(&compile, &entry, sizeof(entry));
        char source[sizeof(toneMappingShader) - 1 + sizeof(conversionShader)];
        std::memcpy(source, toneMappingShader, sizeof(toneMappingShader) - 1);
        std::memcpy(source + sizeof(toneMappingShader) - 1, conversionShader, sizeof(conversionShader));
        auto build = [&](const char *name, Ptr<ID3D11ComputeShader> &kernel) -> HRESULT {
            Ptr<ID3DBlob> code;
            CHECK(compile(source, sizeof(source) - 1, nullptr, nullptr, nullptr, name, "cs_5_0",
                          D3DCOMPILE_ENABLE_STRICTNESS | D3DCOMPILE_IEEE_STRICTNESS,
                          0, code.put(), nullptr));
            return dev->CreateComputeShader(code->GetBufferPointer(), code->GetBufferSize(),
                                            nullptr, kernel.put());
        };
        CHECK(build("convert", convert));
        return build("subsample", subsample);
    }

    HRESULT plane(DXGI_FORMAT format, Ptr<ID3D11UnorderedAccessView> &view) {
        D3D11_UNORDERED_ACCESS_VIEW_DESC desc{};
        desc.Format = format;
        desc.ViewDimension = D3D11_UAV_DIMENSION_TEXTURE2D;
        return dev->CreateUnorderedAccessView(output.p, &desc, view.put());
    }

public:
    // pqInput must come from a verified PQ output, never just a 10-bit format.
    HRESULT open(ID3D11Device *device, int sw, int sh, int w, int h, RECT fit, bool pqInput, bool hdr) {
        if (!device || dev.p || sw < 1 || sh < 1 || w > 3840 || h > 2160 || !frameBytes(w, h) ||
            fit.left < 0 || fit.top < 0 || fit.right > w || fit.bottom > h ||
            fit.right <= fit.left || fit.bottom <= fit.top ||
            ((fit.left | fit.top | fit.right | fit.bottom) & 1)) return E_INVALIDARG;
        if (device->GetFeatureLevel() < D3D_FEATURE_LEVEL_11_0) return DXGI_ERROR_UNSUPPORTED;
        device->AddRef();
        dev.p = device;
        device->GetImmediateContext(ctx.put());
        params = {sw, sh, w, h, int(fit.left), int(fit.top), int(fit.right - fit.left),
                  int(fit.bottom - fit.top), pqInput, hdr, 0, 0};
        CHECK(compileKernels());
        D3D11_BUFFER_DESC cb{};
        cb.ByteWidth = sizeof(Params);
        cb.BindFlags = D3D11_BIND_CONSTANT_BUFFER;
        CHECK(dev->CreateBuffer(&cb, nullptr, constants.put()));

        auto source = videoTexture(sw, sh, inputFormat());
        source.BindFlags = D3D11_BIND_SHADER_RESOURCE;
        CHECK(dev->CreateTexture2D(&source, nullptr, raw.put()));
        CHECK(dev->CreateShaderResourceView(raw.p, nullptr, desktop.put()));
        auto desc = videoTexture(w, h, hdr ? DXGI_FORMAT_P010 : DXGI_FORMAT_NV12);
        desc.BindFlags = D3D11_BIND_UNORDERED_ACCESS;
        CHECK(dev->CreateTexture2D(&desc, nullptr, output.put()));
        CHECK(plane(hdr ? DXGI_FORMAT_R16_UINT : DXGI_FORMAT_R8_UINT, y));
        CHECK(plane(hdr ? DXGI_FORMAT_R16G16_UINT : DXGI_FORMAT_R8G8_UINT, uv));
        desc.Format = DXGI_FORMAT_R16G16_FLOAT;
        desc.BindFlags |= D3D11_BIND_SHADER_RESOURCE;
        Ptr<ID3D11Texture2D> scratch;
        CHECK(dev->CreateTexture2D(&desc, nullptr, scratch.put()));
        CHECK(dev->CreateShaderResourceView(scratch.p, nullptr, chroma.put()));
        return dev->CreateUnorderedAccessView(scratch.p, nullptr, chromaOut.put());
    }

    DXGI_FORMAT inputFormat() const {
        return params.pq ? DXGI_FORMAT_R10G10B10A2_UNORM : DXGI_FORMAT_R16G16B16A16_FLOAT;
    }

    // The owner makes this private snapshot valid only after Close/ReleaseFrame
    // and the post-grab target checks. Never sample undefined WGC padding.
    HRESULT snapshot(ID3D11Texture2D *texture) {
        if (!texture || !raw.p) return E_INVALIDARG;
        D3D11_TEXTURE2D_DESC desc{};
        texture->GetDesc(&desc);
        Ptr<ID3D11Device> owner;
        texture->GetDevice(owner.put());
        if (owner.p != dev.p || desc.Format != inputFormat() ||
            desc.Width < UINT(params.sw) || desc.Height < UINT(params.sh) ||
            desc.MipLevels != 1 || desc.ArraySize != 1 ||
            desc.SampleDesc.Count != 1 || desc.SampleDesc.Quality != 0) return LR_E_FORMAT_LOST;
        D3D11_BOX content{0, 0, 0, UINT(params.sw), UINT(params.sh), 1};
        ctx->CopySubresourceRegion(raw.p, 0, 0, 0, 0, texture, 0, &content);
        return dev->GetDeviceRemovedReason();
    }

    HRESULT dispatch(float whiteNits) {
        if (!chromaOut.p || !(whiteNits >= 40 && whiteNits <= 1000)) return E_INVALIDARG;
        if (params.white != whiteNits) {
            params.white = whiteNits;
            params.shoulder = shoulderParameter(whiteNits);
            ctx->UpdateSubresource(constants.p, 0, nullptr, &params, 0, 0);
        }
        ID3D11UnorderedAccessView *targets[] = {y.p, chromaOut.p}, *none[2] = {};
        ID3D11ShaderResourceView *noInput = nullptr;
        ID3D11Buffer *noConstants = nullptr;
        ctx->CSSetConstantBuffers(0, 1, &constants.p);
        ctx->CSSetShader(convert.p, nullptr, 0);
        ctx->CSSetShaderResources(0, 1, &desktop.p);
        ctx->CSSetUnorderedAccessViews(0, 2, targets, nullptr);
        ctx->Dispatch((params.w + 15) / 16, (params.h + 15) / 16, 1);
        ctx->CSSetUnorderedAccessViews(0, 2, none, nullptr);
        ctx->CSSetShaderResources(0, 1, &noInput);
        ctx->CSSetShader(subsample.p, nullptr, 0);
        ctx->CSSetShaderResources(1, 1, &chroma.p);
        ctx->CSSetUnorderedAccessViews(2, 1, &uv.p, nullptr);
        ctx->Dispatch((params.w + 31) / 32, (params.h + 31) / 32, 1);
        ctx->CSSetUnorderedAccessViews(2, 1, none, nullptr);
        ctx->CSSetShaderResources(1, 1, &noInput);
        ctx->CSSetConstantBuffers(0, 1, &noConstants);
        ctx->CSSetShader(nullptr, nullptr, 0);
        return dev->GetDeviceRemovedReason();
    }

    ID3D11Texture2D *texture() const { return output.p; }

    // Only SDR software encoders and tagged numeric tests need a CPU copy.
    HRESULT readback(uint8_t *dst, size_t capacity) {
        const size_t rowBytes = size_t(params.w) * (params.hdr ? 2 : 1);
        const int rows = params.h + params.h / 2;
        if (!dst || !output.p || capacity != rowBytes * rows) return E_INVALIDARG;
        if (!staging.p) {
            D3D11_TEXTURE2D_DESC desc{};
            output->GetDesc(&desc);
            desc.BindFlags = 0;
            desc.Usage = D3D11_USAGE_STAGING;
            desc.CPUAccessFlags = D3D11_CPU_ACCESS_READ;
            CHECK(dev->CreateTexture2D(&desc, nullptr, staging.put()));
        }
        ctx->CopyResource(staging.p, output.p);
        D3D11_MAPPED_SUBRESOURCE m{};
        CHECK(ctx->Map(staging.p, 0, D3D11_MAP_READ, 0, &m));
        const auto src = static_cast<const uint8_t *>(m.pData);
        if (m.RowPitch >= rowBytes) {
            for (int row = 0; row < rows; ++row)
                std::memcpy(dst + row * rowBytes, src + size_t(row) * m.RowPitch, rowBytes);
        }
        ctx->Unmap(staging.p, 0);
        return m.RowPitch >= rowBytes ? S_OK : E_UNEXPECTED;
    }
};
} // namespace lrcolor
