//go:build windows && cgo

#define NOMINMAX
#define WIN32_LEAN_AND_MEAN
#include <windows.h>
#include <initguid.h>
#include <audioclient.h>
#include <mmdeviceapi.h>
#include <functiondiscoverykeys_devpkey.h>
#include <ks.h>
#include <ksmedia.h>
#include <algorithm>
#include <atomic>
#include <cmath>
#include <cstring>
#include <cwchar>
#include <new>
#include "wasapi_windows.h"

static int status(HRESULT hr) {
    if (SUCCEEDED(hr))
        return LR_AUDIO_OK;
    if (hr == AUDCLNT_E_DEVICE_INVALIDATED || hr == AUDCLNT_E_DEVICE_IN_USE ||
        hr == AUDCLNT_E_SERVICE_NOT_RUNNING || hr == AUDCLNT_E_RESOURCES_INVALIDATED ||
        hr == HRESULT_FROM_WIN32(ERROR_NOT_FOUND))
        return LR_AUDIO_DEVICE_INVALIDATED;
    return LR_AUDIO_ERR;
}

// All derived objects release their interfaces before leaving this apartment.
struct AudioDevices {
    IMMDeviceEnumerator *devices = nullptr;
    bool uninit = false;

    HRESULT connect() {
        HRESULT hr = CoInitializeEx(nullptr, COINIT_MULTITHREADED);
        uninit = SUCCEEDED(hr); // S_FALSE also requires a matching CoUninitialize.
        if (!uninit && hr != RPC_E_CHANGED_MODE)
            return hr;
        return CoCreateInstance(CLSID_MMDeviceEnumerator, nullptr, CLSCTX_ALL, IID_IMMDeviceEnumerator,
                                reinterpret_cast<void **>(&devices));
    }
    ~AudioDevices() {
        if (devices)
            devices->Release();
        if (uninit)
            CoUninitialize();
    }
};

struct lr_audio_outputs : AudioDevices {
    IMMDeviceCollection *items = nullptr;
    LPWSTR default_id = nullptr, id = nullptr;
    PROPVARIANT name{};

    HRESULT enumerate(UINT *count) {
        HRESULT hr = connect();
        if (FAILED(hr))
            return hr;
        IMMDevice *device = nullptr;
        hr = devices->GetDefaultAudioEndpoint(eRender, eConsole, &device);
        if (SUCCEEDED(hr)) {
            hr = device->GetId(&default_id);
            device->Release();
        }
        if (FAILED(hr) && hr != E_NOTFOUND)
            return hr;
        hr = devices->EnumAudioEndpoints(eRender, DEVICE_STATE_ACTIVE, &items);
        return FAILED(hr) ? hr : items->GetCount(count);
    }
    void clear_item() {
        CoTaskMemFree(id);
        id = nullptr;
        PropVariantClear(&name);
    }
    ~lr_audio_outputs() {
        clear_item();
        CoTaskMemFree(default_id);
        if (items)
            items->Release();
    }
};

int lr_audio_outputs_open(lr_audio_outputs **out, uint32_t *count) {
    *out = nullptr;
    auto *h = new (std::nothrow) lr_audio_outputs;
    if (!h)
        return LR_AUDIO_ERR;
    UINT n = 0;
    HRESULT hr = h->enumerate(&n);
    if (FAILED(hr)) {
        delete h;
        return status(hr);
    }
    *count = n;
    *out = h;
    return LR_AUDIO_OK;
}

int lr_audio_outputs_at(lr_audio_outputs *h, uint32_t index, lr_audio_output *info) {
    h->clear_item();
    IMMDevice *device = nullptr;
    HRESULT hr = h->items->Item(index, &device);
    if (FAILED(hr))
        return status(hr);
    hr = device->GetId(&h->id);
    IPropertyStore *props = nullptr;
    if (SUCCEEDED(hr))
        hr = device->OpenPropertyStore(STGM_READ, &props);
    device->Release();
    if (FAILED(hr))
        return status(hr);
    hr = props->GetValue(PKEY_Device_FriendlyName, &h->name);
    props->Release();
    if (FAILED(hr))
        return status(hr);
    info->id = reinterpret_cast<const uint16_t *>(h->id);
    info->name = h->name.vt == VT_LPWSTR && h->name.pwszVal && *h->name.pwszVal
                     ? reinterpret_cast<const uint16_t *>(h->name.pwszVal)
                     : info->id;
    info->is_default = h->default_id && std::wcscmp(h->default_id, h->id) == 0;
    return LR_AUDIO_OK;
}

