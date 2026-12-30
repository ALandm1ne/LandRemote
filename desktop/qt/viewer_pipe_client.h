#pragma once
#include "remote_video_decoder.h"
#include "viewer_pipe_registry.h"
#include <QJsonObject>
#include <QVariantMap>
#include <chrono>
#include <condition_variable>
#include <memory>
#include <optional>

namespace viewer {
enum Message : quint16 {
    Hello=1, PresentReceipt, Key, Pointer, ClearInput, SendSAS, SetAudioMute, DisplayApply,
    DisplayRestore, FileDrop, KeyframeRequest, CloseSession, SetMediaPrefs=13, SetAudioVolume=14,
    SetHudPrefs=15, Video=16, Cursor, SessionState,
    DisplayState, Telemetry, ControlCommand, MediaState=22, SuperScreenSet=23, MonitorMetrics=24,
    SetClipboardSync=25, ClipboardState=26, SetAudioOutput=27, AudioOutputState=28, ListAudioOutputs=29,
    VideoConfig=30, VideoAU2=31, ConfigAck=32, Present2=33, PathStats=34,
    SurfaceVisibility=35, DecoderRuntimeEvent=36, Present3=37, SourcePresentationState=38, DecodeLoadV1=39,
    HostUpdateCommand=40, HostUpdateState=41, ExtendedVideoConfig=44, ColorState=45, SetHDRPreference=46,
    ViewportState=50, SetViewportPrefs=51, RenderDemand=52, FrameGeometry=53, RenderStatus=54, ScalePolicy=55,
    MappedPointer=56, MappedFileDrop=57, DisplayTransition=58, InputEvent2=60,
    GamingModeRequest=70, GamingInputBatch=71, GamingInputState=72
};
struct PresentationIdentity {
    quint64 presentId{}, sourceRevision{}, displayRevision{}, geometryRevision{};
    quint64 windowGeneration{}, visibilityEpoch{}, focusGeneration{}, auSeq{};
};
void offerPipeCapabilities(QJsonObject &hello, const QJsonValue &descriptorCapabilities,
                           bool identityVerified = false);
bool uniqueJsonKeys(QByteArrayView data, bool viewportPayload = false);
bool validViewportState(const QJsonObject &state);
bool validViewportPatch(const QJsonObject &patch, bool peer);
QByteArray frame(Message type, const QByteArray &payload);
QByteArray receipt(const landremote::render::FrameMeta &meta, bool shown, bool active);

struct ParsedFrame {
    Message type;
    QJsonObject object;
    landremote::decoder::VideoAU video;
};
enum class Direction { FromGo, ToGo };
std::optional<ParsedFrame> parseFrame(QByteArray wire, int version, Direction direction = Direction::FromGo,
                                      bool present3 = false, bool viewportControls = false, bool gamingInput = false);
std::optional<landremote::decoder::VideoStreamConfig> parseVideoConfig(const QJsonObject &object);
QByteArray encodeConfigAck(quint32 id, quint64 epoch, bool ok, const QString &reason);
QByteArray encodePresent2(const landremote::render::FrameMeta &meta, bool shown, bool active);
QByteArray encodePresent3(const landremote::render::FrameMeta &meta, bool shown, bool active,
                          const PresentationIdentity &identity);

// Owned by the writer and producers under ViewerPipeClient::mutex_.
class WriteQueue {
public:
    using Clock = std::chrono::steady_clock;
    enum class GameInput { None, Mouse, Pad, ReleaseMouse, ReleasePad };
    struct Write {
        Message type;
        QByteArray bytes;
        quint64 ticket;
        bool pointerMove;
        GameInput game = GameInput::None;
    };
    bool enqueue(Write write);
    std::optional<Write> take(Clock::time_point now);
    std::optional<Clock::time_point> deadline() const;
private:
    std::deque<Write> ready_;
    std::optional<Write> move_;
    Clock::time_point nextMove_ = Clock::time_point::min();
};

class ViewerPipeClient final {
public:
    using VideoHandler = std::function<void(landremote::decoder::VideoAU)>;
    using MessageHandler = std::function<void(Message,QJsonObject)>;
    ViewerPipeClient(VideoHandler video, MessageHandler message, std::function<void()> disconnected);
    ~ViewerPipeClient();
    void bindDescriptor(const QVariantMap &descriptor);
    void start(QString path, QJsonObject hello, Microsoft::WRL::ComPtr<ID3D11Device> device = {});
    bool sendConfigAck(quint32 id, quint64 epoch, bool ok, const QString &reason);
    bool send(Message type, const QJsonObject &object = {});
    void sendReceipt(const landremote::render::FrameMeta &meta, bool shown, bool active,
                     const PresentationIdentity &identity = {});
    void sendClearInput();
    QJsonObject waitForViewportState();
    void closeSession();
private:
    quint64 enqueue(Message type, QByteArray bytes, bool pointerMove = false,
                    WriteQueue::GameInput game = WriteQueue::GameInput::None);
    void run(const QString &path, QJsonObject hello);
    void writeLoop(HANDLE pipe);
    VideoHandler video_;
    MessageHandler message_;
    std::function<void()> disconnected_;
    HANDLE stop_;
    std::mutex mutex_;
    std::condition_variable wake_;
    WriteQueue outbound_;
    quint64 queued_ = 0, written_ = 0;
    int version_ = 1;
    bool authenticated_ = false;
    bool present3_ = false, gamingInput_ = false;
    bool enhanced_ = false, viewportControls_ = false, viewportPending_ = false;
    QJsonObject capabilities_, viewportState_;
    std::shared_ptr<void> server_;
    bool clipboardControls_ = false;
    bool audioOutputControls_ = false;
    bool closed_ = false, closing_ = false, closeWritten_ = false;
    std::thread reader_;
};
}
