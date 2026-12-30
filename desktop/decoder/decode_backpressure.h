#pragma once
#include <chrono>
#include <cstdint>
#include <optional>

namespace landremote::decoder {

enum class PresentOutcome : uint8_t {
    Queued, NeedInput, UploadBusy, OutputBusy, ProofPending, Superseded, Unsupported, DeviceLost, Fatal
};

struct DecodeBackpressure {
    using Clock = std::chrono::steady_clock;
    using Time = Clock::time_point;
    using Duration = Clock::duration;

    struct Age {
        Duration soft, hard;
    };
    static Age thresholds(int fps);
    struct Batch {
        Time started;
        unsigned calls = 0;
        bool canPump(Time now) const;
    };

    // The first block starts a single, non-renewable deadline. Switching
    // wait reasons, replacing the picture or receiving an AU cannot extend it.
    void observe(PresentOutcome, Time now);
    bool expired(Time now) const;
    bool blocked() const { return stalled_.has_value(); }
    std::chrono::milliseconds retryAfter() const { return retry_; }
    void poll(bool progress);

private:
    std::optional<Time> stalled_;
    std::chrono::milliseconds retry_{1};
};
} // namespace landremote::decoder
