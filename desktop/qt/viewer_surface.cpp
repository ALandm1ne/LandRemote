#include "viewer_surface.h"

using namespace landremote::render;

ViewerSurface::ViewerSurface(QQuickItem *parent)
    : D3D11SurfaceItem(parent, AdapterPolicy::HardwareOnly, true)
{
}

std::optional<ViewportLayout> ViewerSurface::shownLayout() const
{
    if (const auto shown = shownCommit(true)) return shown->viewport.layout;
    return {};
}
