import SwiftUI
import UIKit
import LandRemoteCore

private extension PeerRecord {
    var displayName: String {
        guard let label, !label.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty else { return "Windows 主机" }
        return label
    }
}

private struct StatusPill: View {
    let state: PeerAvailabilityState

    private var presentation: (String, Color) {
        switch state {
        case .ready: return ("在线就绪", Color(red: 0.38, green: 0.89, blue: 0.69))
        case .busy: return ("占用中", .yellow)
        case .restricted: return ("锁屏受限", Palette.warning)
        case .online: return ("在线", Palette.accent)
        case .offline: return ("离线", Palette.muted)
        case .unknown: return ("状态未知", Palette.muted)
        }
    }

    var body: some View {
        let (label, color) = presentation
        HStack(spacing: 5) {
            Circle().frame(width: 7, height: 7)
            Text(label).font(.caption.weight(.medium))
        }
        .foregroundStyle(color)
        .padding(.horizontal, 9).padding(.vertical, 4)
        .background(color.opacity(0.12), in: Capsule())
    }
}

struct DeviceFeedback: View {
    @ObservedObject var devices: Devices

    var body: some View {
        if let failure = devices.failure {
            Text(failure.rawValue).foregroundStyle(Palette.warning)
        } else if let notice = devices.notice {
            Text(notice).foregroundStyle(Palette.accent)
        }
    }
}

struct DeviceRow: View {
    let peer: PeerRecord
    let status: PeerStatusSnapshot?
    let selected: Bool
    let canConnect: Bool
    let open: () -> Void
    let connect: (SessionMode) -> Void

    var body: some View {
        let state = status?.state ?? .unknown
        let quickMode: SessionMode = status?.allows(.desktop) == false ? .readOnly : .desktop
        HStack(spacing: 8) {
            Button(action: open) {
                HStack(spacing: 6) {
                    VStack(alignment: .leading, spacing: 6) {
                        Text(peer.displayName).font(.headline).lineLimit(1)
                            .foregroundStyle(state.isOnline ? Palette.text : Palette.muted)
                        Text(peer.deviceID.prefix(12)).font(.caption.monospaced()).foregroundStyle(Palette.muted)
                        StatusPill(state: state)
                    }
                    Spacer(minLength: 0)
                    Image(systemName: "chevron.right").font(.caption).foregroundStyle(Palette.muted)
                        .accessibilityHidden(true)
                }
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .accessibilityHint("打开设备主页")
            .accessibilityAddTraits(selected ? .isSelected : [])
            if status?.allows(quickMode) != false {
                Button(quickMode == .desktop ? "进入桌面" : "仅观看") { connect(quickMode) }
                    .font(.subheadline.weight(.medium)).buttonStyle(.bordered).disabled(!canConnect)
                    .accessibilityHint(peer.displayName)
            }
        }
        .padding(12)
        .background(state.isOnline ? Palette.blue.opacity(0.16) : Palette.surface,
                    in: RoundedRectangle(cornerRadius: 16))
        .overlay {
            if selected { RoundedRectangle(cornerRadius: 16).stroke(Palette.accent).allowsHitTesting(false) }
        }
        .padding(.bottom, 6)
    }
}

struct DeviceHome: View {
    let peer: PeerRecord
    @ObservedObject var devices: Devices
    @ObservedObject var owner: SceneOwner
    @State private var confirmingRevoke = false

