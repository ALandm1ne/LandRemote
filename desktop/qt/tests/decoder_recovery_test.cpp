#include "remote_video_decoder.h"
#include <QQuickWindow>
#include <QScopeGuard>
#include <QSemaphore>
#include <QtTest>
#include <mferror.h>
#include <atomic>
#include <array>

using namespace landremote::decoder;
using namespace landremote::render;
using namespace std::chrono_literals;

namespace landremote::render {
class SurfaceFeedTestAccess {
public:
    static auto take(D3D11SurfaceFeed &feed) { return feed.take(); }
};
}

namespace {
constexpr int queueLimit = 48;
// Hold the worker at codec input while the producer applies transitions in a known order.
QSemaphore entered, resumePush, retired, resumed;
QSemaphore timed, stopped, emptyPolls;
int64_t sampleTime;
int sampleRate;
HRESULT pushResult = S_OK;
HRESULT openError = E_FAIL;
int openedCodecs, blockedCodec, resumedCodec;
int openFailures, startFailures, starts;
int lastCodec, lastChroma;
std::atomic<int> refusals{0};
QByteArray codecInput, inputAtResume;
Texture2D syntheticNv12;
std::atomic<int> releasedSurfaces{0};

class TestSurface : public D3D11SurfaceItem {
public:
    using D3D11SurfaceItem::D3D11SurfaceItem;
    void sync() { updatePaintNode(nullptr, nullptr); }
    int calls = 0;
    bool event(QEvent *event) override
    {
        if (event->type() == QEvent::MetaCall) ++calls;
        return D3D11SurfaceItem::event(event);
    }
};

// Hold the real worker in its condition-variable wait. Once parked, the
// producer can deliver an input/reset, or advance exactly one poll interval.
class ManualClock : public DecoderClock {
public:
    Time now() const override { return current_; }
    void waitUntil(std::condition_variable &wake, std::unique_lock<std::mutex> &lock, Time deadline) override
    {
        if (!mutex_) {
            mutex_ = lock.mutex();
            wake_ = &wake;
        }
        // A spurious notification can re-enter the same timed wait.
        if (deadline_ != deadline) {
            deadline_ = deadline;
            parked.release();
        }
        wake.wait(lock);
    }
    void advance(std::optional<std::chrono::milliseconds> by = {})
    {
        std::lock_guard lock(*mutex_);
        current_ = by ? current_ + *by : deadline_;
        deadline_ = {};
        wake_->notify_one();
    }
    // A new AU can cause a second poll at the same simulated instant.
    void expectAnotherPoll()
    {
        std::lock_guard lock(*mutex_);
        deadline_ = {};
    }
    QSemaphore parked;
private:
    Time current_{}, deadline_{};
    std::mutex *mutex_ = nullptr;
    std::condition_variable *wake_ = nullptr;
};

VideoAU au(char tag, bool idr)
{
    return {QByteArray(1, tag), {}, idr};
}

void fillQueue(RemoteVideoDecoder &decoder)
{
    for (int i = 0; i < queueLimit; ++i)
        decoder.submit(au('D', i == 0));
}
}

struct LRCodec { int instance; std::optional<int64_t> output; bool polled = false, grantCredit = false; };
int32_t lr_start() { return ++starts <= startFailures ? E_FAIL : S_OK; }
void lr_stop() { stopped.release(); }
HRESULT openQuickSurfaceDecoderEx(ID3D11Device *, int codec, int chroma, LRCodec **out, char *, int)
{
    lastCodec = codec;
    lastChroma = chroma;
    if (++openedCodecs <= openFailures) return openError;
    *out = new LRCodec{openedCodecs};
    return S_OK;
}
void lr_free_codec(LRCodec *codec)
{
    delete codec;
    retired.release();
}
int lr_has_input_credit(LRCodec *codec) { return codec->polled && codec->grantCredit; }
HRESULT pushQuickSample(LRCodec *codec, const uint8_t *bytes, int, int64_t pts, bool, int fps)
{
    codecInput.append(char(*bytes));
    if (*bytes == 'F') {
        ++refusals;
        return pushResult;
    }
    if (*bytes == 'C' && !codec->polled) {
        codec->grantCredit = true;
        return LR_NO_CREDIT;
    }
    if (*bytes == 'B' && !codec->polled) return LR_NOT_ACCEPTING;
    if (*bytes == 'G') codec->output = pts;
    if (*bytes == 'T') {
        sampleTime = pts;
        sampleRate = fps;
        timed.release();
    }
    if (*bytes == 'P' && blockedCodec == 0) {
        blockedCodec = codec->instance;
        entered.release();
        resumePush.acquire();
        return pushResult;
    }
    if (*bytes == 'V') {
        resumedCodec = codec->instance;
        inputAtResume = codecInput;
        resumed.release();
    }
    return S_OK;
}
int32_t lr_pop_surface(LRCodec *codec, LRDecodedSurface *out)
{
    codec->polled = true;
    if (!codec->output) {
        emptyPolls.release();
        return S_FALSE;
    }
    syntheticNv12->AddRef();
    *out = {nullptr, syntheticNv12.Get(), 0, 16, 8, 1280, 720, *codec->output};
    codec->output.reset();
    return S_OK;
}
void lr_release_surface(LRDecodedSurface *out)
{
    if (out->texture) {
        out->texture->Release();
        ++releasedSurfaces;
        *out = {};
    }
}

