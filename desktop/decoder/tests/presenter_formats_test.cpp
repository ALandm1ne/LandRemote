#include "remote_video_decoder.h"
#include "quick_soft_output.h"
#include <QtTest>
#include <appmodel.h>
#include <array>
#include <mfapi.h>
#include <mferror.h>
#include <mfidl.h>
// The MinGW UUID library lacks some of the newer DXVA profiles.
#include <initguid.h>
#include <dxva.h>

using namespace landremote::decoder;
using Microsoft::WRL::ComPtr;

namespace landremote::render {
class SurfaceFeedTestAccess {
public:
    // Configuring a decoder only clears the feed. No window or frames needed.
    static auto closedFeed() {
        return std::shared_ptr<D3D11SurfaceFeed>(new D3D11SurfaceFeed(nullptr));
    }
    static auto openFeed(QQuickItem &receiver) {
        return std::shared_ptr<D3D11SurfaceFeed>(new D3D11SurfaceFeed(&receiver));
    }
    static auto take(D3D11SurfaceFeed &feed) { return feed.take(); }
};
}

namespace {
// Feed repeated random-access units to accommodate decoder buffering.
template<class Pop>
HRESULT decodeFirst(LRCodec *codec, const QByteArray &unit, Pop pop)
{
    QElapsedTimer timer;
    timer.start();
    int sent = 0;
    while (timer.elapsed() < 5000) {
        if (sent < 20) {
            int32_t force = 0;
            const auto hr = lr_push(codec, reinterpret_cast<const uint8_t *>(unit.constData()),
                                    int(unit.size()), sent * 166667LL, 1, &force);
            if (hr == S_OK) ++sent;
            else if (hr != LR_NO_CREDIT && hr != LR_NOT_ACCEPTING) return hr;
        }
        const auto hr = pop();
        if (hr != S_FALSE) return hr;
        QTest::qSleep(1);
    }
    return HRESULT_FROM_WIN32(ERROR_TIMEOUT);
}

HRESULT decodeFirstSurface(LRCodec *codec, const QByteArray &unit, SurfaceLease &lease)
{
    return decodeFirst(codec, unit, [&] { return lr_pop_surface(codec, &lease.frame); });
}

// 64x64 yuv444p, Y=126, alternating columns U=80/176, V=176/80.
// One Annex B IDR from libx265 (BT.709 limited, zerolatency, qp=1, info=0).
// Verified by decoding back to identical raw YUV. A 4:2:0 round trip would
// average adjacent columns to gray even with perfect luma reconstruction.
const auto stripes = QByteArray::fromHex(
    "0000000140010c01ffff0408000003009e0800000300001e928090000000014201010408000003009e080000"
    "0300001e90041020b2c9524995cd404040410000030001000003001908000000014401c17030621120000001"
    "2801af06b83373f9a09fe8fc1fd22b6db432fc1f2a375450952794e6d4b00922d5e244b3dbb83fdbd17185e2"
    "879d8bf4f5a88d053f1493a0e7ad78f7b81f485f67f242a0e8855ecb3f848eadea1f19fdb3c709e743dab401"
    "adefaf593e55e83ee7becf1b861eaddcfe8ffc52f919dd07b2cceaa544187f6cd4d94f3cf2c5f1a4a15e6e9f"
    "5f9a038e3b53f40e3f42f29cda97f5fc9fdd7fa7b05a08af60ccc05d31cb37d51a747c0876c60c46199c45d9"
    "e79e8080168e113f5bf9be6ea5b8130bd871fda670be49d6cec71aa5131742ee257b91563a566de399cec73e"
    "70df5a0bbcf47ea68c6db6dc2e4a5365c68b20");

void verifyStripes(ID3D11Device *device, ID3D11Texture2D *texture)
{
    D3D11_TEXTURE2D_DESC desc{};
    texture->GetDesc(&desc);
    QCOMPARE(desc.Format, DXGI_FORMAT_R8G8B8A8_UNORM);
    QCOMPARE(desc.Width, 64u);
    QCOMPARE(desc.Height, 64u);
    QCOMPARE(desc.ArraySize, 1u);
    QCOMPARE(desc.Usage, D3D11_USAGE_DEFAULT);
    desc.BindFlags = 0;
    desc.Usage = D3D11_USAGE_STAGING;
    desc.CPUAccessFlags = D3D11_CPU_ACCESS_READ;
    ComPtr<ID3D11Texture2D> staging;
    QVERIFY(SUCCEEDED(device->CreateTexture2D(&desc, nullptr, &staging)));
    ComPtr<ID3D11DeviceContext> ctx;
    device->GetImmediateContext(&ctx);
    ctx->CopyResource(staging.Get(), texture);
    D3D11_MAPPED_SUBRESOURCE map{};
    QVERIFY(SUCCEEDED(ctx->Map(staging.Get(), 0, D3D11_MAP_READ, 0, &map)));
    const auto unmap = qScopeGuard([&] { ctx->Unmap(staging.Get(), 0); });
    for (int y = 0; y < 64; ++y) {
        const auto *p = static_cast<const uint8_t *>(map.pData) + y * map.RowPitch;
        for (int x = 0; x < 64; ++x, p += 4) {
            QVERIFY(qAbs(p[0] - (x % 2 ? 42 : 214)) <= 2);
            QVERIFY(qAbs(p[1] - (x % 2 ? 143 : 113)) <= 2);
            QVERIFY(qAbs(p[2] - (x % 2 ? 229 : 27)) <= 2);
            QCOMPARE(p[3], 255);
        }
    }
}
}

class PresenterFormatsTest : public QObject {
    Q_OBJECT
private slots:
    void av1Config()
    {
        VideoStreamConfig cfg;
        cfg.configId = 1; cfg.epoch = 1; cfg.maxAU = 4194304;
        cfg.codec = "av1"; cfg.framing = "obu-size"; cfg.profile = "main";
        cfg.chroma = "4:2:0"; cfg.bitDepth = 8;
        QCOMPARE(cfg.codecId(), LR_VIDEO_CODEC_AV1);
        QCOMPARE(cfg.chromaId(), LR_CHROMA_420);
        QVERIFY(cfg.supported());
        auto invalid = cfg;
        invalid.framing = "annexb";
        QVERIFY(!invalid.supported());
        invalid = cfg;
        invalid.chroma = "4:4:4";
        QVERIFY(!invalid.supported());
        invalid = cfg;
        invalid.bitDepth = 10;
        QVERIFY(!invalid.supported());
        invalid = cfg;
        invalid.profile = "high";
        QVERIFY(!invalid.supported());
        invalid = cfg;
        invalid.codec = "hevc";
        QVERIFY(!invalid.supported());
        QCOMPARE(probeQuickDecodeCaps(nullptr).value("av1").toObject(), QJsonObject({{"nv12", false}}));
    }

