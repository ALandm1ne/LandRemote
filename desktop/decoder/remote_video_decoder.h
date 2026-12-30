#pragma once
#include "nv12_presenter.h"
#include <chrono>
#include <condition_variable>
#include <deque>
#include <functional>
#include <thread>

class QJsonObject;
QJsonObject probeQuickDecodeCaps(ID3D11Device *device);
QString quickHevc444Support(ID3D11Device *device);
HRESULT openQuickSurfaceDecoderEx(ID3D11Device *, int, int, LRCodec **, char *, int);

namespace landremote::decoder {
struct VideoStreamConfig {
    quint32 configId = 0;
    quint64 epoch = 0;
    QString codec, profile, tier, framing, chroma;
    int level = 0, bitDepth = 0;
    quint32 codedW = 0, codedH = 0, visibleX = 0, visibleY = 0, visibleW = 0, visibleH = 0;
    QString primaries, transfer, matrix, range;
    quint32 maxAU = 0;

    int codecId() const {
        if (codec == "av1") return LR_VIDEO_CODEC_AV1;
        if (codec == "hevc") return LR_VIDEO_CODEC_HEVC;
        return codec == "h264" ? LR_VIDEO_CODEC_H264 : 0;
    }
    int chromaId() const { return chroma == "4:4:4" ? LR_CHROMA_444 : LR_CHROMA_420; }
    bool supported() const;
    bool matches(quint32 id, quint64 streamEpoch) const { return configId == id && epoch == streamEpoch; }
};

struct VideoAU {
    QByteArray bytes;
    render::FrameMeta meta;
    bool idr = false;
    uint32_t configId = 0;
    uint64_t epoch = 0;
    uint8_t codec = 1;
    uint32_t rtpTimestamp90k = 0;
};

enum class DecoderFailure { Recovering, Terminal };

// Keep the no-output deadline and the interruptible poll on the same clock.
struct DecoderClock {
    using Time = std::chrono::steady_clock::time_point;
    virtual ~DecoderClock() = default;
    virtual Time now() const { return std::chrono::steady_clock::now(); }
    virtual void waitUntil(std::condition_variable &wake, std::unique_lock<std::mutex> &lock, Time deadline)
    {
        wake.wait_until(lock, deadline);
    }
};

class RemoteVideoDecoder final {
public:
    RemoteVideoDecoder(ID3D11Device *device, std::shared_ptr<render::D3D11SurfaceFeed> feed,
                       std::function<void()> requestKey, std::function<void(HRESULT, DecoderFailure)> error,
                       std::shared_ptr<DecoderClock> clock = std::make_shared<DecoderClock>());
    ~RemoteVideoDecoder();
    HRESULT deviceStatus() const { return device_ ? device_->GetDeviceRemovedReason() : E_NOINTERFACE; }
    QString hevc444Support() const { return quickHevc444Support(device_.Get()); }
    QString activeDecoderMode() const;
    // False after terminal failure, or when the AU cannot start a valid reference chain.
    bool configure(const VideoStreamConfig &cfg, QString *reasonOut);
    bool submit(VideoAU au);
    void reset();
    void setTargetSize(QSize size);
    void setViewport(ViewportRequest request);
    void setFrameRate(int fps);
private:
    // Bind source identity on AU admission, before any MFT buffering. Window
    // and visibility epochs, in contrast, belong to each local repaint.
    struct SourceIdentity {
        quint64 sourceRevision = 0, displayRevision = 0;
        bool matches(const ViewportRequest &request) const {
            return sourceRevision == request.sourceRevision && displayRevision == request.displayRevision;
        }
    };
    struct QueuedAU {
        VideoAU unit;
        SourceIdentity source;
    };
    void run();
    void dropQueueLocked();
    Microsoft::WRL::ComPtr<ID3D11Device> device_;
    std::shared_ptr<render::D3D11SurfaceFeed> feed_;
    std::function<void()> requestKey_;
    std::function<void(HRESULT, DecoderFailure)> error_;
    std::shared_ptr<DecoderClock> clock_;
    mutable std::mutex mutex_;
    ViewportRequest viewport_;
    bool viewportDirty_ = false;
    int frameRate_ = LR_FPS;
    std::condition_variable wake_;
    std::deque<QueuedAU> queue_;
    std::optional<VideoStreamConfig> requested_, active_;
    std::condition_variable configured_;
    QString configError_, decoderMode_;
    bool version2_ = false;
    bool stopping_ = false, needIdr_ = true;
    unsigned generation_ = 0;
    unsigned overflowEpoch_ = 0;
    std::thread worker_;
};
}
