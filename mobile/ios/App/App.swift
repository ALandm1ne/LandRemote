import SwiftUI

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

private struct Workbench: View {
    @Environment(\.scenePhase) private var phase
    @Environment(\.horizontalSizeClass) private var size
    @StateObject private var owner = SceneOwner()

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
        .onDisappear { owner.change(.inactive) }
    }

    private var connection: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 16) {
                Label("Paired computer", systemImage: "desktopcomputer")
                    .font(.headline)
                TextField("Peer ID", text: $owner.peer)
                TextField("Profile ID (optional)", text: $owner.profile)
                Toggle("Prefer 60 fps", isOn: $owner.prefer60)
                Label(owner.path.label, systemImage: owner.path.permitsLAN ? "wifi" : "network")
                    .foregroundStyle(.secondary)
                Text(condition)
                    .font(.footnote)
                    .foregroundStyle(.secondary)
                    .fixedSize(horizontal: false, vertical: true)
                Button(action: owner.connect) {
                    Text(owner.retiring ? "Closing…" : "Connect read-only")
                        .fontWeight(.semibold)
                        .frame(maxWidth: .infinity, minHeight: 44)
                }
                .buttonStyle(.borderedProminent)
                .disabled(!owner.canConnect)
            }
            .textFieldStyle(.roundedBorder)
            .textInputAutocapitalization(.never)
            .autocorrectionDisabled()
            .disabled(owner.busy || owner.retiring)
            .padding(16)
            .background(Palette.surface, in: RoundedRectangle(cornerRadius: 12))
        }
        .scrollDismissesKeyboard(.interactively)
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
                        VStack(spacing: 12) {
                            Image(systemName: "display")
                                .font(.system(size: 44, weight: .light))
                                .foregroundStyle(Palette.accent)
                            Text("View a paired computer").font(.title3.weight(.semibold))
                            Text("Choose a peer in the sidebar to begin.").foregroundStyle(.secondary)
                        }
                        .allowsHitTesting(false)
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
