#include "remote_video_decoder.h"
#include <QDateTime>
#include <QDebug>
#include <map>
#include <chrono>
#include <algorithm>
#include <mferror.h>
#include <timeapi.h>

HRESULT pushQuickSample(LRCodec *, const uint8_t *, int, int64_t, bool, int);

namespace landremote::decoder {
using namespace std::chrono_literals;
// Match Go's videoHandoffDepth for bursts after a 150 ms NACK repair at 240 fps.
static constexpr size_t maxQueuedAUs = 48;
static constexpr int maxFailures = 3;
static constexpr auto reopenDelay = 50ms;
static constexpr auto outputTimeout = 2s;

static bool isDeviceLostError(HRESULT hr)
{
    return hr == DXGI_ERROR_DEVICE_REMOVED || hr == DXGI_ERROR_DEVICE_RESET ||
           hr == DXGI_ERROR_DEVICE_HUNG || hr == DXGI_ERROR_DRIVER_INTERNAL_ERROR;
}

RemoteVideoDecoder::RemoteVideoDecoder(ID3D11Device *device, std::shared_ptr<render::D3D11SurfaceFeed> feed,
                                       std::function<void()> requestKey, std::function<void(HRESULT, DecoderFailure)> error,
                                       std::shared_ptr<DecoderClock> clock)
    : device_(device), feed_(std::move(feed)), requestKey_(std::move(requestKey)), error_(std::move(error)),
      clock_(std::move(clock)), worker_(&RemoteVideoDecoder::run, this) {}

RemoteVideoDecoder::~RemoteVideoDecoder()
{
    { std::lock_guard lock(mutex_); stopping_ = true; }
    wake_.notify_one();
    configured_.notify_all();
    worker_.join();
}

void RemoteVideoDecoder::setTargetSize(QSize size)
{
    ViewportRequest request;
    request.canvas = size;
    setViewport(request);
}

void RemoteVideoDecoder::setViewport(ViewportRequest request)
{
    {
        std::lock_guard lock(mutex_);
        viewport_ = std::move(request);
        viewportDirty_ = true;
    }
    wake_.notify_one();
}

bool VideoStreamConfig::supported() const
{
    if (!configId || !epoch || !maxAU || maxAU > 4194304 || bitDepth != 8)
        return false;
    if (codec == "av1") return framing == "obu-size" && chroma == "4:2:0" && profile == "main";
    if (framing != "annexb") return false;
    if (codec == "h264") return chroma == "4:2:0" && profile == "high";
    return codec == "hevc" && ((chroma == "4:2:0" && profile == "main")
                           || (chroma == "4:4:4" && profile == "main_444"));
}

QString RemoteVideoDecoder::activeDecoderMode() const
{
    std::lock_guard lock(mutex_);
    return decoderMode_;
}

bool RemoteVideoDecoder::configure(const VideoStreamConfig &cfg, QString *reasonOut)
{
    std::unique_lock lock(mutex_);
    if (!stopping_) {
        const unsigned ticket = ++generation_;
        version2_ = true;
        dropQueueLocked();
        active_.reset();
        decoderMode_.clear();
        requested_ = cfg;
        wake_.notify_one();
        configured_.notify_all();
        configured_.wait(lock, [&] { return stopping_ || ticket != generation_ || !requested_; });
        if (!stopping_ && ticket == generation_) {
            if (reasonOut) *reasonOut = configError_;
            return active_.has_value();
        }
    }
    if (reasonOut) *reasonOut = "decoder_open_failed";
    return false;
}

void RemoteVideoDecoder::reset()
{
    std::lock_guard lock(mutex_);
    if (stopping_) return;
    ++generation_;
    requested_.reset();
    active_.reset();
    decoderMode_.clear();
    configured_.notify_all();
    dropQueueLocked();
    wake_.notify_one();
}

void RemoteVideoDecoder::setFrameRate(int fps)
{
    std::lock_guard lock(mutex_);
    frameRate_ = std::clamp(fps, 1, 240);
}

void RemoteVideoDecoder::dropQueueLocked()
{
    queue_.clear();
    needIdr_ = true;
}

bool RemoteVideoDecoder::submit(VideoAU au)
{
    bool request = false;
    size_t overflow = 0;
    const bool idr = au.idr;
    {
        std::lock_guard lock(mutex_);
        if (stopping_ || (needIdr_ && !idr)) return false;
        if (version2_) {
            if (!active_ || !active_->matches(au.configId, au.epoch) || au.codec != active_->codecId()
                || au.bytes.isEmpty() || au.bytes.size() > active_->maxAU) return false;
        } else if (au.configId || au.epoch || au.codec != LR_VIDEO_CODEC_H264) return false;
        if ((au.meta.configId || au.meta.epoch) &&
            (au.meta.configId != au.configId || au.meta.epoch != au.epoch)) return false;
        au.meta.configId = au.configId;
        au.meta.epoch = au.epoch;
        if (queue_.size() >= maxQueuedAUs) {
            overflow = queue_.size();
            dropQueueLocked();
            ++overflowEpoch_;
            request = !idr;
        }
        if (idr) needIdr_ = false;
        if (!needIdr_) queue_.push_back({std::move(au), {viewport_.sourceRevision, viewport_.displayRevision}});
    }
    wake_.notify_one();
    if (overflow) {
        qWarning().noquote() << QDateTime::currentDateTimeUtc().toString(Qt::ISODateWithMs)
            << QStringLiteral("qt-decoder: queue overflow (queued=%1, idr=%2, requestKey=%3, retainFrame=true)")
                   .arg(overflow).arg(idr).arg(request);
    }
    if (request) requestKey_();
    return !request;
}

void RemoteVideoDecoder::run()
{
    struct TimerResolution {
        const bool active = timeBeginPeriod(1) == TIMERR_NOERROR;
        ~TimerResolution() { if (active) timeEndPeriod(1); }
    } timerResolution;
    struct Runtime {
        bool started = false;
        ~Runtime() { if (started) lr_stop(); }
    } runtime;
    std::unique_ptr<LRCodec, decltype(&lr_free_codec)> codec(nullptr, lr_free_codec);
    std::unique_ptr<Nv12Presenter> presenter;
    // Keep exactly one decoded sample for static-screen redraws. In-flight
    // conversions independently retain it through their blit fences.
    struct Picture {
        render::FrameMeta meta;
        SourceIdentity source;
    };
    std::shared_ptr<SurfaceLease> latest;
    Picture latestPicture;
    bool freshOutput = false;
    std::optional<DecoderClock::Time> blitStalledSince;
    bool bufferedIdle = false;
    std::map<qint64, Picture> pending;
    qint64 nextPts = 0, lastPts = 0, lastReceived = 0;
    qint64 pts = 0;
    int fps = LR_FPS;
    unsigned generation = 0;
    unsigned inputEpoch = 0;
    std::optional<VideoAU> input;
    SourceIdentity inputSource;
    int failures = 0;
    bool reopen = false, creditReleased = false;
    size_t queuedAtLastAttempt = 0;
    auto pollDelay = 1ms;
    std::optional<DecoderClock::Time> waitingSince;
    DecoderClock::Time lastAttempt{};
    auto discardCodec = [&] {
        latest.reset();
        freshOutput = false;
        blitStalledSince.reset();
        bufferedIdle = false;
        presenter.reset(); // retire decoder leases before closing the MFT
        codec.reset();
        pending.clear();
        input.reset();
        // A fresh MFT may stamp its first output at zero.
        nextPts = lastPts = lastReceived = 0;
        waitingSince.reset();
        creditReleased = false;
        pollDelay = 1ms;
    };
    int codecId = LR_VIDEO_CODEC_H264, chromaId = LR_CHROMA_420;
    QString openedMode;
    DXGI_FORMAT inputFormat = DXGI_FORMAT_UNKNOWN;
    auto openDecoder = [&]() -> HRESULT {
        char name[600]{};
        LRCodec *raw = nullptr;
        const HRESULT hr = openQuickSurfaceDecoderEx(device_.Get(), codecId, chromaId, &raw, name, sizeof(name));
        codec.reset(raw);
        if (FAILED(hr) || !codec) return FAILED(hr) ? hr : E_UNEXPECTED;
        // openCodec supplies a stable mode prefix before the vendor's MFT name.
        const bool hardware = !QByteArrayView(name).startsWith("software MFT:");
        openedMode = hardware ? QStringLiteral("hardware") : QStringLiteral("software");
        inputFormat = decodedSurfaceFormat(chromaId, hardware);
        presenter = std::make_unique<Nv12Presenter>(device_.Get());
        return S_OK;
    };
    auto recover = [&](HRESULT hr) {
        const HRESULT deviceHr = deviceStatus();
        const bool lost = FAILED(deviceHr) || isDeviceLostError(hr);
        if (FAILED(deviceHr)) hr = deviceHr;
        bool terminal;
        {
            std::lock_guard lock(mutex_);
            if (stopping_) return false;
            // A transport reset may already have queued the next generation's IDR.
            if (!lost && generation != generation_) return true;
            ++failures;
            terminal = lost || failures >= maxFailures;
            stopping_ = terminal;
            decoderMode_.clear();
            if (terminal) configured_.notify_all();
            dropQueueLocked();
        }
        qWarning().noquote() << QDateTime::currentDateTimeUtc().toString(Qt::ISODateWithMs)
            << QStringLiteral("qt-decoder: failure (hr=0x%1, pending=%2, deviceLost=%3, terminal=%4)")
                   .arg(quint32(hr), 8, 16, QLatin1Char('0')).arg(pending.size()).arg(lost).arg(terminal);
        if (terminal) {
            (void)feed_->clear();
            error_(hr, DecoderFailure::Terminal);
            return false;
        }
        error_(hr, DecoderFailure::Recovering);
        requestKey_();
        discardCodec();
        reopen = true;
        return true;
    };
    for (;;) {
        bool repaint;
        {
            std::unique_lock lock(mutex_);
            auto interrupted = [&] { return stopping_ || generation != generation_; };
            if (reopen) {
                // Retry even if the sender never responds to our IDR request.
                wake_.wait_for(lock, reopenDelay, [&] { return interrupted() || !queue_.empty(); });
            } else if (version2_ && !active_) {
                // A rejected config waits for Go's fallback. Do not restart
                // the old codec or turn a failed probe into a terminal error.
                wake_.wait(lock, interrupted);
            } else if (runtime.started && !creditReleased) {
                auto ready = [&] {
                    // An existing backlog behind a refused AU must not wake
                    // the worker repeatedly. Observe new arrivals just once.
                    return interrupted() || viewportDirty_ || (!input && !queue_.empty()) ||
                           (input && (inputEpoch != overflowEpoch_ || queue_.size() != queuedAtLastAttempt));
                };
                if (!input && (pending.empty() || bufferedIdle) && !blitStalledSince) {
                    wake_.wait(lock, ready);
                } else {
                    const auto deadline = clock_->now() + pollDelay;
                    while (!ready() && clock_->now() < deadline)
                        clock_->waitUntil(wake_, lock, deadline);
                }
            }
            if (stopping_) return;
            if (generation != generation_) {
                generation = generation_;
                const auto cfg = requested_;
                lock.unlock();
                discardCodec();
                failures = 0;
                reopen = false;
                (void)feed_->clear();
                if (cfg) {
                    QString reason;
                    if (!cfg->supported()) reason = "unsupported_format";
                    else {
                        codecId = cfg->codecId();
                        chromaId = cfg->chromaId();
                        if (!runtime.started) runtime.started = SUCCEEDED(lr_start());
                        if (!runtime.started || FAILED(openDecoder())) reason = "decoder_open_failed";
                        else if (FAILED(presenter->checkConversion(inputFormat)))
                            reason = "unsupported_format";
                    }
                    if (!reason.isEmpty()) discardCodec();
                    lock.lock();
                    if (generation == generation_) {
                        if (reason.isEmpty()) {
                            active_ = cfg;
                            decoderMode_ = openedMode;
                        }
                        configError_ = reason;
                        requested_.reset();
                        configured_.notify_all();
                    }
                }
                continue;
            }
            creditReleased = false;
            repaint = viewportDirty_ || blitStalledSince.has_value();
            viewportDirty_ = false;
            if (!input && !queue_.empty()) {
                inputSource = queue_.front().source;
                input = std::move(queue_.front().unit);
                bufferedIdle = false;
                queue_.pop_front();
                inputEpoch = overflowEpoch_;
                fps = frameRate_;
                const auto received = input->meta.receivedNs;
                // Timestamp once per AU, including retries. Receipts can arrive in bursts
                // or jump after a wall-clock adjustment. Use nominal timing across discontinuities.
                pts = nextPts;
                if (lastReceived > 0 && received > lastReceived) {
                    const qint64 elapsed = (received - lastReceived) / 100;
                    if (elapsed <= 10000000)
                        pts = lastPts + std::max<qint64>(10000000 / 240, elapsed);
                }
            }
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
            if (SUCCEEDED(hr) && chromaId == LR_CHROMA_444) hr = presenter->checkConversion(inputFormat);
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
        bool accepted = false, noCredit = false;
        if (input) {
            // Check after codec setup and before each MFT submission attempt. An attempt
            // already in flight may complete while the producer is resynchronizing.
            std::lock_guard lock(mutex_);
            if (stopping_) return;
            if (generation != generation_ || inputEpoch != overflowEpoch_) input.reset();
        }
        if (SUCCEEDED(hr) && input) {
            hr = pushQuickSample(codec.get(), reinterpret_cast<const uint8_t *>(input->bytes.constData()),
                                 int(input->bytes.size()), pts, input->idr, fps);
            if (hr == MF_E_NOTACCEPTING) hr = LR_NOT_ACCEPTING;
            noCredit = hr == LR_NO_CREDIT;
            if (hr == S_OK) {
                accepted = true;
                pending.emplace(pts, Picture{input->meta, inputSource});
                lastReceived = input->meta.receivedNs;
                lastPts = pts;
                nextPts = pts + 10000000 / fps;
                presenter->setFrameRate(fps);
                input.reset();
            }
        }
        // A refused input may need an output poll to recover credit even
        // before the first accepted timestamp. Don't poll for a redraw alone.
        if (SUCCEEDED(hr) && (input || (!pending.empty() && !bufferedIdle))) {
            auto source = std::make_shared<SurfaceLease>();
            hr = lr_pop_surface(codec.get(), &source->frame);
            if (hr == S_OK) {
                auto it = pending.find(source->frame.time_100ns);
                if (it == pending.end()) hr = E_UNEXPECTED;
                else {
                    latest = std::move(source);
                    latestPicture = it->second;
                    if (!freshOutput) blitStalledSince.reset();
                    freshOutput = true;
                    pending.erase(it);
                    waitingSince.reset();
                    creditReleased = input.has_value();
                    repaint = true;
                }
            } else if (hr == S_FALSE && noCredit) {
                // The output poll also pumps asynchronous NeedInput events.
                creditReleased = lr_has_input_credit(codec.get());
            }
        }
        if (hr == S_FALSE && !creditReleased) {
            const auto now = clock_->now();
            if (!waitingSince || (accepted && now - lastAttempt >= outputTimeout)) waitingSince = now;
            if (input || accepted) lastAttempt = now;
            if (now - *waitingSince >= outputTimeout) {
                if (input || accepted) hr = HRESULT_FROM_WIN32(ERROR_TIMEOUT);
                else {
                    // A quiet stream can leave a buffered timestamp. Keep it
                    // for the next AU, but stop polling an idle transform.
                    bufferedIdle = true;
                    waitingSince.reset();
                }
            }
        }
        pollDelay = accepted || hr == S_OK ? 1ms : std::min(pollDelay * 2, 8ms);
        if (SUCCEEDED(hr) && repaint && latest) {
            {
                std::unique_lock lock(mutex_);
                if (generation != generation_ || stopping_) continue;
                // A retained sample can be re-presented after a window change,
                // but must never acquire a new display or source identity.
                if (!latestPicture.source.matches(viewport_)) {
                    lock.unlock();
                    latest.reset();
                    freshOutput = false;
                    blitStalledSince.reset();
                    continue;
                }
                presenter->setViewport(viewport_);
                viewportDirty_ = false;
            }
            render::SurfaceFrame frame;
            hr = presenter->prepare(latest, latestPicture.meta, frame);
            if (hr == DXGI_ERROR_WAS_STILL_DRAWING) {
                // New MFT output replaces latest but cannot renew the
                // presentation deadline. Retry even on a static desktop.
                const auto now = clock_->now();
                if (!blitStalledSince) blitStalledSince = now;
                // A local-only pan has no missing decoder output. Keep its
                // latest intent and poll for a slot without requesting an IDR.
                if (!freshOutput) pollDelay = 8ms;
                hr = freshOutput && now - *blitStalledSince >= outputTimeout
                    ? HRESULT_FROM_WIN32(ERROR_TIMEOUT) : S_OK;
            } else if (SUCCEEDED(hr)) {
                std::lock_guard lock(mutex_);
                if (generation != generation_ || stopping_) continue;
                if (!latestPicture.source.matches(viewport_) ||
                    frame.viewport->windowGeneration != viewport_.windowGeneration ||
                    frame.viewport->visibilityEpoch != viewport_.visibilityEpoch) {
                    blitStalledSince.reset();
                    continue;
                }
                // Each frame carries its own applied layout. Let the one-slot
                // feed coalesce updates so continuous panning can't starve it.
                if (feed_->submit(std::move(frame)) != render::SubmitResult::Queued)
                    hr = HRESULT_FROM_WIN32(ERROR_OPERATION_ABORTED);
                else {
                    freshOutput = false;
                    blitStalledSince.reset();
                    failures = 0; // reopening alone is not proof of recovery
                }
            }
        }
        if (SUCCEEDED(hr) && pending.size() > 64) hr = E_UNEXPECTED;
        if (FAILED(hr) && !recover(hr)) return;
    }
}
}
