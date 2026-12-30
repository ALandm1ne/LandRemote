#pragma once
#include "color_converter.hpp"
#include "desktop_capture.hpp"
#include <memory>

// Tagged probes use synthetic textures only. No monitor or capture permission
// is needed to exercise the same kernels and plane views as a real session.
namespace lrcolor::test {
constexpr int width = 1200, height = 8, ramp = 9 * 16;
constexpr int y10[] = {64, 490, 509, 551, 573, 636, 723, 855, 940};
constexpr int y8[][9] = {
    {16, 201, 204, 208, 210, 216, 222, 230, 235},
    {16, 171, 189, 202, 205, 212, 220, 229, 235},
    {16, 153, 169, 197, 202, 211, 219, 229, 235},
};
constexpr float whites[] = {80, 160, 203};

inline HRESULT makeSource(ID3D11Device *device, bool pq, Ptr<ID3D11Texture2D> &texture) {
    // 0, 80, 100, 160, 203, 400, 1000, 4000, 10000 nits.
    constexpr uint16_t half[] = {0, 0x3c00, 0x3d00, 0x4000, 0x4113, 0x4500, 0x4a40, 0x5240, 0x57d0};
    constexpr uint16_t rgb10[] = {0, 497, 520, 569, 594, 668, 769, 923, 1023};
    uint16_t data[width * height * 4]{};
    for (int y = 0; y < height; ++y) {
        for (int x = 0; x < width; ++x) {
            const int i = y * width + x;
            const int step = x - ramp;
            if (pq) {
                uint32_t code = step < 0 ? rgb10[x / 16] : step < 1024 ? step : 0;
                const uint32_t color = 0xc0000000u | (x == 1176 ? 1023u : code | (code << 10) | (code << 20));
                std::memcpy(data + i * 2, &color, sizeof(color));
            } else {
                uint16_t code = step < 0 ? half[x / 16] : step < 1024 ? uint16_t(step * 0x57d0 / 1023) : 0;
                if (x >= 1184) code = x < 1192 ? 0x7e00 : 0x7c00; // NaN, +Inf
                data[i * 4] = x == 1176 ? 0x3c00 : code;
                data[i * 4 + 1] = data[i * 4 + 2] = code;
                data[i * 4 + 3] = 0x3c00;
            }
        }
    }
    auto desc = videoTexture(width, height, pq ? DXGI_FORMAT_R10G10B10A2_UNORM : DXGI_FORMAT_R16G16B16A16_FLOAT);
    D3D11_SUBRESOURCE_DATA initial{data, UINT(width * (pq ? 4 : 8)), 0};
    return device->CreateTexture2D(&desc, &initial, texture.put());
}

inline HRESULT checkPlanes(ID3D11Device *device, bool pq, bool hdr) {
    Ptr<ID3D11Texture2D> source;
    CHECK(makeSource(device, pq, source));
    Converter converter;
    CHECK(converter.open(device, width, height, width, height, {0, 0, width, height}, pq, hdr));
    CHECK(converter.snapshot(source.p));
    source.reset(); // White updates must use the private raw snapshot.
    for (int w = 0; w < 3; ++w) {
        CHECK(converter.dispatch(whites[w]));
        uint16_t data[width * height * 3 / 2]{};
        auto bytes = reinterpret_cast<uint8_t *>(data);
        CHECK(converter.readback(bytes, hdr ? sizeof(data) : sizeof(data) / 2));
        auto code = [&](int x, int row) {
            const int i = row * width + x;
            return hdr ? data[i] >> 6 : int(bytes[i]);
        };
        if (hdr) {
            for (auto v : data)
                if (v & 63) return E_FAIL;
        }
        const int neutral = hdr ? 512 : 128;
        for (int row = 0; row < height; ++row) {
            int previous = 0;
            for (int i = 0; i < 9; ++i) {
                const int x = 16 * i + 8, value = code(x, row);
                if (std::abs(value - (hdr ? y10[i] : y8[w][i])) > 2 ||
                    std::abs(code(x, height + row / 2) - neutral) > 2 ||
                    std::abs(code(x + 1, height + row / 2) - neutral) > 2 ||
                    (i >= 6 && value < previous + 4)) return E_FAIL;
                previous = value;
            }
            for (int i = 1; i < 1024; ++i)
                if (code(ramp + i, row) < code(ramp + i - 1, row)) return E_FAIL;
            if (code(1188, row) != (hdr ? 64 : 16) || code(1196, row) != (hdr ? 64 : 16)) return E_FAIL;
        }
        // One red line on black. At even x the horizontal filter halves Cr.
        if (code(1177, height) <= neutral || code(1175, height) != neutral ||
            code(1179, height) != neutral || (hdr && pq && std::abs(code(1177, height) - 736) > 2))
            return E_FAIL;
    }
    return S_OK;
}

inline HRESULT checkFit(ID3D11Device *device) {
    // Odd source, white markers in four black corners, bright resource padding
    // and a wider output canvas. No padding may leak into the sampled image.
    constexpr int sw = 321, sh = 181, pitch = 336, w = 168, h = 90;
    std::unique_ptr<uint16_t[]> pixels(new (std::nothrow) uint16_t[pitch * (sh + 1) * 4]);
    if (!pixels) return E_OUTOFMEMORY;
    for (int y = 0; y <= sh; ++y) {
        for (int x = 0; x < pitch; ++x) {
            bool corner = (x < 4 || x >= sw - 4) && (y < 4 || y >= sh - 4);
            uint16_t v = x >= sw || y >= sh ? 0x57d0 : corner ? 0x3c00 : 0;
            for (int i = 0; i < 4; ++i) pixels[4 * (y * pitch + x) + i] = v;
        }
    }
    auto desc = videoTexture(pitch, sh + 1, DXGI_FORMAT_R16G16B16A16_FLOAT);
    D3D11_SUBRESOURCE_DATA initial{pixels.get(), pitch * 8, 0};
    Ptr<ID3D11Texture2D> texture;
    CHECK(device->CreateTexture2D(&desc, &initial, texture.put()));
    Converter converter;
    CHECK(converter.open(device, sw, sh, w, h, {4, 0, 164, 90}, false, false));
    CHECK(converter.snapshot(texture.p));
    CHECK(converter.dispatch(80));
    uint8_t nv12[w * h * 3 / 2]{};
    CHECK(converter.readback(nv12, sizeof(nv12)));
    for (int y : {0, h - 1}) {
        for (int x : {0, w / 2, w - 1})
            if (nv12[y * w + x] != 16) return E_FAIL;
        for (int x : {4, 163})
            if (std::abs(int(nv12[y * w + x]) - 201) > 2) return E_FAIL;
    }
    return S_OK;
}

inline HRESULT checkPQScale(ID3D11Device *device) {
    // Alternate black and 10000-nit stripes. A 2:1 downsample in linear
    // light gives 5000 nits (Y10 = 876), averaging PQ codes gives Y10 = 502.
    constexpr int w = 32, h = 16;
    uint32_t pixels[2 * w * h];
    for (int i = 0; i < 2 * w * h; ++i) pixels[i] = i % 2 ? 0xffffffffu : 0xc0000000u;
    auto desc = videoTexture(2 * w, h, DXGI_FORMAT_R10G10B10A2_UNORM);
    D3D11_SUBRESOURCE_DATA initial{pixels, 2 * w * 4, 0};
    Ptr<ID3D11Texture2D> texture;
    CHECK(device->CreateTexture2D(&desc, &initial, texture.put()));
    Converter converter;
    CHECK(converter.open(device, 2 * w, h, w, h, {0, 0, w, h}, true, true));
    CHECK(converter.snapshot(texture.p));
    CHECK(converter.dispatch(80));
    uint16_t p010[w * h * 3 / 2]{};
    CHECK(converter.readback(reinterpret_cast<uint8_t *>(p010), sizeof(p010)));
    for (int i = 0; i < w * h; ++i)
        if (std::abs(int(p010[i] >> 6) - 876) > 2) return E_FAIL;
    return S_OK;
}
} // namespace lrcolor::test