void lr_audio_outputs_close(lr_audio_outputs *h) { delete h; }

class Notifications final : public IMMNotificationClient {
    std::atomic<ULONG> refs{1};

  public:
    std::atomic<bool> changed{false}, removed{false};
    HRESULT STDMETHODCALLTYPE QueryInterface(REFIID id, void **out) override {
        if (!out)
            return E_POINTER;
        *out = nullptr;
        if (id != IID_IUnknown && id != IID_IMMNotificationClient)
            return E_NOINTERFACE;
        *out = static_cast<IMMNotificationClient *>(this);
        AddRef();
        return S_OK;
    }
    ULONG STDMETHODCALLTYPE AddRef() override { return ++refs; }
    ULONG STDMETHODCALLTYPE Release() override {
        ULONG remaining = --refs;
        if (!remaining)
            delete this;
        return remaining;
    }
    HRESULT STDMETHODCALLTYPE OnDefaultDeviceChanged(EDataFlow flow, ERole role, LPCWSTR) override {
        if (flow == eRender && role == eConsole)
            changed.store(true);
        return S_OK;
    }
    HRESULT STDMETHODCALLTYPE OnDeviceAdded(LPCWSTR) override { return S_OK; }
    HRESULT STDMETHODCALLTYPE OnDeviceRemoved(LPCWSTR) override {
        removed.store(true);
        return S_OK;
    }
    HRESULT STDMETHODCALLTYPE OnDeviceStateChanged(LPCWSTR, DWORD state) override {
        if (state != DEVICE_STATE_ACTIVE)
            removed.store(true);
        return S_OK;
    }
    HRESULT STDMETHODCALLTYPE OnPropertyValueChanged(LPCWSTR, const PROPERTYKEY) override { return S_OK; }
};

struct Endpoint : AudioDevices {
    const char *stage = "connect";
    IMMDevice *device = nullptr;
    LPWSTR id = nullptr;
    Notifications *notify = nullptr;
    IAudioClient *client = nullptr;
    WAVEFORMATEX *mix = nullptr;
    UINT32 capacity = 0;
    unsigned bytes = 0, valid_bits = 0;
    bool floating = false, registered = false, started = false, follow_default = true;

    ~Endpoint() {
        if (started)
            client->Stop();
        if (registered)
            devices->UnregisterEndpointNotificationCallback(notify);
        if (notify)
            notify->Release();
        if (client)
            client->Release();
        if (device)
            device->Release();
        CoTaskMemFree(id);
        CoTaskMemFree(mix);
    }

    bool changed() {
        if (follow_default && notify->changed.load())
            return true;
        // Notifications cover all endpoints. Check this one on the owning thread.
        if (!notify->removed.exchange(false))
            return false;
        DWORD state = 0;
        return FAILED(device->GetState(&state)) || state != DEVICE_STATE_ACTIVE;
    }

