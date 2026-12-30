#include "decode_backpressure.h"
#include "decode_backend.h"
#include <cstdio>

using namespace landremote::decoder;
using namespace std::chrono_literals;

#define VERIFY(condition) do { if (!(condition)) { std::fprintf(stderr, "line %d: %s\n", __LINE__, #condition); return 1; } } while (0)

int main()
{
    using Pressure = DecodeBackpressure;
    Pressure pressure;
    Pressure::Time start{};
    VERIFY(Pressure::thresholds(0).soft == Pressure::thresholds(60).soft);
    VERIFY(Pressure::thresholds(60).soft == 33333333ns && Pressure::thresholds(60).hard == 83333333ns);
    VERIFY(Pressure::thresholds(120).soft == 25ms && Pressure::thresholds(120).hard == 80ms);
    VERIFY(Pressure::thresholds(15).soft == 80ms && Pressure::thresholds(15).hard == 200ms);
    Pressure::Batch batch{start};
    for (; batch.calls < 4; ++batch.calls) VERIFY(batch.canPump(start));
    VERIFY(!batch.canPump(start));
    batch.calls = 1;
    VERIFY(batch.canPump(start + 1999us) && !batch.canPump(start + 2ms));

    pressure.observe(PresentOutcome::UploadBusy, start);
    VERIFY(pressure.blocked() && pressure.retryAfter() == 1ms);
    for (auto delay : {2ms, 4ms, 8ms, 8ms}) {
        pressure.poll(false);
        VERIFY(pressure.retryAfter() == delay);
    }
    pressure.observe(PresentOutcome::OutputBusy, start + 1200ms);
    pressure.observe(PresentOutcome::Superseded, start + 1900ms);
    pressure.observe(PresentOutcome::ProofPending, start + 1999ms);
    VERIFY(!pressure.expired(start + 1999ms) && pressure.expired(start + 2s));
    pressure.observe(PresentOutcome::Queued, start + 2s);
    VERIFY(!pressure.blocked() && pressure.retryAfter() == 1ms);

    DecodeOptions options{true, true, true};
    DecodeCapabilities caps{};
    caps.hevc444Software = caps.hevc444Dxva = caps.packedPS = caps.avx2 = caps.ayuvVP = true;
    auto select = [&](bool hardware) {
        return selectQuickDecodePath(caps, LR_VIDEO_CODEC_HEVC, LR_CHROMA_444, 8, hardware, options);
    };
    VERIFY(select(true) == DecodePath::HardwareVP);
    VERIFY(select(false) == DecodePath::SoftwarePackedPS); // independent of RGBA VP
    caps.packedPS = false;
    VERIFY(select(false) == DecodePath::Unsupported);
    caps.rgbaVP = true;
    VERIFY(select(false) == DecodePath::SoftwareAvx2VP);
    options.avx2 = false;
    VERIFY(select(false) == DecodePath::SoftwareScalarVP);
    caps.ayuvVP = false;
    VERIFY(select(true) == DecodePath::Unsupported);
    VERIFY(selectQuickDecodePath(caps, LR_VIDEO_CODEC_H264, LR_CHROMA_420, 8, true, options) == DecodePath::Unsupported);
    caps.h264Nv12 = true;
    VERIFY(selectQuickDecodePath(caps, LR_VIDEO_CODEC_H264, LR_CHROMA_420, 8, true, options) == DecodePath::HardwareVP);
    VERIFY(selectQuickDecodePath(caps, LR_VIDEO_CODEC_HEVC, LR_CHROMA_444, 10, false, options) == DecodePath::Unsupported);
    return 0;
}
