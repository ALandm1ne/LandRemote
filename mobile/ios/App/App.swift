import SwiftUI
import LandRemoteCore

enum Palette {
    static let canvas = Color(red: 18/255, green: 19/255, blue: 21/255)
    static let surface = Color(red: 26/255, green: 27/255, blue: 30/255)
    static let blue = Color(red: 52/255, green: 101/255, blue: 232/255)
    static let accent = Color(red: 138/255, green: 176/255, blue: 1)
}

@main struct LandRemoteApp: App {
    var body: some Scene {
        WindowGroup {
            Workbench()
                .preferredColorScheme(.dark)
                .tint(Palette.blue)
        }
    }
}

private enum DevicePanel: Identifiable, Equatable {
    case pair, signal, rename(PeerRecord)

    var id: String {
        switch self {
        case .pair: return "Pair Device"
        case .signal: return "Signal Server"
        case .rename: return "Rename Device"
        }
    }
}

private extension Notification.Name {
    static let peerChanged = Notification.Name("LandRemote.peerChanged")
}

@MainActor private final class Devices: ObservableObject {
    @Published var panel: DevicePanel?
    @Published private(set) var directory: PeerList?
    @Published private(set) var verification: PairResult?
    @Published private(set) var failure: SessionFailure?
    @Published private(set) var notice: String?
    @Published private(set) var request: ManagementRequest?
    private var pairing = false

    func open(_ panel: DevicePanel) {
        failure = nil
        notice = nil
        verification = nil
        self.panel = panel
    }

    func run(_ command: ControllerCommand, profile: String = "") {
        guard request == nil else { return }
        let current = ManagementRequest()
        request = current
        failure = nil
        let changedID: String?
        let message: String
        switch command {
        case .revokePeer(let id):
            changedID = id
            message = "Access revoked."
        case .upsertPeer(let peer):
            changedID = peer.deviceID
            message = "Device renamed."
        default:
            changedID = nil
            message = "Signal server saved."
        }
        if case .pair = command { pairing = true }
        current.start(command, profile: profile) { [weak self] result in
            // A committed revocation still applies to viewers in other windows
            // when this window loses focus before Go returns.
            if case .success(.success) = result, let changedID {
                NotificationCenter.default.post(name: .peerChanged, object: changedID)
            }
            guard let self, self.request === current else { return }
            self.request = nil
            self.pairing = false
            switch result {
            case .success(.peers(let list)):
                self.directory = list
            case .success(.paired(let pair)):
                self.verification = pair
                self.directory = nil
            case .success(.success):
                self.panel = nil
                self.verification = nil
                self.notice = message
                if changedID != nil {
                    self.directory = nil
                    self.run(.listPeers)
                }
            case .success(.status):
                self.failure = .rejected
            case .failure(let error):
                self.notice = nil
                self.failure = error
                if error == .locked || error == .noSecrets || error == .storage {
                    self.directory = nil
                    self.panel = nil
                    self.verification = nil
                }
            }
        }
    }

    func pathChanged() {
        guard pairing else { return }
        cancelPanel()
        failure = .pairFailed
    }

    func confirmMatch() {
        verification = nil
        panel = nil
        run(.listPeers)
    }

    func cancelPanel() {
        request?.cancel()
        request = nil
        panel = nil
        verification = nil
        notice = nil
        pairing = false
    }

    func suspend() {
        cancelPanel()
        directory = nil
        failure = nil
    }
}

private struct Workbench: View {
    @Environment(\.scenePhase) private var phase
    @Environment(\.horizontalSizeClass) private var size
    @StateObject private var owner = SceneOwner()
    @StateObject private var devices = Devices()

    var body: some View {
        Group {
            if size == .regular {
                NavigationSplitView {
                    connection
                        .padding()
                        .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
                        .background(Palette.canvas)
                        .navigationTitle("LandRemote")
                } detail: {
                    viewer
                        .navigationTitle("Desktop")
                        .navigationBarTitleDisplayMode(.inline)
                }
                .navigationSplitViewStyle(.balanced)
            } else {
                NavigationStack {
                    viewer
                        .navigationTitle("LandRemote")
                        .navigationBarTitleDisplayMode(.inline)
                }
            }
        }
        .onAppear { owner.change(phase) }
        .onChange(of: phase) { owner.change($0) }
        .onChange(of: owner.active) { active in
            if active { devices.run(.listPeers) } else { devices.suspend() }
        }
        .onChange(of: owner.path) { _ in devices.pathChanged() }
        .onChange(of: owner.retiring) { retiring in
            if !retiring && owner.active { devices.run(.listPeers) }
        }
        .onReceive(NotificationCenter.default.publisher(for: .peerChanged)) { note in
            if let id = note.object as? String, id == owner.peer, owner.busy {
                owner.disconnect("Pairing changed. Review the updated device list.")
            } else if owner.active && !owner.busy && !owner.retiring && devices.panel == nil {
                devices.run(.listPeers)
            }
        }
        .onDisappear { devices.suspend(); owner.change(.inactive) }
        .sheet(item: $devices.panel) { panel in
            DeviceSheet(panel: panel, devices: devices, owner: owner)
        }
    }