    bool parse_format() {
        WORD tag = mix->wFormatTag;
        valid_bits = mix->wBitsPerSample;
        if (tag == WAVE_FORMAT_EXTENSIBLE) {
            if (mix->cbSize < sizeof(WAVEFORMATEXTENSIBLE) - sizeof(WAVEFORMATEX))
                return false;
            auto *ext = reinterpret_cast<WAVEFORMATEXTENSIBLE *>(mix);
            // MinGW's libuuid does not always export the KS subtype symbols.
            static constexpr GUID pcm = {STATIC_KSDATAFORMAT_SUBTYPE_PCM};
            static constexpr GUID ieee = {STATIC_KSDATAFORMAT_SUBTYPE_IEEE_FLOAT};
            if (ext->SubFormat == pcm)
                tag = WAVE_FORMAT_PCM;
            if (ext->SubFormat == ieee)
                tag = WAVE_FORMAT_IEEE_FLOAT;
            if (ext->Samples.wValidBitsPerSample)
                valid_bits = ext->Samples.wValidBitsPerSample;
        }
        floating = tag == WAVE_FORMAT_IEEE_FLOAT;
        WORD bits = mix->wBitsPerSample;
        if (floating ? bits != 32 : (tag != WAVE_FORMAT_PCM || (bits != 16 && bits != 24 && bits != 32)))
            return false;
        bytes = bits / 8;
        return valid_bits > 0 && valid_bits <= bits && mix->nSamplesPerSec && mix->nChannels &&
               mix->nBlockAlign == bytes * mix->nChannels;
    }

    HRESULT select_device(LPCWSTR requested) {
        stage = "select_device";
        if (!requested)
            return devices->GetDefaultAudioEndpoint(eRender, eConsole, &device);
        follow_default = false;
        HRESULT hr = devices->GetDevice(requested, &device);
        if (FAILED(hr))
            return hr;
        stage = "get_state";
        DWORD state = 0;
        hr = device->GetState(&state);
        if (FAILED(hr) || state != DEVICE_STATE_ACTIVE)
            return FAILED(hr) ? hr : E_NOTFOUND;
        stage = "get_dataflow";
        IMMEndpoint *endpoint = nullptr;
        hr = device->QueryInterface(IID_IMMEndpoint, reinterpret_cast<void **>(&endpoint));
        if (FAILED(hr))
            return hr;
        EDataFlow flow;
        hr = endpoint->GetDataFlow(&flow);
        endpoint->Release();
        if (FAILED(hr))
            return hr;
        return flow == eRender ? S_OK : E_NOTFOUND;
    }

    HRESULT activate() {
        // A failed Initialize can leave the client unusable. Re-activate the
        // same IMMDevice so a retry can never silently switch to the default.
        if (client) {
            client->Release();
            client = nullptr;
        }
        stage = "activate";
        return device->Activate(IID_IAudioClient, CLSCTX_ALL, nullptr, reinterpret_cast<void **>(&client));
    }

    HRESULT start_shared(DWORD flags, REFERENCE_TIME duration) {
        stage = "parse_format";
        if (!parse_format())
            return AUDCLNT_E_UNSUPPORTED_FORMAT;
        stage = "initialize";
        return client->Initialize(AUDCLNT_SHAREMODE_SHARED, flags, duration, 0, mix, nullptr);
    }

    static bool format_error(HRESULT hr) {
        return hr == AUDCLNT_E_UNSUPPORTED_FORMAT || hr == AUDCLNT_E_BUFFER_SIZE_NOT_ALIGNED ||
               hr == E_INVALIDARG;
    }

    void record(lr_audio_trace *trace, HRESULT hr) const {
        if (trace && trace->count < 4)
            trace->failures[trace->count++] = {stage, static_cast<uint32_t>(hr)};
    }

    HRESULT retry_render(lr_audio_trace *trace) {
        HRESULT hr = activate();
        if (FAILED(hr))
            return hr;
        WAVEFORMATEX *closest = nullptr;
        stage = "is_format_supported";
        hr = client->IsFormatSupported(AUDCLNT_SHAREMODE_SHARED, mix, &closest);
        if (hr == S_FALSE && closest) {
            CoTaskMemFree(mix);
            mix = closest;
            closest = nullptr;
        }
        CoTaskMemFree(closest);
        if (SUCCEEDED(hr))
            hr = start_shared(0, 0); // closest or native mix, engine-selected duration
        if (!format_error(hr))
            return hr;
        record(trace, hr);
        hr = activate();
        if (FAILED(hr))
            return hr;
        // Use an engine-convertible stereo stream if the native layout
        // cannot be represented by our PCM renderer.
        *mix = {WAVE_FORMAT_IEEE_FLOAT, 2, 48000, 48000 * 8, 8, 32, 0};
        return start_shared(AUDCLNT_STREAMFLAGS_AUTOCONVERTPCM | AUDCLNT_STREAMFLAGS_SRC_DEFAULT_QUALITY, 0);
    }

