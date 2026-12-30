#include "remote_video_decoder.h"
#include "decode_backpressure.h"
#include "hevc_hdr_restart.hpp"
#include "ayuv_avx2.h"
#include <QDebug>
#include <algorithm>
#include <deque>
#include <map>
#include <mferror.h>
#include <timeapi.h>

HRESULT pushQuickSample(LRCodec *, const uint8_t *, int, int64_t, bool, int);

namespace landremote::decoder {
using namespace std::chrono_literals;
namespace {
using Time = DecoderClock::Time;
constexpr auto outputTimeout = 2s;
constexpr auto reopenDelay = 50ms;
constexpr int maxFailures = 3;
// The legacy transport also admits NACK bursts at 240 fps.
constexpr size_t legacyQueueLimit = 48, guardedQueueLimit = 16;

uint64_t elapsedUs(Time begin, Time end)
{
    return end > begin ? std::chrono::duration_cast<std::chrono::microseconds>(end - begin).count() : 0;
}

static bool isDeviceLostError(HRESULT hr)
{
    return hr == DXGI_ERROR_DEVICE_REMOVED || hr == DXGI_ERROR_DEVICE_RESET ||
           hr == DXGI_ERROR_DEVICE_HUNG || hr == DXGI_ERROR_DRIVER_INTERNAL_ERROR;
}


struct SourceIdentity {
    quint64 sourceRevision = 0, displayRevision = 0;
    quint64 windowGeneration = 0, visibilityEpoch = 0;
    bool native = false;
    bool matches(const ViewportRequest &request) const {
        return sourceRevision == request.sourceRevision && displayRevision == request.displayRevision &&
               (!native || (windowGeneration == request.windowGeneration && visibilityEpoch == request.visibilityEpoch));
    }
};

struct QueuedAU {
    VideoAU unit;
    SourceIdentity source;
    Time queued;
};
struct Picture {
    render::FrameMeta meta;
    SourceIdentity source;
    uint64_t decoderGeneration;
    uint32_t recoveryId;
    Time accepted;
    render::HdrTicket hdrTicket;
};
} // namespace

struct RemoteVideoDecoder::State {
    Microsoft::WRL::ComPtr<ID3D11Device> device_;
    std::shared_ptr<render::D3D11SurfaceFeed> feed_;
    std::function<void()> requestKey_;
    std::function<void(HRESULT, DecoderFailure)> error_;
    std::shared_ptr<DecoderClock> clock_;
    OpenQuickDecoder open_;
    uint64_t deviceGeneration_ = 0;
    DecodeMetrics metrics_;
    std::mutex mutex_, callbacks_;
    std::condition_variable wake_, retired_;
    ViewportRequest viewport_;
    bool viewportDirty_ = false;
    int frameRate_ = LR_FPS;
    std::deque<QueuedAU> queue_;
    std::optional<VideoStreamConfig> requested_, active_;
    P010Presenter::Frame hdrFrame_;
    ConfigureTicket ticket_;
    std::optional<std::promise<ConfigureResult>> response_;
    QString decoderMode_;
    bool version2_ = false, stopping_ = false, needIdr_ = true;
    bool finished_ = false, isolated_ = false;
    uint64_t generation_ = 0, overflowEpoch_ = 0;