class DecoderRecoveryTest : public QObject {
    Q_OBJECT
    Microsoft::WRL::ComPtr<ID3D11Device> device_;
    Texture2D texture_;
    HRESULT createSyntheticNv12()
    {
        D3D11_TEXTURE2D_DESC desc{};
        desc.Width = 1312; desc.Height = 736; // visible aperture begins at (16, 8)
        desc.ArraySize = desc.MipLevels = desc.SampleDesc.Count = 1;
        desc.Format = DXGI_FORMAT_NV12;
        desc.BindFlags = D3D11_BIND_DECODER;
        return device_->CreateTexture2D(&desc, nullptr, &syntheticNv12);
    }
private slots:
    void initTestCase()
    {
        auto hr = D3D11CreateDevice(nullptr, D3D_DRIVER_TYPE_HARDWARE, nullptr, D3D11_CREATE_DEVICE_VIDEO_SUPPORT, nullptr, 0,
                                    D3D11_SDK_VERSION, &device_, nullptr, nullptr);
        if (FAILED(hr))
            hr = D3D11CreateDevice(nullptr, D3D_DRIVER_TYPE_WARP, nullptr, 0, nullptr, 0,
                                   D3D11_SDK_VERSION, &device_, nullptr, nullptr);
        QVERIFY(SUCCEEDED(hr));
        D3D11_TEXTURE2D_DESC desc{};
        desc.Width = desc.Height = desc.ArraySize = desc.MipLevels = desc.SampleDesc.Count = 1;
        desc.Format = DXGI_FORMAT_R8G8B8A8_UNORM;
        desc.BindFlags = D3D11_BIND_SHADER_RESOURCE;
        QVERIFY(SUCCEEDED(device_->CreateTexture2D(&desc, nullptr, &texture_)));
    }

    void configureFallback()
    {
        TestSurface item;
        RemoteVideoDecoder decoder(device_.Get(), item.feed(), [] {}, [](HRESULT, DecoderFailure) {});
        VideoStreamConfig cfg;
        cfg.configId = 7; cfg.epoch = 9007199254740999ULL;
        cfg.codec = "hevc"; cfg.chroma = "4:4:4"; cfg.profile = "main_444";
        cfg.bitDepth = 8; cfg.framing = "annexb"; cfg.maxAU = 4;
        QString reason;
        openFailures = 1;
        QVERIFY(!decoder.configure(cfg, &reason));
        QCOMPARE(reason, "decoder_open_failed");
        QCOMPARE(lastCodec, int(LR_VIDEO_CODEC_HEVC));
        QCOMPARE(lastChroma, int(LR_CHROMA_444));
        QVERIFY(!decoder.submit(au('T', true)));
        if (FAILED(Nv12Presenter(device_.Get()).checkConversion(DXGI_FORMAT_NV12)))
            QSKIP("D3D11 video processing unavailable");
        cfg.configId++; cfg.epoch++;
        cfg.codec = "h264"; cfg.chroma = "4:2:0"; cfg.profile = "high";
        QVERIFY(decoder.configure(cfg, &reason));
        QVERIFY(reason.isEmpty());
        QCOMPARE(lastCodec, int(LR_VIDEO_CODEC_H264));
        QCOMPARE(lastChroma, int(LR_CHROMA_420));
        auto next = au('T', true);
        next.configId = cfg.configId;
        next.epoch = cfg.epoch;
        auto invalid = next;
        --invalid.configId;
        QVERIFY(!decoder.submit(invalid));
        invalid = next;
        --invalid.epoch;
        QVERIFY(!decoder.submit(invalid));
        invalid = next;
        invalid.codec = 2;
        QVERIFY(!decoder.submit(invalid));
        invalid = next;
        invalid.bytes = "large";
        QVERIFY(!decoder.submit(invalid));
        invalid = next;
        invalid.idr = false;
        QVERIFY(!decoder.submit(invalid));
        QVERIFY(decoder.submit(next));
        QVERIFY(timed.tryAcquire(1, 2000));
        cfg.codec = "av1";
        QVERIFY(!decoder.configure(cfg, &reason));
        QCOMPARE(reason, "unsupported_format");
        QVERIFY(retired.tryAcquire());
        QVERIFY(!decoder.submit(next));
    }

