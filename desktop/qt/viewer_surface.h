#pragma once

#include <landremote/render/d3d11_surface_item.h>

// Production Quick surfaces require the applied crop and the decoded identity.
class ViewerSurface : public landremote::render::D3D11SurfaceItem {
    Q_OBJECT
public:
    explicit ViewerSurface(QQuickItem *parent = nullptr);
    std::optional<landremote::render::ViewportLayout> shownLayout() const;
};