    private var connection: some View {
        ScrollView {
            LazyVStack(alignment: .leading, spacing: 12) {
                HStack {
                    Text("Paired devices").font(.headline)
                    Spacer()
                    if devices.request != nil { ProgressView().controlSize(.small) }
                    Button { devices.run(.listPeers) } label: {
                        Image(systemName: "arrow.clockwise").frame(width: 44, height: 44)
                    }
                    .foregroundStyle(Palette.accent)
                    .accessibilityLabel("Refresh devices")
                }
                if let failure = devices.failure {
                    Label(failure.rawValue, systemImage: failure == .locked ? "lock.fill" : "exclamationmark.triangle")
                        .font(.subheadline).foregroundStyle(.orange)
                        .fixedSize(horizontal: false, vertical: true)
                } else if let notice = devices.notice {
                    Text(notice).font(.subheadline).foregroundStyle(Palette.accent)
                }
                if let list = devices.directory {
                    Text("This device · \(list.deviceID.prefix(12))").font(.caption.monospaced())
                        .foregroundStyle(.secondary)
                    HStack {
                        Button("Pair Device") { devices.open(.pair) }
                            .buttonStyle(.borderedProminent)
                            .disabled(!owner.path.permitsLAN)
                        Button("Signal Server") { devices.open(.signal) }
                            .buttonStyle(.bordered).tint(Palette.accent)
                    }
                    .controlSize(.large)
                    if list.peers.isEmpty { Text("No paired devices").foregroundStyle(.secondary) }
                    ForEach(list.peers, id: \.deviceID) { peer in
                        Divider()
                        peerRow(peer)
                    }
                }
                Divider()
                DisclosureGroup("Viewing options") {
                    TextField("Profile ID (optional)", text: $owner.profile)
                    Toggle("Prefer 60 fps", isOn: $owner.prefer60)
                }
                .tint(Palette.accent)
                Text(condition)
                    .font(.footnote)
                    .foregroundStyle(.secondary)
                    .fixedSize(horizontal: false, vertical: true)
            }
            .textFieldStyle(.roundedBorder)
            .textInputAutocapitalization(.never)
            .autocorrectionDisabled()
            .disabled(!owner.active || owner.busy || owner.retiring || devices.request != nil)
            .padding(16)
            .background(Palette.surface, in: RoundedRectangle(cornerRadius: 12))
        }
        .scrollDismissesKeyboard(.interactively)
    }

    private func peerRow(_ peer: PeerRecord) -> some View {
        VStack(alignment: .leading, spacing: 6) {
            HStack {
                VStack(alignment: .leading, spacing: 4) {
                    Text(peer.label.flatMap { $0.isEmpty ? nil : $0 } ?? "Computer")
                        .font(.subheadline.weight(.semibold)).lineLimit(1)
                    Text("\(peer.deviceID.prefix(12)) · \(peer.revoked ? "Revoked" : "Paired")")
                        .font(.caption.monospaced())
                        .foregroundStyle(peer.revoked ? Color.orange : .secondary)
                }
                Spacer()
                if !peer.revoked {
                    Button { devices.open(.rename(peer)) } label: {
                        Image(systemName: "pencil").frame(width: 44, height: 44)
                    }
                    .foregroundStyle(Palette.accent)
                    .accessibilityLabel("Rename device")
                }
            }
            if !peer.revoked {
                HStack {
                    Button("Connect read-only") {
                        owner.peer = peer.deviceID
                        owner.connect()
                    }
                    .buttonStyle(.borderedProminent)
                    .disabled(!owner.path.permitsLAN || owner.fps == 0)
                    Spacer(minLength: 4)
                    Button("Revoke", role: .destructive) { devices.run(.revokePeer(peer.deviceID)) }
                        .frame(minHeight: 44)
                }
                .font(.subheadline)
            }
        }
    }

    private var condition: String {
        if owner.fps == 0 { return "Paused for cooling." }
        if !owner.path.permitsLAN { return "Join an unmetered Wi-Fi or Ethernet network to view." }
        if owner.prefer60 && owner.fps < 60 { return "30 fps until power and network conditions have been stable for one minute." }
        return "\(owner.fps) fps ceiling · H.264 · Local network"
    }