    void rearmPendingWake()
    {
        TestSurface item;
        const auto feed = item.feed();
        QCoreApplication::sendPostedEvents(&item, QEvent::MetaCall);
        item.calls = 0;
        for (int i = 1; i <= 3; ++i) {
            // No window and no scene sync. Each burst must queue one
            // update even though the previous texture was never taken.
            for (int j = 0; j < 8; ++j)
                QCOMPARE(feed->submit(texture_), SubmitResult::Queued);
            QCoreApplication::sendPostedEvents(&item, QEvent::MetaCall);
            QCOMPARE(item.calls, i);
        }
        QCOMPARE(feed->stats().superseded, 23u);
        QVERIFY(SurfaceFeedTestAccess::take(*feed));
    }

    void presentationStarvation()
    {
        Microsoft::WRL::ComPtr<ID3D11VideoDevice> video;
        if (FAILED(device_.As(&video))) QSKIP("D3D11 video processing unavailable");
        QCOMPARE(createSyntheticNv12(), S_OK);
        TestSurface surface;
        const auto feed = surface.feed();
        auto clock = std::make_shared<ManualClock>();
        QSemaphore requested;
        HRESULT reason = S_OK;
        std::array<std::optional<SurfaceFrame>, 4> held;
        RemoteVideoDecoder decoder(device_.Get(), feed, [&] { requested.release(); },
                                   [&](HRESULT hr, DecoderFailure) { reason = hr; }, clock);
        decoder.setTargetSize({640, 360});
        // Pin all consumer leases, independently of GPU query timing.
        quint64 submitted = 0;
        for (auto &slot : held) {
            QVERIFY(decoder.submit(au('G', true)));
            ++submitted;
            QTRY_COMPARE(feed->stats().submitted, submitted);
            slot = SurfaceFeedTestAccess::take(*feed);
            QVERIFY(slot && slot->lease);
        }
        QVERIFY(decoder.submit(au('G', false)));
        QVERIFY(clock->parked.tryAcquire(1, 2000));
        clock->advance(1999ms);
        QVERIFY(clock->parked.tryAcquire(1, 2000));
        clock->expectAnotherPoll();
        QVERIFY(decoder.submit(au('G', false))); // MFT progress cannot reset the blit deadline.
        QVERIFY(clock->parked.tryAcquire(1, 2000));
        QCOMPARE(requested.available(), 0);
        clock->advance(1ms); // No new input. Retry the retained frame.
        QVERIFY(requested.tryAcquire(1, 2000));
        QCOMPARE(reason, HRESULT_FROM_WIN32(ERROR_TIMEOUT));
        QVERIFY(retired.tryAcquire(1, 2000));
        QCOMPARE(feed->stats().submitted, 4u);
        QVERIFY(decoder.submit(au('G', true)));
        QTRY_COMPARE(feed->stats().submitted, 5u);
    }

    void nv12Viewport()
    {
        ViewportRequest request;
        request.canvas = {1280, 720};
        request.remote = {2560, 1440};
        request.dpr = 1.5;
        request.revision = 42;
        auto fit = planNv12Blit(request, request.remote);
        QVERIFY(fit);
        QCOMPARE(fit->output, request.canvas);
        QCOMPARE(fit->sourceRectPx.width, 2560);
        QCOMPARE(fit->viewport.sampleRectPx.width, 1280.);
        QCOMPARE(fit->viewport.layout.revision, 42u);
        QCOMPARE(fit->viewport.layout.devicePixelRatio, 1.5);
        request.mode = ScaleMode::Actual1To1;
        request.pan = FPoint{123, 87};
        const auto odd = planNv12Blit(request, request.remote);
        QVERIFY(odd);
        QCOMPARE(odd->sourceRectPx.x, 122);
        QCOMPARE(odd->sourceRectPx.y, 86);
        QCOMPARE(odd->viewport.sampleRectPx.x, 1.);
        QCOMPARE(odd->viewport.sampleRectPx.y, 1.);
        QCOMPARE(odd->viewport.sampleRectPx.width, 1280.);
        QCOMPARE(odd->viewport.sampleRectPx.height, 720.);
        QVERIFY(odd->viewport.layout.is1To1PixelExact);
        request.pan = FPoint{124, 88};
        const auto even = planNv12Blit(request, request.remote);
        QVERIFY(even);
        QCOMPARE(even->output, odd->output);
        QCOMPARE(even->viewport.sampleRectPx.x, 0.);
        request.overrideLayout = odd->viewport.layout;
        const auto resized = planNv12Blit(request, {1920,1080});
        QVERIFY(resized);
        QCOMPARE(resized->viewport.layout.sourceRectPx.x, 320.);
        QCOMPARE(resized->viewport.layout.sourceRectPx.y, 180.);
        request.overrideLayout.reset();
        request.mode = ScaleMode::Fill;
        request.canvas = {1001, 801};
        request.pan = FPoint{123.25, 0};
        const auto fill = planNv12Blit(request, request.remote);
        QVERIFY(fill);
        QCOMPARE(fill->sourceRectPx.x, 122);
        QCOMPARE(fill->viewport.sampleRectPx.x, 1.25);
        QCOMPARE(fill->viewport.sampleRectPx.width, 1001. * 1440. / 801.);
        QCOMPARE(fill->viewport.layout.destRectPx.width, 1001.);
        request.pan = FPoint{1e6, 1e6};
        const auto edge = planNv12Blit(request, request.remote);
        QVERIFY(edge);
        QCOMPARE(edge->sourceRectPx.x + edge->sourceRectPx.width, 2560);
        QCOMPARE(edge->sourceRectPx.y + edge->sourceRectPx.height, 1440);
        QVERIFY(!planNv12Blit(request, {1919,1080}));
    }