    HRESULT initialize(bool loopback, LPCWSTR requested, lr_audio_trace *trace) {
        HRESULT hr = connect();
        if (FAILED(hr))
            return hr;
        stage = "register";
        notify = new (std::nothrow) Notifications;
        if (!notify)
            return E_OUTOFMEMORY;
        hr = devices->RegisterEndpointNotificationCallback(notify);
        if (FAILED(hr))
            return hr;
        registered = true;
        hr = select_device(requested);
        if (FAILED(hr))
            return hr;
        if (!loopback) {
            stage = "get_id";
            hr = device->GetId(&id);
            if (FAILED(hr))
                return hr;
        }
        hr = activate();
        if (FAILED(hr))
            return hr;
        stage = "get_mix_format";
        hr = client->GetMixFormat(&mix);
        if (FAILED(hr))
            return hr;
        hr = start_shared(loopback ? AUDCLNT_STREAMFLAGS_LOOPBACK : 0, loopback ? 400000 : 800000);
        if (!loopback && format_error(hr)) {
            record(trace, hr);
            hr = retry_render(trace);
        }
        if (FAILED(hr))
            return hr;
        stage = "get_buffer_size";
        return client->GetBufferSize(&capacity);
    }
    lr_audio_format format() const { return {mix->nSamplesPerSec, mix->nChannels, capacity}; }
};

struct lr_audio_capture : Endpoint {
    IAudioCaptureClient *service = nullptr;
    ~lr_audio_capture() {
        if (service)
            service->Release();
    }
};
struct lr_audio_render : Endpoint {
    IAudioRenderClient *service = nullptr;
    ~lr_audio_render() {
        if (service)
            service->Release();
    }
};

template <class Handle>
static int open_endpoint(Handle **out, REFIID iid, bool loopback, LPCWSTR requested, lr_audio_trace *trace) {
    *out = nullptr;
    if (trace)
        trace->count = 0;
    auto *h = new (std::nothrow) Handle;
    if (!h) {
        if (trace)
            trace->failures[trace->count++] = {"allocate", static_cast<uint32_t>(E_OUTOFMEMORY)};
        return LR_AUDIO_ERR;
    }
    HRESULT hr = h->initialize(loopback, requested, trace);
    if (SUCCEEDED(hr)) {
        h->stage = "get_service";
        hr = h->client->GetService(iid, reinterpret_cast<void **>(&h->service));
    }
    if (SUCCEEDED(hr)) {
        h->stage = "start";
        hr = h->client->Start();
    }
    if (FAILED(hr)) {
        h->record(trace, hr);
        // A malformed saved ID is unavailable, but retain its original HRESULT.
        const bool invalid_id = requested && hr == E_INVALIDARG && std::strcmp(h->stage, "select_device") == 0;
        delete h;
        return invalid_id ? LR_AUDIO_DEVICE_INVALIDATED : status(hr);
    }
    h->started = true;
    *out = h;
    return LR_AUDIO_OK;
}
int lr_audio_capture_open(lr_audio_capture **out) {
    return open_endpoint(out, IID_IAudioCaptureClient, true, nullptr, nullptr);
}
int lr_audio_render_open(lr_audio_render **out, const uint16_t *id, lr_audio_trace *trace) {
    return open_endpoint(out, IID_IAudioRenderClient, false, reinterpret_cast<LPCWSTR>(id), trace);
}
const uint16_t *lr_audio_render_id(lr_audio_render *h) { return reinterpret_cast<const uint16_t *>(h->id); }
lr_audio_format lr_audio_capture_format(lr_audio_capture *h) { return h->format(); }
lr_audio_format lr_audio_render_format(lr_audio_render *h) { return h->format(); }
int lr_audio_capture_device_changed(lr_audio_capture *h) { return h->changed(); }
int lr_audio_render_device_changed(lr_audio_render *h) { return h->changed(); }
void lr_audio_capture_close(lr_audio_capture *h) { delete h; }
void lr_audio_render_close(lr_audio_render *h) { delete h; }

