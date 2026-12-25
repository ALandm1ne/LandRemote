#pragma once

#include <landremote/render/d3d11_surface_item.h>

// Keep the shared surface's device checks, texture leases and swap receipts.
// Only the viewer understands the decoder's cropped RGBA texture coordinates.
class ViewerSurface : public landremote::render::D3D11SurfaceItem {
    Q_OBJECT
public:
    explicit ViewerSurface(QQuickItem *parent = nullptr);
    std::optional<landremote::render::ViewportLayout> shownLayout() const;

protected:
    QSGNode *updatePaintNode(QSGNode *oldNode, UpdatePaintNodeData *data) override;

private:
    struct Presentation;
    std::shared_ptr<Presentation> presentation_;
    QMetaObject::Connection swap_;
    void attachWindow(QQuickWindow *window);
};