    void staticFrameRepaint()
    {
        Microsoft::WRL::ComPtr<ID3D11VideoDevice> video;
        if (FAILED(device_.As(&video))) QSKIP("D3D11 video processing unavailable");
        QVERIFY(SUCCEEDED(createSyntheticNv12()));
        ViewportRequest request;
        request.canvas = {640, 360};
        {
            Nv12Presenter presenter(device_.Get());
            auto odd = request;
            odd.mode = ScaleMode::Actual1To1;
            odd.pan = FPoint{123,87};
            odd.revision = 42;
            presenter.setViewport(odd);
            auto lease = std::make_shared<SurfaceLease>();
            LRCodec source{0, 0};
            QCOMPARE(lr_pop_surface(&source, &lease->frame), S_OK);
            SurfaceFrame frame;
            QCOMPARE(presenter.prepare(lease, {}, frame), S_OK);
            TextureViewport view;
            UINT size = sizeof(view);
            QCOMPARE(frame.texture->GetPrivateData(viewportGuid, &size, &view), S_OK);
            QCOMPARE(size, UINT(sizeof(view)));
            QCOMPARE(view.layout.revision, 42u);
            QCOMPARE(view.layout.sourceRectPx.x, 123.);
            QCOMPARE(view.layout.sourceRectPx.y, 87.);
            QCOMPARE(view.sampleRectPx.x, 1.);
            QCOMPARE(view.sampleRectPx.y, 1.);
            QCOMPARE(view.sampleRectPx.width, view.layout.destRectPx.width);
            QCOMPARE(view.sampleRectPx.height, view.layout.destRectPx.height);
            QCOMPARE(frame.meta.width, 1280);
            QCOMPARE(frame.meta.height, 720);
        }
        QCOMPARE(releasedSurfaces.load(), 1);
        releasedSurfaces = 0;
        QQuickWindow window;
        TestSurface surface(window.contentItem());
        const auto feed = surface.feed();
        std::atomic<int> keyCount{0}, lastError{S_OK};
        RemoteVideoDecoder decoder(device_.Get(), feed, [&] { ++keyCount; },
                                   [&](HRESULT hr, DecoderFailure) { lastError = hr; });
        decoder.setViewport(request);
        decoder.submit(au('G', true));
        QTRY_COMPARE(feed->stats().submitted, 1u);
        for (auto mode : {ScaleMode::Actual1To1, ScaleMode::Actual1To1, ScaleMode::Fill, ScaleMode::Fit}) {
            request.mode = mode;
            ++request.revision;
            request.pan = FPoint{123. * request.revision, 87.};
            if (mode == ScaleMode::Fill) request.canvas = {640, 476};
            decoder.setViewport(request);
            QTRY_COMPARE(feed->stats().submitted, 1 + request.revision);
            QCOMPARE(releasedSurfaces.load(), 0);
        }
        QCOMPARE(lastError.load(), int(S_OK));
        QCOMPARE(keyCount.load(), 0);
        decoder.reset();
        QVERIFY(retired.tryAcquire(1, 5000));
        QCOMPARE(releasedSurfaces.load(), 1);
        QCOMPARE(openedCodecs, 1);
        QCOMPARE(codecInput, QByteArray("G"));
        QTRY_COMPARE(feed->stats().superseded, 5u); // four replacements, then one boundary clear
        decoder.setViewport(request);
        decoder.submit(au('T', true));
        QVERIFY(timed.tryAcquire(1, 5000));
        QCOMPARE(feed->stats().submitted, 5u);
    }

