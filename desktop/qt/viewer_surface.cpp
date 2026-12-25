#include "viewer_surface.h"
#include "viewport_request.h"
#include <QQuickWindow>
#include <QSGImageNode>
#include <utility>

using namespace landremote;

// frameSwapped can overlap GUI input and item destruction. Its direct
// connection owns only this window's snapshots, never the Quick item.
struct ViewerSurface::Presentation {
    std::mutex mutex;
    std::optional<render::ViewportLayout> drawing, shown;

    void clear()
    {
        std::lock_guard lock(mutex);
        drawing.reset();
        shown.reset();
    }
};

ViewerSurface::ViewerSurface(QQuickItem *parent) : D3D11SurfaceItem(parent)
{
    connect(this, &ViewerSurface::surfaceLost, this, [this] { presentation_->clear(); });
    connect(this, &ViewerSurface::physicalSizeChanged, this, [this] { presentation_->clear(); });
    connect(this, &QQuickItem::windowChanged, this, &ViewerSurface::attachWindow);
    attachWindow(window());
}

void ViewerSurface::attachWindow(QQuickWindow *w)
{
    disconnect(swap_);
    presentation_ = std::make_shared<Presentation>();
    if (!w) return;
    swap_ = connect(w, &QQuickWindow::frameSwapped, this, [state = presentation_] {
        std::lock_guard lock(state->mutex);
        if (state->drawing) state->shown = std::exchange(state->drawing, std::nullopt);
    }, Qt::DirectConnection);
}

std::optional<render::ViewportLayout> ViewerSurface::shownLayout() const
{
    std::lock_guard lock(presentation_->mutex);
    return presentation_->shown;
}

QSGNode *ViewerSurface::updatePaintNode(QSGNode *oldNode, UpdatePaintNodeData *data)
{
    auto *node = D3D11SurfaceItem::updatePaintNode(oldNode, data);
    if (!node) {
        presentation_->clear();
        return nullptr;
    }
    // The shared surface owns one QSGImageNode. Read only its small CPU-side
    // metadata block. The D3D texture stays in the scene graph throughout.
    auto *image = dynamic_cast<QSGImageNode *>(node->firstChild());
    auto *native = image ? image->texture()->nativeInterface<QNativeInterface::QSGD3D11Texture>() : nullptr;
    auto *texture = native ? static_cast<ID3D11Texture2D *>(native->nativeTexture()) : nullptr;
    decoder::TextureViewport view;
    UINT bytes = sizeof(view);
    if (!texture || FAILED(texture->GetPrivateData(decoder::viewportGuid, &bytes, &view)) ||
        bytes != sizeof(view)) {
        presentation_->clear();
        return node; // Plain, uncropped surface.
    }

    const auto &sample = view.sampleRectPx;
    const auto &dest = view.layout.destRectPx;
    const auto dpr = window()->effectiveDevicePixelRatio();
    image->setSourceRect({sample.x, sample.y, sample.width, sample.height});
    image->setRect({dest.x / dpr, dest.y / dpr, dest.width / dpr, dest.height / dpr});
    // Fit may already have been resized by the video processor.
    const bool exact = view.layout.is1To1PixelExact ||
        (view.layout.mode == render::ScaleMode::Fit && sample.width == dest.width && sample.height == dest.height);
    image->setFiltering(exact ? QSGTexture::Nearest : QSGTexture::Linear);

    // A resize can sync the old texture before the decoder re-blits latest.
    // Keep drawing its own crop, but don't publish it for the new canvas.
    if (physicalSize() != QSize(view.layout.canvasWidthPx, view.layout.canvasHeightPx) ||
        dpr != view.layout.devicePixelRatio) {
        presentation_->clear();
        return node;
    }
    // Every sync replaces the preceding candidate, even A -> B -> A with
    // no intervening swap and no change in decoded sequence number.
    std::lock_guard lock(presentation_->mutex);
    // Don't let input race Present() itself. Unchanged video frames can
    // keep accepting input while a different mapping must wait for swap.
    auto &shown = presentation_->shown;
    if (shown && (shown->revision != view.layout.revision ||
                  shown->remoteWidthPx != view.layout.remoteWidthPx ||
                  shown->remoteHeightPx != view.layout.remoteHeightPx))
        shown.reset();
    presentation_->drawing = view.layout;
    return node;
}
