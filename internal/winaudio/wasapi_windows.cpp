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
#include <cstddef>
#include "wasapi_windows.h"

static_assert(eRender == 0 && eConsole == 0 && eMultimedia == 1 && eCommunications == 2);
#define LR_OFFSET(type, field, offset) static_assert(offsetof(type, field) == offset)
static_assert(sizeof(lr_audio_progress_v1) == 48 && alignof(lr_audio_progress_v1) == 8);
LR_OFFSET(lr_audio_progress_v1, submitted_frames, 0);
LR_OFFSET(lr_audio_progress_v1, position, 8);
LR_OFFSET(lr_audio_progress_v1, frequency, 16);
LR_OFFSET(lr_audio_progress_v1, qpc_100ns, 24);
LR_OFFSET(lr_audio_progress_v1, padding_frames, 32);
LR_OFFSET(lr_audio_progress_v1, capacity_frames, 36);
LR_OFFSET(lr_audio_progress_v1, flags, 40);
LR_OFFSET(lr_audio_progress_v1, clock_hr, 44);
static_assert(sizeof(lr_audio_watch_sample_v1) == 48 && alignof(lr_audio_watch_sample_v1) == 8);
LR_OFFSET(lr_audio_watch_sample_v1, sequence, 0);
LR_OFFSET(lr_audio_watch_sample_v1, dirty_mask, 8);
LR_OFFSET(lr_audio_watch_sample_v1, flags, 12);
LR_OFFSET(lr_audio_watch_sample_v1, counts, 16);
static_assert(sizeof(lr_audio_error_v1) == 16 && alignof(lr_audio_error_v1) == 4);
LR_OFFSET(lr_audio_error_v1, stage, 0);
LR_OFFSET(lr_audio_error_v1, hr, 4);
LR_OFFSET(lr_audio_error_v1, detail, 8);
LR_OFFSET(lr_audio_error_v1, reserved, 12);
static_assert(sizeof(lr_audio_heartbeat_v1) == 16 && alignof(lr_audio_heartbeat_v1) == 8);
LR_OFFSET(lr_audio_heartbeat_v1, call_seq, 0);
LR_OFFSET(lr_audio_heartbeat_v1, stage, 8);
LR_OFFSET(lr_audio_heartbeat_v1, flags, 12);

// The older MinGW SDK lacks WTSINFOEXW. Check the prefix used by the Go
// session gate against a declaring SDK when building with Zig.
#if __MINGW64_VERSION_MAJOR >= 13
#include <wtsapi32.h>
LR_OFFSET(WTSINFOEXW, Level, 0);
LR_OFFSET(WTSINFOEXW, Data.WTSInfoExLevel1.SessionId, 8);
LR_OFFSET(WTSINFOEXW, Data.WTSInfoExLevel1.SessionState, 12);
LR_OFFSET(WTSINFOEXW, Data.WTSInfoExLevel1.SessionFlags, 16);
#endif
#undef LR_OFFSET

enum Stage : uint32_t {
    idle, com_initialize, create_enumerator, register_notifications, resolve_default, select_device,
    get_id, get_state, get_dataflow, activate, get_mix_format, parse_format, is_format_supported,
    initialize, get_buffer_size, get_render_service, get_clock_service, get_frequency, prime, start,
    get_padding, get_position, get_buffer, release_buffer, stop, reset, release, unregister_notifications,
    com_uninitialize, allocate
};

const char *lr_audio_stage_name_v1(uint32_t stage) {
    static const char *const names[] = {
        "unknown", "com_initialize", "create_enumerator", "register", "resolve_default", "select_device",
        "get_id", "get_state", "get_dataflow", "activate", "get_mix_format", "parse_format", "is_format_supported",
        "initialize", "get_buffer_size", "get_render_service", "get_clock_service", "get_frequency", "prime", "start",
        "get_padding", "get_position", "get_buffer", "release_buffer", "stop", "reset", "release", "unregister",
        "com_uninitialize", "allocate"
    };
    static_assert(sizeof(names) / sizeof(names[0]) == allocate + 1);
    return names[stage <= allocate ? stage : 0];
}

// This ring belongs exclusively to the COM owner. Counting at prepare time
// misses retries that cross a window boundary inside a slow driver.
struct ActivationBudget {
    static constexpr unsigned limit = 180;
    uint64_t times[limit]{};
    unsigned next = 0, count = 0;

    bool reserve(uint64_t now, uint64_t minute) {
        if (count == limit && (now < times[next] || now - times[next] < minute))
            return false;
        times[next] = now;
        next = (next + 1) % limit;
        if (count < limit)
            ++count;
        return true;
    }

    bool reserve_now() {
        LARGE_INTEGER frequency, now;
        return QueryPerformanceFrequency(&frequency) && frequency.QuadPart > 0 &&
               QueryPerformanceCounter(&now) && reserve(now.QuadPart, uint64_t(frequency.QuadPart) * 60);
    }
};

struct lr_audio_control_v1 {
    std::atomic<uint64_t> revision{0}, call_seq{0};
    std::atomic<uint32_t> closing{0}, stage{idle};
    ActivationBudget activations;
};

int lr_audio_control_create_v1(lr_audio_control_v1 **out) {
    *out = new (std::nothrow) lr_audio_control_v1;
    return *out ? LR_AUDIO_OK : LR_AUDIO_ERR;
}