    void backpressureBeforeFirstFrame()
    {
        QQuickWindow window;
        TestSurface surface(window.contentItem());
        RemoteVideoDecoder decoder(device_.Get(), surface.feed(), [] {}, [](HRESULT, DecoderFailure) {});
        decoder.submit(au('B', true));
        decoder.submit(au('V', false));
        QVERIFY(resumed.tryAcquire(1, 5000));
        QCOMPARE(inputAtResume, QByteArray("BBV"));
        QCOMPARE(openedCodecs, 1);
    }

    void reopenAfterStartupFailure()
    {
        openFailures = 1;
        QVERIFY(SUCCEEDED(createSyntheticNv12()));
        QQuickWindow window;
        TestSurface surface(window.contentItem());
        QSemaphore keyRequested;
        RemoteVideoDecoder decoder(device_.Get(), surface.feed(), [&] { keyRequested.release(); },
                                   [](HRESULT, DecoderFailure) {});
        decoder.setTargetSize({640, 360});
        decoder.submit(au('A', true));
        QVERIFY(keyRequested.tryAcquire(1, 2000));
        QVERIFY(!decoder.submit(au('D', false)));
        QVERIFY(decoder.submit(au('G', true)));
        QTRY_COMPARE(surface.feed()->stats().submitted, 1u);
        QCOMPARE(openedCodecs, 2);
        QCOMPARE(codecInput, QByteArray("G"));
    }

    void terminalFailure_data()
    {
        QTest::addColumn<int>("runtimeFailures");
        QTest::addColumn<int>("codecFailures");
        QTest::addColumn<int>("reason");
        QTest::addColumn<int>("attempts");
        QTest::newRow("runtime") << 10 << 0 << int(E_FAIL) << 3;
        QTest::newRow("open") << 0 << 10 << int(E_FAIL) << 3;
        QTest::newRow("repeated-decode") << 0 << 0 << int(E_FAIL) << 3;
        QTest::newRow("open-removed") << 0 << 10 << int(DXGI_ERROR_DEVICE_REMOVED) << 1;
        QTest::newRow("open-reset") << 0 << 10 << int(DXGI_ERROR_DEVICE_RESET) << 1;
    }

    void terminalFailure()
    {
        QFETCH(int, runtimeFailures);
        QFETCH(int, codecFailures);
        QFETCH(int, reason);
        QFETCH(int, attempts);
        startFailures = runtimeFailures;
        openFailures = codecFailures;
        pushResult = openError = reason;
        QQuickWindow window;
        TestSurface surface(window.contentItem());
        QSemaphore requested, terminal;
        int lastError = S_OK;
        {
            RemoteVideoDecoder decoder(device_.Get(), surface.feed(), [&] { requested.release(); },
                                       [&](HRESULT hr, DecoderFailure failure) {
                                           lastError = hr;
                                           if (failure == DecoderFailure::Terminal) terminal.release();
                                       });
            if (!runtimeFailures) QVERIFY(decoder.submit(au('F', true)));
            if (!runtimeFailures && !codecFailures) {
                // Reopening works but every IDR fails before producing a frame.
                for (int i = 1; i < attempts; ++i) {
                    QVERIFY(requested.tryAcquire(1, 2000));
                    QVERIFY(decoder.submit(au('F', true)));
                }
            }
            QVERIFY(terminal.tryAcquire(1, 2000));
            decoder.reset();
            QVERIFY(!decoder.submit(au('V', true)));
        }
        QCOMPARE(terminal.available(), 0);
        QCOMPARE(lastError, reason);
        QCOMPARE(starts, runtimeFailures ? attempts : 1);
        QCOMPARE(stopped.available(), runtimeFailures ? 0 : 1);
        QCOMPARE(openedCodecs, runtimeFailures ? 0 : attempts);
        QCOMPARE(retired.available(), runtimeFailures || codecFailures ? 0 : attempts);
        QCOMPARE(requested.available(), runtimeFailures || codecFailures ? attempts - 1 : 0);
    }