    void av1DecoderPolicy()
    {
        QCOMPARE(lr_start(), S_OK);
        const auto stop = qScopeGuard([] { lr_stop(); });
        auto open = [](int chroma, int encode, int allowHw) {
            LRCodec *raw = nullptr;
            char name[600]{};
            int32_t fallback;
            uint32_t limit;
            const auto hr = lr_codec_ex(LR_VIDEO_CODEC_AV1, chroma, encode, 1280, 720, 60, 8000000, 10000000,
                                        0, allowHw, &raw, name, sizeof(name), &fallback, &limit);
            lr_free_codec(raw);
            return hr;
        };
        QCOMPARE(open(LR_CHROMA_420, 1, 1), E_INVALIDARG);
        QCOMPARE(open(LR_CHROMA_444, 0, 1), E_INVALIDARG);
        QCOMPARE(open(LR_CHROMA_420, 0, 0), MF_E_TOPO_CODEC_NOT_FOUND);
    }

    void av1HardwareDecode()
    {
        QCOMPARE(lr_start(), S_OK);
        const auto stop = qScopeGuard([] { lr_stop(); });
        ComPtr<ID3D11Device> device;
        if (FAILED(D3D11CreateDevice(nullptr, D3D_DRIVER_TYPE_HARDWARE, nullptr, D3D11_CREATE_DEVICE_VIDEO_SUPPORT,
                                    nullptr, 0, D3D11_SDK_VERSION, &device, nullptr, nullptr)))
            QSKIP("D3D11 video unavailable");
        ComPtr<ID3D11VideoDevice> video;
        BOOL nv12 = FALSE;
        const bool dxva = SUCCEEDED(device.As(&video)) &&
            SUCCEEDED(video->CheckVideoDecoderFormat(&DXVA_ModeAV1_VLD_Profile0, DXGI_FORMAT_NV12, &nv12)) && nv12;
        const auto enumerate = reinterpret_cast<decltype(&MFTEnumEx)>(
            GetProcAddress(GetModuleHandleW(L"mfplat.dll"), "MFTEnumEx"));
        QVERIFY(enumerate);
        constexpr UINT32 flags = MFT_ENUM_FLAG_HARDWARE | MFT_ENUM_FLAG_SYNCMFT |
                                 MFT_ENUM_FLAG_ASYNCMFT | MFT_ENUM_FLAG_LOCALMFT;
        MFT_REGISTER_TYPE_INFO input{MFMediaType_Video, MFVideoFormat_AV1};
        IMFActivate **list = nullptr;
        UINT32 count = 0;
        QCOMPARE(enumerate(MFT_CATEGORY_VIDEO_DECODER, flags, &input, nullptr, &list, &count), S_OK);
        for (UINT32 i = 0; i < count; ++i) list[i]->Release();
        CoTaskMemFree(list);

        const bool advertised = probeQuickDecodeCaps(device.Get()).value("av1").toObject().value("nv12").toBool();
        LRCodec *raw = nullptr;
        char name[600]{};
        const HRESULT hr = lr_open_surface_decoder_ex(device.Get(), LR_VIDEO_CODEC_AV1, LR_CHROMA_420,
                                                      &raw, name, sizeof(name));
        std::unique_ptr<LRCodec, decltype(&lr_free_codec)> codec(raw, lr_free_codec);
        qInfo("AV1 DXVA NV12=%d, decoder MFTs=%u, Quick NV12=%d, surface open=0x%08lx %s",
              dxva, count, advertised, hr, name);
        if (!count) {
            QVERIFY(!advertised && !codec);
            QCOMPARE(hr, MF_E_TOPO_CODEC_NOT_FOUND);
            QSKIP("No AV1 decoder MFT registered. Hardware decode unavailable.");
        }
        if (!advertised && hr == MF_E_TOPO_CODEC_NOT_FOUND)
            QSKIP("No D3D11-aware AV1 MFT with compatible DXVA profile.");
        QCOMPARE(hr, S_OK);
        QVERIFY(dxva && codec && lr_codec_is_hardware(raw));
        QCOMPARE(advertised, SUCCEEDED(Nv12Presenter(device.Get()).checkConversion(DXGI_FORMAT_NV12)));
        // RTX 5070 Ti NVENC Main, 640x360 NV12 (all bytes 128), BT.709 limited.
        // Temporal delimiter, in-band sequence header and a forced key frame.
        const auto key = QByteArray::fromHex(
            "12000a0e00000046627fb380433202020208321c100102c100820820200080004098669d52e60883bb36cadfc548fdda");
        SurfaceLease lease;
        QCOMPARE(decodeFirstSurface(raw, key, lease), S_OK);
        const auto &frame = lease.frame;
        QVERIFY(frame.texture && frame.sample && !frame.upload);
        QCOMPARE(frame.time_100ns, 0);
        QCOMPARE(frame.width, 640);
        QCOMPARE(frame.height, 360);
        D3D11_TEXTURE2D_DESC desc{};
        frame.texture->GetDesc(&desc);
        QCOMPARE(desc.Format, DXGI_FORMAT_NV12);
        QVERIFY(desc.BindFlags & D3D11_BIND_DECODER);
        ComPtr<ID3D11Device> owner;
        frame.texture->GetDevice(&owner);
        QCOMPARE(owner.Get(), device.Get());
        LRDecodeTransfers transfers{};
        lr_decode_transfers(raw, &transfers);
        QCOMPARE(transfers.leased_frames, 1u);
        QCOMPARE(transfers.staging_copies, 0u);
        QCOMPARE(transfers.cpu_readbacks, 0u);
        QCOMPARE(transfers.uploaded_frames, 0u);
    }

