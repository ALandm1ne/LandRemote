#include "decode_backpressure.h"
#include <algorithm>

namespace landremote::decoder {
using namespace std::chrono_literals;

DecodeBackpressure::Age DecodeBackpressure::thresholds(int fps)
{
    if (fps < 1 || fps > 240) fps = 60;
    return {std::clamp(2000000000ns / fps, 25000000ns, 80000000ns),
            std::clamp(5000000000ns / fps, 80000000ns, 200000000ns)};
}

bool DecodeBackpressure::Batch::canPump(Time now) const
{
    return calls < 4 && now - started < 2ms;
}

void DecodeBackpressure::observe(PresentOutcome result, Time now)
{
    if (result == PresentOutcome::Queued) {
        stalled_.reset();
        retry_ = 1ms;
    } else if (result == PresentOutcome::UploadBusy || result == PresentOutcome::OutputBusy ||
               result == PresentOutcome::ProofPending) {
        if (!stalled_) stalled_ = now;
    }
}

void DecodeBackpressure::poll(bool progress)
{
    retry_ = progress ? 1ms : std::min(retry_ * 2, 8ms);
}

bool DecodeBackpressure::expired(Time now) const
{
    return stalled_ && now - *stalled_ >= 2s;
}
} // namespace landremote::decoder