    void staleDecodeFailureAfterReset()
    {
        pushResult = E_FAIL;
        QQuickWindow window;
        TestSurface surface(window.contentItem());
        QSemaphore requested, errors;
        RemoteVideoDecoder decoder(device_.Get(), surface.feed(), [&] { requested.release(); },
                                   [&](HRESULT, DecoderFailure) { errors.release(); });
        auto unblockOnFailure = qScopeGuard([] { resumePush.release(); });
        decoder.submit(au('P', true));
        QVERIFY(entered.tryAcquire(1, 2000));
        decoder.reset();
        QVERIFY(decoder.submit(au('V', true)));
        resumePush.release();
        unblockOnFailure.dismiss();
        QVERIFY(resumed.tryAcquire(1, 2000));
        QCOMPARE(inputAtResume, QByteArray("PV"));
        QCOMPARE(resumedCodec, 2);
        QCOMPARE(requested.available(), 0);
        QCOMPARE(errors.available(), 0);
    }

    void persistentBackpressure_data()
    {
        QTest::addColumn<int>("result");
        QTest::newRow("no-credit") << int(LR_NO_CREDIT);
        QTest::newRow("not-accepting") << int(LR_NOT_ACCEPTING);
        QTest::newRow("raw-not-accepting") << int(MF_E_NOTACCEPTING);
    }

    void persistentBackpressure()
    {
        QFETCH(int, result);
        pushResult = result;
        QQuickWindow window;
        TestSurface surface(window.contentItem());
        auto clock = std::make_shared<ManualClock>();
        QSemaphore keyRequested;
        HRESULT reason = S_OK;
        RemoteVideoDecoder decoder(device_.Get(), surface.feed(), [&] { keyRequested.release(); },
                                   [&](HRESULT hr, DecoderFailure) { reason = hr; }, clock);
        QVERIFY(decoder.submit(au('F', true)));
        QVERIFY(clock->parked.tryAcquire(1, 2000));
        QCOMPARE(refusals.load(), 1);
        QVERIFY(decoder.submit(au('V', false))); // new input wakes the blocked worker once
        QVERIFY(clock->parked.tryAcquire(1, 2000));
        QCOMPARE(refusals.load(), 2);
        clock->advance(0ms); // spurious wake with an AU still queued
        QVERIFY(clock->parked.tryAcquire(1, 2000));
        QCOMPARE(refusals.load(), 2);
        clock->advance();
        QVERIFY(clock->parked.tryAcquire(1, 2000));
        QCOMPARE(refusals.load(), 3);
        clock->advance(2s);
        QVERIFY(keyRequested.tryAcquire(1, 2000));
        QCOMPARE(reason, HRESULT_FROM_WIN32(ERROR_TIMEOUT));
        QCOMPARE(refusals.load(), 4);
        QCOMPARE(resumed.available(), 0);
    }

    void interruptBackpressure()
    {
        pushResult = LR_NOT_ACCEPTING;
        QQuickWindow window;
        TestSurface surface(window.contentItem());
        auto clock = std::make_shared<ManualClock>();
        QElapsedTimer shutdown;
        {
            RemoteVideoDecoder decoder(device_.Get(), surface.feed(), [] {}, [](HRESULT, DecoderFailure) {}, clock);
            decoder.submit(au('F', true));
            QVERIFY(clock->parked.tryAcquire(1, 2000));
            decoder.reset();
            QVERIFY(retired.tryAcquire(1, 2000));
            clock->advance(0ms);
            QVERIFY(!decoder.submit(au('D', false)));
            decoder.submit(au('F', true));
            QVERIFY(clock->parked.tryAcquire(1, 2000));
            QCOMPARE(refusals.load(), 2);
            shutdown.start();
        }
        QVERIFY(shutdown.elapsed() < 1000);
        QCOMPARE(stopped.available(), 1);
        QCOMPARE(retired.available(), 1);
    }

    void overflowDoesNotRenewStallDeadline()
    {
        pushResult = LR_NOT_ACCEPTING;
        QQuickWindow window;
        TestSurface surface(window.contentItem());
        auto clock = std::make_shared<ManualClock>();
        QSemaphore requested;
        RemoteVideoDecoder decoder(device_.Get(), surface.feed(), [&] { requested.release(); },
                                   [](HRESULT, DecoderFailure) {}, clock);
        auto unblockOnFailure = qScopeGuard([] { resumePush.release(); });
        decoder.submit(au('F', true));
        QVERIFY(clock->parked.tryAcquire(1, 2000));
        clock->advance(1s);
        QVERIFY(clock->parked.tryAcquire(1, 2000));
        fillQueue(decoder);
        QVERIFY(decoder.submit(au('P', true))); // replace the blocked AU and its backlog
        QVERIFY(entered.tryAcquire(1, 2000));
        QCOMPARE(requested.available(), 0);
        clock->advance(1s);
        resumePush.release();
        unblockOnFailure.dismiss();
        QVERIFY(requested.tryAcquire(1, 2000));
        QVERIFY(retired.tryAcquire(1, 2000));
    }