    void alignment()
    {
        ViewportRequest request;
        request.mode = landremote::render::ScaleMode::Actual1To1;
        request.canvas = {320, 240};
        request.pan = landremote::render::FPoint{3, 5};
        const auto nv12 = planNv12Blit(request, {640, 480}, DXGI_FORMAT_NV12);
        const auto ayuv = planNv12Blit(request, {640, 480}, DXGI_FORMAT_AYUV);
        const auto rgba = planNv12Blit(request, {640, 480}, DXGI_FORMAT_R8G8B8A8_UNORM);
        const auto packed = planSurfaceBlit(request, {641, 481}, DXGI_FORMAT_R8G8B8A8_UINT);
        QVERIFY(nv12 && ayuv && rgba && packed);
        QCOMPARE(packed->sourceRectPx.x, 3);
        QCOMPARE(packed->sourceRectPx.y, 5);
        QCOMPARE(nv12->sourceRectPx.x % 2, 0);
        QCOMPARE(nv12->sourceRectPx.y % 2, 0);
        QCOMPARE(ayuv->sourceRectPx.x, 3);
        QCOMPARE(ayuv->sourceRectPx.y, 5);
        QCOMPARE(rgba->sourceRectPx.x, 3);
        QCOMPARE(rgba->sourceRectPx.y, 5);
        QVERIFY(!planNv12Blit({}, {641,481}, DXGI_FORMAT_NV12));
        QVERIFY(!planNv12Blit({}, {640,480}, DXGI_FORMAT_P010));
        const auto odd = planNv12Blit({}, {641,481}, DXGI_FORMAT_AYUV);
        QVERIFY(odd);
        QCOMPARE(odd->output, QSize(641,481));
        const auto rgbOdd = planNv12Blit({}, {641,481}, DXGI_FORMAT_R8G8B8A8_UNORM);
        QVERIFY(rgbOdd);
        QCOMPARE(rgbOdd->output, QSize(641,481));
        QCOMPARE(resolveSourceColorSpace(LR_COLOR_MATRIX_RGB, LR_COLOR_RANGE_FULL),
                 DXGI_COLOR_SPACE_RGB_FULL_G22_NONE_P709);
    }

    void oversizedFit()
    {
        ViewportRequest request;
        request.canvas = {7680, 4320};
        const auto plan = planSurfaceBlit(request, {1920, 1080}, DXGI_FORMAT_R8G8B8A8_UINT);
        QVERIFY(plan && plan->budgetLimited);
        QCOMPARE(plan->output, QSize(1920, 1080));
        QCOMPARE(plan->viewport.layout.destRectPx.width, 7680.);
        QVERIFY(!plan->viewport.nearest);
    }

    void independentBackendSelection()
    {
        DecodeOptions options;
        options.avx2 = options.packedPS = true;
        DecodeCapabilities caps;
        auto select = [&](bool hardware = false) {
            return selectQuickDecodePath(caps, LR_VIDEO_CODEC_HEVC, LR_CHROMA_444, 8, hardware, options);
        };
        caps.hevc444Software = true;
        caps.packedPS = true;
        QCOMPARE(select(), DecodePath::SoftwarePackedPS); // no VP
        QCOMPARE(select(true), DecodePath::Unsupported);
        caps.ayuvVP = caps.hevc444Dxva = true;
        QCOMPARE(select(true), DecodePath::HardwareVP);
        caps.rgbaVP = caps.avx2 = true;
        QCOMPARE(select(), DecodePath::SoftwarePackedPS);
        options.packedPS = false;
        QCOMPARE(select(), DecodePath::SoftwareAvx2VP);
        options.avx2 = false;
        QCOMPARE(select(), DecodePath::SoftwareScalarVP);
        caps.rgbaVP = false;
        QCOMPARE(select(), DecodePath::Unsupported);
    }

    void apertureAndFallback()
    {
        using namespace landremote::render;
        ViewportRequest request;
        request.mode = ScaleMode::Actual1To1;
        request.canvas = {319, 237};
        request.remote = {640, 480};
        request.revision = 9007199254740999ULL;
        request.pan = FPoint{13, 15};
        const RECT aperture{16, 8, 656, 488};
        auto plan = planNv12Blit(request, request.remote);
        QVERIFY(plan);
        const auto rect = plan->inputRect(aperture);
        QCOMPARE(rect.left, 28);
        QCOMPARE(rect.top, 22);
        QVERIFY(rect.right <= aperture.right && rect.bottom <= aperture.bottom);
        QCOMPARE((rect.left | rect.top | rect.right | rect.bottom) & 1, 0);
        QCOMPARE(plan->output, QSize(rect.right - rect.left, rect.bottom - rect.top));
        const auto &view = plan->viewport;
        QVERIFY(view.nearest);
        QCOMPARE(view.layout.revision, request.revision);
        QCOMPARE(view.sampleRectPx.x, 1.);
        QCOMPARE(view.sampleRectPx.y, 1.);
        QCOMPARE(view.sampleRectPx.width, 319.);
        QCOMPARE(view.sampleRectPx.height, 237.);
        plan->useFullAperture();
        QCOMPARE(plan->inputRect(aperture).left, aperture.left);
        QCOMPARE(plan->inputRect(aperture).top, aperture.top);
        QCOMPARE(plan->output, request.remote);
        QCOMPARE(view.sampleRectPx.x, 13.);
        QCOMPARE(view.sampleRectPx.y, 15.);
        QCOMPARE(view.sampleRectPx.width, 319.);
        QCOMPARE(view.sampleRectPx.height, 237.);
        QVERIFY(view.nearest);

        request.canvas = {1, 1};
        request.pan = FPoint{639, 479};
        const auto last = planNv12Blit(request, request.remote);
        QVERIFY(last && last->viewport.nearest);
        QCOMPARE(last->output, QSize(2, 2));
        QCOMPARE(last->inputRect(aperture).right, aperture.right);
        QCOMPARE(last->inputRect(aperture).bottom, aperture.bottom);
        QCOMPARE(last->viewport.sampleRectPx.x, 1.);
        QCOMPARE(last->viewport.sampleRectPx.y, 1.);
        QCOMPARE(last->viewport.sampleRectPx.width, 1.);
        QCOMPARE(last->viewport.sampleRectPx.height, 1.);

        request.canvas = {319, 237};
        request.mode = ScaleMode::Fit;
        auto fit = planNv12Blit(request, request.remote);
        QVERIFY(fit && fit->viewport.nearest);
        QCOMPARE(fit->viewport.sampleRectPx.width, double(fit->output.width()));
        fit->useFullAperture();
        QCOMPARE(fit->viewport.sampleRectPx.width, 640.);
        QVERIFY(!fit->viewport.nearest);
        request.overrideLayout = fit->viewport.layout;
        request.overrideLayout->sourceRectPx = {1, 1, 638, 478};
        QVERIFY(!planNv12Blit(request, request.remote));
    }

