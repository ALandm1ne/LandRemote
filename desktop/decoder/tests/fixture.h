#pragma once
#include "nv12_presenter.h"
#include <QByteArray>
#include <QQuickRenderControl>
#include <QQuickWindow>
#include <array>
#include <vector>

namespace proof {
using landremote::render::Texture2D;
using Microsoft::WRL::ComPtr;
void check(bool ok, const char *why);
void ok(HRESULT hr, const char *op); // S_OK only
struct Device {
    ComPtr<ID3D11Device> gpu;
    ComPtr<ID3D11DeviceContext> ctx;
    Device();
    Texture2D texture(DXGI_FORMAT format, UINT w, UINT h, bool staging = false,
                      const D3D11_SUBRESOURCE_DATA *data = nullptr) const;
};
struct AU { int start, size; int64_t time; };
struct Corpus { QByteArray bytes; std::vector<AU> units; };
constexpr char digest[] = "6597d6fc2a888b2775935da348951c34de709ed54de33482fc16d35f96976734";
Corpus load(const QString &path);
Corpus verify(QByteArray bytes);

using Markers = std::array<uint32_t, 32>;
struct Scene {
    Device &d;
    Texture2D output, stripe;
    QQuickRenderControl control;
    QQuickWindow window;
    landremote::render::D3D11SurfaceItem item;
    unsigned draws = 0, markerCopies = 0, markerReads = 0;
    explicit Scene(Device &d);
    Markers renderAndRead(unsigned frame);
};
} // namespace proof