    void quietStreamWithBufferedInput()
    {
        QQuickWindow window;
        TestSurface surface(window.contentItem());
        auto clock = std::make_shared<ManualClock>();
        QSemaphore errors;
        RemoteVideoDecoder decoder(device_.Get(), surface.feed(), [] {},
                                   [&](HRESULT, DecoderFailure) { errors.release(); }, clock);
        decoder.submit(au('T', true));
        QVERIFY(clock->parked.tryAcquire(1, 2000));
        clock->advance(3s);
        QVERIFY(emptyPolls.tryAcquire(2, 2000));
        QVERIFY(!clock->parked.tryAcquire(1, 100)); // No more timed polling until input resumes.
        QVERIFY(decoder.submit(au('V', false)));
        QVERIFY(resumed.tryAcquire(1, 2000));
        QVERIFY(clock->parked.tryAcquire(1, 2000));
        QCOMPARE(errors.available(), 0);
        QCOMPARE(retired.available(), 0);
    }

    void creditReleasedByOutputPoll()
    {
        QQuickWindow window;
        TestSurface surface(window.contentItem());
        auto clock = std::make_shared<ManualClock>();
        RemoteVideoDecoder decoder(device_.Get(), surface.feed(), [] {}, [](HRESULT, DecoderFailure) {}, clock);
        decoder.submit(au('C', true));
        QVERIFY(clock->parked.tryAcquire(1, 2000));
        // No time has passed. The second push was unlocked by NeedInput.
        QCOMPARE(codecInput, QByteArray("CC"));
    }

    void timing()
    {
        QQuickWindow window;
        TestSurface surface(window.contentItem());
        RemoteVideoDecoder decoder(device_.Get(), surface.feed(), [] {}, [](HRESULT, DecoderFailure) {});
        auto check = [&](int fps, qint64 receivedNs, qint64 expectedPts) {
            decoder.setFrameRate(fps);
            auto input = au('T', true);
            input.meta.receivedNs = receivedNs;
            decoder.submit(std::move(input));
            QVERIFY(timed.tryAcquire(1, 5000));
            QCOMPARE(sampleTime, expectedPts);
            QCOMPARE(sampleRate, fps);
        };
        check(240, 0, 0);
        check(120, 10000000, 10000000 / 240);
        check(15, 19000000, 10000000 / 240 + 90000);
        check(15, 18000000, 10000000 / 240 + 90000 + 10000000 / 15);
    }

    void recovery_data()
    {
        QTest::addColumn<bool>("boundary");
        QTest::addColumn<bool>("overflow");
        QTest::addColumn<bool>("overflowIdr");
        QTest::addColumn<int>("result");
        QTest::addColumn<bool>("clear");
        QTest::addColumn<int>("requests");
        QTest::newRow("overflow") << false << true << false << int(S_OK) << false << 1;
        QTest::newRow("overflow-idr") << false << true << true << int(S_OK) << false << 0;
        QTest::newRow("overflow-backpressure") << false << true << false << int(LR_NOT_ACCEPTING) << false << 1;
        QTest::newRow("overflow-idr-backpressure") << false << true << true << int(LR_NOT_ACCEPTING) << false << 0;
        QTest::newRow("boundary") << true << false << false << int(S_OK) << true << 0;
        QTest::newRow("boundary-overflow") << true << true << false << int(S_OK) << true << 1;
        for (HRESULT hr : {E_FAIL, E_UNEXPECTED, MF_E_INVALID_STREAM_DATA})
            QTest::addRow("recoverable-%08x", unsigned(hr)) << false << false << false << int(hr) << false << 1;
        for (HRESULT hr : {DXGI_ERROR_DEVICE_REMOVED, DXGI_ERROR_DEVICE_RESET, DXGI_ERROR_DEVICE_HUNG,
                           DXGI_ERROR_DRIVER_INTERNAL_ERROR})
            QTest::addRow("device-lost-%08x", unsigned(hr)) << false << false << false << int(hr) << true << 0;
    }