    void retainedCenter()
    {
        using namespace landremote::render;
        ViewportRequest request;
        request.mode = ScaleMode::Actual1To1;
        request.canvas = {320, 240};
        request.remote = {640, 480};
        request.pan = FPoint{0, 240};
        request.normalizedCenter = FPoint{.25, .75};
        const auto old = request.layoutFor(request.remote);
        QCOMPARE(old.sourceRectPx.x, 0.);
        QCOMPARE(old.sourceRectPx.y, 240.);
        const auto resized = request.layoutFor({1280, 960});
        QCOMPARE(resized.sourceRectPx.x, 160.);
        QCOMPARE(resized.sourceRectPx.y, 600.);
        request.normalizedCenter.reset();
        const auto changed = request.layoutFor({1280, 960});
        QCOMPARE(changed.sourceRectPx.x, 480.);
        QCOMPARE(changed.sourceRectPx.y, 360.);
        request.mode = ScaleMode::Manual;
        request.zoom = 2.;
        QCOMPARE(request.layoutFor(request.remote).sourceRectPx.width, 160.);
    }

    void nv12LeaseAndIdentity()
    {
        using namespace landremote::render;
        ComPtr<ID3D11Device> device;
        if (FAILED(D3D11CreateDevice(nullptr, D3D_DRIVER_TYPE_HARDWARE, nullptr, D3D11_CREATE_DEVICE_VIDEO_SUPPORT,
                                    nullptr, 0, D3D11_SDK_VERSION, &device, nullptr, nullptr)))
            QSKIP("D3D11 video unavailable");
        Nv12Presenter presenter(device.Get());
        if (FAILED(presenter.checkConversion(DXGI_FORMAT_NV12))) QSKIP("NV12 conversion unavailable");
        D3D11_TEXTURE2D_DESC d{};
        d.Width = 672; d.Height = 496;
        d.Format = DXGI_FORMAT_NV12;
        d.MipLevels = d.SampleDesc.Count = 1;
        d.ArraySize = 2;
        d.BindFlags = D3D11_BIND_DECODER;
        auto source = std::make_shared<SurfaceLease>();
        source->frame = {nullptr, nullptr, 0, 16, 8, 640, 480};
        QCOMPARE(device->CreateTexture2D(&d, nullptr, &source->frame.texture), S_OK);
        ViewportRequest request;
        request.mode = ScaleMode::Actual1To1;
        request.canvas = {320, 240};
        request.windowGeneration = 5;
        request.visibilityEpoch = 7;
        request.sourceRevision = 11;
        request.displayRevision = 17;
        request.canvasOriginPx = {0, 64};
        FrameMeta meta{1, 2, 3, true, 672, 496, 23, 9007199254740999ULL};
        SurfaceFrame rejected;
        source->frame.x = 15;
        QCOMPARE(presenter.prepare(source, meta, rejected), E_INVALIDARG);
        source->frame.x = 16;
        source->frame.subresource = d.ArraySize;
        QCOMPARE(presenter.prepare(source, meta, rejected), E_INVALIDARG);
        source->frame.subresource = 1;
        auto incomplete = meta;
        incomplete.epoch = 0;
        QCOMPARE(presenter.prepare(source, incomplete, rejected), E_INVALIDARG);
        QVERIFY(!rejected.texture && !rejected.viewport && !rejected.lease);

        std::array<SurfaceFrame, 4> held;
        for (int i = 0; i < 4; ++i) {
            request.pan = FPoint{13. + i, 15.};
            ++request.revision;
            presenter.setViewport(request);
            auto &frame = held[i];
            QCOMPARE(presenter.prepare(source, meta, frame), S_OK);
            QVERIFY(frame.lease && frame.viewport && frame.texture);
            const auto &view = *frame.viewport;
            QCOMPARE(frame.meta.width, 640);
            QCOMPARE(frame.meta.height, 480);
            QCOMPARE(frame.meta.seq, meta.seq);
            QCOMPARE(view.frame.encodedWidth, frame.meta.width);
            QCOMPARE(view.frame.encodedHeight, frame.meta.height);
            QCOMPARE(view.frame.configId, meta.configId);
            QCOMPARE(view.frame.mediaEpoch, meta.epoch);
            QCOMPARE(view.windowGeneration, request.windowGeneration);
            QCOMPARE(view.visibilityEpoch, request.visibilityEpoch);
            QCOMPARE(view.frame.sourceRevision, request.sourceRevision);
            QCOMPARE(view.frame.displayRevision, request.displayRevision);
            QCOMPARE(view.canvasOriginPx.y, 64.);
            QCOMPARE(view.layout.revision, request.revision);
            QCOMPARE(view.layout.sourceRectPx.x, 13. + i);
            QVERIFY(!view.frame.verifiedSource && !view.sourcePixelExact);
            for (int j = 0; j < i; ++j) QVERIFY(held[j].texture.Get() != frame.texture.Get());
        }
        QCOMPARE(presenter.prepare(source, meta, rejected), DXGI_ERROR_WAS_STILL_DRAWING);
        request.canvas = {480, 360};
        presenter.setViewport(request);
        QCOMPARE(presenter.prepare(source, meta, rejected), DXGI_ERROR_WAS_STILL_DRAWING);
        QCOMPARE(presenter.blits(), 4u);
        QCOMPARE(presenter.nonzeroDecoderSlices(), 4u);
        QVERIFY(!rejected.texture && !rejected.viewport && !rejected.lease);
        held[1] = {};
        QElapsedTimer timer;
        timer.start();
        HRESULT hr = DXGI_ERROR_WAS_STILL_DRAWING;
        while (hr == DXGI_ERROR_WAS_STILL_DRAWING && timer.elapsed() < 2000) {
            QTest::qSleep(1);
            hr = presenter.prepare(source, meta, rejected);
        }
        QCOMPARE(hr, S_OK);
        QVERIFY(rejected.viewport);
        QCOMPARE(rejected.viewport->layout.canvasWidthPx, 480);
        QCOMPARE(presenter.blits(), 5u);
    }

