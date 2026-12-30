#pragma once
#include "nv12_presenter.h"
#include <chrono>
#include <condition_variable>
#include <deque>
#include "decode_metrics.h"
#include "quick_soft_output.h"
#include <future>
#include <functional>
#include <thread>

class QJsonObject;
QJsonObject probeQuickDecodeCaps(ID3D11Device *device);
QString quickHevc444Support(ID3D11Device *device);
HRESULT openQuickSurfaceDecoderEx(ID3D11Device *, int, int, LRCodec **, char *, int);

namespace landremote::decoder {
// Only the protocol adapter can supply these after verifying the stream's
// limits and recovery barrier. Legacy VideoConfig remains unchanged.
struct DecodeGuard {
    DecodeLimits limits;
    uint64_t connectionGeneration = 0;
    uint32_t recoveryId = 0;
};

struct VideoStreamConfig {
    quint32 configId = 0;
    quint64 epoch = 0;
    QString codec, profile, tier, framing, chroma;
    int level = 0, bitDepth = 0;
    quint32 codedW = 0, codedH = 0, visibleX = 0, visibleY = 0, visibleW = 0, visibleH = 0;
    QString primaries, transfer, matrix, range;
    quint32 maxAU = 0;
    std::optional<DecodeGuard> guard;
    // Local output policy. True requires an active native PQ presenter and
    // a ticket frozen on each AU. False selects the GPU SDR fallback.
    bool hdrOutput = false;
    float sdrWhiteNits = 80;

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
    uint32_t recoveryId = 0;
    bool strictRestart = false; // set only by the verified HEVC inspector path
    render::HdrTicket hdrTicket{};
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


struct ConfigureTicket {
    uint64_t connectionGeneration = 0, epoch = 0;
    uint32_t configId = 0, recoveryId = 0;
    uint64_t decoderGeneration = 0, deviceGeneration = 0;
};
struct ConfigureResult {
    ConfigureTicket ticket;
    bool ok = false;
    DecodePath path = DecodePath::Unsupported;
    HRESULT hr = E_ABORT;
    QString reason = QStringLiteral("decoder_open_failed");
};

// The frozen recovery fixture supplies a surface-only MFT implementation.
// Keep its link boundary independent of the real Media Foundation library.
#ifdef LANDREMOTE_RECOVERY_TEST_METADATA
inline constexpr OpenQuickDecoder defaultQuickDecoder = nullptr;
#else
inline constexpr OpenQuickDecoder defaultQuickDecoder = openQuickDecoder;
#endif

class RemoteVideoDecoder final {
public:
    RemoteVideoDecoder(ID3D11Device *device, std::shared_ptr<render::D3D11SurfaceFeed> feed,
                       std::function<void()> requestKey, std::function<void(HRESULT, DecoderFailure)> error,
                       std::shared_ptr<DecoderClock> clock = std::make_shared<DecoderClock>(),
                       OpenQuickDecoder open = defaultQuickDecoder);
    ~RemoteVideoDecoder();
    HRESULT deviceStatus() const;
    QString hevc444Support() const { return quickHevc444Support(device_.Get()); }
    QString activeDecoderMode() const;
    DecodeWindow metrics(bool rotate = false) const;
    std::future<ConfigureResult> configureAsync(const VideoStreamConfig &, ConfigureTicket *ticket = nullptr);
    bool configure(const VideoStreamConfig &cfg, QString *reasonOut);
    bool submit(VideoAU au);
    // GUI thread. Pass *frame to HdrPresenter::present and retain the
    // shared handle until SamplingDone, also on a failed Present.
    P010Presenter::Frame takeHdrFrame();
    void reset();
    void requestStop();
    void setTargetSize(QSize size);
    void setViewport(ViewportRequest request);
    void setFrameRate(int fps);
private:
    struct State;
    Microsoft::WRL::ComPtr<ID3D11Device> device_;
    std::shared_ptr<State> state_;
    std::thread worker_;
};
}