    void recovery()
    {
        QFETCH(bool, boundary);
        QFETCH(bool, overflow);
        QFETCH(bool, overflowIdr);
        QFETCH(int, result);
        QFETCH(bool, clear);
        QFETCH(int, requests);
        pushResult = result;
        QQuickWindow window;
        TestSurface surface(window.contentItem());
        auto feed = surface.feed();
        std::atomic<int> keyCount{0}, lastError{S_OK};
        std::atomic<int> terminalCount{0};
        RemoteVideoDecoder decoder(device_.Get(), feed, [&] { ++keyCount; },
                                   [&](HRESULT hr, DecoderFailure failure) {
                                       lastError = hr;
                                       if (failure == DecoderFailure::Terminal) ++terminalCount;
                                   });
        auto unblockOnFailure = qScopeGuard([] { resumePush.release(); });
        decoder.submit(au('A', true));
        decoder.submit(au('P', false));
        QVERIFY(entered.tryAcquire(1, 5000));
        QCOMPARE(feed->submit(texture_), SubmitResult::Queued);
        if (boundary) decoder.reset();
        if (overflow) {
            fillQueue(decoder);
            QCOMPARE(keyCount.load(), 0);
            decoder.submit(au(overflowIdr ? 'V' : 'D', overflowIdr));
            QCOMPARE(keyCount.load(), requests);
            if (!overflowIdr) {
                for (int i = 0; i < queueLimit; ++i)
                    decoder.submit(au('D', false));
                QCOMPARE(keyCount.load(), requests);
            }
        }
        resumePush.release();
        unblockOnFailure.dismiss();
        const bool hardReset = boundary || FAILED(result);
        if (hardReset) QVERIFY(retired.tryAcquire(1, 5000));
        if (FAILED(result) && clear) {
            QVERIFY(stopped.tryAcquire(1, 1000));
            decoder.reset();
            QVERIFY(!decoder.submit(au('V', true)));
            QCOMPARE(terminalCount.load(), 1);
            QCOMPARE(lastError.load(), result);
            QCOMPARE(openedCodecs, 1);
            QCOMPARE(keyCount.load(), 0);
            QCOMPARE(feed->stats().superseded, 1u);
            surface.sync();
            QCOMPARE(feed->stats().lastSync, SyncResult::Cleared);
            return;
        }
        if (!overflowIdr) decoder.submit(au('V', true));
        // Observe the resume input after any hard reset and feed clear have run.
        QVERIFY(resumed.tryAcquire(1, 5000));
        QCOMPARE(retired.available(), 0);
        QCOMPARE(resumedCodec, blockedCodec + int(hardReset));
        QCOMPARE(terminalCount.load(), 0);
        QCOMPARE(inputAtResume, QByteArray("APV"));
        QCOMPARE(lastError.load(), FAILED(result) ? result : int(S_OK));
        QCOMPARE(keyCount.load(), requests);
        QCOMPARE(feed->stats().superseded, clear ? 1u : 0u);
        surface.sync();
        // The software scene graph identifies a retained D3D texture at import.
        QCOMPARE(feed->stats().lastSync, clear ? SyncResult::Cleared : SyncResult::UnsupportedBackend);
    }

    void pendingLimitAfterOverflow()
    {
        pushResult = S_OK;
        QQuickWindow window;
        TestSurface surface(window.contentItem());
        std::atomic<int> keyCount{0}, lastError{S_OK};
        RemoteVideoDecoder decoder(device_.Get(), surface.feed(), [&] { ++keyCount; },
                                   [&](HRESULT hr, DecoderFailure) { lastError = hr; });
        auto unblockOnFailure = qScopeGuard([] { resumePush.release(); });
        // The fake codec accepts these inputs without returning any surfaces.
        for (int i = 0; i < 63; ++i) {
            decoder.submit(au('T', i == 0));
            QVERIFY(timed.tryAcquire(1, 5000));
        }
        decoder.submit(au('P', false));
        QVERIFY(entered.tryAcquire(1, 5000));
        fillQueue(decoder);
        decoder.submit(au('V', true));
        resumePush.release();
        unblockOnFailure.dismiss();
        QVERIFY(resumed.tryAcquire(1, 5000));
        QCOMPARE(resumedCodec, blockedCodec);
        // The 64th in-flight input and 65th (replacement IDR) reach the same pending limit.
        QVERIFY(retired.tryAcquire(1, 5000));
        QCOMPARE(lastError.load(), int(E_UNEXPECTED));
        QCOMPARE(keyCount.load(), 1);
        decoder.submit(au('V', true));
        QVERIFY(resumed.tryAcquire(1, 5000));
        QCOMPARE(resumedCodec, blockedCodec + 1);
    }

    void cleanup()
    {
        for (auto *signal : {&entered, &resumePush, &retired, &resumed, &timed, &stopped, &emptyPolls})
            signal->tryAcquire(signal->available());
        openedCodecs = blockedCodec = resumedCodec = 0;
        startFailures = starts = openFailures = 0;
        openError = E_FAIL;
        refusals = 0;
        codecInput.clear();
        inputAtResume.clear();
        syntheticNv12.Reset();
        releasedSurfaces = 0;
    }
};

QTEST_MAIN(DecoderRecoveryTest)
#include "decoder_recovery_test.moc"
