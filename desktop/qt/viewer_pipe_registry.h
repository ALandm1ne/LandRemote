#pragma once

#include <QtGlobal>
#include <array>

namespace viewer {
// Read-only mirror of cmd/landremote/viewer_pipe_registry.go. An empty
// entry is forbidden. Registration alone does not enable an extension.
struct ViewerPipeRule { quint32 limit; bool fromQt; };

inline constexpr std::array<ViewerPipeRule, 64> viewerPipeRules{{
    {}, // 0 reserved
    {65536, true}, // 1 Hello
    {65536, true}, // 2 PresentReceipt
    {65536, true}, // 3 Key
    {65536, true}, // 4 Pointer
    {65536, true}, // 5 ClearInput
    {65536, true}, // 6 SendSAS
    {65536, true}, // 7 SetAudioMute
    {65536, true}, // 8 DisplayApply
    {65536, true}, // 9 DisplayRestore
    {65536, true}, // 10 FileDrop
    {65536, true}, // 11 KeyframeRequest
    {65536, true}, // 12 CloseSession
    {65536, true}, // 13 SetMediaPrefs
    {65536, true}, // 14 SetAudioVolume
    {65536, true}, // 15 SetHudPrefs
    {4194336, false}, // 16 Video
    {131072, false}, // 17 Cursor
    {65536, false}, // 18 SessionState
    {65536, false}, // 19 DisplayState
    {65536, false}, // 20 Telemetry
    {65536, false}, // 21 ControlCommand
    {65536, false}, // 22 MediaState
    {65536, true}, // 23 SuperScreenSet
    {65536, true}, // 24 MonitorMetrics
    {65536, true}, // 25 SetClipboardSync
    {65536, false}, // 26 ClipboardState
    {65536, true}, // 27 SetAudioOutput
    {65536, false}, // 28 AudioOutputState
    {65536, true}, // 29 ListAudioOutputs
    {65536, false}, // 30 VideoConfig
    {4194352, false}, // 31 VideoAU2
    {65536, true}, // 32 ConfigAck
    {65536, true}, // 33 Present2
    {65536, false}, // 34 PathStats
    {1024, true}, // 35 SurfaceVisibility
    {2048, true}, // 36 DecoderRuntimeEvent
    {1024, true}, // 37 Present3
    {2048, false}, // 38 SourcePresentationState
    {1024, true}, // 39 DecodeLoadV1
    {4096, true}, // 40 HostUpdateCommand
    {8192, false}, // 41 HostUpdateState
    {}, // 42 reserved
    {}, // 43 reserved
    {65536, false}, // 44 ExtendedVideoConfig
    {1024, false}, // 45 ColorState
    {1024, true}, // 46 SetHDRPreference
    {}, // 47 reserved
    {}, // 48 reserved
    {}, // 49 reserved
    {8192, false}, // 50 ViewportState
    {4096, true}, // 51 SetViewportPrefs
    {512, true}, // 52 RenderDemand
    {1024, false}, // 53 FrameGeometry
    {1024, false}, // 54 RenderStatus
    {1024, false}, // 55 ScalePolicy
    {512, true}, // 56 MappedPointer
    {65536, true}, // 57 MappedFileDrop
    {2048, false}, // 58 DisplayTransition
    {}, // 59 reserved
    {1024, true}, // 60 InputEvent2
    {}, // 61 reserved
    {}, // 62 reserved
    {}, // 63 reserved
}};

constexpr quint32 viewerPipeLimit(quint16 kind, bool fromQt)
{
    if (kind >= viewerPipeRules.size()) return 0;
    const auto rule = viewerPipeRules[kind];
    return rule.fromQt == fromQt ? rule.limit : 0;
}

constexpr bool viewerPipeSizeOK(quint16 kind, bool fromQt, quint32 size)
{
    if (size > viewerPipeLimit(kind, fromQt)) return false;
    if (kind == 16) return size > 32;
    if (kind == 31) return size > 48;
    return size >= 2 && (kind < 30 || size > 2);
}
}