    private var status: PeerStatusSnapshot? { devices.statuses[peer.deviceID] }

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 16) {
                HStack(spacing: 8) {
                    Text(peer.displayName).font(.title2.bold()).lineLimit(2)
                        .frame(maxWidth: .infinity, alignment: .leading)
                    StatusPill(state: status?.state ?? .unknown)
                    Menu {
                        Button { devices.open(.rename(peer)) } label: {
                            Label("重命名设备", systemImage: "pencil")
                        }
                        Button(role: .destructive) { confirmingRevoke = true } label: {
                            Label("撤销配对", systemImage: "trash")
                        }
                    } label: {
                        Image(systemName: "ellipsis.circle").font(.title2).frame(width: 44, height: 44)
                    }
                    .accessibilityLabel("设备管理")
                }
                hero
                if !owner.path.permitsLAN {
                    Text("请连接非计费的无线或有线局域网。").foregroundStyle(Palette.warning)
                } else if owner.fps == 0 {
                    Text("设备过热，已暂停。").foregroundStyle(Palette.warning)
                }
                DeviceFeedback(devices: devices)
                DevicePreferences(peerID: peer.deviceID, remembered: ScreenChoice.saved(peer: peer.deviceID) != nil) {
                    devices.run(.setDisplayEnabled(enabled: false, peerID: peer.deviceID))
                }
            }
            .frame(maxWidth: 600).padding(16).frame(maxWidth: .infinity)
        }
        .background(Palette.canvas)
        .foregroundStyle(Palette.text).tint(Palette.accent)
        .navigationBarTitleDisplayMode(.inline)
        .alert("确定撤销与「\(peer.displayName)」的配对？", isPresented: $confirmingRevoke) {
            Button("取消", role: .cancel) {}
            Button("确认撤销", role: .destructive) { devices.run(.revokePeer(peer.deviceID)) }
        } message: {
            Text("下次连接需要重新配对。")
        }
    }

    private var hint: String {
        if status?.state == .busy { return "电脑当前正在被其他设备连接。" }
        if status?.state == .restricted { return "电脑处于锁屏或受限界面，当前仅可等待或仅观看。" }
        if status?.controlMode == "read-only" { return "电脑当前仅允许观看。" }
        return "锁屏、登录和安全提示期间会暂停控制。"
    }

    private var hero: some View {
        VStack(spacing: 16) {
            HStack {
                VStack(alignment: .leading, spacing: 4) {
                    Text("Windows · \(peer.deviceID.prefix(12))").font(.caption.monospaced())
                    if let version = status?.appVersion, !version.isEmpty {
                        Text("LandRemote \(version)").font(.caption).lineLimit(1).foregroundStyle(Palette.muted)
                    }
                }
                Spacer()
                if devices.probe != nil || devices.request != nil { ProgressView().controlSize(.small) }
                Button("刷新") { devices.probeStatuses(for: owner) }
                    .frame(minHeight: 44).disabled(!owner.path.permitsLAN || devices.probe != nil)
            }
            Image(systemName: "desktopcomputer").font(.system(size: 68))
                .foregroundStyle(Palette.accent).accessibilityHidden(true)
            Text(hint).font(.subheadline).multilineTextAlignment(.center)
            HStack(spacing: 12) {
                Button { devices.connect(peer, mode: .desktop, owner: owner) } label: {
                    Text("进入桌面").frame(maxWidth: .infinity)
                }
                .buttonStyle(.borderedProminent).tint(Palette.blue)
                .accessibilityHint("触控与键鼠控制，仅限普通桌面")
                .disabled(status?.allows(.desktop) == false)
                Button { devices.connect(peer, mode: .readOnly, owner: owner) } label: {
                    Text("仅观看").frame(maxWidth: .infinity)
                }
                .buttonStyle(.bordered)
                .disabled(status?.allows(.readOnly) == false)
            }
            .controlSize(.large)
            .disabled(!owner.path.permitsLAN || owner.fps == 0)
        }
        .padding(16)
        .background(LinearGradient(colors: [Palette.blue.opacity(0.3), Palette.surface],
                                   startPoint: .topLeading, endPoint: .bottomTrailing),
                    in: RoundedRectangle(cornerRadius: 18))
    }
}

private struct DevicePreferences: View {
    let peerID: String
    let remembered: Bool
    let forget: () -> Void
    @State private var mode: TouchMode
    @State private var sound: Bool

    init(peerID: String, remembered: Bool, forget: @escaping () -> Void) {
        self.peerID = peerID
        self.remembered = remembered
        self.forget = forget
        _mode = State(initialValue: TouchMode.load(peer: peerID, pad: UIDevice.current.userInterfaceIdiom == .pad))
        _sound = State(initialValue: RemoteSound.enabled(peer: peerID))
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 12) {
            Text("本机对此设备的偏好").font(.headline)
            Text("操控模式").font(.subheadline).foregroundStyle(Palette.muted)
            Picker("操控模式", selection: $mode) {
                Text("直接触控").tag(TouchMode.direct)
                Text("鼠标指针").tag(TouchMode.pointer)
            }
            .pickerStyle(.segmented)
            .onChange(of: mode) { $0.save(peer: peerID) }
            Toggle(isOn: $sound) {
                HStack {
                    Text("远程声音")
                    Spacer()
                    Text(sound ? "开启" : "关闭").font(.subheadline).foregroundStyle(Palette.muted)
                }
            }
            .onChange(of: sound) { RemoteSound.save(enabled: $0, peer: peerID) }
            Divider()
            HStack {
                VStack(alignment: .leading, spacing: 4) {
                    Text("超级屏偏好")
                    Text(remembered ? "已记忆自动启用" : "按需手动开启")
                        .font(.subheadline).foregroundStyle(Palette.muted)
                }
                Spacer()
                if remembered { Button("清除记忆", action: forget).frame(minHeight: 44) }
            }
            Text("进入桌面后可设置超级屏，避开挖孔默认关闭。").font(.footnote).foregroundStyle(Palette.muted)
        }
        .padding(16).background(Palette.surface, in: RoundedRectangle(cornerRadius: 18))
    }
}