    private var viewer: some View {
        VStack(spacing: 0) {
            HStack(spacing: 8) {
                if owner.busy && owner.status != "Viewing" { ProgressView().controlSize(.small) }
                Text(owner.status)
                    .font(.subheadline.weight(.medium))
                    .foregroundStyle(owner.busy ? Palette.accent : .secondary)
                Spacer()
            }
            .padding(.horizontal, 18)
            .padding(.vertical, 10)
            ZStack {
                RemoteSurface(owner: owner)
                    .frame(maxWidth: .infinity, maxHeight: .infinity)
                if !owner.busy && !owner.editing {
                    if size == .regular {
                        Text("Choose a paired device in the sidebar.").foregroundStyle(.secondary)
                    } else {
                        connection.padding(.horizontal)
                    }
                }
            }
            .clipped()
        }
        .safeAreaInset(edge: .bottom, spacing: 0) {
            ActionBar(owner: owner)
                .padding(.horizontal, 12)
                .padding(.vertical, 8)
        }
        .background(Palette.canvas)
    }
}

private struct DeviceSheet: View {
    let panel: DevicePanel
    @ObservedObject var devices: Devices
    @ObservedObject var owner: SceneOwner
    @State private var credential = ""
    @State private var hostHint = ""
    @State private var url = ""
    @State private var certPin = ""
    @State private var name = ""

    var body: some View {
        NavigationStack {
            ScrollView {
                VStack(alignment: .leading, spacing: 16) {
                    if let pair = devices.verification {
                        Text("Compare all six SAS digits with the host \(pair.peerID.prefix(12)).")
                        Text(pair.sas).font(.largeTitle.monospaced().weight(.semibold))
                            .foregroundStyle(Palette.accent).privacySensitive()
                        Text("The device is already paired. Revoke access if the numbers differ.")
                            .font(.subheadline).foregroundStyle(.secondary)
                        Button("Codes match") { devices.confirmMatch() }.buttonStyle(.borderedProminent)
                        Button("Mismatch · Revoke", role: .destructive) { devices.run(.revokePeer(pair.peerID)) }
                            .frame(minHeight: 44)
                    } else if case .rename(let peer) = panel {
                        TextField("Device name", text: $name)
                            .onAppear { name = peer.label ?? "" }
                        Button("Save Name") { devices.run(.upsertPeer(peer.renamed(name))) }
                            .buttonStyle(.borderedProminent)
                            .disabled(name.unicodeScalars.count > 64 || name == (peer.label ?? ""))
                    } else if panel == .pair {
                        SecureField("Pairing code", text: $credential).privacySensitive()
                        TextField("Host ID or host:port (optional)", text: $hostHint)
                        Button("Pair Device") {
                            devices.run(.pair(code: credential, hostHint: hostHint), profile: owner.profile)
                            credential = ""
                        }
                        .buttonStyle(.borderedProminent)
                        .disabled(credential.isEmpty || !owner.path.permitsLAN)
                    } else {
                        TextField("wss://signal.example.com", text: $url).keyboardType(.URL)
                        TextField("SHA-256 certificate pin (optional)", text: $certPin)
                        SecureField("Token (optional)", text: $credential).privacySensitive()
                        Text("A blank token clears the saved token.").font(.footnote).foregroundStyle(.secondary)
                        Button("Save Server") {
                            devices.run(.configureSignal(url: url, certPin: certPin, token: credential))
                            credential = ""
                        }
                        .buttonStyle(.borderedProminent)
                        .disabled(url.isEmpty)
                    }
                    if devices.request != nil { ProgressView() }
                    if let failure = devices.failure { Text(failure.rawValue).foregroundStyle(.orange) }
                }
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(20)
                .controlSize(.large)
                .textFieldStyle(.roundedBorder)
                .textInputAutocapitalization(.never)
                .autocorrectionDisabled()
                .disabled(!owner.active || owner.busy || owner.retiring || devices.request != nil)
            }
            .background(Palette.canvas)
            .navigationTitle(devices.verification == nil ? panel.id : "Verify SAS")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("Cancel") { devices.cancelPanel() }
                        .foregroundStyle(Palette.accent)
                        .disabled(devices.verification != nil || devices.request != nil)
                }
            }
        }
        .interactiveDismissDisabled(devices.request != nil || devices.verification != nil)
        .onDisappear {
            credential = ""
            hostHint = ""
            url = ""
            certPin = ""
        }
    }
}
