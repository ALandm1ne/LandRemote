// Exercise the exact implementation embedded in the Qt bridge, with a
// deterministic transform and real Media Foundation samples/buffers.
#include "mf_windows.cpp"

#define REQUIRE(test) do { if (!(test)) { fprintf(stderr, "%d: %s\n", __LINE__, #test); return 1; } } while (0)

namespace {
struct Transform final : IMFTransform, IMFMediaEventGenerator {
    DWORD width = 5, alignment = 16, flags = 0, status = 0, outputs = 1;
    int calls = 0;
    HRESULT result = S_OK;
    bool wrapCallerBuffer = false, supplyBuffer = false;
    IMFMediaType *format = nullptr;
    IMFMediaBuffer *surface = nullptr;

    ULONG STDMETHODCALLTYPE AddRef() override { return 1; }
    ULONG STDMETHODCALLTYPE Release() override { return 1; }
    HRESULT STDMETHODCALLTYPE QueryInterface(REFIID, void **) override { return E_NOINTERFACE; }
    HRESULT STDMETHODCALLTYPE GetEvent(DWORD, IMFMediaEvent **) override { return MF_E_NO_EVENTS_AVAILABLE; }
    HRESULT STDMETHODCALLTYPE GetStreamCount(DWORD *in, DWORD *out) override {
        *in = 1;
        *out = outputs;
        return S_OK;
    }
    HRESULT STDMETHODCALLTYPE GetOutputStreamInfo(DWORD, MFT_OUTPUT_STREAM_INFO *info) override {
        if (supplyBuffer) info->dwFlags = MFT_OUTPUT_STREAM_PROVIDES_SAMPLES;
        info->cbAlignment = alignment;
        info->cbSize = 4 * width * 3;
        return S_OK;
    }
    HRESULT STDMETHODCALLTYPE GetOutputAvailableType(DWORD, DWORD index, IMFMediaType **type) override {
        if (index) return MF_E_NO_MORE_TYPES;
        if (format) return GetOutputCurrentType(0, type);
        CHECK(mf().mediaType(type));
        CHECK((*type)->SetGUID(MF_MT_SUBTYPE, MFVideoFormat_AYUV));
        CHECK((*type)->SetUINT32(MF_MT_DEFAULT_STRIDE, width)); // HEVC extension reports pixels.
        return (*type)->SetUINT64(MF_MT_FRAME_SIZE, (uint64_t(width) << 32) | 3);
    }
    HRESULT STDMETHODCALLTYPE GetOutputCurrentType(DWORD, IMFMediaType **type) override {
        if (!format) return E_NOTIMPL;
        format->AddRef();
        *type = format;
        return S_OK;
    }
    HRESULT STDMETHODCALLTYPE SetOutputType(DWORD, IMFMediaType *, DWORD) override { return S_OK; }
    HRESULT STDMETHODCALLTYPE ProcessOutput(DWORD, DWORD, MFT_OUTPUT_DATA_BUFFER *o, DWORD *state) override {
        ++calls;
        *state = status;
        o->dwStatus = flags;
        if (result != S_OK || (flags & 0x300)) return result;
        if (surface) {
            CHECK(mf().sample(&o->pSample));
            CHECK(o->pSample->AddBuffer(surface));
            return o->pSample->SetSampleTime(calls);
        }
        Ptr<IMFMediaBuffer> buffer;
        if (supplyBuffer) {
            if (o->pSample) return E_UNEXPECTED;
            CHECK(mf().buffer(width * 12, buffer.put()));
        } else {
            CHECK(o->pSample->GetBufferByIndex(0, buffer.put()));
        }
        if (wrapCallerBuffer || supplyBuffer) {
            CHECK(mf().sample(&o->pSample));
            CHECK(o->pSample->AddBuffer(buffer.p));
        }
        CHECK(o->pSample->SetSampleTime(calls));
        BYTE *p;
        DWORD capacity;
        CHECK(buffer->Lock(&p, &capacity, nullptr));
        memset(p, calls, capacity);
        CHECK(buffer->Unlock());
        return buffer->SetCurrentLength(capacity);
    }

#define UNUSED_METHOD(name, ...) HRESULT STDMETHODCALLTYPE name(__VA_ARGS__) override { return E_NOTIMPL; }
    UNUSED_METHOD(BeginGetEvent, IMFAsyncCallback *, IUnknown *)
    UNUSED_METHOD(EndGetEvent, IMFAsyncResult *, IMFMediaEvent **)
    UNUSED_METHOD(QueueEvent, MediaEventType, REFGUID, HRESULT, const PROPVARIANT *)
    UNUSED_METHOD(GetStreamLimits, DWORD *, DWORD *, DWORD *, DWORD *)
    UNUSED_METHOD(GetStreamIDs, DWORD, DWORD *, DWORD, DWORD *)
    UNUSED_METHOD(GetInputStreamInfo, DWORD, MFT_INPUT_STREAM_INFO *)
    UNUSED_METHOD(GetAttributes, IMFAttributes **)
    UNUSED_METHOD(GetInputStreamAttributes, DWORD, IMFAttributes **)
    UNUSED_METHOD(GetOutputStreamAttributes, DWORD, IMFAttributes **)
    UNUSED_METHOD(DeleteInputStream, DWORD)
    UNUSED_METHOD(AddInputStreams, DWORD, DWORD *)
    UNUSED_METHOD(GetInputAvailableType, DWORD, DWORD, IMFMediaType **)
    UNUSED_METHOD(SetInputType, DWORD, IMFMediaType *, DWORD)
    UNUSED_METHOD(GetInputCurrentType, DWORD, IMFMediaType **)
    UNUSED_METHOD(GetInputStatus, DWORD, DWORD *)
    UNUSED_METHOD(GetOutputStatus, DWORD *)
    UNUSED_METHOD(SetOutputBounds, LONGLONG, LONGLONG)
    UNUSED_METHOD(ProcessEvent, DWORD, IMFMediaEvent *)
    UNUSED_METHOD(ProcessMessage, MFT_MESSAGE_TYPE, ULONG_PTR)
    UNUSED_METHOD(ProcessInput, DWORD, IMFSample *, DWORD)
#undef UNUSED_METHOD
};

#ifdef LANDREMOTE_HDR_SELFTEST
// Exercise a real MF/DXGI sample on a host without the HEVC extension.
// Only the transform is scripted. Use a padded decoder texture and slice 1.
int p010Pump() {
    Transform m;
    LRCodec c;
    c.codec = LR_VIDEO_CODEC_HEVC;
    c.p010 = c.surfaceMode = c.dxva = c.supportsExplicitColor = true;
    c.m.p = &m;
    c.events.p = &m;
    m.supplyBuffer = true;
    Ptr<IMFMediaType> media;
    REQUIRE(mf().mediaType(media.put()) == S_OK);
    m.format = media.p;
    REQUIRE(media->SetGUID(MF_MT_SUBTYPE, MFVideoFormat_NV12) == S_OK);
    REQUIRE(c.setDecodedType() == S_OK && !c.outputP010);
    c.started = true;
    REQUIRE(c.setDecodedType() == MF_E_NO_MORE_TYPES);
    REQUIRE(media->SetGUID(MF_MT_SUBTYPE, MFVideoFormat_P010) == S_OK);
    REQUIRE(media->SetUINT64(MF_MT_FRAME_SIZE, (128ull << 32) | 80) == S_OK);
    const MFVideoArea aperture{{0, 8}, {0, 4}, {96, 64}};
    REQUIRE(media->SetBlob(MF_MT_MINIMUM_DISPLAY_APERTURE,
        reinterpret_cast<const BYTE *>(&aperture), sizeof(aperture)) == S_OK);
    REQUIRE(media->SetUINT32(MF_MT_TRANSFER_FUNCTION, MFVideoTransFunc_709) == S_OK);
    REQUIRE(c.setDecodedType() == LR_E_COLOR_INVALID && !c.outputP010);
    REQUIRE(media->SetUINT32(MF_MT_TRANSFER_FUNCTION, MFVideoTransFunc_2084) == S_OK);
    REQUIRE(media->SetUINT32(MF_MT_VIDEO_NOMINAL_RANGE, MFNominalRange_0_255) == S_OK);
    REQUIRE(c.setDecodedType() == LR_E_COLOR_INVALID && !c.outputP010);
    REQUIRE(media->SetUINT32(MF_MT_VIDEO_NOMINAL_RANGE, MFNominalRange_16_235) == S_OK);
    decode::SurfaceLease lease;
    LRDecodedColorV1 color{sizeof(color), 1};
    auto pop = [&] {
        c.has = 1;
        return lr_pop_surface_v2(&c, &lease.frame, &color);
    };
    m.result = MF_E_TRANSFORM_STREAM_CHANGE;
    REQUIRE(pop() == S_FALSE && !color.generation && !lease.frame.texture && c.outputP010 && c.pitch == 256);
    if (FAILED(D3D11CreateDevice(nullptr, D3D_DRIVER_TYPE_HARDWARE, nullptr, D3D11_CREATE_DEVICE_VIDEO_SUPPORT,
                                  nullptr, 0, D3D11_SDK_VERSION, c.device.put(), nullptr, nullptr))) return 77;
    D3D11_TEXTURE2D_DESC d{};
    d.Width = 160; d.Height = 96; d.ArraySize = 2;
    d.Format = DXGI_FORMAT_P010;
    d.MipLevels = d.SampleDesc.Count = 1;
    d.BindFlags = D3D11_BIND_DECODER;
    Ptr<ID3D11Texture2D> texture;
    if (FAILED(c.device->CreateTexture2D(&d, nullptr, texture.put()))) return 77;
    const auto wrap = reinterpret_cast<decltype(&MFCreateDXGISurfaceBuffer)>(
        GetProcAddress(GetModuleHandleW(L"mfplat.dll"), "MFCreateDXGISurfaceBuffer"));
    Ptr<IMFMediaBuffer> buffer;
    REQUIRE(wrap && wrap(__uuidof(ID3D11Texture2D), texture.p, 1, FALSE, buffer.put()) == S_OK);
    m.surface = buffer.p;
    m.result = S_OK;
    REQUIRE(pop() == S_OK && color.generation && color.pixel_format == LR_PIX_P010 && color.bit_depth == 10);
    REQUIRE(color.primaries == 9 && color.transfer == 16 && color.matrix == 9 && color.range == 1);
    auto &f = lease.frame;
    REQUIRE(f.texture == texture.p && f.sample && f.subresource == 1 && f.x == 8 && f.y == 4);
    REQUIRE(f.width == 96 && f.height == 64 && f.time_100ns == 2 && !f.upload);
    lr_release_surface(&f);
    REQUIRE(!f.texture && !f.sample && !f.width);
    REQUIRE(lr_pop_surface_v2(&c, &f, &color) == S_FALSE && !color.generation && !f.texture);
    d.Format = DXGI_FORMAT_NV12;
    REQUIRE(c.device->CreateTexture2D(&d, nullptr, texture.put()) == S_OK);
    REQUIRE(wrap(__uuidof(ID3D11Texture2D), texture.p, 1, FALSE, buffer.put()) == S_OK);
    m.surface = buffer.p;
    REQUIRE(pop() == MF_E_INVALIDMEDIATYPE && !f.texture && !color.generation);
    REQUIRE(c.transfers.leased_frames == 1 && !c.transfers.cpu_frames && !c.transfers.staging_copies);
    return 0;
}
#endif

int pump() {
    Transform m;
    LRCodec c;
    c.codec = LR_VIDEO_CODEC_HEVC;
    c.ayuv = c.surfaceMode = c.started = true;
    c.m.p = &m;
    c.events.p = &m;
    c.budget = decode::pixelBudget(&c);
    SoftPicture first, second, third;
    auto pop = [&](SoftPicture &picture) {
        c.has = 1;
        return decode::popSoftwarePicture(&c, picture);
    };
    m.result = MF_E_TRANSFORM_STREAM_CHANGE;
    m.flags = MFT_OUTPUT_DATA_BUFFER_FORMAT_CHANGE;
    m.status = MFT_PROCESS_OUTPUT_STATUS_NEW_STREAMS;
    const auto change = pop(first);
    REQUIRE(change.result == PumpResult::FormatChanged && change.consumedCredit && !c.has);
    REQUIRE(decode::popSoftwarePicture(&c, first).result == PumpResult::NeedOutputCredit);
    REQUIRE(m.calls == 1 && c.outputAYUV && c.pitch == 20);
    m.result = S_OK;
    m.status = 0;
    m.flags = MFT_OUTPUT_DATA_BUFFER_NO_SAMPLE | MFT_OUTPUT_DATA_BUFFER_INCOMPLETE;
    const auto empty = pop(first);
    REQUIRE(empty.result == PumpResult::EventOnly && !first.sample && empty.incomplete && !c.has);
    m.flags = MFT_OUTPUT_DATA_BUFFER_INCOMPLETE;
    REQUIRE(pop(first).result == PumpResult::Picture && first.pts100ns == 3 && !c.has);
    REQUIRE(first.storage == SoftOutputStorage::CallerProvided);
    m.width = 7;
    m.alignment = 64;
    m.flags = MFT_OUTPUT_DATA_BUFFER_FORMAT_CHANGE;
    REQUIRE(pop(second).result == PumpResult::FormatChanged);
    m.flags = 0;
    REQUIRE(pop(second).result == PumpResult::Picture && second.pts100ns == 5);
    REQUIRE(first.layout.width == 5 && second.layout.width == 7 && first.buffer != second.buffer);
    REQUIRE(pop(third).hr == DXGI_ERROR_WAS_STILL_DRAWING && c.has == 1 && m.calls == 5);
    auto check = [](void *, const decode::AyuvReadView &v) -> int32_t {
        return v.scan0[0] == 3 && v.pitch == 20 ? S_OK : E_FAIL;
    };
    REQUIRE(decode::withLockedAyuv(first, check, nullptr) == S_OK);
    first = {};
    REQUIRE(decode::popSoftwarePicture(&c, third).result == PumpResult::Picture && !c.has);
    LRDecodedSurface surface{};
    REQUIRE(lr_pop_surface(&c, &surface) == MF_E_INVALIDREQUEST);
    second = {};
    third = {};
    m.wrapCallerBuffer = true;
    REQUIRE(pop(first).result == PumpResult::Picture && first.storage == SoftOutputStorage::CallerProvided);
    REQUIRE(pop(second).result == PumpResult::Picture && first.buffer != second.buffer);
    first = {};
    second = {};
    m.wrapCallerBuffer = false;
    m.supplyBuffer = true;
    REQUIRE(pop(first).result == PumpResult::Picture && first.storage == SoftOutputStorage::MftProvided);
    REQUIRE(pop(second).result == PumpResult::Picture && first.buffer != second.buffer);
    first = {};
    second = {};
    m.supplyBuffer = false;
    m.alignment = 17;
    REQUIRE(pop(first).hr == MF_E_INVALIDMEDIATYPE && c.has == 1);
    m.alignment = 32;
    m.flags = MFT_OUTPUT_DATA_BUFFER_STREAM_END;
    REQUIRE(pop(first).result == PumpResult::StreamEnded && !c.has);
    m.flags = MFT_OUTPUT_DATA_BUFFER_FORMAT_CHANGE;
    m.status = MFT_PROCESS_OUTPUT_STATUS_NEW_STREAMS;
    m.outputs = 2;
    REQUIRE(pop(first).result == PumpResult::Failed);
    m.outputs = 1;
    for (int i = 0; i < 4; ++i) REQUIRE(pop(first).result == PumpResult::FormatChanged);
    REQUIRE(pop(first).result == PumpResult::Failed);
    return 0;
}

// Old IMF2DBuffer does not expose allocation bounds. Calling Lock2D here
// would give the caller an unprovable physical range.
struct Storage final : IMFMediaBuffer, IMF2DBuffer {
    BYTE pixels[24]{};
    bool old2D = true;
    DWORD size = sizeof(pixels);
    int copies = 0, unlocks = 0;
    HRESULT unlockResult = S_OK;
    ULONG STDMETHODCALLTYPE AddRef() override { return 1; }
    ULONG STDMETHODCALLTYPE Release() override { return 1; }
    HRESULT STDMETHODCALLTYPE QueryInterface(REFIID id, void **out) override {
        *out = nullptr;
        if (old2D && id == __uuidof(IMF2DBuffer)) *out = static_cast<IMF2DBuffer *>(this);
        return *out ? S_OK : E_NOINTERFACE;
    }
    HRESULT STDMETHODCALLTYPE Lock(BYTE **start, DWORD *capacity, DWORD *current) override {
        *start = pixels;
        *capacity = sizeof(pixels);
        *current = size;
        return S_OK;
    }
    HRESULT STDMETHODCALLTYPE Unlock() override { ++unlocks; return unlockResult; }
    HRESULT STDMETHODCALLTYPE SetCurrentLength(DWORD) override { return E_NOTIMPL; }
    HRESULT STDMETHODCALLTYPE GetMaxLength(DWORD *n) override { *n = sizeof(pixels); return S_OK; }
    HRESULT STDMETHODCALLTYPE GetCurrentLength(DWORD *n) override { *n = size; return S_OK; }
    HRESULT STDMETHODCALLTYPE Lock2D(BYTE **, LONG *) override { return E_UNEXPECTED; }
    HRESULT STDMETHODCALLTYPE Unlock2D() override { return E_UNEXPECTED; }
    HRESULT STDMETHODCALLTYPE GetScanline0AndPitch(BYTE **, LONG *) override { return E_NOTIMPL; }
    HRESULT STDMETHODCALLTYPE IsContiguousFormat(BOOL *) override { return E_NOTIMPL; }
    HRESULT STDMETHODCALLTYPE GetContiguousLength(DWORD *n) override { return GetCurrentLength(n); }
    HRESULT STDMETHODCALLTYPE ContiguousCopyFrom(const BYTE *, DWORD) override { return E_NOTIMPL; }
    HRESULT STDMETHODCALLTYPE ContiguousCopyTo(BYTE *dest, DWORD length) override {
        if (length != sizeof(pixels)) return E_INVALIDARG;
        ++copies;
        memcpy(dest, pixels, length);
        return S_OK;
    }
};

int storageChecks() {
    Storage storage;
    storage.pixels[0] = 42;
    storage.pixels[12] = 9;
    SoftPicture picture;
    picture.buffer = {&storage, [](IMFMediaBuffer *) {}};
    picture.budget = std::make_shared<decode::PixelBudget>();
    picture.layout = {3, 2, -12, 1, 0, 2, 1, LR_COLOR_MATRIX_BT709, LR_COLOR_RANGE_FULL};
    auto read = [](void *, const decode::AyuvReadView &v) -> int32_t {
        return v.left == 1 && v.scan0[0] == (v.pitch < 0 ? 9 : 42) ? S_OK : E_FAIL;
    };
    REQUIRE(decode::withLockedAyuv(picture, read, nullptr) == S_OK);
    REQUIRE(picture.cpuRowCopyBytes == 24 && !picture.budget->bytes());
    storage.size = 23;
    REQUIRE(decode::withLockedAyuv(picture, read, nullptr) == MF_E_INVALIDMEDIATYPE);
    REQUIRE(storage.copies == 1);
    storage.old2D = false;
    REQUIRE(decode::withLockedAyuv(picture, read, nullptr) == MF_E_INVALIDMEDIATYPE);
    REQUIRE(storage.unlocks == 1);
    storage.size = 24;
    REQUIRE(decode::withLockedAyuv(picture, read, nullptr) == S_OK);
    storage.unlockResult = E_ABORT;
    REQUIRE(decode::withLockedAyuv(picture, read, nullptr) == E_ABORT);
    REQUIRE(storage.unlocks == 3 && picture.invalidated);
    REQUIRE(decode::withLockedAyuv(picture, read, nullptr) == MF_E_INVALIDREQUEST);
    return 0;
}

int splitBuffer() {
    LRCodec c;
    c.budget = decode::pixelBudget(&c);
    c.width = c.codedW = 3;
    c.height = c.codedH = 2;
    c.pitch = 12;
    c.ayuv = c.outputAYUV = true;
    Ptr<IMFSample> sample;
    REQUIRE(mf().sample(sample.put()) == S_OK);
    REQUIRE(sample->SetSampleTime(1) == S_OK);
    for (int i = 0; i < 2; ++i) {
        Ptr<IMFMediaBuffer> row;
        REQUIRE(mf().buffer(12, row.put()) == S_OK);
        REQUIRE(row->SetCurrentLength(12) == S_OK);
        REQUIRE(sample->AddBuffer(row.p) == S_OK);
    }
    SoftPicture picture;
    c.outputAYUV = false;
    REQUIRE(preparePicture(c, sample, picture) == MF_E_INVALIDMEDIATYPE);
    REQUIRE(!c.budget->bytes());
    c.outputAYUV = true;
    c.pitch = 16;
    REQUIRE(preparePicture(c, sample, picture) == MF_E_INVALIDMEDIATYPE);
    REQUIRE(!c.budget->bytes());
    c.pitch = 12;
    REQUIRE(preparePicture(c, sample, picture) == S_OK);
    REQUIRE(picture.storage == SoftOutputStorage::OwnedContiguous && c.budget->bytes() == 24);
    picture = {};
    REQUIRE(!c.budget->bytes());
    return 0;
}

int budgetAndTuning() {
    auto budget = std::make_shared<decode::PixelBudget>();
    decode::PixelReservation first, second;
    REQUIRE(first.reserve(budget, budget->limit));
    REQUIRE(!second.reserve(budget, 1));
    second = std::move(first);
    REQUIRE(!first.reserve(budget, UINT64_MAX) && budget->bytes() == budget->limit);
    second.reset();
    REQUIRE(!budget->bytes());
    decode::DecoderTuningV1 tuning;
    for (int n = -1; n < 12; ++n) {
        tuning.workerThreads = n;
        REQUIRE(tuning.valid() == (n == 0 || n == 1 || n == 2 || n == 4 || n == 6 || n == 8));
    }
    return 0;
}
} // namespace

int main(int argc, char **argv) {
#ifdef LANDREMOTE_HDR_SELFTEST
    if (argc == 2 && !strcmp(argv[1], "p010")) {
        REQUIRE(SUCCEEDED(lr_start()));
        const int result = p010Pump();
        lr_stop();
        return result;
    }
#endif
    REQUIRE(!budgetAndTuning());
    REQUIRE(!storageChecks());
    REQUIRE(SUCCEEDED(lr_start()));
    const int result = pump() || splitBuffer();
    lr_stop();
    return result;
}