    void ayuvPrimariesAndAperture()
    {
        // Red, green, blue in V,U,Y order. Rounding the primaries to 8-bit
        // YUV can shift a reconstructed channel by one. Check exact bytes.
        struct Case {
            LRColorMatrix matrix;
            LRColorRange range;
            uint8_t source[3][3], expected[3][3];
        };
        const Case cases[] = {
            {LR_COLOR_MATRIX_BT709, LR_COLOR_RANGE_LIMITED,
             {{240,102,63},{26,42,173},{118,240,32}}, {{255,1,0},{0,255,1},{1,0,255}}},
            {LR_COLOR_MATRIX_BT709, LR_COLOR_RANGE_FULL,
             {{255,99,54},{12,30,182},{116,255,18}}, {{254,0,0},{0,255,0},{0,0,254}}},
            {LR_COLOR_MATRIX_BT601, LR_COLOR_RANGE_LIMITED,
             {{240,90,81},{34,54,145},{110,240,41}}, {{254,0,0},{0,255,1},{0,0,255}}},
            {LR_COLOR_MATRIX_BT601, LR_COLOR_RANGE_FULL,
             {{255,85,76},{21,44,150},{107,255,29}}, {{254,0,0},{0,255,1},{0,0,254}}},
            {LR_COLOR_MATRIX_BT2020, LR_COLOR_RANGE_LIMITED,
             {{240,97,74},{25,47,164},{119,240,29}}, {{255,0,1},{0,254,0},{0,0,255}}},
            {LR_COLOR_MATRIX_BT2020, LR_COLOR_RANGE_FULL,
             {{255,92,67},{11,36,173},{118,255,15}}, {{254,0,0},{0,255,0},{0,0,254}}},
            {LR_COLOR_MATRIX_UNKNOWN, LR_COLOR_RANGE_UNKNOWN,
             {{240,102,63},{26,42,173},{118,240,32}}, {{255,1,0},{0,255,1},{1,0,255}}},
        };
        for (const auto &test : cases) {
            const bool full = test.range == LR_COLOR_RANGE_FULL;
            constexpr int pitch = 36;
            uint8_t rows[4 * pitch]{};
            uint8_t expected[40]{}, rgba[40]{};
            for (int row = 0; row < 2; ++row) {
                for (int x = 0; x < 5; ++x) {
                    const int i = row ? 4 - x : x;
                    auto *src = rows + (row + 1) * pitch + 4 * (x + 1);
                    auto *dst = expected + row * 20 + 4 * x;
                    if (i < 3) {
                        memcpy(src, test.source[i], 3);
                        memcpy(dst, test.expected[i], 3);
                    } else {
                        src[0] = src[1] = 128;
                        src[2] = i == 3 ? (full ? 255 : 235) : (full ? 0 : 16);
                        dst[0] = dst[1] = dst[2] = i == 3 ? 255 : 0;
                    }
                    src[3] = i * 20;
                    dst[3] = 255;
                }
            }
            convertAyuvToRgba(rows, pitch, 1, 1, 5, 2, test.matrix, test.range, rgba);
            QCOMPARE(memcmp(rgba, expected, 40), 0);
            convertAyuvToRgba(rows + 3 * pitch, -pitch, 1, 1, 5, 2, test.matrix, test.range, rgba);
            QCOMPARE(memcmp(rgba, expected + 20, 20), 0);
            QCOMPARE(memcmp(rgba + 20, expected, 20), 0);
        }
    }

    void rgbaConversion_data()
    {
        QTest::addColumn<bool>("native2D");
        QTest::newRow("padded system memory") << false;
        QTest::newRow("native 2D buffer") << true;
    }