// Extensible integer PCM is left-aligned in its little-endian container.
static float read_pcm(const BYTE *p, unsigned bytes) {
    uint32_t word = 0;
    std::memcpy(&word, p, bytes);
    return static_cast<int32_t>(word << (32 - 8 * bytes)) / 2147483648.0f;
}
static void write_pcm(BYTE *p, unsigned bytes, unsigned bits, float value) {
    const int64_t scale = int64_t{1} << (bits - 1);
    double sample = std::isnan(value) ? 0 : std::clamp<double>(value, -1, 1);
    int64_t rounded = std::llround(sample * scale);
    uint32_t word = static_cast<uint32_t>(std::min(rounded, scale - 1)) << (8 * bytes - bits);
    std::memcpy(p, &word, bytes);
}

#ifdef LR_AUDIO_MEDIATEST
// Exercise the same converters used by WASAPI without opening an endpoint.
extern "C" float lr_audio_test_pcm(unsigned bytes, unsigned bits, float sample, uint32_t *encoded) {
    BYTE packed[4]{};
    write_pcm(packed, bytes, bits, sample);
    std::memcpy(encoded, packed, sizeof(packed));
    return read_pcm(packed, bytes);
}
#endif

int lr_audio_capture_read(lr_audio_capture *h, float *dst, uint32_t capacity, uint32_t *frames, int *silent) {
    *frames = 0;
    *silent = 0;
    UINT32 n = 0;
    HRESULT hr = h->service->GetNextPacketSize(&n);
    if (FAILED(hr))
        return status(hr);
    if (!n)
        return LR_AUDIO_AGAIN;
    BYTE *data = nullptr;
    DWORD flags = 0;
    hr = h->service->GetBuffer(&data, &n, &flags, nullptr, nullptr);
    if (FAILED(hr))
        return status(hr);
    if (hr == AUDCLNT_S_BUFFER_EMPTY)
        return LR_AUDIO_AGAIN;
    if (n > capacity) {
        h->service->ReleaseBuffer(0);
        return LR_AUDIO_ERR;
    }
    size_t count = size_t(n) * h->mix->nChannels;
    *silent = (flags & AUDCLNT_BUFFERFLAGS_SILENT) != 0;
    if (*silent)
        std::fill_n(dst, count, 0.0f);
    else if (h->floating)
        std::memcpy(dst, data, count * sizeof(float));
    else
        for (size_t i = 0; i < count; ++i)
            dst[i] = read_pcm(data + i * h->bytes, h->bytes);
    *frames = n;
    return status(h->service->ReleaseBuffer(n));
}

int lr_audio_render_padding(lr_audio_render *h, uint32_t *frames) {
    return status(h->client->GetCurrentPadding(frames));
}
int lr_audio_render_write(lr_audio_render *h, const float *src, uint32_t frames, int silent) {
    UINT32 padding = 0;
    HRESULT hr = h->client->GetCurrentPadding(&padding);
    if (FAILED(hr))
        return status(hr);
    if (padding > h->capacity || frames > h->capacity - padding)
        return LR_AUDIO_AGAIN;
    BYTE *data = nullptr;
    hr = h->service->GetBuffer(frames, &data);
    if (hr == AUDCLNT_E_BUFFER_TOO_LARGE)
        return LR_AUDIO_AGAIN;
    if (FAILED(hr))
        return status(hr);
    if (!silent) {
        size_t count = size_t(frames) * h->mix->nChannels;
        if (h->floating) {
            for (size_t i = 0; i < count; ++i) {
                float value = std::isnan(src[i]) ? 0 : std::clamp(src[i], -1.0f, 1.0f);
                std::memcpy(data + i * sizeof(float), &value, sizeof(value));
            }
        } else {
            for (size_t i = 0; i < count; ++i)
                write_pcm(data + i * h->bytes, h->bytes, h->valid_bits, src[i]);
        }
    }
    return status(h->service->ReleaseBuffer(frames, silent ? AUDCLNT_BUFFERFLAGS_SILENT : 0));
}