void lr_audio_control_publish_v1(lr_audio_control_v1 *c, uint64_t revision, uint32_t closing) {
    if (closing)
        c->closing.store(1); // irrevocable even if a publisher races shutdown
    c->revision.store(revision);
}

int lr_audio_control_allows_v1(lr_audio_control_v1 *c, uint64_t expected) {
    return expected && c->revision.load() == expected && !c->closing.load();
}

void lr_audio_control_heartbeat_v1(lr_audio_control_v1 *c, lr_audio_heartbeat_v1 *out) {
    *out = {c->call_seq.load(), c->stage.load(), c->closing.load()};
}

void lr_audio_control_destroy_v1(lr_audio_control_v1 *c) { delete c; }

// Only the COM owner writes heartbeat state. Capture and standalone
// enumeration do not share a control block with render.
struct NativeCall {
    lr_audio_control_v1 *control;
    NativeCall(lr_audio_control_v1 *c, Stage stage) : control(c) {
        if (c) {
            c->call_seq.fetch_add(1);
            c->stage.store(stage);
        }
    }
    ~NativeCall() {
        if (control)
            control->stage.store(idle);
    }
};

static int status(HRESULT hr) {
    if (SUCCEEDED(hr))
        return LR_AUDIO_OK;
    if (hr == AUDCLNT_E_DEVICE_INVALIDATED || hr == AUDCLNT_E_DEVICE_IN_USE ||
        hr == AUDCLNT_E_SERVICE_NOT_RUNNING || hr == AUDCLNT_E_RESOURCES_INVALIDATED ||
        hr == HRESULT_FROM_WIN32(ERROR_NOT_FOUND))
        return LR_AUDIO_DEVICE_INVALIDATED;
    return LR_AUDIO_ERR;
}

static int failure(lr_audio_error_v1 *error, Stage stage, HRESULT hr, uint32_t detail = 0) {
    *error = {stage, static_cast<uint32_t>(hr), detail, 0};
    return status(hr);
}

// All derived objects release their interfaces before leaving this apartment.
struct AudioDevices {
    lr_audio_control_v1 *control = nullptr;
    IMMDeviceEnumerator *devices = nullptr;
    Stage stage = idle;
    bool uninit = false;

    template<class F>
    HRESULT call(Stage next, F invoke) {
        stage = next;
        NativeCall active(control, next);
        return invoke();
    }
    template<class T>
    void drop(T *&object) {
        if (object) {
            NativeCall active(control, release);
            object->Release();
            object = nullptr;
        }
    }
    HRESULT connect() {
        HRESULT hr = call(com_initialize, [] { return CoInitializeEx(nullptr, COINIT_MULTITHREADED); });
        uninit = SUCCEEDED(hr); // S_FALSE also requires a matching CoUninitialize.
        if (!uninit && (control || hr != RPC_E_CHANGED_MODE))
            return hr;
        return call(create_enumerator, [&] {
            return CoCreateInstance(CLSID_MMDeviceEnumerator, nullptr, CLSCTX_ALL, IID_IMMDeviceEnumerator,
                                    reinterpret_cast<void **>(&devices));
        });
    }
    ~AudioDevices() {
        drop(devices);
        if (uninit) {
            NativeCall active(control, com_uninitialize);
            CoUninitialize();
        }
    }
};

#ifdef LR_AUDIO_MEDIATEST
// Only the disposable lifetime-test child calls these fault injectors.
static std::atomic<unsigned> enumeration_stall{0};
extern "C" unsigned lr_audio_test_enumeration(unsigned arm) {
    if (arm)
        enumeration_stall.store(1);
    return enumeration_stall.load();
}
extern "C" void lr_audio_test_delay(lr_audio_control_v1 *control, uint32_t stage, uint32_t ms) {
    NativeCall active(control, Stage(stage));
    Sleep(ms);
}
#endif

struct lr_audio_outputs : AudioDevices {
    IMMDeviceCollection *items = nullptr;
    LPWSTR default_id = nullptr, id = nullptr;
    PROPVARIANT name{};