    void rgbaConversion()
    {
        QFETCH(bool, native2D);
        QCOMPARE(lr_start(), S_OK);
        const auto stop = qScopeGuard([] { lr_stop(); });
        ComPtr<ID3D11Device> device;
        ComPtr<ID3D11DeviceContext> context;
        if (FAILED(D3D11CreateDevice(nullptr, D3D_DRIVER_TYPE_HARDWARE, nullptr, D3D11_CREATE_DEVICE_VIDEO_SUPPORT,
                                    nullptr, 0, D3D11_SDK_VERSION, &device, nullptr, &context)))
            QSKIP("D3D11 video unavailable");
        const auto platform = GetModuleHandleW(L"mfplat.dll");
        const auto memory = reinterpret_cast<decltype(&MFCreateMemoryBuffer)>(GetProcAddress(platform, "MFCreateMemoryBuffer"));
        const auto twoD = reinterpret_cast<decltype(&MFCreate2DMediaBuffer)>(GetProcAddress(platform, "MFCreate2DMediaBuffer"));
        QVERIFY(memory && twoD);
        const AyuvLayout layout{66, 66, 288, 1, 1, 64, 64, LR_COLOR_MATRIX_BT709, LR_COLOR_RANGE_LIMITED};
        const DWORD size = layout.pitch * layout.codedH;
        ComPtr<IMFMediaBuffer> buffer;
        ComPtr<IMF2DBuffer> plane;
        LONG pitch = layout.pitch;
        BYTE *scan0 = nullptr;
        if (native2D) {
            QCOMPARE(twoD(66, 66, MFVideoFormat_AYUV.Data1, FALSE, &buffer), S_OK);
            QCOMPARE(buffer.As(&plane), S_OK);
            QCOMPARE(plane->Lock2D(&scan0, &pitch), S_OK);
        } else {
            QCOMPARE(memory(size, &buffer), S_OK);
            QCOMPARE(buffer->Lock(&scan0, nullptr, nullptr), S_OK);
        }
        for (int row = 1; row <= 64; ++row) {
            auto *p = scan0 + row * pitch + 4;
            for (int x = 0; x < 64; x += 2, p += 8) {
                const uint8_t pair[] = {176,80,126,0,80,176,126,0};
                memcpy(p, pair, 8);
            }
        }
        AyuvUploader pool;
        std::array<SurfaceLease, 6> held;
        auto upload = [&](LRDecodedSurface &frame) {
            return pool.upload(context.Get(), buffer.Get(), layout, 123, &frame);
        };
        if (plane) {
            QCOMPARE(plane->Unlock2D(), S_OK);
        } else {
            QCOMPARE(buffer->Unlock(), S_OK);
            QCOMPARE(buffer->SetCurrentLength(20), S_OK);
            QCOMPARE(upload(held[0].frame), MF_E_INVALIDMEDIATYPE);
            QCOMPARE(buffer->SetCurrentLength(size), S_OK);
        }
        for (auto &lease : held) {
            QCOMPARE(upload(lease.frame), S_OK);
            for (const auto &other : held)
                if (&other != &lease) QVERIFY(other.frame.texture != lease.frame.texture);
        }
        SurfaceLease next;
        QCOMPARE(upload(next.frame), DXGI_ERROR_WAS_STILL_DRAWING);
        auto *released = held[3].frame.texture;
        lr_release_surface(&held[3].frame);
        QCOMPARE(upload(next.frame), S_OK);
        QCOMPARE(next.frame.texture, released);
        QCOMPARE(next.frame.time_100ns, 123);
        QCOMPARE(next.frame.x, 0);
        QCOMPARE(next.frame.y, 0);
        verifyStripes(device.Get(), held[0].frame.texture);
        Nv12Presenter presenter(device.Get());
        QVERIFY(SUCCEEDED(presenter.checkConversion(DXGI_FORMAT_R8G8B8A8_UNORM)));
        auto source = std::make_shared<SurfaceLease>();
        std::swap(source->frame, next.frame);
        landremote::render::SurfaceFrame output;
        QCOMPARE(presenter.prepare(std::move(source), {}, output), S_OK);
        // Only the presenter's blit fence still holds that upload.
        QCOMPARE(upload(next.frame), DXGI_ERROR_WAS_STILL_DRAWING);
        verifyStripes(device.Get(), output.texture.Get());
        QCOMPARE(presenter.retireCompletedBlits(), S_OK);
        QCOMPARE(upload(next.frame), S_OK);
        QCOMPARE(next.frame.texture, released);
    }

    void softwareHevc444()
    {
        QCOMPARE(lr_start(), S_OK);
        const auto stop = qScopeGuard([] { lr_stop(); });
        ComPtr<ID3D11Device> device;
        if (FAILED(D3D11CreateDevice(nullptr, D3D_DRIVER_TYPE_HARDWARE, nullptr, 0, nullptr, 0,
                                    D3D11_SDK_VERSION, &device, nullptr, nullptr)))
            QVERIFY(SUCCEEDED(D3D11CreateDevice(nullptr, D3D_DRIVER_TYPE_WARP, nullptr, 0, nullptr, 0,
                                               D3D11_SDK_VERSION, &device, nullptr, nullptr)));
        LRCodec *raw = nullptr;
        char name[600]{};
        const HRESULT open = lr_open_software_hevc444_decoder(device.Get(), &raw, name, sizeof(name));
        std::unique_ptr<LRCodec, decltype(&lr_free_codec)> codec(raw, lr_free_codec);
        if (open == MF_E_TOPO_CODEC_NOT_FOUND) {
            UINT32 count = 0, length = 0;
            const LONG status = GetPackagesByPackageFamily(L"Microsoft.HEVCVideoExtension_8wekyb3d8bbwe",
                                                           &count, nullptr, &length, nullptr);
            if (status == ERROR_SUCCESS && !count) QSKIP("Microsoft.HEVCVideoExtension absent");
        }
        QCOMPARE(open, S_OK);
        QVERIFY(codec && !lr_codec_is_hardware(raw));
        QVERIFY(QByteArrayView(name).startsWith("software MFT:"));
        SurfaceLease lease;
        QCOMPARE(decodeFirstSurface(raw, stripes, lease), S_OK);
        const auto &frame = lease.frame;
        QVERIFY(frame.texture && frame.upload);
        QCOMPARE(frame.time_100ns, 0);
        QCOMPARE(frame.width, 64);
        QCOMPARE(frame.height, 64);
        QCOMPARE(frame.matrix, LR_COLOR_MATRIX_RGB);
        QCOMPARE(frame.range, LR_COLOR_RANGE_FULL);
        LRDecodeTransfers transfers{};
        lr_decode_transfers(raw, &transfers);
        QCOMPARE(transfers.leased_frames, 0u);
        QCOMPARE(transfers.uploaded_frames, 1u);
        verifyStripes(device.Get(), frame.texture);
    }

    void privateSoftwareOutput_data()
    {
        QTest::addColumn<int>("pathId");
        QTest::newRow("scalar") << int(DecodePath::SoftwareScalarVP);
        QTest::newRow("simd") << int(DecodePath::SoftwareAvx2VP);
        QTest::newRow("packed") << int(DecodePath::SoftwarePackedPS);
    }

