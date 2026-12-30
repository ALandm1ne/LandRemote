#pragma once

#include <landremote/render/frame_geometry.h>

#include <QPointer>
#include <QQuickItem>
#include <d3d11.h>
#include <wrl/client.h>

#include <cstdint>
#include <memory>
#include <mutex>
#include <optional>

namespace landremote::render {

using Texture2D = Microsoft::WRL::ComPtr<ID3D11Texture2D>;

// Quick exposes the full (possibly clipped) image to scrollbars and zoom anchors.
PhysicalRect computeViewportPixels(int canvasW, int canvasH, int frameW, int frameH,
                                   bool actualSize, double zoom, double &panX, double &panY,
                                   bool center = false);

struct SurfaceFrame {
    Texture2D texture;
    FrameMeta meta;
    std::shared_ptr<void> lease;
    std::optional<AppliedViewport> viewport;
};

enum class AdapterPolicy { HardwareOnly, AllowSoftwareForTest };
enum class SubmitResult { Queued, EmptyTexture, Closed };
enum class SyncResult {
    None, Wrapped, Cleared, UnsupportedBackend, NoSceneGraphDevice,
    ForeignDevice, SingleThreadedDevice, UnknownAdapter, SoftwareAdapter,
    UnsupportedFormat, UnsupportedLayout, ImportFailed
};

struct SurfaceStats {
    std::uint64_t submitted = 0;        // non-null frames queued, not necessarily rendered
    std::uint64_t superseded = 0;       // pending frames overwritten by submit or clear
    std::uint64_t discardedOnClose = 0; // pending frame at item destruction
    std::uint64_t wrapped = 0;          // native texture installed on the image node, not Present()
    std::uint64_t rejected = 0;         // frames refused at scene graph sync
    SyncResult lastSync = SyncResult::None;
    bool lastNearest = false;
    int lastTextureWidth = 0, lastTextureHeight = 0;
    QSize lastSourceSize{0, 0};
};

// The producer thread owns a shared feed handle. Superseding an unpublished
// frame releases its lease. The producer may recycle a texture only after
// the feed/node lease is released and its sampling fence signals.
class D3D11SurfaceFeed final : public std::enable_shared_from_this<D3D11SurfaceFeed> {
public:
    [[nodiscard]] SubmitResult submit(SurfaceFrame frame);
    [[nodiscard]] SubmitResult submit(Texture2D texture, FrameMeta meta = {}, std::shared_ptr<void> lease = {});
    [[nodiscard]] SubmitResult clear();
    [[nodiscard]] SurfaceStats stats() const;

private:
    friend class D3D11SurfaceItem;
    friend class SurfaceFeedTestAccess;
    explicit D3D11SurfaceFeed(QQuickItem *item) : receiver_(item) {}
    SubmitResult enqueue(SurfaceFrame frame);
    std::optional<SurfaceFrame> take();
    void discardPending();
    void record(SyncResult result);
    void close();

    mutable std::mutex mutex_;
    QQuickItem *receiver_;              // guarded by mutex_; detached before QObject teardown
    bool wakePosted_ = false;
    std::optional<SurfaceFrame> pending_;  // no change / explicit clear / frame
    SurfaceStats stats_;
};

// Create, size, and destroy on the GUI thread. The feed may outlive the item.
class D3D11SurfaceItem : public QQuickItem {
    Q_OBJECT
    Q_PROPERTY(QRectF viewportRect READ viewportRect NOTIFY viewportChanged)
    Q_PROPERTY(int frameWidth READ frameWidth NOTIFY viewportChanged)
    Q_PROPERTY(int frameHeight READ frameHeight NOTIFY viewportChanged)
    Q_PROPERTY(bool actualSize READ actualSize WRITE setActualSize NOTIFY actualSizeChanged)
    Q_PROPERTY(qreal zoomFactor READ zoomFactor WRITE setZoomFactor NOTIFY viewportChanged)
    Q_PROPERTY(qreal panX READ panX WRITE setPanX NOTIFY viewportChanged)
    Q_PROPERTY(qreal panY READ panY WRITE setPanY NOTIFY viewportChanged)
    Q_PROPERTY(qreal contentWidth READ contentWidth NOTIFY viewportChanged)
    Q_PROPERTY(qreal contentHeight READ contentHeight NOTIFY viewportChanged)
    Q_PROPERTY(qreal hScrollPosition READ hScrollPosition NOTIFY viewportChanged)
    Q_PROPERTY(qreal hScrollSize READ hScrollSize NOTIFY viewportChanged)
    Q_PROPERTY(qreal vScrollPosition READ vScrollPosition NOTIFY viewportChanged)
    Q_PROPERTY(qreal vScrollSize READ vScrollSize NOTIFY viewportChanged)
    Q_PROPERTY(bool scrollableX READ scrollableX NOTIFY viewportChanged)
    Q_PROPERTY(bool scrollableY READ scrollableY NOTIFY viewportChanged)
public:
    explicit D3D11SurfaceItem(QQuickItem *parent = nullptr,
                              AdapterPolicy policy = AdapterPolicy::HardwareOnly, bool requireViewport = false);
    ~D3D11SurfaceItem() override;
    [[nodiscard]] std::shared_ptr<D3D11SurfaceFeed> feed() const { return feed_; }