    HRESULT enumerate(UINT *count) {
        HRESULT hr = connect();
        if (FAILED(hr))
            return hr;
#ifdef LR_AUDIO_MEDIATEST
        if (enumeration_stall.load()) {
            enumeration_stall.store(2);
            Sleep(INFINITE);
        }
#endif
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

// MMDevice registration does not hold the callback alive. Keep a bounded set
// of process-lifetime slots, never a pointer to a client, watch or Go object.
// A late callback on a reused slot can only request another owner-side audit.
class NotificationSlot : public IMMNotificationClient {
    std::atomic<ULONG> refs{1}; // one permanent reference
    std::atomic<bool> reserved{false};
    std::atomic<uint32_t> in_flight{0};
  protected:
    std::atomic<bool> closing{true};

    template<class F>
    HRESULT callback(F bump) {
        in_flight.fetch_add(1);
        if (!closing.load())
            bump();
        in_flight.fetch_sub(1);
        return S_OK;
    }
  public:
    bool claim() { return !reserved.exchange(true); }
    void enable() { closing.store(false); }
    void disable() { closing.store(true); }
    void drain() {
        while (in_flight.load())
            Sleep(1);
    }
    void recycle() { reserved.store(false); }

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
    ULONG STDMETHODCALLTYPE Release() override { return --refs; }
};

class CaptureNotifications final : public NotificationSlot {
  public:
    std::atomic<bool> changed{false}, removed{false};
    HRESULT STDMETHODCALLTYPE OnDefaultDeviceChanged(EDataFlow flow, ERole role, LPCWSTR) override {
        return callback([&] {
            if (lr_audio_capture_default(flow, role))
                changed.store(true);
        });
    }
    HRESULT STDMETHODCALLTYPE OnDeviceAdded(LPCWSTR) override { return S_OK; }
    HRESULT STDMETHODCALLTYPE OnDeviceRemoved(LPCWSTR) override {
        return callback([&] { removed.store(true); });
    }
    HRESULT STDMETHODCALLTYPE OnDeviceStateChanged(LPCWSTR, DWORD state) override {
        return state == DEVICE_STATE_ACTIVE ? S_OK : OnDeviceRemoved(nullptr);
    }
    HRESULT STDMETHODCALLTYPE OnPropertyValueChanged(LPCWSTR, const PROPERTYKEY) override { return S_OK; }
};

class RenderNotifications final : public NotificationSlot {
    std::atomic<uint64_t> sequence{0};
    std::atomic<uint32_t> dirty_mask{0}, counts[8]{};
    HANDLE wake = nullptr;

    HRESULT signal(unsigned bit) {
        return callback([&] {
            uint32_t n = counts[bit].load();
            while (n != UINT32_MAX && !counts[bit].compare_exchange_weak(n, n + 1)) {}
            dirty_mask.fetch_or((1u << bit) | (n == UINT32_MAX ? 0x80u : 0u));
            sequence.fetch_add(1);
            SetEvent(wake);
        });
    }
  public:
    bool begin() {
        wake = CreateEventW(nullptr, TRUE, FALSE, nullptr);
        if (!wake)
            return false;
        sequence.store(0);
        dirty_mask.store(0);
        for (auto &n : counts)
            n.store(0);
        enable();
        return true;
    }
    void finish() {
        drain();
        CloseHandle(wake);
        wake = nullptr;
    }
    void poll(lr_audio_watch_sample_v1 *sample) {
        ResetEvent(wake);
        sample->dirty_mask = dirty_mask.exchange(0);
        sample->sequence = sequence.load();
        for (int i = 0; i < 8; ++i)
            sample->counts[i] = counts[i].exchange(0);
    }
    HRESULT STDMETHODCALLTYPE OnDefaultDeviceChanged(EDataFlow flow, ERole role, LPCWSTR) override {
        int bit = lr_audio_render_default_bit(flow, role);
        return bit < 0 ? S_OK : signal(bit);
    }
    HRESULT STDMETHODCALLTYPE OnDeviceAdded(LPCWSTR) override { return signal(3); }
    HRESULT STDMETHODCALLTYPE OnDeviceRemoved(LPCWSTR) override { return signal(4); }
    HRESULT STDMETHODCALLTYPE OnDeviceStateChanged(LPCWSTR, DWORD) override { return signal(5); }
    HRESULT STDMETHODCALLTYPE OnPropertyValueChanged(LPCWSTR, const PROPERTYKEY) override { return signal(6); }
};

static CaptureNotifications capture_slots[8];
static RenderNotifications render_slots[8];
static std::atomic<bool> poll_only{false};

struct lr_audio_watch : AudioDevices {
    RenderNotifications *notify = nullptr;
    LPWSTR resolved_id = nullptr;
    ~lr_audio_watch() { CoTaskMemFree(resolved_id); }
};

int lr_audio_watch_open_v1(lr_audio_control_v1 *control, lr_audio_watch **out, lr_audio_error_v1 *error) {
    *out = nullptr;
    *error = {};
    auto *watch = new (std::nothrow) lr_audio_watch;
    if (!watch)
        return failure(error, allocate, E_OUTOFMEMORY);
    watch->control = control;
    HRESULT hr = watch->connect();
    if (FAILED(hr)) {
        auto result = failure(error, watch->stage, hr, hr == RPC_E_CHANGED_MODE ? LR_APARTMENT_CONFLICT : 0);
        delete watch;
        return result;
    }
    *out = watch;
    if (!poll_only.load()) {
        for (auto &slot : render_slots) {
            if (!slot.claim())
                continue;
            if (!slot.begin()) {
                hr = HRESULT_FROM_WIN32(GetLastError());
                slot.recycle();
                break;
            }
            hr = watch->call(register_notifications, [&] {
                return watch->devices->RegisterEndpointNotificationCallback(&slot);
            });
            if (SUCCEEDED(hr)) {
                watch->notify = &slot;
                return LR_AUDIO_OK;
            }
            slot.disable();
            slot.finish();
            slot.recycle();
            break;
        }
    }
    // Enumeration remains available if registration is unavailable.
    failure(error, register_notifications, FAILED(hr) ? hr : E_FAIL, LR_NOTIFY_UNAVAILABLE);
    return LR_AUDIO_OK;
}

int lr_audio_watch_poll_v1(lr_audio_watch *watch, lr_audio_watch_sample_v1 *sample, lr_audio_error_v1 *error) {
    *error = {};
    *sample = {};
    if (watch->notify)
        watch->notify->poll(sample);
    else
        sample->flags = 1; // polling only
    return LR_AUDIO_OK;
}

int lr_audio_watch_close_v1(lr_audio_watch *watch, lr_audio_error_v1 *error) {
    *error = {};
    HRESULT hr = S_OK;
    if (auto *slot = watch->notify) {
        slot->disable();
        hr = watch->call(unregister_notifications, [&] {
            return watch->devices->UnregisterEndpointNotificationCallback(slot);
        });
        slot->finish();
        if (SUCCEEDED(hr))
            slot->recycle();
        else
            poll_only.store(true); // includes E_NOTFOUND: never reuse this slot
    }
    delete watch;
    return FAILED(hr) ? failure(error, unregister_notifications, hr, LR_UNREGISTER_FAILED) : LR_AUDIO_OK;
}

// Both resolution and preparation validate the endpoint. The latter must
// reopen by its exact ID, even if the default has changed in the meantime.
static HRESULT select_render(AudioDevices &owner, LPCWSTR id, ERole role, IMMDevice **out,
                             DWORD &state, uint32_t &detail) {
    HRESULT hr = id ? owner.call(select_device, [&] { return owner.devices->GetDevice(id, out); })
                    : owner.call(resolve_default, [&] {
                          return owner.devices->GetDefaultAudioEndpoint(eRender, role, out);
                      });
    if (FAILED(hr))
        return hr;
    hr = owner.call(get_state, [&] { return (*out)->GetState(&state); });
    if (FAILED(hr))
        return hr;
    if (state != DEVICE_STATE_ACTIVE) {
        detail = LR_TARGET_INACTIVE;
        return E_NOTFOUND;
    }
    IMMEndpoint *endpoint = nullptr;
    hr = owner.call(get_dataflow, [&] {
        return (*out)->QueryInterface(IID_IMMEndpoint, reinterpret_cast<void **>(&endpoint));
    });
    if (FAILED(hr))
        return hr;
    EDataFlow flow;
    hr = owner.call(get_dataflow, [&] { return endpoint->GetDataFlow(&flow); });
    owner.drop(endpoint);
    if (SUCCEEDED(hr) && flow != eRender) {
        detail = LR_WRONG_DATAFLOW;
        return E_NOTFOUND;
    }
    return hr;
}

int lr_audio_watch_resolve_v1(lr_audio_watch *watch, uint32_t role, const uint16_t *requested,
                              const uint16_t **resolved, uint32_t *state, lr_audio_error_v1 *error) {
    *error = {};
    *resolved = nullptr;
    *state = 0;
    CoTaskMemFree(watch->resolved_id);
    watch->resolved_id = nullptr;
    if (role > eCommunications || (requested && !*requested))
        return failure(error, select_device, E_INVALIDARG);
    IMMDevice *device = nullptr;
    DWORD current = 0;
    uint32_t detail = 0;
    HRESULT hr = select_render(*watch, reinterpret_cast<LPCWSTR>(requested), ERole(role), &device, current, detail);
    if (SUCCEEDED(hr))
        hr = watch->call(get_id, [&] { return device->GetId(&watch->resolved_id); });
    watch->drop(device);
    if (FAILED(hr))
        return failure(error, watch->stage, hr, detail);
    *state = current;
    *resolved = reinterpret_cast<const uint16_t *>(watch->resolved_id);
    return LR_AUDIO_OK;
}

struct Endpoint : AudioDevices {
    IMMDevice *device = nullptr;
    IAudioClient *client = nullptr;
    WAVEFORMATEX *mix = nullptr;
    UINT32 capacity = 0;
    unsigned bytes = 0, valid_bits = 0;
    bool floating = false, started = false;

    ~Endpoint() {
        drop(client);
        drop(device);
        CoTaskMemFree(mix);
    }

    bool supported_format(bool loopback) {
        if (!loopback) {
            if (mix->nSamplesPerSec > 384000 || mix->nChannels > 32)
                return false;
            if (mix->nChannels > 2 && mix->wFormatTag != WAVE_FORMAT_EXTENSIBLE)
                return false;
        }
        WORD tag = mix->wFormatTag;
        valid_bits = mix->wBitsPerSample;
        if (tag == WAVE_FORMAT_EXTENSIBLE) {
            if (mix->cbSize < sizeof(WAVEFORMATEXTENSIBLE) - sizeof(WAVEFORMATEX))
                return false;
            auto *ext = reinterpret_cast<WAVEFORMATEXTENSIBLE *>(mix);
            // Extensible channels follow ascending speaker-bit order.
            if (!loopback && mix->nChannels > 2) {
                unsigned speakers = 0;
                for (DWORD mask = ext->dwChannelMask; mask; mask &= mask - 1)
                    ++speakers;
                if ((ext->dwChannelMask & 3u) != 3u || speakers != mix->nChannels)
                    return false;
            }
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

    HRESULT activate_client() {
        // A failed Initialize can leave the client unusable. Re-activate the
        // same IMMDevice so a retry cannot switch to another default.
        drop(client);
        return call(activate, [&] {
            if (control && !control->activations.reserve_now())
                return HRESULT_FROM_WIN32(ERROR_RETRY);
            return device->Activate(IID_IAudioClient, CLSCTX_ALL, nullptr, reinterpret_cast<void **>(&client));
        });
    }

    HRESULT initialize_shared(DWORD flags, REFERENCE_TIME duration) {
        stage = parse_format;
        if (!supported_format((flags & AUDCLNT_STREAMFLAGS_LOOPBACK) != 0))
            return AUDCLNT_E_UNSUPPORTED_FORMAT;
        return call(initialize, [&] {
            return client->Initialize(AUDCLNT_SHAREMODE_SHARED, flags, duration, 0, mix, nullptr);
        });
    }

    static bool format_error(HRESULT hr) {
        return hr == AUDCLNT_E_UNSUPPORTED_FORMAT || hr == AUDCLNT_E_BUFFER_SIZE_NOT_ALIGNED ||
               hr == E_INVALIDARG;
    }

    void record(lr_audio_trace *trace, HRESULT hr) const {
        if (trace && trace->count < 4)
            trace->failures[trace->count++] = {lr_audio_stage_name_v1(stage), static_cast<uint32_t>(hr)};
    }

    HRESULT retry_render(lr_audio_trace *trace) {
        HRESULT hr = activate_client();
        if (FAILED(hr))
            return hr;
        WAVEFORMATEX *closest = nullptr;
        hr = call(is_format_supported, [&] {
            return client->IsFormatSupported(AUDCLNT_SHAREMODE_SHARED, mix, &closest);
        });
        if (hr == S_FALSE && closest) {
            CoTaskMemFree(mix);
            mix = closest;
            closest = nullptr;
        }
        CoTaskMemFree(closest);
        if (SUCCEEDED(hr))
            hr = initialize_shared(0, 0);
        if (!format_error(hr))
            return hr;
        record(trace, hr);
        hr = activate_client();
        if (FAILED(hr))
            return hr;
        *mix = {WAVE_FORMAT_IEEE_FLOAT, 2, 48000, 48000 * 8, 8, 32, 0};
        return initialize_shared(AUDCLNT_STREAMFLAGS_AUTOCONVERTPCM | AUDCLNT_STREAMFLAGS_SRC_DEFAULT_QUALITY, 0);
    }

    HRESULT configure(bool loopback, lr_audio_trace *trace) {
        HRESULT hr = activate_client();
        if (FAILED(hr))
            return hr;
        hr = call(get_mix_format, [&] { return client->GetMixFormat(&mix); });
        if (FAILED(hr))
            return hr;
        hr = initialize_shared(loopback ? AUDCLNT_STREAMFLAGS_LOOPBACK : 0, loopback ? 400000 : 800000);
        if (!loopback && format_error(hr)) {
            record(trace, hr);
            hr = retry_render(trace);
        }
        if (FAILED(hr))
            return hr;
        hr = call(get_buffer_size, [&] { return client->GetBufferSize(&capacity); });
        if (SUCCEEDED(hr) && !loopback && (!capacity || capacity > 2 * mix->nSamplesPerSec))
            return AUDCLNT_E_UNSUPPORTED_FORMAT;
        return hr;
    }
    lr_audio_format format() const { return {mix->nSamplesPerSec, mix->nChannels, capacity}; }
};

struct lr_audio_capture : Endpoint {
    IAudioCaptureClient *service = nullptr;
    CaptureNotifications *notify = nullptr;

    HRESULT open() {
        HRESULT hr = connect();
        if (FAILED(hr))
            return hr;
        for (auto &slot : capture_slots) {
            if (!slot.claim())
                continue;
            slot.changed.store(false);
            slot.removed.store(false);
            slot.enable();
            hr = devices->RegisterEndpointNotificationCallback(&slot);
            if (FAILED(hr)) {
                slot.disable();
                slot.drain();
                slot.recycle();
                return hr;
            }
            notify = &slot;
            break;
        }
        if (!notify)
            return E_OUTOFMEMORY;
        hr = devices->GetDefaultAudioEndpoint(eRender, eConsole, &device);
        if (SUCCEEDED(hr))
            hr = configure(true, nullptr);
        if (SUCCEEDED(hr))
            hr = client->GetService(IID_IAudioCaptureClient, reinterpret_cast<void **>(&service));
        if (SUCCEEDED(hr)) {
            hr = client->Start();
            started = SUCCEEDED(hr);
        }
        return hr;
    }

    bool changed() {
        if (notify->changed.load())
            return true;
        if (!notify->removed.exchange(false))
            return false;
        DWORD state = 0;
        return FAILED(device->GetState(&state)) || state != DEVICE_STATE_ACTIVE;
    }

    ~lr_audio_capture() {
        if (started)
            client->Stop();
        drop(service);
        if (notify) {
            notify->disable();
            HRESULT hr = devices->UnregisterEndpointNotificationCallback(notify);
            notify->drain();
            if (SUCCEEDED(hr))
                notify->recycle();
        }
    }
};

int lr_audio_capture_open(lr_audio_capture **out) {
    *out = nullptr;
    auto *h = new (std::nothrow) lr_audio_capture;
    if (!h)
        return LR_AUDIO_ERR;
    HRESULT hr = h->open();
    if (FAILED(hr)) {
        delete h;
        return status(hr);
    }
    *out = h;
    return LR_AUDIO_OK;
}
lr_audio_format lr_audio_capture_format(lr_audio_capture *h) { return h->format(); }
int lr_audio_capture_device_changed(lr_audio_capture *h) { return h->changed(); }
void lr_audio_capture_close(lr_audio_capture *h) { delete h; }

struct lr_audio_render : Endpoint {
    LPWSTR id = nullptr;
    IAudioRenderClient *service = nullptr;
    IAudioClock *clock = nullptr;
    HRESULT clock_hr = E_NOINTERFACE;
    UINT64 frequency = 0, submitted = 0;
#ifdef LR_AUDIO_MEDIATEST
    struct SimulatedIO *simulated = nullptr;
#endif

    HRESULT prepare(LPCWSTR requested, lr_audio_trace *trace, uint32_t &detail) {
        HRESULT hr = connect();
        if (FAILED(hr))
            return hr;
        DWORD state = 0;
        hr = select_render(*this, requested, eConsole, &device, state, detail);
        if (FAILED(hr))
            return hr;
        hr = call(get_id, [&] { return device->GetId(&id); });
        if (FAILED(hr))
            return hr;
        if (std::wcscmp(requested, id) != 0)
            return E_NOTFOUND;
        hr = configure(false, trace);
        if (FAILED(hr))
            return hr;
        hr = call(get_render_service, [&] {
            return client->GetService(IID_IAudioRenderClient, reinterpret_cast<void **>(&service));
        });
        if (FAILED(hr))
            return hr;
        clock_hr = call(get_clock_service, [&] {
            return client->GetService(IID_IAudioClock, reinterpret_cast<void **>(&clock));
        });
        if (SUCCEEDED(clock_hr))
            clock_hr = call(get_frequency, [&] { return clock->GetFrequency(&frequency); });
        // Clock is optional, but a lost device is never an optional failure.
        return status(clock_hr) == LR_AUDIO_DEVICE_INVALIDATED ? clock_hr : S_OK;
    }

    ~lr_audio_render() {
        drop(clock);
        drop(service);
        drop(client);
        drop(device);
        CoTaskMemFree(id);
    }
};

int lr_audio_render_prepare_v1(lr_audio_control_v1 *c, lr_audio_render **out,
                               const uint16_t *requested, lr_audio_trace *trace, lr_audio_error_v1 *error) {
    *out = nullptr;
    *error = {};
    if (trace)
        *trace = {};
    if (!c || !requested || !*requested)
        return failure(error, select_device, E_INVALIDARG);
    auto *h = new (std::nothrow) lr_audio_render;
    if (!h)
        return failure(error, allocate, E_OUTOFMEMORY);
    h->control = c;
    uint32_t detail = 0;
    HRESULT hr = h->prepare(reinterpret_cast<LPCWSTR>(requested), trace, detail);
    if (FAILED(hr)) {
        h->record(trace, hr);
        int result = failure(error, h->stage, hr, detail);
        delete h;
        return result;
    }
    *out = h;
    return LR_AUDIO_OK;
}

const uint16_t *lr_audio_render_id(lr_audio_render *h) { return reinterpret_cast<const uint16_t *>(h->id); }
lr_audio_format lr_audio_render_format(lr_audio_render *h) { return h->format(); }

int lr_audio_render_close_v1(lr_audio_render *h, uint32_t discard, lr_audio_error_v1 *error) {
    *error = {};
    HRESULT hr = S_OK;
    if (h->started)
        hr = h->call(stop, [&] { return h->client->Stop(); });
    if (SUCCEEDED(hr) && discard && h->submitted)
        hr = h->call(reset, [&] { return h->client->Reset(); });
    int result = FAILED(hr) ? failure(error, h->stage, hr) : LR_AUDIO_OK;
    delete h;
    return result;
}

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

int lr_audio_render_probe_v1(lr_audio_render *h, uint32_t query_clock, lr_audio_progress_v1 *p,
                             lr_audio_error_v1 *error) {
    *error = {};
    *p = {};
    uint32_t padding = 0;
    HRESULT hr = h->call(get_padding, [&] { return h->client->GetCurrentPadding(&padding); });
    if (FAILED(hr))
        return failure(error, get_padding, hr);
    p->capacity_frames = h->capacity;
    p->submitted_frames = h->submitted;
    p->padding_frames = padding;
    p->flags = padding <= h->capacity && padding <= h->submitted ? LR_PADDING_VALID : LR_PADDING_INVALID;
    if (h->started)
        p->flags |= LR_STARTED;
    if (h->clock)
        p->flags |= LR_CLOCK_PRESENT;
    if (!query_clock)
        return LR_AUDIO_OK;
    p->frequency = h->frequency;
    hr = h->clock_hr;
    if (h->clock && hr == S_OK && h->frequency) {
        hr = h->call(get_position, [&] { return h->clock->GetPosition(&p->position, &p->qpc_100ns); });
        if (status(hr) == LR_AUDIO_DEVICE_INVALIDATED) {
            *p = {};
            return failure(error, get_position, hr);
        }
        if (hr == S_OK)
            p->flags |= LR_CLOCK_VALID;
    }
    p->clock_hr = static_cast<uint32_t>(hr);
    if (hr == S_FALSE)
        p->flags |= LR_CLOCK_FALSE;
    if (!(p->flags & LR_CLOCK_VALID))
        p->flags |= LR_CLOCK_DEGRADED;
    return LR_AUDIO_OK;
}

static void convert_pcm(const lr_audio_render &h, BYTE *data, const float *src, uint32_t frames) {
    size_t count = size_t(frames) * h.mix->nChannels;
    if (h.floating) {
        for (size_t i = 0; i < count; ++i) {
            float value = std::isnan(src[i]) ? 0 : std::clamp(src[i], -1.0f, 1.0f);
            std::memcpy(data + i * sizeof(float), &value, sizeof(value));
        }
    } else {
        for (size_t i = 0; i < count; ++i)
            write_pcm(data + i * h.bytes, h.bytes, h.valid_bits, src[i]);
    }
}

struct RenderIO {
    lr_audio_render &h;
    bool authorized(uint64_t expected) { return lr_audio_control_allows_v1(h.control, expected); }
    HRESULT padding(UINT32 *n) { return h.client->GetCurrentPadding(n); }
    HRESULT acquire(UINT32 n, BYTE **data) { return h.service->GetBuffer(n, data); }
    HRESULT commit(UINT32 n, DWORD flags) { return h.service->ReleaseBuffer(n, flags); }
};

#ifdef LR_AUDIO_MEDIATEST
// Substitute the three driver calls only. Authorization, conversion,
// heartbeat, GetBuffer/ReleaseBuffer pairing and accounting stay unchanged.
struct SimulatedIO {
    lr_audio_control_v1 *control;
    unsigned point;
    uint32_t *out;
    unsigned checks = 0;
    BYTE data[8]{};
    void revoke(unsigned n) {
        if (point == n)
            lr_audio_control_publish_v1(control, 2, 0);
    }
    bool authorized(uint64_t expected) {
        revoke(++checks == 1 ? 1 : checks == 2 ? 4 : 5);
        return lr_audio_control_allows_v1(control, expected);
    }
    HRESULT padding(UINT32 *n) {
        revoke(2);
        *n = 0;
        return S_OK;
    }
    HRESULT acquire(UINT32, BYTE **buffer) {
        revoke(3);
        if (point == 7)
            return AUDCLNT_E_BUFFER_TOO_LARGE;
        ++out[0];
        *buffer = data;
        return S_OK;
    }
    HRESULT commit(UINT32, DWORD flags) {
        ++out[1];
        out[2] = flags;
        std::memcpy(&out[3], data, sizeof(uint32_t));
        revoke(6); // already inside the uncancellable call
        return point == 8 ? E_FAIL : S_OK;
    }
};
#endif

template<class IO>
static int submit(lr_audio_render &h, IO &io, const float *src, uint32_t frames, bool silent,
                  uint64_t expected, uint32_t *flags, lr_audio_error_v1 *error) {
    *flags = 0;
    *error = {};
    if (!frames || frames > h.capacity || (!silent && !src))
        return failure(error, get_buffer, E_INVALIDARG);
    bool revoked = !silent && !io.authorized(expected);
    UINT32 padding = 0;
    HRESULT hr = h.call(get_padding, [&] { return io.padding(&padding); });
    if (FAILED(hr))
        return failure(error, get_padding, hr);
    if (padding > h.capacity || padding > h.submitted || frames > h.capacity - padding) {
        error->stage = get_padding;
        error->detail = padding > h.capacity || padding > h.submitted ? LR_INVALID_PADDING : LR_NO_ROOM;
        return LR_AUDIO_AGAIN;
    }
    BYTE *data = nullptr;
    hr = h.call(get_buffer, [&] { return io.acquire(frames, &data); });
    if (hr == AUDCLNT_E_BUFFER_TOO_LARGE || hr == AUDCLNT_E_BUFFER_ERROR) {
        failure(error, get_buffer, hr, hr == AUDCLNT_E_BUFFER_TOO_LARGE ? LR_BUFFER_TOO_LARGE : LR_BUFFER_ERROR);
        return LR_AUDIO_AGAIN;
    }
    if (FAILED(hr))
        return failure(error, get_buffer, hr, LR_WRITE_REJECTED);

    // No early returns between successful GetBuffer and the matching
    // ReleaseBuffer. Revocation can arrive inside the driver or the converter.
    revoked = revoked || (!silent && !io.authorized(expected));
    if (!silent && !revoked)
        convert_pcm(h, data, src, frames);
    hr = h.call(release_buffer, [&] {
        revoked = revoked || (!silent && !io.authorized(expected));
        return io.commit(frames, silent || revoked ? AUDCLNT_BUFFERFLAGS_SILENT : 0);
    });
    if (FAILED(hr))
        return failure(error, release_buffer, hr, LR_WRITE_REJECTED);
    h.submitted += frames;
    *flags = LR_RELEASED | (silent || revoked ? LR_SILENT : LR_REAL_PCM) | (revoked ? LR_REVOKED : 0);
    return LR_AUDIO_OK;
}

int lr_audio_render_write_v1(lr_audio_render *h, const float *src, uint32_t frames, uint32_t silent,
                             uint64_t expected, uint32_t *flags, lr_audio_error_v1 *error) {
    if (!h->started) {
        *flags = 0;
        return failure(error, get_buffer, E_UNEXPECTED);
    }
#ifdef LR_AUDIO_MEDIATEST
    if (h->simulated)
        return submit(*h, *h->simulated, src, frames, silent != 0, expected, flags, error);
#endif
    RenderIO io{*h};
    return submit(*h, io, src, frames, silent != 0, expected, flags, error);
}

int lr_audio_render_prime_v1(lr_audio_render *h, uint32_t frames, lr_audio_error_v1 *error) {
    const uint32_t wanted = std::max<uint32_t>(1, h->mix->nSamplesPerSec / 100);
    if (h->started || h->submitted || frames != std::min(h->capacity, wanted))
        return failure(error, prime, E_INVALIDARG);
    RenderIO io{*h};
    uint32_t flags = 0;
    return submit(*h, io, nullptr, frames, true, 0, &flags, error);
}

int lr_audio_render_start_v1(lr_audio_render *h, lr_audio_error_v1 *error) {
    *error = {};
    if (h->started || !h->submitted || h->control->closing.load())
        return failure(error, start, E_UNEXPECTED);
    HRESULT hr = h->call(start, [&] { return h->client->Start(); });
    if (FAILED(hr))
        return failure(error, start, hr);
    h->started = true;
    return LR_AUDIO_OK;
}

#ifdef LR_AUDIO_MEDIATEST
extern "C" void lr_audio_test_activations(const uint64_t *times, uint8_t *accepted, size_t count) {
    ActivationBudget budget;
    for (size_t i = 0; i < count; ++i)
        accepted[i] = budget.reserve(times[i], 60000);
}

extern "C" int lr_audio_test_write(unsigned point, uint32_t *out) {
    lr_audio_control_v1 control;
    lr_audio_control_publish_v1(&control, 1, 0);
    SimulatedIO io{&control, point, out};
    lr_audio_render h;
    h.control = &control;
    h.simulated = &io;
    WAVEFORMATEX mix{WAVE_FORMAT_IEEE_FLOAT, 2, 48000, 48000 * 8, 8, 32, 0};
    h.mix = &mix;
    h.floating = h.started = true;
    h.capacity = 480;
    float frame[] = {0.5f, -0.5f};
    lr_audio_error_v1 error{};
    int result = lr_audio_render_write_v1(&h, frame, 1, point == 9, 1, &out[4], &error);
    out[5] = uint32_t(h.submitted);
    out[6] = error.stage;
    out[7] = lr_audio_control_allows_v1(&control, 1);
    h.mix = nullptr;
    return result;
}

extern "C" int lr_audio_test_format(uint32_t rate, uint16_t channels, uint32_t mask, uint16_t bits) {
    Endpoint endpoint;
    WAVEFORMATEXTENSIBLE fmt{};
    fmt.Format = {WAVE_FORMAT_EXTENSIBLE, channels, rate, rate * channels * 4, WORD(channels * 4), 32,
                  sizeof(WAVEFORMATEXTENSIBLE) - sizeof(WAVEFORMATEX)};
    fmt.Samples.wValidBitsPerSample = bits;
    fmt.dwChannelMask = mask;
    fmt.SubFormat = {STATIC_KSDATAFORMAT_SUBTYPE_IEEE_FLOAT};
    endpoint.mix = &fmt.Format;
    bool ok = endpoint.supported_format(false);
    endpoint.mix = nullptr;
    return ok;
}

struct NotificationStorm {
    RenderNotifications &slot;
    std::atomic<bool> started{false}, done{false};
    static DWORD WINAPI dispatch(void *arg) {
        auto *storm = static_cast<NotificationStorm *>(arg);
        storm->slot.OnDeviceAdded(nullptr);
        storm->started.store(true);
        while (!storm->done.load())
            storm->slot.OnDeviceStateChanged(nullptr, DEVICE_STATE_ACTIVE);
        return 0;
    }
};

extern "C" int lr_audio_test_notifications(lr_audio_watch_sample_v1 *out) {
    CaptureNotifications capture;
    RenderNotifications render;
    if (!render.begin())
        return 1;
    capture.enable();
    capture.OnDefaultDeviceChanged(eRender, eConsole, nullptr);
    render.OnDefaultDeviceChanged(eCapture, eConsole, nullptr);
    lr_audio_watch_sample_v1 empty{};
    render.poll(&empty);
    bool isolated = capture.changed.exchange(false) && !empty.sequence && !empty.dirty_mask;
    for (int i = 0; i < 3; ++i)
        render.OnDefaultDeviceChanged(eRender, ERole(i), nullptr);
    render.OnDeviceAdded(nullptr);
    render.OnDeviceRemoved(nullptr);
    render.OnDeviceStateChanged(nullptr, DEVICE_STATE_ACTIVE);
    render.OnPropertyValueChanged(nullptr, PROPERTYKEY{});
    render.poll(out);
    render.poll(&empty);
    isolated = isolated && !empty.dirty_mask && !capture.changed.load() && !capture.removed.load();
    render.disable();
    render.OnDeviceAdded(nullptr);
    render.poll(&empty);
    render.finish();
    // Simulate an already-dispatched callback reaching its slot late.
    render.OnDeviceRemoved(nullptr);
    if (!isolated || empty.sequence != out->sequence || empty.dirty_mask)
        return 2;
    if (!render.begin())
        return 3;
    NotificationStorm storm{render};
    HANDLE thread = CreateThread(nullptr, 0, NotificationStorm::dispatch, &storm, 0, nullptr);
    if (thread) {
        while (!storm.started.load())
            Sleep(1);
    }
    render.disable();
    render.finish(); // must drain in-flight events while dispatch is still active
    if (!thread)
        return 4;
    storm.done.store(true);
    WaitForSingleObject(thread, INFINITE);
    CloseHandle(thread);
    return 0;
}
#endif