    void privateSoftwareOutput()
    {
        QFETCH(int, pathId);
        const auto path = DecodePath(pathId);
        const bool packed = path == DecodePath::SoftwarePackedPS;
        QCOMPARE(lr_start(), S_OK);
        const auto stop = qScopeGuard([] { lr_stop(); });
        ComPtr<ID3D11Device> device;
        if (FAILED(D3D11CreateDevice(nullptr, D3D_DRIVER_TYPE_HARDWARE, nullptr, 0, nullptr, 0,
                                    D3D11_SDK_VERSION, &device, nullptr, nullptr)))
            QSKIP("D3D11 hardware unavailable");
        LRCodec *raw = nullptr;
        char name[600]{};
        const HRESULT open = lr_open_software_hevc444_decoder(device.Get(), &raw, name, sizeof(name));
        std::unique_ptr<LRCodec, decltype(&lr_free_codec)> codec(raw, lr_free_codec);
        if (open == MF_E_TOPO_CODEC_NOT_FOUND) QSKIP("Software HEVC MFT unavailable");
        QCOMPARE(open, S_OK);
        QCOMPARE(setDecodeLimits(raw, 64, 64, 4u << 20), S_OK);
        Nv12Presenter presenter(device.Get(), pixelBudget(raw));
        if (packed && FAILED(presenter.checkConversion(DXGI_FORMAT_R8G8B8A8_UINT)))
            QSKIP("Packed UINT shader unavailable");
        QuickSoftPicture picture;
        QCOMPARE(decodeFirst(raw, stripes, [&] { return popQuickSoftwarePicture(raw, picture).hr; }), S_OK);
        QVERIFY(picture.buffer && picture.storage != SoftOutputStorage::None);
        QCOMPARE(picture.layout.width, 64);
        QCOMPARE(picture.layout.height, 64);
        QCOMPARE(picture.pts100ns, 0);
        SurfaceLease forbidden;
        QCOMPARE(lr_pop_surface(raw, &forbidden.frame), MF_E_INVALIDREQUEST);
        LRDecodeTransfers transfers{};
        lr_decode_transfers(raw, &transfers);
        QCOMPARE(transfers.uploaded_frames, 0u);
        QuickSurface input;
        QCOMPARE(materializeQuickPicture(raw, picture, path, presenter, input), S_OK);
        picture = {};
        lr_decode_transfers(raw, &transfers);
        QCOMPARE(transfers.uploaded_frames, packed ? 0u : 1u);
        if (!packed) {
            QVERIFY(input.surface && !input.packed);
            verifyStripes(device.Get(), input.surface->frame.texture);
            return;
        }
        QVERIFY(input.packed && !input.surface);
        landremote::render::SurfaceFrame frame;
        QCOMPARE(presenter.prepareQuick(input, {}, frame), S_FALSE);
        QVERIFY(!frame.texture && !frame.lease);
        HRESULT hr;
        while ((hr = presenter.pollProof(frame)) == S_FALSE) QTest::qSleep(1);
        QCOMPARE(hr, S_OK);
        verifyStripes(device.Get(), frame.texture.Get());
    }

    void softwareWorker()
    {
        using namespace landremote::render;
        ComPtr<ID3D11Device> device;
        if (FAILED(D3D11CreateDevice(nullptr, D3D_DRIVER_TYPE_HARDWARE, nullptr, 0, nullptr, 0,
                                    D3D11_SDK_VERSION, &device, nullptr, nullptr)))
            QSKIP("D3D11 hardware unavailable");
        // Exercise real software decoding even if this GPU can decode HEVC 444.
        auto open = [](ID3D11Device *gpu, int codec, int chroma, const DecodeLimits &limits,
                       const std::shared_ptr<PixelBudget> &budget, bool, LRCodec **out, QuickOutput &output) {
            return openQuickDecoder(gpu, codec, chroma, limits, budget, true, out, output);
        };
        QQuickItem receiver;
        const auto feed = SurfaceFeedTestAccess::openFeed(receiver);
        std::atomic<HRESULT> failure{S_OK};
        RemoteVideoDecoder worker(device.Get(), feed, [] {}, [&](HRESULT hr, DecoderFailure) { failure = hr; },
                                  std::make_shared<DecoderClock>(), open);
        VideoStreamConfig cfg;
        cfg.configId = 9; cfg.epoch = 11; cfg.maxAU = 4 << 20;
        cfg.codec = "hevc"; cfg.profile = "main_444"; cfg.chroma = "4:4:4";
        cfg.bitDepth = 8; cfg.framing = "annexb";
        ConfigureTicket ticket;
        auto future = worker.configureAsync(cfg, &ticket);
        QVERIFY(future.wait_for(std::chrono::seconds(5)) == std::future_status::ready);
        const auto result = future.get();
        if (result.hr == MF_E_TOPO_CODEC_NOT_FOUND) QSKIP("Software HEVC MFT unavailable");
        QCOMPARE(result.hr, S_OK);
        QVERIFY(result.ok);
        QCOMPARE(result.ticket.decoderGeneration, ticket.decoderGeneration);
        QCOMPARE(worker.activeDecoderMode(), QStringLiteral("software"));
        const bool packed = result.path == DecodePath::SoftwarePackedPS;
        if (decodeOptions().packedPS && Nv12Presenter(device.Get()).checkConversion(DXGI_FORMAT_R8G8B8A8_UINT) == S_OK)
            QVERIFY(packed);
        else
            QVERIFY(result.path == DecodePath::SoftwareAvx2VP || result.path == DecodePath::SoftwareScalarVP);
        for (int i = 1; i <= 8; ++i) {
            VideoAU au{stripes, {}, true, cfg.configId, cfg.epoch, LR_VIDEO_CODEC_HEVC};
            au.meta.seq = i;
            au.meta.receivedNs = 1000000000LL + i * 16666667LL;
            QVERIFY(worker.submit(std::move(au)));
        }
        QTRY_VERIFY_WITH_TIMEOUT(feed->stats().submitted > 0 || FAILED(failure.load()), 5000);
        QCOMPARE(failure.load(), S_OK);
        auto frame = SurfaceFeedTestAccess::take(*feed);
        QVERIFY(frame && frame->texture && frame->lease && frame->viewport);
        QCOMPARE(frame->meta.configId, cfg.configId);
        QCOMPARE(frame->meta.epoch, cfg.epoch);
        QVERIFY(frame->meta.seq >= 1 && frame->meta.seq <= 8);
        QCOMPARE(frame->meta.receivedNs, qint64(1000000000LL + frame->meta.seq * 16666667LL));
        verifyStripes(device.Get(), frame->texture.Get());
        QTRY_VERIFY_WITH_TIMEOUT(worker.metrics().outcomes[size_t(FrameOutcome::HandedToFeed)] > 0, 2000);
        const auto stats = worker.metrics();
        QVERIFY(stats.accepted && stats.decoded && stats.conserved());
        QVERIFY(stats.logicalUploadBytes >= 64u * 64 * 4);
        QCOMPARE(stats.cpuConvertBytes, packed ? 0ull : stats.logicalUploadBytes);
    }