    void run();
    void cancelLocked() {
        // Replacing the entire worker on the same device must not resurrect
        // an old native presentation ticket with the same config and epoch.
        static std::atomic<uint64_t> nextGeneration{0};
        if (active_ && active_->bitDepth == 10) (void)feed_->clear();
        if (response_) response_->set_value({ticket_});
        response_.reset();
        requested_.reset();
        active_.reset();
        hdrFrame_.reset();
        decoderMode_.clear();
        dropQueueLocked();
        generation_ = ++nextGeneration;
    }
    void dropQueueLocked() {
        queue_.clear();
        needIdr_ = true;
    }
    HRESULT deviceStatus() const { return device_ ? device_->GetDeviceRemovedReason() : E_NOINTERFACE; }
};

// A stalled external driver may outlive shutdown. Its complete worker state
// stays owned until return. Never start an unbounded series of replacements.
static std::atomic<unsigned> isolatedWorkers{0};

RemoteVideoDecoder::RemoteVideoDecoder(ID3D11Device *device, std::shared_ptr<render::D3D11SurfaceFeed> feed,
                                       std::function<void()> requestKey, std::function<void(HRESULT, DecoderFailure)> error,
                                       std::shared_ptr<DecoderClock> clock, OpenQuickDecoder open)
    : device_(device), state_(std::make_shared<State>())
{
    auto &s = *state_;
    s.device_ = device;
    s.feed_ = std::move(feed);
    s.requestKey_ = std::move(requestKey);
    s.error_ = std::move(error);
    s.clock_ = std::move(clock);
    s.open_ = open;
    s.deviceGeneration_ = quickDeviceGeneration(device);
    if (isolatedWorkers.load()) {
        s.finished_ = s.stopping_ = true;
        return;
    }
    worker_ = std::thread([state = state_] {
        state->run();
        state->metrics_.cancelRemaining(FrameOutcome::CanceledByShutdown);
        std::lock_guard lock(state->mutex_);
        state->finished_ = true;
        if (state->isolated_) --isolatedWorkers;
        state->retired_.notify_all();
    });
}

void RemoteVideoDecoder::requestStop()
{
    auto &s = *state_;
    {
        std::lock_guard lock(s.mutex_);
        s.stopping_ = true;
        s.cancelLocked();
    }
    s.wake_.notify_all();
}

RemoteVideoDecoder::~RemoteVideoDecoder()
{
    requestStop();
    if (!worker_.joinable()) return;
    auto &s = *state_;
    // Drain the short controller notifications, then prevent late callbacks.
    {
        std::lock_guard lock(s.callbacks_);
        s.error_ = {};
        s.requestKey_ = {};
    }
    std::unique_lock lock(s.mutex_);
    if (!s.retired_.wait_for(lock, 2s, [&] { return s.finished_; })) {
        s.isolated_ = true;
        ++isolatedWorkers;
        worker_.detach(); // owns only State, never the destroyed decoder
        return;
    }
    lock.unlock();
    worker_.join();
}

HRESULT RemoteVideoDecoder::deviceStatus() const
{
    return state_->deviceStatus();
}

DecodeWindow RemoteVideoDecoder::metrics(bool rotate) const
{
    return state_->metrics_.snapshot(state_->clock_->now(), rotate);
}

void RemoteVideoDecoder::setTargetSize(QSize size)
{
    ViewportRequest request;
    request.canvas = size;
    setViewport(request);
}

void RemoteVideoDecoder::setViewport(ViewportRequest request)
{
    auto &s = *state_;
    {
        std::lock_guard lock(s.mutex_);
        if (s.viewport_.sourceRevision != request.sourceRevision ||
            s.viewport_.displayRevision != request.displayRevision ||
            s.viewport_.visibilityEpoch != request.visibilityEpoch ||
            s.viewport_.windowGeneration != request.windowGeneration)
            s.hdrFrame_.reset();
        s.viewport_ = std::move(request);
        s.viewportDirty_ = true;
    }
    s.wake_.notify_one();
}

bool VideoStreamConfig::supported() const
{
    if (!configId || !epoch || !maxAU || maxAU > 4194304) return false;
    if (guard) {
        const auto &limits = guard->limits;
        if (!LANDREMOTE_ENABLE_DECODE_GUARD || !guard->connectionGeneration || !guard->recoveryId ||
            !limits.maxWidth || !limits.maxHeight || !limits.maxAU || limits.maxAU > maxAU || limits.hdr ||
            visibleW > limits.maxWidth || visibleH > limits.maxHeight ||
            codedW > std::min(3840u, limits.maxWidth) + 256 ||
            codedH > std::min(2160u, limits.maxHeight) + 256) return false;
    }
    if (bitDepth == 10) {
        if (chroma != "4:2:0" || primaries != "bt2020" || transfer != "pq" ||
            matrix != "bt2020nc" || range != "limited" || tier != "main" || level != 51 ||
            !(sdrWhiteNits >= 40 && sdrWhiteNits <= 1000)) return false;
        // Config can precede the first SPS. Never use a ceiling as geometry.
        const auto geometry = codedW | codedH | visibleW | visibleH | visibleX | visibleY;
        if (geometry && ((geometry & 1) || !visibleW || !visibleH || visibleW > 3840 || visibleH > 2160 ||
            codedW > 4096 || codedH > 2304 || visibleX > codedW || visibleW > codedW - visibleX ||
            visibleY > codedH || visibleH > codedH - visibleY)) return false;
        return (codec == "hevc" && framing == "annexb" && profile == "main10") ||
               (codec == "av1" && framing == "obu-size" && profile == "main");
    }
    if (bitDepth != 8 || hdrOutput || transfer == "pq") return false;
    if (chroma == "4:4:4" && (visibleW > 3840 || visibleH > 2160 || codedW > 4096 || codedH > 2304 ||
        visibleX > codedW || visibleW > codedW - visibleX || visibleY > codedH || visibleH > codedH - visibleY))
        return false;
    if (codec == "av1") return framing == "obu-size" && chroma == "4:2:0" && profile == "main";
    if (framing != "annexb") return false;
    if (codec == "h264") return chroma == "4:2:0" && profile == "high";
    return codec == "hevc" && ((chroma == "4:2:0" && profile == "main")
                           || (chroma == "4:4:4" && profile == "main_444"));
}


QString RemoteVideoDecoder::activeDecoderMode() const
{
    std::lock_guard lock(state_->mutex_);
    return state_->decoderMode_;
}

P010Presenter::Frame RemoteVideoDecoder::takeHdrFrame()
{
    std::lock_guard lock(state_->mutex_);
    return std::move(state_->hdrFrame_);
}

std::future<ConfigureResult> RemoteVideoDecoder::configureAsync(const VideoStreamConfig &cfg, ConfigureTicket *ticket)
{
    auto &s = *state_;
    std::promise<ConfigureResult> response;
    auto result = response.get_future();
    std::lock_guard lock(s.mutex_);
    s.cancelLocked();
    s.ticket_ = {cfg.guard ? cfg.guard->connectionGeneration : 0, cfg.epoch, cfg.configId,
                 cfg.guard ? cfg.guard->recoveryId : 0, s.generation_, s.deviceGeneration_};
    if (ticket) *ticket = s.ticket_;
    if (s.stopping_) response.set_value({s.ticket_});
    else {
        s.version2_ = true;
        s.requested_ = cfg;
        s.response_ = std::move(response);
        s.wake_.notify_one();
    }
    return result;
}

bool RemoteVideoDecoder::configure(const VideoStreamConfig &cfg, QString *reasonOut)
{
    ConfigureTicket ticket;
    auto response = configureAsync(cfg, &ticket);
    if (response.wait_for(5s) == std::future_status::ready) {
        auto result = response.get();
        if (reasonOut) *reasonOut = result.reason;
        return result.ok;
    }
    // Compatibility call for the existing synchronous GUI. A late success
    // must not activate a configuration already refused by its caller.
    auto &s = *state_;
    std::lock_guard lock(s.mutex_);
    if (s.generation_ == ticket.decoderGeneration) s.cancelLocked();
    s.wake_.notify_one();
    if (reasonOut) *reasonOut = QStringLiteral("decoder_open_failed");
    return false;
}

void RemoteVideoDecoder::reset()
{
    auto &s = *state_;
    std::lock_guard lock(s.mutex_);
    if (s.stopping_) return;
    s.cancelLocked();
    s.wake_.notify_one();
}

void RemoteVideoDecoder::setFrameRate(int fps)
{
    std::lock_guard lock(state_->mutex_);
    state_->frameRate_ = std::clamp(fps, 1, 240);
}

bool RemoteVideoDecoder::submit(VideoAU au)
{
    auto &s = *state_;
    bool request = false;
    {
        std::lock_guard lock(s.mutex_);
        if (s.stopping_ || (s.needIdr_ && !au.idr) || au.bytes.isEmpty() || au.bytes.size() > (4 << 20)) return false;
        if (s.version2_) {
            if (!s.active_ || !s.active_->matches(au.configId, au.epoch) || au.codec != s.active_->codecId()
                || au.bytes.size() > s.active_->maxAU) return false;
            if (s.active_->bitDepth == 10) {
                if (!au.meta.seq || au.meta.captureNs || au.meta.receivedNs <= 0) return false;
                if (au.codec == LR_VIDEO_CODEC_HEVC && au.idr && !au.strictRestart &&
                    (s.active_->hdrOutput || s.active_->guard || !hevc::hdrRestart(au.bytes, *s.active_)))
                    return false;
                const auto &t = au.hdrTicket;
                if (s.active_->hdrOutput && (t.configId != au.configId || t.epoch != au.epoch ||
                    t.decoderGeneration != s.generation_ || !t.outputGeneration ||
                    !t.visibilityGeneration || !t.layoutRevision)) return false;
            }
        } else if (au.configId || au.epoch || au.codec != LR_VIDEO_CODEC_H264) return false;
        const auto *guard = s.active_ && s.active_->guard ? &*s.active_->guard : nullptr;
        if (guard && (au.recoveryId != guard->recoveryId || au.bytes.size() > guard->limits.maxAU ||
            (s.needIdr_ && s.active_->chromaId() == LR_CHROMA_444 && !au.strictRestart))) return false;
        if ((au.meta.configId || au.meta.epoch) &&
            (au.meta.configId != au.configId || au.meta.epoch != au.epoch)) return false;
        au.meta.configId = au.configId;
        au.meta.epoch = au.epoch;
        if (s.queue_.size() >= (guard ? guardedQueueLimit : legacyQueueLimit)) {
            s.dropQueueLocked();
            ++s.overflowEpoch_;
            // Only a new guard/barrier can reauthorize a broken chain.
            const bool barrier = guard || (s.active_ && s.active_->bitDepth == 10);
            request = barrier || !au.idr;
            if (barrier) s.cancelLocked();
        }
        if (!request) {
            s.needIdr_ = false;
            const auto &v = s.viewport_;
            const SourceIdentity source{v.sourceRevision, v.displayRevision, v.windowGeneration, v.visibilityEpoch,
                                        s.active_ && s.active_->hdrOutput};
            s.queue_.push_back({std::move(au), source, s.clock_->now()});
        }
    }
    s.wake_.notify_one();
    if (request) {
        std::lock_guard lock(s.callbacks_);
        if (s.requestKey_) s.requestKey_();
    }
    return !request;
}

void RemoteVideoDecoder::State::run()
{
    struct TimerResolution {
        const bool active = timeBeginPeriod(1) == TIMERR_NOERROR;
        ~TimerResolution() { if (active) timeEndPeriod(1); }
    } timerResolution;
    struct Runtime {
        bool started = false;
        ~Runtime() { if (started) lr_stop(); }
    } runtime;
    const auto budget = std::make_shared<PixelBudget>();
    const auto options = decodeOptions();
    std::unique_ptr<LRCodec, decltype(&lr_free_codec)> codec(nullptr, lr_free_codec);
    std::unique_ptr<Nv12Presenter> presenter;
    QuickOutput output;
    DecodeLimits limits;
    std::optional<VideoStreamConfig> hdr;
    int codecId = LR_VIDEO_CODEC_H264, chromaId = LR_CHROMA_420;
    QString openedMode;
    // An initially provisional DXVA type can fail once the SPS is known.
    // Remember that choice across a new recovery barrier for this stream.
    std::optional<ConfigureTicket> softwareRequired;
    ConfigureTicket current{};
    uint64_t generation = 0, instance = 0, inputEpoch = 0;
    uint32_t recoveryId = 0;
    std::map<qint64, Picture> pending;
    std::optional<QuickSoftPicture> candidate;
    std::optional<QuickSoftPicture> uploaded;
    std::weak_ptr<void> previousLease;
    Picture candidateMeta{};
    QuickSurface latest;
    Picture latestMeta{};
    bool fresh = false, repaint = false;
    std::optional<Time> proof;
    DecodeBackpressure pressure;
    bool bufferedIdle = false, reopen = false, creditReleased = false;
    std::optional<Time> waitingSince;
    Time lastAttempt{};
    size_t queuedAtLastAttempt = 0;
    qint64 pts = 0, nextPts = 0, lastPts = 0, lastReceived = 0;
    int fps = LR_FPS, failures = 0;
    std::optional<QueuedAU> input;
    bool severe = false;

    auto discardCodec = [&](FrameOutcome reason) {
        metrics_.cancelRemaining(reason);
        pending.clear();
        input.reset();
        candidate.reset();
        uploaded.reset();
        latest = {};
        proof.reset();
        presenter.reset(); // retire producer leases before closing their MFT
        codec.reset();
        fresh = repaint = bufferedIdle = creditReleased = false;
        pressure = {};
        nextPts = lastPts = lastReceived = 0;
        waitingSince.reset();
    };
    auto fallbackToCpu = [&]() {
        disablePacked(device_.Get());
        if (FAILED(deviceStatus()) || presenter->checkConversion(DXGI_FORMAT_R8G8B8A8_UNORM) != S_OK) return false;
        DecodeCapabilities caps;
        caps.hevc444Software = caps.rgbaVP = true;
        caps.avx2 = options.avx2 && ayuvAvx2Available();
        output.path = selectQuickDecodePath(caps, codecId, chromaId, 8, false, options);
        if (output.path == DecodePath::Unsupported) return false;
        // The failed shader path is permanently retired on this device.
        // Its proof deadline cannot also be the CPU retry deadline.
        pressure = {};
        return true;
    };
    auto openDecoder = [&]() -> HRESULT {
        LRCodec *raw = nullptr;
        output = {};
        HRESULT hr;
        if (open_) {
            hr = open_(device_.Get(), codecId, chromaId, limits, budget, softwareRequired.has_value(), &raw, output);
        } else {
            char name[600]{};
            hr = openQuickSurfaceDecoderEx(device_.Get(), codecId, chromaId, &raw, name, sizeof(name));
            output.path = DecodePath::HardwareVP;
        }
        codec.reset(raw);
        if (FAILED(hr) || !codec) return FAILED(hr) ? hr : E_UNEXPECTED;
        ++instance;
        const bool tenBit = output.path == DecodePath::HardwareP010;
        if (tenBit != bool(hdr) || tenBit != bool(output.popP010) || (tenBit && output.pop)) return E_UNEXPECTED;
        const bool hardware = output.path == DecodePath::HardwareVP || tenBit;
        if (output.path == DecodePath::Unsupported || (!hardware && (!output.pop || !output.materialize)))
            return E_UNEXPECTED;
        openedMode = hardware ? QStringLiteral("hardware") : QStringLiteral("software");
        presenter = std::make_unique<Nv12Presenter>(device_.Get(), budget);
        if (tenBit) {
            openedMode.clear(); // the MFT's provisional type proves no actual DXVA output
            return presenter->p010().probe(!hdr->hdrOutput);
        }
        if (output.path == DecodePath::SoftwarePackedPS) {
            hr = presenter->checkConversion(DXGI_FORMAT_R8G8B8A8_UINT);
            if (hr != S_OK && !fallbackToCpu()) return FAILED(hr) ? hr : DXGI_ERROR_UNSUPPORTED;
        }
        return S_OK;
    };
    auto recover = [&](HRESULT hr, bool resourceFailure = false) {
        const HRESULT deviceHr = deviceStatus();
        const bool lost = FAILED(deviceHr) || isDeviceLostError(hr);
        if (FAILED(deviceHr)) hr = deviceHr;
        const bool requireConfig = recoveryId || hdr.has_value();
        bool terminal;
        {
            std::lock_guard lock(mutex_);
            if (stopping_) return false;
            if (!lost && generation != generation_) return true;
            terminal = lost || resourceFailure || ++failures >= maxFailures;
            stopping_ = terminal;
            if (terminal || requireConfig) cancelLocked();
            else {
                decoderMode_.clear();
                dropQueueLocked();
            }
        }
        qWarning("qt-decoder: hr=0x%08lx pending=%zu deviceLost=%d terminal=%d", hr, pending.size(), lost, terminal);
        if (!hdr && (terminal || recoveryId)) (void)feed_->clear();
        {
            std::lock_guard lock(callbacks_);
            if (error_) error_(hr, terminal ? DecoderFailure::Terminal : DecoderFailure::Recovering);
            if (!terminal && requestKey_) requestKey_();
        }
        if (terminal) return false;
        discardCodec(FrameOutcome::DroppedForReferenceRecovery);
        reopen = !requireConfig;
        return true;
    };

    auto pollOutput = [&](bool catchUp, unsigned &decoded, DecodeBackpressure::Batch &batch) -> HRESULT {
        do {
            ++batch.calls;
            QuickSoftPicture picture;
            QuickSurface surface;
            const auto start = clock_->now();
            int64_t timestamp = 0;
            HRESULT hr;
            if (output.pop) {
                const auto status = output.pop(codec.get(), picture);
                metrics_.sample(DecodeTiming::OutputCall, elapsedUs(start, clock_->now()));
                if (FAILED(status.hr)) return status.hr;
                if (status.result == PumpResult::FormatChanged || status.result == PumpResult::EventOnly) {
                    // These events consume no PTS. The pump checks real MFT
                    // output credit again before any further ProcessOutput.
                    continue;
                }
                if (status.result != PumpResult::Picture) break;
                if (status.hr != S_OK || !validAyuvLayout(picture.layout, limits.maxWidth, limits.maxHeight))
                    return MF_E_INVALIDMEDIATYPE;
                timestamp = picture.pts100ns;
            } else {
                surface.encoding = output.popP010 ? SurfaceEncoding::P010 :
                    chromaId == LR_CHROMA_444 ? SurfaceEncoding::DxvaAyuv : SurfaceEncoding::Nv12;
                surface.surface = std::make_shared<SurfaceLease>();
                if (output.popP010) {
                    LRDecodedColorV1 color{sizeof(color), 1};
                    auto &f = surface.surface->frame;
                    hr = output.popP010(codec.get(), &f, &color);
                    if (hr == S_OK && (color.pixel_format != LR_PIX_P010 || color.bit_depth != 10 ||
                        color.primaries != 9 || color.transfer != 16 || color.matrix != 9 || color.range != 1 ||
                        !color.generation || !f.sample || !f.texture || f.upload)) return LR_E_COLOR_INVALID;
                    if (hr == S_OK && hdr->visibleW && (UINT(f.width) != hdr->visibleW ||
                        UINT(f.height) != hdr->visibleH || UINT(f.x) != hdr->visibleX ||
                        UINT(f.y) != hdr->visibleY)) return MF_E_INVALIDMEDIATYPE;
                } else {
                    hr = lr_pop_surface(codec.get(), &surface.surface->frame);
                }
                metrics_.sample(DecodeTiming::OutputCall, elapsedUs(start, clock_->now()));
                if (chromaId == LR_CHROMA_444 && (hr == MF_E_INVALIDMEDIATYPE || hr == MF_E_NO_MORE_TYPES ||
                    hr == DXGI_ERROR_UNSUPPORTED)) softwareRequired = current;
                if (hr != S_OK) return hr;
                timestamp = surface.surface->frame.time_100ns;
            }

            const auto it = pending.find(timestamp);
            if (it == pending.end() || (output.pop && it != pending.begin()) ||
                it->second.decoderGeneration != instance || it->second.recoveryId != recoveryId)
                return E_UNEXPECTED;
            const auto &meta = it->second;
            const auto now = clock_->now();
            metrics_.sample(DecodeTiming::Residence, elapsedUs(meta.accepted, now));
            if (output.pop) {
                // A newer validated picture can take over CPU fallback if
                // the in-flight shader draw subsequently fails its proof.
                uploaded.reset();
                if (candidate) metrics_.finish(FrameOutcome::CoalescedBeforeUpload, now);
                picture.decoderGeneration = instance;
                picture.recoveryId = recoveryId;
                candidate = std::move(picture);
                candidateMeta = meta;
            } else {
                if (fresh) metrics_.finish(FrameOutcome::SupersededAfterUpload, now);
                latest = std::move(surface);
                latestMeta = meta;
                fresh = repaint = true;
            }
            pending.erase(it);
            ++decoded;
            waitingSince.reset();
            creditReleased = input.has_value();
            if (!output.pop || !catchUp || pending.empty()) break;
            std::lock_guard lock(mutex_);
            if (generation != generation_ || stopping_ || viewportDirty_) break;
        } while (batch.canPump(clock_->now()));
        return decoded ? S_OK : S_FALSE;
    };

    auto present = [&]() -> HRESULT {
        render::SurfaceFrame frame;
        HRESULT hr = S_OK;
        if (proof) {
            hr = presenter->pollProof(frame);
            if (hr == S_FALSE) return S_FALSE;
            metrics_.sample(DecodeTiming::ProducerFenceAge, elapsedUs(*proof, clock_->now()));
            proof.reset();
        } else {
            ViewportRequest view;
            {
                std::lock_guard lock(mutex_);
                if (generation != generation_ || stopping_) return S_FALSE;
                view = viewport_;
                viewportDirty_ = false;
            }
            if (candidate && !candidateMeta.source.matches(view)) {
                candidate.reset();
                metrics_.finish(FrameOutcome::CanceledByGeneration, clock_->now());
                pressure = {};
            }
            if (candidate) {
                QuickSurface next;
                if (candidate->decoderGeneration != instance || candidate->recoveryId != recoveryId) return E_UNEXPECTED;
                hr = output.materialize(codec.get(), *candidate, output.path, *presenter, next);
                if (hr == DXGI_ERROR_WAS_STILL_DRAWING) {
                    pressure.observe(PresentOutcome::UploadBusy, clock_->now());
                    return S_FALSE;
                }
                if (FAILED(hr)) {
                    if (output.path == DecodePath::SoftwarePackedPS && hr == DXGI_ERROR_UNSUPPORTED && fallbackToCpu())
                        return S_FALSE;
                    return hr;
                }
                if (hr != S_OK || !next) return E_UNEXPECTED;
                const auto &layout = candidate->layout;
                metrics_.upload(uint64_t(layout.width) * layout.height * 4, candidate->cpuRowCopyBytes,
                                candidate->uploadCpuUs, output.path != DecodePath::SoftwarePackedPS, candidate->convertUs);
                if (fresh) metrics_.finish(FrameOutcome::SupersededAfterUpload, clock_->now());
                latest = std::move(next);
                latestMeta = candidateMeta;
                fresh = repaint = true;
                if (output.path == DecodePath::SoftwarePackedPS) {
                    // Keep the source only until proof or a newer valid
                    // picture. Do not charge explicit copies twice on retry.
                    candidate->cpuRowCopyBytes = 0;
                    uploaded = std::move(candidate);
                }
                candidate.reset();
            }
            if (!latest || !repaint) return S_OK;
            if (!latestMeta.source.matches(view)) {
                if (fresh) metrics_.finish(FrameOutcome::CanceledByGeneration, clock_->now());
                latest = {};
                uploaded.reset();
                fresh = repaint = false;
                pressure = {};
                return S_OK;
            }
            presenter->setViewport(view);
            if (hdr) {
                if (!latest.p010) {
                    auto ticket = latestMeta.hdrTicket;
                    if (!hdr->hdrOutput) ticket = {current.epoch, generation, 0, 0, 0, current.configId};
                    hr = presenter->p010().copy(latest.surface, latestMeta.meta, ticket, latest.p010);
                    if (hr == S_OK) latest.surface.reset(); // copy query now pins the decoder sample
                }
                if (hr == S_OK && hdr->hdrOutput) {
                    std::lock_guard lock(mutex_);
                    if (generation != generation_ || stopping_ || !latestMeta.source.matches(viewport_))
                        return S_FALSE;
                    hdrFrame_ = std::move(latest.p010);
                    decoderMode_ = QStringLiteral("hardware");
                    metrics_.finish(FrameOutcome::HandedToFeed, clock_->now());
                    fresh = repaint = false;
                    pressure.observe(PresentOutcome::Queued, clock_->now());
                    failures = 0;
                    return S_OK;
                }
                if (hr == S_OK) hr = presenter->prepareSDR(latest.p010, hdr->sdrWhiteNits, frame);
            } else {
                hr = presenter->prepareQuick(latest, latestMeta.meta, frame);
            }
            if (hr == DXGI_ERROR_WAS_STILL_DRAWING) {
                pressure.observe(PresentOutcome::OutputBusy, clock_->now());
                return S_FALSE;
            }
            if (hr == S_FALSE) {
                proof = clock_->now();
                pressure.observe(PresentOutcome::ProofPending, *proof);
                return S_FALSE;
            }
        }
        if (FAILED(hr)) {
            if (output.path == DecodePath::SoftwarePackedPS) {
                disablePacked(device_.Get());
                if ((candidate || uploaded) && fallbackToCpu()) {
                    if (uploaded) {
                        candidate = std::move(uploaded);
                        uploaded.reset();
                        candidateMeta = latestMeta;
                    } else if (fresh) {
                        metrics_.finish(FrameOutcome::SupersededAfterUpload, clock_->now());
                    }
                    latest = {};
                    fresh = repaint = false;
                    return S_FALSE;
                }
            } else if (chromaId == LR_CHROMA_444 && output.path == DecodePath::HardwareVP &&
                       hr == DXGI_ERROR_UNSUPPORTED) softwareRequired = current;
            return hr;
        }
        if (!frame.viewport || !frame.texture) return E_UNEXPECTED;
        const auto pin = previousLease.lock();
        const auto pendingLease = frame.lease;
        {
            std::lock_guard lock(mutex_);
            if (generation != generation_ || stopping_ || latestMeta.decoderGeneration != instance ||
                latestMeta.recoveryId != recoveryId || !latestMeta.source.matches(viewport_) ||
                !viewport_.matches(*frame.viewport)) {
                repaint = true;
                return S_FALSE;
            }
            // Submission is serialized with revocation. Keep another
            // reference to the last lease until after leaving this lock.
            if (feed_->submit(std::move(frame)) != render::SubmitResult::Queued)
                return HRESULT_FROM_WIN32(ERROR_OPERATION_ABORTED);
            if (hdr) decoderMode_ = QStringLiteral("hardware");
        }
        previousLease = pendingLease;
        uploaded.reset();
        if (fresh) metrics_.finish(FrameOutcome::HandedToFeed, clock_->now(), presenter->lastBlitBudgetLimited());
        fresh = repaint = false;
        pressure.observe(PresentOutcome::Queued, clock_->now());
        failures = 0;
        return S_OK;
    };

    for (;;) {
        bool catchUp = false;
        {
            std::unique_lock lock(mutex_);
            auto interrupted = [&] { return stopping_ || generation != generation_; };
            if (reopen) {
                wake_.wait_for(lock, reopenDelay, [&] { return interrupted() || !queue_.empty(); });
            } else if (version2_ && !active_) {
                wake_.wait(lock, interrupted);
            } else if (runtime.started && !creditReleased) {
                auto ready = [&] {
                    return interrupted() || viewportDirty_ || (!input && !queue_.empty()) ||
                           (input && (inputEpoch != overflowEpoch_ || queue_.size() != queuedAtLastAttempt));
                };
                const bool work = input || (!pending.empty() && !bufferedIdle) || candidate || proof || (repaint && latest);
                // GPU retirement proceeds on its own real clock even when the
                // media clock is parked on a static or paused stream.
                if (!work && presenter && presenter->hasPendingBlits())
                    wake_.wait_for(lock, pressure.retryAfter(), ready);
                else if (!work) wake_.wait(lock, ready);
                else {
                    const auto deadline = clock_->now() + pressure.retryAfter();
                    while (!ready() && clock_->now() < deadline) clock_->waitUntil(wake_, lock, deadline);
                }
            }
            if (stopping_) return;
            if (generation != generation_) {
                generation = generation_;
                const auto cfg = requested_;
                current = ticket_;
                lock.unlock();
                discardCodec(FrameOutcome::CanceledByGeneration);
                failures = 0;
                reopen = false;
                if (cfg && softwareRequired && (!cfg->guard || cfg->chromaId() != LR_CHROMA_444 ||
                    current.connectionGeneration != softwareRequired->connectionGeneration ||
                    current.epoch != softwareRequired->epoch || current.configId != softwareRequired->configId))
                    softwareRequired.reset();
                (void)feed_->clear();
                if (cfg) {
                    QString reason;
                    HRESULT hr = E_INVALIDARG;
                    if (!cfg->supported()) reason = QStringLiteral("unsupported_format");
                    else {
                        codecId = cfg->codecId();
                        chromaId = cfg->chromaId();
                        recoveryId = cfg->guard ? cfg->guard->recoveryId : 0;
                        limits = cfg->guard ? cfg->guard->limits : DecodeLimits{};
                        limits.maxAU = std::min(limits.maxAU, cfg->maxAU);
                        hdr = cfg->bitDepth == 10 ? cfg : std::nullopt;
                        if (hdr) {
                            // Initial media-type hints only. The MFT reports
                            // actual allocation and aperture after the SPS.
                            limits.hdr = LRVideoSpecV1{sizeof(LRVideoSpecV1), 1, UINT(codecId), UINT(chromaId),
                                10, LR_PIX_P010, LR_ENCODING_PQ2020, cfg->visibleW ? cfg->visibleW : 1280u,
                                cfg->visibleH ? cfg->visibleH : 720u, LR_FPS, UINT(cfg->level), 0};
                        }
                        hr = runtime.started ? S_OK : lr_start();
                        runtime.started = SUCCEEDED(hr);
                        if (runtime.started) hr = openDecoder();
                        if (FAILED(hr)) reason = hr == DXGI_ERROR_UNSUPPORTED
                            ? QStringLiteral("unsupported_format") : QStringLiteral("decoder_open_failed");
                    }
                    if (!reason.isEmpty()) discardCodec(FrameOutcome::CanceledByGeneration);
                    lock.lock();
                    if (generation == generation_ && !stopping_) {
                        if (reason.isEmpty()) {
                            active_ = cfg;
                            decoderMode_ = openedMode;
                        }
                        response_->set_value({ticket_, reason.isEmpty(), reason.isEmpty() ? output.path :
                                              DecodePath::Unsupported, hr, reason});
                        response_.reset();
                        requested_.reset();
                    }
                }
                continue;
            }
            creditReleased = false;
            repaint |= viewportDirty_;
            viewportDirty_ = false;
            if (!input && !queue_.empty()) {
                input = std::move(queue_.front());
                queue_.pop_front();
                bufferedIdle = false;
                inputEpoch = overflowEpoch_;
                fps = frameRate_;
                const auto age = clock_->now() - input->queued;
                metrics_.sample(DecodeTiming::QueueAge, elapsedUs(input->queued, clock_->now()));
                severe = age >= DecodeBackpressure::thresholds(fps).hard;
                const auto received = input->unit.meta.receivedNs;
                pts = nextPts;
                // Preserve the transport receipt and legacy media-timestamp
                // spacing. Neither is a clock for queue age or stall deadlines.
                if (lastReceived > 0 && received > lastReceived) {
                    const qint64 elapsed = (received - lastReceived) / 100;
                    if (elapsed <= 10000000 && lastPts <= INT64_MAX - 10000000)
                        pts = lastPts + std::max<qint64>(10000000 / 240, elapsed);
                }
            }
            const auto now = clock_->now();
            const auto age = DecodeBackpressure::thresholds(fps).soft;
            catchUp = options.coalesce && output.pop &&
                      ((input && now - input->queued >= age) ||
                       (!pending.empty() && now - pending.begin()->second.accepted >= age));
            queuedAtLastAttempt = queue_.size();
        }
        HRESULT hr = S_OK;
        if (!runtime.started) {
            hr = lr_start();
            if (FAILED(hr)) {
                if (!recover(hr)) return;
                continue;
            }
            runtime.started = true;
        }
        if (!codec && (input || reopen)) {
            hr = openDecoder();
            if (FAILED(hr)) {
                if (!recover(hr)) return;
                continue;
            }
            std::lock_guard lock(mutex_);
            if (generation != generation_ || stopping_) continue;
            decoderMode_ = openedMode;
            reopen = false;
        }
        if (!codec) continue;
        hr = presenter->retireCompletedBlits();
        const auto batchStart = clock_->now();
        DecodeBackpressure::Batch batch{batchStart};
        unsigned decoded = 0;
        bool accepted = false, noCredit = false, polled = false;
        // Drain ready pictures first in catch-up mode. A single subsequent
        // input and any further output share this turn's four-call budget.
        if (SUCCEEDED(hr) && catchUp && !pending.empty() && !bufferedIdle) {
            polled = true;
            hr = pollOutput(true, decoded, batch);
        }
        if (input) {
            std::lock_guard lock(mutex_);
            if (stopping_) return;
            if (generation != generation_ || inputEpoch != overflowEpoch_) input.reset();
        }
        if (SUCCEEDED(hr) && input) {
            const auto &au = input->unit;
            if (pts < 0 || pts > INT64_MAX - 10000000 / fps || (nextPts && pts <= lastPts)) hr = E_UNEXPECTED;
            else {
                const auto inputStart = clock_->now();
                hr = pushQuickSample(codec.get(), reinterpret_cast<const uint8_t *>(au.bytes.constData()),
                                     int(au.bytes.size()), pts, au.idr, fps);
                metrics_.sample(DecodeTiming::InputCall, elapsedUs(inputStart, clock_->now()));
            }
            if (hr == MF_E_NOTACCEPTING) hr = LR_NOT_ACCEPTING;
            noCredit = hr == LR_NO_CREDIT;
            if (hr == S_OK) {
                accepted = true;
                const auto now = clock_->now();
                metrics_.accept(now, severe);
                pending.emplace(pts, Picture{au.meta, input->source, instance, recoveryId, now, au.hdrTicket});
                lastReceived = au.meta.receivedNs;
                lastPts = pts;
                nextPts = pts + 10000000 / fps;
                presenter->setFrameRate(fps);
                input.reset();
            }
        }
        // If upload blocked, keep the last valid picture until a newer one
        // exists. A standalone retry does not depend on another ProcessInput.
        if (SUCCEEDED(hr) && (input || (!pending.empty() && !bufferedIdle)) &&
            (!candidate || catchUp) && (!polled || (accepted && batch.canPump(clock_->now())))) {
            polled = true;
            hr = pollOutput(catchUp, decoded, batch);
        }
        if (polled && noCredit && !decoded) creditReleased = lr_has_input_credit(codec.get());
        if (polled && SUCCEEDED(hr) && !decoded && !creditReleased) {
            const auto now = clock_->now();
            if (!waitingSince || (accepted && now - lastAttempt >= outputTimeout)) waitingSince = now;
            if (input || accepted) lastAttempt = now;
            if (now - *waitingSince >= outputTimeout) {
                if (input || accepted) hr = HRESULT_FROM_WIN32(ERROR_TIMEOUT);
                else {
                    bufferedIdle = true;
                    waitingSince.reset();
                }
            }
        }
        if (SUCCEEDED(hr) && (candidate || proof || (repaint && latest))) hr = present();
        const auto now = clock_->now();
        if (polled || accepted || decoded) metrics_.batch(elapsedUs(batchStart, now), decoded);
        pressure.poll(accepted || decoded || creditReleased);
        if (SUCCEEDED(hr) && pressure.expired(now) && (candidate || proof || (repaint && latest))) {
            metrics_.resourceStall();
            hr = HRESULT_FROM_WIN32(ERROR_TIMEOUT);
            // A stuck GPU pool is not repaired by flushing the software MFT.
            if (output.pop) {
                if (!recover(hr, true)) return;
                continue;
            }
        }
        if (SUCCEEDED(hr) && pending.size() > 64) hr = E_UNEXPECTED;
        if (FAILED(hr) && !recover(hr)) return;
    }
}
} // namespace landremote::decoder
