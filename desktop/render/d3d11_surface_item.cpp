#include <landremote/render/d3d11_surface_item.h>

#include <QQuickWindow>
#include <QSGImageNode>
#include <QSGRendererInterface>
#include <QSGTexture>

#include <dxgi1_2.h>
#include <algorithm>
#include <cmath>
#include <limits>
#include <utility>

namespace landremote::render {

PhysicalRect computeViewportPixels(int canvasW, int canvasH, int frameW, int frameH,
                                   bool actualSize, double zoom, double &panX, double &panY, bool center)
{
    if (!actualSize) {
        panX = panY = 0;
        return fitViewportPixels(canvasW, canvasH, frameW, frameH);
    }
    // Existing Quick zoom and scroll offsets refer to the scaled image grid.
    auto scaled = [zoom](int extent) {
        if (extent <= 0 || !std::isfinite(zoom) || zoom <= 0) return 0;
        return int(std::clamp(std::round(extent * zoom), 1., double(std::numeric_limits<int>::max())));
    };
    std::optional<FPoint> pan;
    if (!center) pan = FPoint{panX, panY};
    const auto layout = ComputeViewportLayout(scaled(frameW), scaled(frameH), canvasW, canvasH,
                                               1, ScaleMode::Actual1To1, pan);
    panX = layout.clampedPanPx.x;
    panY = layout.clampedPanPx.y;
    return {int(layout.destRectPx.x - layout.sourceRectPx.x), int(layout.destRectPx.y - layout.sourceRectPx.y),
            layout.remoteWidthPx, layout.remoteHeightPx};
}

SubmitResult D3D11SurfaceFeed::submit(Texture2D texture, FrameMeta meta, std::shared_ptr<void> lease)
{
    return texture.Get() ? enqueue({std::move(texture), meta, std::move(lease)}) : SubmitResult::EmptyTexture;
}

SubmitResult D3D11SurfaceFeed::clear()
{
    return enqueue({});
}

SubmitResult D3D11SurfaceFeed::enqueue(SurfaceFrame frame)
{
    std::lock_guard lock(mutex_);
    if (!receiver_)
        return SubmitResult::Closed;
    if (pending_ && pending_->texture.Get())
        ++stats_.superseded;
    if (frame.texture.Get())
        ++stats_.submitted;
    // Quick may skip sync after servicing an update. Only a queued GUI
    // invocation can coalesce another wake, not an unconsumed frame.
    const bool needsWake = !wakePosted_;
    if (!pending_)
        pending_.emplace();
    std::swap(*pending_, frame); // old COM reference goes away outside the lock

    if (needsWake) {
        wakePosted_ = true;
        // Posting and close() exclude each other. Qt cancels this contextual
        // callback on destruction; it carries no frame or extra COM reference.
        QMetaObject::invokeMethod(receiver_, [self = shared_from_this()] {
            QQuickItem *item;
            {
                std::lock_guard lock(self->mutex_);
                self->wakePosted_ = false;
                item = self->pending_ ? self->receiver_ : nullptr;
            }
            if (item)
                item->update(); // GUI thread only
        }, Qt::QueuedConnection);
    }
    return SubmitResult::Queued;
}

std::optional<SurfaceFrame> D3D11SurfaceFeed::take()
{
    std::lock_guard lock(mutex_);
    return std::exchange(pending_, std::nullopt);
}

void D3D11SurfaceFeed::close()
{
    std::optional<SurfaceFrame> discard;
    std::lock_guard lock(mutex_);
    receiver_ = nullptr;
    if (pending_ && pending_->texture.Get())
        ++stats_.discardedOnClose;
    pending_.swap(discard);
}

void D3D11SurfaceFeed::record(SyncResult result)
{
    std::lock_guard lock(mutex_);
    stats_.lastSync = result;
    if (result == SyncResult::Wrapped)
        ++stats_.wrapped;
    else if (result != SyncResult::Cleared)
        ++stats_.rejected;
}

SurfaceStats D3D11SurfaceFeed::stats() const
{
    std::lock_guard lock(mutex_);
    return stats_;
}

namespace {
using Microsoft::WRL::ComPtr;

// Owned by the scene graph, never the GUI item. Member destruction order is
// deliberate: image node -> borrowed QSGTexture wrapper -> native texture.
class SurfaceNode final : public QSGNode {
public:
    explicit SurfaceNode(QSGImageNode *image) : image_(image)
    {
        image_->setFlag(QSGNode::OwnedByParent, false);
        image_->setOwnsTexture(false);
        appendChildNode(image_.get());
    }