    void localProbeMetadata()
    {
        // No Quick device means a legacy, control-only Hello.
        QCOMPARE(probeQuickDecodeCaps(nullptr).value("h264").toObject(), QJsonObject({{"nv12", true}}));
        ComPtr<ID3D11Device> device;
        if (FAILED(D3D11CreateDevice(nullptr, D3D_DRIVER_TYPE_HARDWARE, nullptr, 0, nullptr, 0,
                                    D3D11_SDK_VERSION, &device, nullptr, nullptr)))
            QSKIP("D3D11 hardware unavailable");
        QVERIFY(quickHevc444Support(device.Get()).isEmpty());
        const auto caps = probeQuickDecodeCaps(device.Get());
        const auto mode = quickHevc444Support(device.Get());
        QVERIFY(mode == "hardware" || mode == "software" || mode == "unsupported");
        const auto hevc = caps.value("hevc").toObject();
        QVERIFY(hevc.value("nv12").isBool());
        const auto av1Nv12 = caps.value("av1").toObject().value("nv12");
        QVERIFY(av1Nv12.isBool());
        const auto h264Nv12 = caps.value("h264").toObject().value("nv12");
        QVERIFY(h264Nv12.isBool());
        const QJsonObject expected{{"h264", QJsonObject{{"nv12", h264Nv12}}},
                                   {"hevc", QJsonObject{{"nv12", hevc.value("nv12")}, {"yuv444", mode != "unsupported"}}},
                                   {"av1", QJsonObject{{"nv12", av1Nv12}}}};
        QCOMPARE(caps, expected);
        RemoteVideoDecoder worker(device.Get(), landremote::render::SurfaceFeedTestAccess::closedFeed(),
                                  [] {}, [](HRESULT, DecoderFailure) {});
        VideoStreamConfig cfg;
        cfg.configId = 1; cfg.epoch = 1; cfg.bitDepth = 8; cfg.framing = "annexb"; cfg.maxAU = 4194304;
        cfg.codec = "hevc"; cfg.profile = "main_444"; cfg.chroma = "4:4:4";
        QCOMPARE(worker.hevc444Support(), mode);
        QCOMPARE(worker.configure(cfg, nullptr), mode != "unsupported");
        QCOMPARE(worker.activeDecoderMode(), mode == "unsupported" ? QString{} : mode);
        ++cfg.configId;
        cfg.profile = "main"; cfg.chroma = "4:2:0";
        QCOMPARE(worker.configure(cfg, nullptr), hevc.value("nv12").toBool());
        QCOMPARE(worker.activeDecoderMode(), hevc.value("nv12").toBool() ? QStringLiteral("hardware") : QString{});
        ++cfg.configId;
        cfg.codec = "av1"; cfg.framing = "obu-size";
        QCOMPARE(worker.configure(cfg, nullptr), av1Nv12.toBool());
        QCOMPARE(worker.activeDecoderMode(), av1Nv12.toBool() ? QStringLiteral("hardware") : QString{});
        ++cfg.configId;
        cfg.codec = "h264"; cfg.framing = "annexb"; cfg.profile = "high";
        QCOMPARE(worker.configure(cfg, nullptr), h264Nv12.toBool());
        QCOMPARE(worker.activeDecoderMode(), h264Nv12.toBool() ? QStringLiteral("hardware") : QString{});
        worker.reset();
        QVERIFY(worker.activeDecoderMode().isEmpty());
        QCOMPARE(lr_start(), S_OK);
        const auto stop = qScopeGuard([] { lr_stop(); });
        for (int id : {LR_VIDEO_CODEC_H264, LR_VIDEO_CODEC_HEVC, LR_VIDEO_CODEC_AV1}) {
            LRCodec *raw = nullptr;
            char name[600]{};
            const auto open = openQuickSurfaceDecoderEx(device.Get(), id, LR_CHROMA_420, &raw, name, sizeof(name));
            std::unique_ptr<LRCodec, decltype(&lr_free_codec)> codec(raw, lr_free_codec);
            if (SUCCEEDED(open)) QVERIFY(codec && lr_codec_is_hardware(raw));
            if (id == LR_VIDEO_CODEC_H264)
                QCOMPARE(h264Nv12.toBool(), SUCCEEDED(open) &&
                         SUCCEEDED(Nv12Presenter(device.Get()).checkConversion(DXGI_FORMAT_NV12)));
            if (id == LR_VIDEO_CODEC_AV1)
                QCOMPARE(av1Nv12.toBool(), SUCCEEDED(open) &&
                         SUCCEEDED(Nv12Presenter(device.Get()).checkConversion(DXGI_FORMAT_NV12)));
        }
    }

    void hardwareConversion()
    {
        Microsoft::WRL::ComPtr<ID3D11Device> device;
        if (FAILED(D3D11CreateDevice(nullptr, D3D_DRIVER_TYPE_HARDWARE, nullptr, D3D11_CREATE_DEVICE_VIDEO_SUPPORT,
                                    nullptr, 0, D3D11_SDK_VERSION, &device, nullptr, nullptr)))
            QSKIP("D3D11 video unavailable");
        Nv12Presenter presenter(device.Get());
        for (auto format : {DXGI_FORMAT_NV12, DXGI_FORMAT_AYUV, DXGI_FORMAT_NV12}) {
            if (FAILED(presenter.checkConversion(format))) QSKIP("GPU does not support both conversions");
            D3D11_TEXTURE2D_DESC d{};
            d.Width = 1280; d.Height = 720;
            d.MipLevels = d.ArraySize = d.SampleDesc.Count = 1;
            d.Format = format;
            d.BindFlags = D3D11_BIND_DECODER;
            landremote::render::Texture2D source, output;
            QVERIFY(SUCCEEDED(device->CreateTexture2D(&d, nullptr, &source)));
            QVERIFY(SUCCEEDED(presenter.convert(source.Get(), 0, {0,0,1280,720}, output)));
            output->GetDesc(&d);
            QCOMPARE(d.Format, DXGI_FORMAT_R8G8B8A8_UNORM);
        }
        QCOMPARE(presenter.blits(), 3u);
    }
};

QTEST_GUILESS_MAIN(PresenterFormatsTest)
#include "presenter_formats_test.moc"