    Commit shownCommit(bool forInput = false) const;
    AppliedViewport canvasIdentity() const;
    // Both retire the current visibility epoch on the GUI thread. Revocation
    // keeps size hints for relayout. Invalidation also forgets the old source.
    void revokePresentation();
    void invalidatePresentation();
    QRectF viewportRect() const;
    QSize physicalSize() const;
    int frameWidth() const { return presented_.width; }
    int frameHeight() const { return presented_.height; }
    bool actualSize() const { return actualSize_; }
    qreal zoomFactor() const { return zoom_; }
    qreal panX() const { return panX_; }
    qreal panY() const { return panY_; }
    qreal contentWidth() const { return viewportRect().width(); }
    qreal contentHeight() const { return viewportRect().height(); }
    qreal hScrollPosition() const { return viewport_.width ? panX_ / viewport_.width : 0; }
    qreal vScrollPosition() const { return viewport_.height ? panY_ / viewport_.height : 0; }
    qreal hScrollSize() const;
    qreal vScrollSize() const;
    bool scrollableX() const { return hScrollSize() < 1; }
    bool scrollableY() const { return vScrollSize() < 1; }
    Q_INVOKABLE void setActualSize(bool enabled);
    Q_INVOKABLE void setZoomFactor(qreal zoom);
    Q_INVOKABLE void zoomAt(qreal factor, QPointF anchorLogical);
    Q_INVOKABLE void panByLogical(qreal dx, qreal dy);
    Q_INVOKABLE void setScrollPosition(qreal hPos, qreal vPos);
    void setPanX(qreal x) { setPan(x, panY_); }
    void setPanY(qreal y) { setPan(panX_, y); }
signals:
    void actualSizeChanged();
    void physicalSizeChanged();
    void viewportChanged();
    void framePresented(landremote::render::FrameMeta meta);
    void surfaceLost();

protected:
    bool eventFilter(QObject *watched, QEvent *event) override;
    QSGNode *updatePaintNode(QSGNode *oldNode, UpdatePaintNodeData *) override;
    void geometryChange(const QRectF &newGeometry, const QRectF &oldGeometry) override;
    void itemChange(ItemChange change, const ItemChangeData &value) override;

private:
    FrameMeta presented_;
    bool actualSize_ = false, centerPending_ = false;
    double zoom_ = 1, panX_ = 0, panY_ = 0;
    PhysicalRect viewport_;
    void refreshViewport();
    void setPan(double x, double y);
    PhysicalRect frameRect(FrameMeta meta, double &x, double &y) const;
    std::shared_ptr<PresentationState> state_ = std::make_shared<PresentationState>();
    Commit delivered_;
    bool requireViewport_;
    void consumeSwap();
    void lost();
    QPointer<QQuickWindow> trackedWindow_;
    QMetaObject::Connection swap_, swappedGui_, invalidated_, lostGui_, visibility_, screen_;
    void attachWindow(QQuickWindow *w);
    void updatePhysicalGeometry();
    const AdapterPolicy adapterPolicy_;
    const std::shared_ptr<D3D11SurfaceFeed> feed_;
};

} // namespace landremote::render
Q_DECLARE_METATYPE(landremote::render::FrameMeta)
