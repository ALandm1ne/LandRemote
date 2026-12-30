import AppKit
import SwiftUI

struct KeyboardHint: View {
    var body: some View {
        Label("Control → Ctrl　Option → Alt　Command 快捷键留给 Mac", systemImage: "keyboard")
            .font(Theme.compact).foregroundColor(Theme.secondary)
            .fixedSize(horizontal: false, vertical: true)
    }
}

// Device detail and Settings edit the same defaults as the viewer.
struct VideoPreferences: View {
    @AppStorage("viewer.format") private var format = "auto"
    @AppStorage("viewer.lan.rate") private var rate = 20

    var body: some View {
        PreferenceRow("默认视频格式") {
            Picker("默认视频格式", selection: $format) {
                Text("自动").tag("auto")
                Text("HEVC 4:4:4").tag("hevc444")
                Text("HEVC 4:2:0").tag("hevc")
                Text("H.264").tag("h264")
            }.labelsHidden().frame(width: 180)
        }
        Hairline()
        PreferenceRow("默认画质档位") {
            Picker("默认画质档位", selection: $rate) {
                ForEach(LANQuality.choices.indices, id: \.self) { index in
                    Text(LANQuality.choices[index].1).tag(LANQuality.choices[index].0)
                }
            }.labelsHidden().frame(width: 180)
        }
    }
}

// The custom WSS profile lives in Workspace only for the current app run.
// The assist protocol never uses a pairing enrollment token.
struct AssistSignalFields: View {
    @Binding var signal: AssistSignal
    let builtin: Bool
    let host: String

    var body: some View {
        VStack(alignment: .leading, spacing: 8) {
            if builtin {
                Toggle("使用自定义协助信令", isOn: $signal.custom).toggleStyle(.checkbox)
                if !signal.custom {
                    Text("使用内置信令 · " + host).foregroundColor(Theme.secondary).textSelection(.enabled)
                }
            }
            if signal.custom || !builtin {
                Text("协助信令地址 · 仅本次运行使用").font(Theme.compact.weight(.medium))
                TextField("wss://signal.example.com/v1/ws", text: $signal.address)
                    .accessibilityLabel("协助信令地址")
                TextField("证书 SHA-256 指纹（留空使用系统信任）", text: $signal.pin)
                    .accessibilityLabel("协助信令证书指纹")
                if let problem = signal.problem(builtin: builtin) {
                    Text(problem).foregroundColor(Theme.warning)
                }
            }
        }
        .textFieldStyle(.roundedBorder)
        .font(Theme.compact)
        .padding(.vertical, 12)
    }
}

struct SettingsView: View {
    @ObservedObject var model: Controller
    @Binding var appearance: Appearance
    @Binding var signal: AssistSignal
    @AppStorage("viewer.smooth") private var smooth = false
    @AppStorage("viewer.hud") private var hud = false
    @State private var decoder = "正在探测…"
    @State private var copied = false

    var body: some View {
        VStack(alignment: .leading, spacing: 16) {
            Text("设置").font(Theme.heading).accessibilityAddTraits(.isHeader)
            InsetGroup("外观与交互") {
                PreferenceRow("外观模式") {
                    Picker("外观模式", selection: $appearance) {
                        ForEach(Appearance.allCases, id: \.rawValue) { item in
                            Text(item.title).tag(item)
                        }
                    }
                    .labelsHidden().pickerStyle(.segmented).frame(width: 234)
                }
                Hairline()
                KeyboardHint().padding(.vertical, 12)
            }
            playback
            network
            about
        }
    }

    private var playback: some View {
        InsetGroup("画质与播放") {
            VideoPreferences()
            Hairline()
            PreferenceRow("默认播放模式") {
                Picker("默认播放模式", selection: $smooth) {
                    Text("交互").tag(false)
                    Text("平稳").tag(true)
                }.labelsHidden().pickerStyle(.segmented).frame(width: 180)
            }
            Hairline()
            PreferenceRow("默认显示状态浮层") {
                Text("⌥⌘H").font(Theme.mono).foregroundColor(Theme.secondary)
                Toggle("默认显示状态浮层", isOn: $hud).labelsHidden().toggleStyle(.switch)
            }
            Hairline()
            Text("下次连接生效。临时协助使用 H.264，码率由伙伴设备决定。")
                .font(Theme.caption).foregroundColor(Theme.secondary).padding(.vertical, 10)
        }
    }

    private var network: some View {
        InsetGroup("网络与信令") {
            PreferenceRow("内置内测信令") {
                Text(model.builtinSignal ? "已配置 · " + model.builtinSignalHost : "未内置")
                    .font(Theme.mono).foregroundColor(Theme.secondary).textSelection(.enabled)
            }
            Hairline()
            AssistSignalFields(signal: $signal, builtin: model.builtinAssist, host: model.builtinSignalHost)
            Hairline()
            PreferenceRow("本机网络") {
                Text(model.network.isEmpty ? "未就绪" : model.network)
                    .multilineTextAlignment(.trailing).font(Theme.mono).textSelection(.enabled)
            }
            Hairline()
            PreferenceRow("本机设备身份") {
                Text(model.localID.isEmpty ? "未就绪" : model.localID)
                    .font(Theme.mono).lineLimit(1).truncationMode(.middle)
                    .textSelection(.enabled).help(model.localID)
                Button(copied ? "已复制" : "复制") {
                    let board = NSPasteboard.general
                    board.clearContents()
                    copied = board.setString(model.localID, forType: .string)
                }
                .disabled(model.localID.isEmpty)
                .task(id: copied) {
                    guard copied else { return }
                    try? await Task.sleep(nanoseconds: 2_000_000_000)
                    copied = false
                }
            }
        }
    }

    private var about: some View {
        InsetGroup("关于") {
            PreferenceRow("LandRemote") {
                Text(Bundle.main.object(forInfoDictionaryKey: "LandRemotePreviewVersion") as? String ?? "Mac 预览版")
                    .font(Theme.mono).textSelection(.enabled)
            }
            Hairline()
            PreferenceRow("VideoToolbox 硬件解码") {
                Text(decoder).font(Theme.compact).foregroundColor(Theme.secondary)
            }
            Hairline()
            Text("Apple Silicon · Metal 显示 · 已配对远控与临时协助 · 仅主控端")
                .font(Theme.caption).foregroundColor(Theme.secondary).padding(.vertical, 10)
        }
        .task {
            let best = await Task.detached(priority: .utility) { VideoDecoder.best }.value
            switch best {
            case "hevc444": decoder = "HEVC 4:4:4 / 4:2:0"
            case "hevc": decoder = "HEVC 4:2:0"
            default: decoder = "HEVC 探测未通过，使用 H.264"
            }
        }
    }
}
