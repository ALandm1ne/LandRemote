#include "decode_metrics.h"
#include <cstdio>

using namespace landremote::decoder;
using namespace std::chrono_literals;

#define VERIFY(condition) do { if (!(condition)) { std::fprintf(stderr, "line %d: %s\n", __LINE__, #condition); return 1; } } while (0)

int main()
{
    DecodeMetrics::Time start{};
    DecodeMetrics metrics(start);
    for (int i = 1; i <= 100; ++i) metrics.sample(DecodeTiming::QueueAge, i);
    for (int i = 0; i < 5; ++i) metrics.accept(start, i == 0);
    metrics.batch(2000, 0);
    metrics.batch(70000, 4);
    for (int i = 0; i < 3; ++i) metrics.finish(FrameOutcome::CoalescedBeforeUpload, start + 71ms);
    metrics.upload(16384000, 0, 1531, false, 0);
    metrics.finish(FrameOutcome::HandedToFeed, start + 72ms, true);
    const auto first = metrics.snapshot(start + 1s, true);
    VERIFY(first.conserved() && first.accepted == 5 && first.decoded == 4 && first.inFlight == 1);
    VERIFY(first.maxConsecutiveDrops == 3 && first.maxFeedGapUs == 928000 && first.severeBacklog == 1);
    VERIFY(first.logicalUploadBytes == 16384000 && !first.cpuConvertBytes);
    VERIFY(first.budgetLimitedFitFrames == 1);
    VERIFY(first.timings[size_t(DecodeTiming::Convert)].count == 0);
    const auto service = first.timings[size_t(DecodeTiming::WorkerService)];
    VERIFY(service.count == 4 && service.p95 == 18000 && service.maximum == 18000);
    auto age = first.timings[size_t(DecodeTiming::QueueAge)];
    VERIFY(age.p50 == 50 && age.p95 == 95 && age.p99 == 99 && first.durationUs == 1000000);

    metrics.upload(256, 256, 42, true, 115);
    metrics.finish(FrameOutcome::SupersededAfterUpload, start + 1001ms);
    metrics.accept(start + 1002ms, false);
    metrics.cancelRemaining(FrameOutcome::CanceledByGeneration);
    for (unsigned i = 0; i < 2048; ++i) metrics.sample(DecodeTiming::InputCall, i);
    const auto next = metrics.snapshot(start + 2s, false);
    VERIFY(next.conserved() && next.accepted == 1 && next.initialInFlight == 1 && !next.inFlight);
    VERIFY(next.cpuConvertBytes == 256 && next.cpuRowCopyBytes == 256);
    VERIFY(!next.budgetLimitedFitFrames);
    VERIFY(next.timings[size_t(DecodeTiming::QueueAge)].count == 0);
    auto input = next.timings[size_t(DecodeTiming::InputCall)];
    VERIFY(input.count == 2048 && input.maximum == 2047 && input.p50 == 1791);
    VERIFY(metrics.snapshot(start, false).durationUs == 0);
    return 0;
}
