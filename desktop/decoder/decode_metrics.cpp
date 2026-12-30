#include "decode_metrics.h"
#include <algorithm>
#include <numeric>

namespace landremote::decoder {
namespace {
uint64_t elapsed(DecodeMetrics::Time from, DecodeMetrics::Time to)
{
    return to <= from ? 0 : std::chrono::duration_cast<std::chrono::microseconds>(to - from).count();
}
}

bool DecodeWindow::conserved() const
{
    return initialInFlight + accepted == std::accumulate(outcomes.begin(), outcomes.end(), inFlight);
}

void DecodeMetrics::Samples::add(uint64_t us)
{
    values[count++ % values.size()] = uint32_t(std::min<uint64_t>(us, UINT32_MAX));
    maximum = std::max(maximum, us);
}

DecodeWindow::Distribution DecodeMetrics::Samples::distribution() const
{
    if (!count) return {};
    auto sorted = values;
    const auto n = std::min<uint64_t>(count, sorted.size());
    std::sort(sorted.begin(), sorted.begin() + n);
    auto percentile = [&](unsigned p) { return sorted[(n * p + 99) / 100 - 1]; };
    return {count, percentile(50), percentile(95), percentile(99), maximum};
}

void DecodeMetrics::sample(DecodeTiming stage, uint64_t us)
{
    std::lock_guard lock(mutex_);
    samples_[size_t(stage)].add(us);
}

void DecodeMetrics::accept(Time now, bool severe)
{
    std::lock_guard lock(mutex_);
    if (!totals_.inFlight++) firstPending_ = now;
    ++totals_.accepted;
    totals_.severeBacklog += severe;
}

void DecodeMetrics::finish(FrameOutcome outcome, Time now, bool budgetLimitedFit)
{
    std::lock_guard lock(mutex_);
    if (!totals_.inFlight) return;
    --totals_.inFlight;
    ++totals_.outcomes[size_t(outcome)];
    if (outcome == FrameOutcome::HandedToFeed) {
        totals_.budgetLimitedFitFrames += budgetLimitedFit;
        totals_.maxFeedGapUs = std::max(totals_.maxFeedGapUs, elapsed(firstPending_, now));
        firstPending_ = now;
        drops_ = 0;
    } else {
        totals_.maxConsecutiveDrops = std::max(totals_.maxConsecutiveDrops, ++drops_);
    }
}

void DecodeMetrics::cancelRemaining(FrameOutcome outcome)
{
    std::lock_guard lock(mutex_);
    totals_.outcomes[size_t(outcome)] += totals_.inFlight;
    totals_.maxConsecutiveDrops = std::max(totals_.maxConsecutiveDrops, drops_ + totals_.inFlight);
    totals_.inFlight = drops_ = unassignedUs_ = 0;
}

void DecodeMetrics::resourceStall()
{
    std::lock_guard lock(mutex_);
    ++totals_.stalls;
}

void DecodeMetrics::upload(uint64_t bytes, uint64_t copied, uint64_t uploadUs, bool cpu, uint64_t convertUs)
{
    std::lock_guard lock(mutex_);
    totals_.logicalUploadBytes += bytes;
    totals_.cpuRowCopyBytes += copied;
    samples_[size_t(DecodeTiming::UploadCpu)].add(uploadUs);
    if (cpu) {
        totals_.cpuConvertBytes += bytes;
        samples_[size_t(DecodeTiming::Convert)].add(convertUs);
    }
}

void DecodeMetrics::batch(uint64_t activeUs, unsigned outputs)
{
    std::lock_guard lock(mutex_);
    unassignedUs_ += activeUs;
    if (!outputs) return;
    totals_.decoded += outputs;
    for (unsigned i = 0; i < outputs; ++i)
        samples_[size_t(DecodeTiming::WorkerService)].add(unassignedUs_ / outputs);
    unassignedUs_ = 0;
}

DecodeWindow DecodeMetrics::snapshot(Time now, bool rotate)
{
    decltype(samples_) samples;
    DecodeWindow result;
    {
        std::lock_guard lock(mutex_);
        samples = samples_;
        result = totals_;
        result.durationUs = elapsed(start_, now);
        if (result.inFlight) result.maxFeedGapUs = std::max(result.maxFeedGapUs, elapsed(firstPending_, now));
        if (rotate) {
            totals_ = {};
            totals_.initialInFlight = totals_.inFlight = result.inFlight;
            start_ = now;
            for (auto &series : samples_) series.count = series.maximum = 0;
        }
    }
    for (size_t i = 0; i < samples.size(); ++i) result.timings[i] = samples[i].distribution();
    return result;
}
} // namespace landremote::decoder