    void replace(SurfaceFrame frame, std::unique_ptr<QSGTexture> wrapper)
    {
        image_->setTexture(wrapper.get());
        image_->setSourceRect(QRectF(QPointF(), wrapper->textureSize()));
        wrapper_ = std::move(wrapper);
        native_ = std::move(frame);
    }

    void setRect(const QRectF &rect) { image_->setRect(rect); }
    void setFiltering(QSGTexture::Filtering f) { image_->setFiltering(f); }
    QSize textureSize() const { return wrapper_->textureSize(); }
    FrameMeta meta() const { return native_.meta; }
private:
    SurfaceFrame native_;
    std::unique_ptr<QSGTexture> wrapper_;
    std::unique_ptr<QSGImageNode> image_;
};

bool sameDevice(ID3D11Device *qtDevice, ID3D11Texture2D *texture)
{
    ComPtr<ID3D11Device> owner;
    texture->GetDevice(owner.GetAddressOf());
    if (qtDevice == owner.Get())
        return true;
    ComPtr<IUnknown> qtIdentity, ownerIdentity;
    return owner.Get() && SUCCEEDED(owner.As(&ownerIdentity))
        && SUCCEEDED(qtDevice->QueryInterface(IID_PPV_ARGS(qtIdentity.GetAddressOf())))
        && qtIdentity.Get() == ownerIdentity.Get();
}

SyncResult checkAdapter(ID3D11Device *device, AdapterPolicy policy)
{
    ComPtr<IDXGIDevice> dxgi;
    ComPtr<IDXGIAdapter> adapter;
    ComPtr<IDXGIAdapter1> adapter1;
    DXGI_ADAPTER_DESC1 info{};
    if (FAILED(device->QueryInterface(IID_PPV_ARGS(dxgi.GetAddressOf())))
        || FAILED(dxgi->GetAdapter(adapter.GetAddressOf())) || FAILED(adapter.As(&adapter1))
        || FAILED(adapter1->GetDesc1(&info)))
        return SyncResult::UnknownAdapter;
    if ((info.Flags & DXGI_ADAPTER_FLAG_SOFTWARE) && policy == AdapterPolicy::HardwareOnly)
        return SyncResult::SoftwareAdapter;
    return SyncResult::None;
}

SyncResult importSurface(QQuickWindow *window, SurfaceFrame frame, AdapterPolicy policy, SurfaceNode *&node)
{
    const auto &texture = frame.texture;
    auto *ri = window->rendererInterface();
    if (!ri || ri->graphicsApi() != QSGRendererInterface::Direct3D11)
        return SyncResult::UnsupportedBackend;
    auto *device = static_cast<ID3D11Device *>(ri->getResource(window, QSGRendererInterface::DeviceResource));
    if (!device)
        return SyncResult::NoSceneGraphDevice;
    if (device->GetCreationFlags() & D3D11_CREATE_DEVICE_SINGLETHREADED)
        return SyncResult::SingleThreadedDevice;
    if (!sameDevice(device, texture.Get()))
        return SyncResult::ForeignDevice;

    D3D11_TEXTURE2D_DESC d{};
    texture->GetDesc(&d);
    if (d.Format != DXGI_FORMAT_R8G8B8A8_UNORM)
        return SyncResult::UnsupportedFormat;
    constexpr UINT binds = D3D11_BIND_SHADER_RESOURCE | D3D11_BIND_RENDER_TARGET;
    if (!d.Width || !d.Height || d.ArraySize != 1 || d.MipLevels != 1
        || d.SampleDesc.Count != 1 || d.SampleDesc.Quality || d.MiscFlags || d.CPUAccessFlags
        || !(d.BindFlags & D3D11_BIND_SHADER_RESOURCE) || (d.BindFlags & ~binds)
        || (d.Usage != D3D11_USAGE_DEFAULT && d.Usage != D3D11_USAGE_IMMUTABLE))
        return SyncResult::UnsupportedLayout;

    // An existing node belongs to this scene graph; Qt destroys it on invalidation.
    if (!node) {
        auto adapter = checkAdapter(device, policy);
        if (adapter != SyncResult::None)
            return adapter;
        // Device-owned marker also covers node replacement and shared Qt windows.
        static constexpr GUID latencyConfigured{0xafe4e05d,0x7255,0x4dd6,{0xaa,0x0b,0xef,0x44,0x19,0xda,0x7f,0x55}};
        UINT attempted = 1, bytes = sizeof(attempted);
        if (device->GetPrivateData(latencyConfigured, &bytes, &attempted) == DXGI_ERROR_NOT_FOUND) {
            ComPtr<IDXGIDevice1> dxgi;
            if (SUCCEEDED(device->QueryInterface(IID_PPV_ARGS(dxgi.GetAddressOf()))))
                dxgi->SetMaximumFrameLatency(1);
            device->SetPrivateData(latencyConfigured, sizeof(attempted), &attempted);
        }
    }
    using Native = QNativeInterface::QSGD3D11Texture;
    std::unique_ptr<QSGTexture> wrapper(Native::fromNative(texture.Get(), window, QSize(int(d.Width), int(d.Height))));
    auto *imported = wrapper ? wrapper->nativeInterface<Native>() : nullptr;
    if (!imported || imported->nativeTexture() != texture.Get())
        return SyncResult::ImportFailed;
    if (!node) {
        auto *image = window->createImageNode();
        if (!image)
            return SyncResult::ImportFailed;
        node = new SurfaceNode(image);
    }
    if (frame.meta.width <= 0 || frame.meta.height <= 0) {
        frame.meta.width = int(d.Width);
        frame.meta.height = int(d.Height);
    }
    node->replace(std::move(frame), std::move(wrapper));
    return SyncResult::Wrapped;
}

qreal effectiveDpr(const QQuickWindow *window)
{
    const qreal dpr = window ? window->effectiveDevicePixelRatio() : 1;
    return dpr > 0 ? dpr : 1;
}

QRectF logicalRect(PhysicalRect rect, qreal dpr)
{
    if (rect.isEmpty()) return {};
    return {rect.x / dpr, rect.y / dpr, rect.width / dpr, rect.height / dpr};
}
} // namespace

D3D11SurfaceItem::D3D11SurfaceItem(QQuickItem *parent, AdapterPolicy policy)
    : QQuickItem(parent), adapterPolicy_(policy), feed_(new D3D11SurfaceFeed(this))
{
    setFlag(ItemHasContents, true);
    setClip(true);
    connect(this, &D3D11SurfaceItem::framePresented, this, [this](FrameMeta meta) {
        const bool resized = meta.width != frameWidth() || meta.height != frameHeight();
        presented_ = meta;
        if (resized) refreshViewport();
    });
    connect(this, &QQuickItem::windowChanged, this, &D3D11SurfaceItem::attachWindow);
    connect(this, &QQuickItem::visibleChanged, this, [this] {
        if (isVisible()) update();
    });
    attachWindow(window());
}

void D3D11SurfaceItem::attachWindow(QQuickWindow *w)
{
    if (trackedWindow_) trackedWindow_->removeEventFilter(this);
    trackedWindow_ = w;
    disconnect(swap_); disconnect(invalidated_); disconnect(visibility_); disconnect(screen_);
    resetPresentation();
    updatePhysicalGeometry();
    if (!w) return;
    w->installEventFilter(this);
    screen_ = connect(w, &QWindow::screenChanged, this, &D3D11SurfaceItem::updatePhysicalGeometry);
    visibility_ = connect(w, &QWindow::visibilityChanged, this, [this,w] {
        if (!w->isVisible() || w->visibility() == QWindow::Minimized) resetPresentation();
        else update();
    });
    invalidated_ = connect(w, &QQuickWindow::sceneGraphInvalidated, this,
                           &D3D11SurfaceItem::resetPresentation, Qt::QueuedConnection);
    swap_ = connect(w, &QQuickWindow::frameSwapped, this, [feed=feed_,w] {
        // A swap can overlap GUI destruction. close() detaches the receiver
        // under the same lock used to post this contextual notification.
        std::lock_guard lock(feed->mutex_);
        const auto meta = std::exchange(feed->drawing_, {});
        auto *item = static_cast<D3D11SurfaceItem *>(feed->receiver_);
        if (!item || !meta.width) return;
        QMetaObject::invokeMethod(item, [item,w,meta,epoch=feed->drawingEpoch_] {
            if (epoch != item->visibilityEpoch_ || item->window() != w || !w->isExposed()
                || !item->isVisible() || w->visibility() == QWindow::Minimized) return;
            emit item->framePresented(meta);
        }, Qt::QueuedConnection);
    }, Qt::DirectConnection);
}

bool D3D11SurfaceItem::eventFilter(QObject *watched, QEvent *event)
{
    if (event->type() == QEvent::Expose && watched == trackedWindow_ && trackedWindow_->isExposed())
        update();
    return QQuickItem::eventFilter(watched, event);
}

D3D11SurfaceItem::~D3D11SurfaceItem()
{
    // QQuickItem detaches from the window in its destructor, after all
    // surface members are gone. Don't re-enter either attachWindow slot.
    disconnect(this, nullptr, this, nullptr);
    if (trackedWindow_) trackedWindow_->removeEventFilter(this);
    disconnect(swap_); disconnect(invalidated_); disconnect(visibility_); disconnect(screen_);
    feed_->close();
}

QSGNode *D3D11SurfaceItem::updatePaintNode(QSGNode *oldNode, UpdatePaintNodeData *)
{
    auto *node = static_cast<SurfaceNode *>(oldNode);
    if (auto pending = feed_->take()) {
        const auto result = pending->texture.Get() ? importSurface(window(), std::move(*pending), adapterPolicy_, node)
                                           : SyncResult::Cleared;
        feed_->record(result);
        if (result != SyncResult::Wrapped) {
            feed_->drawing_ = {};
            QMetaObject::invokeMethod(this, &D3D11SurfaceItem::resetPresentation, Qt::QueuedConnection);
            delete node; // Fail closed: don't silently keep showing a stale frame
            return nullptr;
        }
    }
    if (node) {
        const auto meta = node->meta();
        feed_->drawing_ = meta;
        feed_->drawingEpoch_ = visibilityEpoch_;
        double x = panX_, y = panY_;
        const auto phys = frameRect(meta, x, y);
        const auto texture = node->textureSize();
        const bool nearest = !phys.isEmpty() && phys.width == texture.width() && phys.height == texture.height();
        node->setRect(logicalRect(phys, effectiveDpr(window())));
        node->setFiltering(nearest ? QSGTexture::Nearest : QSGTexture::Linear);
        std::lock_guard lock(feed_->mutex_);
        feed_->stats_.lastNearest = nearest;
        feed_->stats_.lastTextureWidth = texture.width();
        feed_->stats_.lastTextureHeight = texture.height();
        feed_->stats_.lastSourceSize = QSize(meta.width, meta.height);
    }
    return node;
}

void D3D11SurfaceItem::geometryChange(const QRectF &now, const QRectF &before)
{
    QQuickItem::geometryChange(now, before);
    if (now.size() != before.size()) updatePhysicalGeometry();
}

void D3D11SurfaceItem::itemChange(ItemChange change, const ItemChangeData &value)
{
    QQuickItem::itemChange(change, value);
    if (change == ItemDevicePixelRatioHasChanged) updatePhysicalGeometry();
}

void D3D11SurfaceItem::updatePhysicalGeometry()
{
    emit physicalSizeChanged();
    refreshViewport();
}

void D3D11SurfaceItem::resetPresentation()
{
    ++visibilityEpoch_;
    presented_ = {};
    centerPending_ = actualSize_;
    refreshViewport();
    emit surfaceLost();
}

QSize D3D11SurfaceItem::physicalSize() const
{
    const auto dpr = effectiveDpr(window());
    return {std::max(0, int(std::lround(width() * dpr))), std::max(0, int(std::lround(height() * dpr)))};
}

QRectF D3D11SurfaceItem::viewportRect() const
{
    return logicalRect(viewport_, effectiveDpr(window()));
}

PhysicalRect D3D11SurfaceItem::frameRect(FrameMeta meta, double &x, double &y) const
{
    const auto canvas = physicalSize();
    return computeViewportPixels(canvas.width(), canvas.height(), meta.width, meta.height,
                                 actualSize_, zoom_, x, y, centerPending_);
}

void D3D11SurfaceItem::refreshViewport()
{
    viewport_ = frameRect(presented_, panX_, panY_);
    if (!viewport_.isEmpty()) centerPending_ = false;
    emit viewportChanged();
    update();
}

qreal D3D11SurfaceItem::hScrollSize() const
{
    return viewport_.width ? std::min(1., double(physicalSize().width()) / viewport_.width) : 1.;
}

qreal D3D11SurfaceItem::vScrollSize() const
{
    return viewport_.height ? std::min(1., double(physicalSize().height()) / viewport_.height) : 1.;
}

void D3D11SurfaceItem::setActualSize(bool enabled)
{
    if (actualSize_ == enabled) return;
    actualSize_ = centerPending_ = enabled;
    zoom_ = 1;
    refreshViewport();
    emit actualSizeChanged();
}

void D3D11SurfaceItem::setZoomFactor(qreal zoom)
{
    zoomAt(zoom, boundingRect().center());
}

void D3D11SurfaceItem::zoomAt(qreal factor, QPointF anchor)
{
    if (!std::isfinite(factor) || !std::isfinite(anchor.x()) || !std::isfinite(anchor.y())) return;
    factor = std::clamp(factor, .25, 4.);
    if (actualSize_ && zoom_ == factor) return;
    const bool entering = !actualSize_;
    actualSize_ = true;
    zoom_ = factor;
    const QPointF pixel = anchor * effectiveDpr(window());
    centerPending_ = viewport_.isEmpty();
    if (!centerPending_) {
        const double u = (pixel.x() - viewport_.x) / viewport_.width;
        const double v = (pixel.y() - viewport_.y) / viewport_.height;
        panX_ = u * std::lround(frameWidth() * zoom_) - pixel.x();
        panY_ = v * std::lround(frameHeight() * zoom_) - pixel.y();
    }
    refreshViewport();
    if (entering) emit actualSizeChanged();
}

void D3D11SurfaceItem::setPan(double x, double y)
{
    if (!actualSize_ || !std::isfinite(x) || !std::isfinite(y)) return;
    frameRect(presented_, x, y);
    if (x == panX_ && y == panY_) return;
    panX_ = x;
    panY_ = y;
    refreshViewport();
}

void D3D11SurfaceItem::panByLogical(qreal dx, qreal dy)
{
    const auto dpr = effectiveDpr(window());
    setPan(panX_ - dx * dpr, panY_ - dy * dpr);
}

void D3D11SurfaceItem::setScrollPosition(qreal hPos, qreal vPos)
{
    setPan(hPos * viewport_.width, vPos * viewport_.height);
}
} // namespace landremote::render
