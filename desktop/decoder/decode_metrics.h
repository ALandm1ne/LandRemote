#pragma once
#include <array>
#include <chrono>
#include <cstdint>
#include <mutex>

namespace landremote::decoder {
enum class DecodeTiming : uint8_t {
    QueueAge, InputCall, OutputCall, Residence, WorkerService, Convert, UploadCpu, ProducerFenceAge, Count
};

// The decoder can prove handoff only. Presentation is measured downstream
// at swap, never inferred from an upload, redraw or queue insertion.
enum class FrameOutcome : uint8_t {
    HandedToFeed, CoalescedBeforeUpload, SupersededAfterUpload, DroppedForReferenceRecovery,
    InvalidOutput, CanceledByGeneration, CanceledByShutdown, Count
};

struct DecodeWindow {
    struct Distribution {
        uint64_t count = 0, p50 = 0, p95 = 0, p99 = 0, maximum = 0;
    };
    std::array<Distribution, size_t(DecodeTiming::Count)> timings{};
    std::array<uint64_t, size_t(FrameOutcome::Count)> outcomes{};
    uint64_t initialInFlight = 0, accepted = 0, decoded = 0, inFlight = 0;
    uint64_t logicalUploadBytes = 0, cpuConvertBytes = 0, cpuRowCopyBytes = 0;
    uint64_t budgetLimitedFitFrames = 0;
    uint64_t severeBacklog = 0, stalls = 0, maxConsecutiveDrops = 0, maxFeedGapUs = 0;
    uint64_t durationUs = 0;
    bool conserved() const;
};

class DecodeMetrics final {
public:
    using Time = std::chrono::steady_clock::time_point;
    explicit DecodeMetrics(Time start = std::chrono::steady_clock::now()) : start_(start) {}
    void sample(DecodeTiming stage, uint64_t us);
    void accept(Time now, bool severe);
    void finish(FrameOutcome outcome, Time now, bool budgetLimitedFit = false);
    void cancelRemaining(FrameOutcome);
    void upload(uint64_t bytes, uint64_t copied, uint64_t uploadUs, bool cpu, uint64_t convertUs);
    void batch(uint64_t activeUs, unsigned outputs);
    void resourceStall();
    DecodeWindow snapshot(Time now, bool rotate);

private:
    // Enough for a one-second window at 240 fps with retries. Timing quantiles
    // use the most recent samples, counts and maxima cover the whole window.
    struct Samples {
        std::array<uint32_t, 512> values{};
        uint64_t count = 0, maximum = 0;
        void add(uint64_t us);
        DecodeWindow::Distribution distribution() const;
    };
    std::array<Samples, size_t(DecodeTiming::Count)> samples_{};
    DecodeWindow totals_{};
    uint64_t unassignedUs_ = 0, drops_ = 0;
    Time start_, firstPending_{};
    std::mutex mutex_;
};
} // namespace landremote::decoder
