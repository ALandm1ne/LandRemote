#pragma once
#include "common.hpp"
#include "damage.hpp"
#include <d3d11_1.h>

inline bool videoProcessingUnsupported(HRESULT hr) {
    return hr == E_NOINTERFACE || hr == E_NOTIMPL || hr == E_INVALIDARG ||
           hr == DXGI_ERROR_UNSUPPORTED;
}

inline D3D11_TEXTURE2D_DESC videoTexture(UINT width, UINT height, DXGI_FORMAT format) {
    D3D11_TEXTURE2D_DESC desc{};
    desc.Width = width;
    desc.Height = height;
    desc.MipLevels = desc.ArraySize = desc.SampleDesc.Count = 1;
    desc.Format = format;
    return desc;
}

struct VideoProcessor {
    Ptr<ID3D11VideoDevice> device;
    Ptr<ID3D11VideoContext> context;
    Ptr<ID3D11VideoProcessorEnumerator> formats;
    Ptr<ID3D11VideoProcessor> processor;

    // S_FALSE means this driver cannot perform the requested conversion.
    HRESULT open(ID3D11Device *dev, ID3D11DeviceContext *ctx, UINT srcW, UINT srcH,
                 UINT dstW, UINT dstH, bool toNV12) {
        HRESULT hr = dev->QueryInterface(__uuidof(ID3D11VideoDevice), device.out());
        if (FAILED(hr)) return videoProcessingUnsupported(hr) ? S_FALSE : hr;
        hr = ctx->QueryInterface(__uuidof(ID3D11VideoContext), context.out());
        if (FAILED(hr)) return videoProcessingUnsupported(hr) ? S_FALSE : hr;
        D3D11_VIDEO_PROCESSOR_CONTENT_DESC desc{};
        desc.InputFrameFormat = D3D11_VIDEO_FRAME_FORMAT_PROGRESSIVE;
        desc.InputFrameRate = desc.OutputFrameRate = {LR_FPS, 1};
        desc.InputWidth = srcW;
        desc.InputHeight = srcH;
        desc.OutputWidth = dstW;
        desc.OutputHeight = dstH;
        desc.Usage = D3D11_VIDEO_USAGE_PLAYBACK_NORMAL;
        hr = device->CreateVideoProcessorEnumerator(&desc, formats.put());
        if (FAILED(hr)) return videoProcessingUnsupported(hr) ? S_FALSE : hr;

        DXGI_FORMAT in = toNV12 ? DXGI_FORMAT_B8G8R8A8_UNORM : DXGI_FORMAT_NV12;
        DXGI_FORMAT out = toNV12 ? DXGI_FORMAT_NV12 : DXGI_FORMAT_B8G8R8A8_UNORM;
        UINT inFlags = 0, outFlags = 0;
        CHECK(formats->CheckVideoProcessorFormat(in, &inFlags));
        CHECK(formats->CheckVideoProcessorFormat(out, &outFlags));
        if (!(inFlags & D3D11_VIDEO_PROCESSOR_FORMAT_SUPPORT_INPUT) ||
            !(outFlags & D3D11_VIDEO_PROCESSOR_FORMAT_SUPPORT_OUTPUT))
            return S_FALSE;
        Ptr<ID3D11VideoContext1> color;
        Ptr<ID3D11VideoProcessorEnumerator1> conversions;
        context->QueryInterface(__uuidof(ID3D11VideoContext1), color.out());
        formats->QueryInterface(__uuidof(ID3D11VideoProcessorEnumerator1), conversions.out());
        auto rgb = DXGI_COLOR_SPACE_RGB_FULL_G22_NONE_P709;
        auto yuv = DXGI_COLOR_SPACE_YCBCR_STUDIO_G22_LEFT_P709;
        if (color.p && conversions.p) {
            BOOL supported = FALSE;
            hr = conversions->CheckVideoProcessorFormatConversion(in, toNV12 ? rgb : yuv,
                                                                   out, toNV12 ? yuv : rgb, &supported);
            if (FAILED(hr)) return videoProcessingUnsupported(hr) ? S_FALSE : hr;
            if (!supported) return S_FALSE;
        }
        hr = device->CreateVideoProcessor(formats.p, 0, processor.put());
        if (FAILED(hr)) return videoProcessingUnsupported(hr) ? S_FALSE : hr;
        context->VideoProcessorSetStreamAutoProcessingMode(processor.p, 0, FALSE);
        if (color.p) {
            color->VideoProcessorSetStreamColorSpace1(processor.p, 0, toNV12 ? rgb : yuv);
            color->VideoProcessorSetOutputColorSpace1(processor.p, toNV12 ? yuv : rgb);
        } else {
            D3D11_VIDEO_PROCESSOR_COLOR_SPACE full{}, limited{};
            // RGB_Range=0 is full range. YCbCr_Matrix=1 selects BT.709.
            full.YCbCr_Matrix = limited.YCbCr_Matrix = 1;
            full.Nominal_Range = D3D11_VIDEO_PROCESSOR_NOMINAL_RANGE_0_255;
            limited.Nominal_Range = D3D11_VIDEO_PROCESSOR_NOMINAL_RANGE_16_235;
            context->VideoProcessorSetStreamColorSpace(processor.p, 0, toNV12 ? &full : &limited);
            context->VideoProcessorSetOutputColorSpace(processor.p, toNV12 ? &limited : &full);
        }
        D3D11_VIDEO_COLOR black{};
        if (toNV12)
            black.YCbCr = {16.0f / 255, 128.0f / 255, 128.0f / 255, 1};
        else
            black.RGBA = {0, 0, 0, 1};
        context->VideoProcessorSetOutputBackgroundColor(processor.p, toNV12, &black);
        return S_OK;
    }
    HRESULT inputView(ID3D11Texture2D *tex, UINT slice, Ptr<ID3D11VideoProcessorInputView> &view) {
        D3D11_VIDEO_PROCESSOR_INPUT_VIEW_DESC desc{};
        desc.ViewDimension = D3D11_VPIV_DIMENSION_TEXTURE2D;
        desc.Texture2D.ArraySlice = slice;
        return device->CreateVideoProcessorInputView(tex, formats.p, &desc, view.put());
    }
    HRESULT outputView(ID3D11Texture2D *tex, Ptr<ID3D11VideoProcessorOutputView> &view) {
        D3D11_VIDEO_PROCESSOR_OUTPUT_VIEW_DESC desc{};
        desc.ViewDimension = D3D11_VPOV_DIMENSION_TEXTURE2D;
        return device->CreateVideoProcessorOutputView(tex, formats.p, &desc, view.put());
    }
    HRESULT blit(ID3D11VideoProcessorInputView *input, ID3D11VideoProcessorOutputView *output,
                 RECT source, RECT dest, RECT target) {
        context->VideoProcessorSetStreamSourceRect(processor.p, 0, TRUE, &source);
        context->VideoProcessorSetStreamDestRect(processor.p, 0, TRUE, &dest);
        context->VideoProcessorSetOutputTargetRect(processor.p, TRUE, &target);
        D3D11_VIDEO_PROCESSOR_STREAM stream{};
        stream.Enable = TRUE;
        stream.pInputSurface = input;
        return context->VideoProcessorBlt(processor.p, output, 0, 1, &stream);
    }
    HRESULT blitPartial(ID3D11VideoProcessorInputView *input, ID3D11VideoProcessorOutputView *output,
                        RECT source, RECT dest, const RefreshPlan &plan) {
        // Keep the full-frame sampling transform. Only the write mask changes.
        for (int i = 0; i < plan.count; ++i)
            CHECK(blit(input, output, source, dest, plan.rects[i]));
        return S_OK;
    }
};
