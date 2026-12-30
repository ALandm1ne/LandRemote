import AppKit
import Foundation
import SwiftUI

@MainActor final class TestWindow: ViewerWindow {
    var hasEnded = false
    var connectionChanged: ((Bool) -> Void)?
    var disconnected: (() -> Void)?
    var closed: (() -> Void)?
    var reveals = 0
    func show() { reveals += 1 }
    func close() { closed?() }
    func fail() {
        hasEnded = true
        disconnected?()
    }
}

@main struct Regression {
    static func checkInvites() throws {
        struct Vector: Decodable {
            let name, text: String
            let id, code: String?
        }
        struct Corpus: Decodable {
            let valid, invalid: [Vector]
        }
        // test.sh runs the binary from the repository root.
        let url = URL(fileURLWithPath: "internal/assist/testdata/invite-v1.json")
        let corpus = try JSONDecoder().decode(Corpus.self, from: Data(contentsOf: url))
        precondition(!corpus.valid.isEmpty && !corpus.invalid.isEmpty)
        for vector in corpus.valid {
            let invite = AssistInviteParser.parse(vector.text)
            precondition(invite != nil && invite?.deviceID == vector.id && invite?.code == vector.code, vector.name)
        }
        for vector in corpus.invalid {
            precondition(AssistInviteParser.parse(vector.text) == nil, vector.name)
        }
        let id = "001234567"
        let expected = AssistInvite(deviceID: id, code: "ABCD2345")
        let text = "【LandRemote】\n设备 ID：001-234-567\n验证码: abcd-23 45\n请及时使用\nlandremote://assist?id=976035642&code=ZZZZ2345"
        precondition(AssistInviteParser.parse(text) == expected)
        precondition(AssistInviteParser.parse("\n【LandRemote】\r\nID:001 234 567\n设备验证码：ABCD2345\n") == expected)
        for invalid in [
            "", "\u{0}\u{1}", "【网易UU远程】\nID:001234567\n验证码:ABCD2345",
            "【LandRemote】\nID:001234567\nhttps://host.test/?code=ABCD2345",
            "【LandRemote】\nID:0012345678\n验证码:ABCD2345",
            "【LandRemote】\nID:001234567\n验证码:ABCD2345\u{0}",
            text + "\n设备ID:111222333", text + "\n设备验证码:ZZZZ2345",
        ] {
            precondition(AssistInviteParser.parse(invalid) == nil)
        }
        precondition(AssistInviteParser.formatID(id) == "001 234 567")
        var form = AssistForm()
        precondition(form.applyClipboard(text, changeCount: 1))
        precondition(form.autofilled && form.invite == expected && form.deviceID == "001 234 567")
        func unexpectedRead() -> String? { fatalError("unchanged clipboard was read again") }
        precondition(!form.applyClipboard(unexpectedRead(), changeCount: 1))
        form.code = "zzzz-2345"
        precondition(!form.autofilled && form.code == "ZZZZ2345")
        precondition(!form.applyClipboard(text, changeCount: 1))
        precondition(!form.applyClipboard(text, changeCount: 2) && form.code == "ZZZZ2345")
        form.selectRecent("976035642")
        precondition(form.deviceID == "976 035 642" && form.invite == nil && form.code.isEmpty)
        form.clearCode()
        precondition(!form.applyClipboard(unexpectedRead(), changeCount: 2))
        precondition(!form.applyClipboard(nil, changeCount: 3))
        precondition(!form.applyClipboard(unexpectedRead(), changeCount: 3))
        precondition(form.applyClipboard(text, changeCount: 4))
        form.clearCode()
        precondition(!form.applyClipboard(unexpectedRead(), changeCount: 4))
        precondition(!form.autofilled && form.invite == nil)
    }

    static func checkRecents(_ defaults: UserDefaults) {
        let ids = (1...8).map { "00000000" + String($0) }
        var store = AssistRecentStore(defaults: defaults)
        precondition(store.ids.isEmpty)
        for id in ids { store.record(id) }
        precondition(store.ids == Array(ids.suffix(6).reversed()))
        store.record(ids[4])
        store.record(ids[4])
        store.record("ABCD2345")
        store.record("001234567 ABCD2345")
        store.record("９７６035642")
        let ordered = [ids[4], ids[7], ids[6], ids[5], ids[3], ids[2]]
        precondition(store.ids == ordered && AssistRecentStore(defaults: defaults).ids == ordered)
        precondition(defaults.stringArray(forKey: AssistRecentStore.key) == ordered)
        store.remove(ids[4])
        precondition(AssistRecentStore(defaults: defaults).ids == Array(ordered.dropFirst()))
        defaults.set(["invalid-record", ids[2], ids[2], ids[7]], forKey: AssistRecentStore.key)
        store = AssistRecentStore(defaults: defaults)
        precondition(store.ids == [ids[2], ids[7]])
        precondition(defaults.stringArray(forKey: AssistRecentStore.key) == store.ids)
        store.clear()
        precondition(store.ids.isEmpty && defaults.object(forKey: AssistRecentStore.key) == nil)
    }

    @MainActor static func checkAssistSession(_ defaults: UserDefaults) {
        let invite = AssistInvite(deviceID: "976035642", code: "ABCD2345")
        let paired = Device(id: String(repeating: "a", count: 64), name: "Windows", since: 1)
        let signal = AssistSignal()
        var windows = [TestWindow]()
        var modes = [SessionMode]()
        let controller = Controller(recent: AssistRecentStore(defaults: defaults)) { device, mode, launch in
            precondition(device.id == invite.deviceID && launch?.code == invite.code)
            precondition(launch?.address == "" && launch?.pin == "")
            let window = TestWindow()
            windows.append(window)
            modes.append(mode)
            return window
        }
        precondition(!controller.assist(invite, mode: .control, signal: signal))
        controller.builtinAssist = true
        controller.busy = true
        precondition(!controller.assist(invite, mode: .watch, signal: signal))
        controller.busy = false
        controller.pending = Response(status: "verify")
        precondition(!controller.assist(invite, mode: .watch, signal: signal))
        controller.pending = nil
        precondition(controller.assist(invite, mode: .watch, signal: signal))
        precondition(controller.session?.assisting == true && controller.session?.status == "连接中")
        controller.connect(paired, mode: .control)
        precondition(!controller.assist(invite, mode: .control, signal: signal))
        precondition(modes == [.watch] && controller.recent.ids.isEmpty)
        windows[0].fail()
        precondition(controller.session?.retryMode == nil && controller.recent.ids.isEmpty)
        controller.closeAssist()
        precondition(controller.viewing == nil)
        precondition(controller.assist(invite, mode: .control, signal: signal))
        windows[0].connectionChanged?(true)
        precondition(controller.recent.ids.isEmpty)
        windows[1].connectionChanged?(true)
        precondition(controller.session?.status == "查看中" && modes == [.watch, .control])
        precondition(controller.recent.ids == [invite.deviceID])
        controller.closeAssist()
        precondition(controller.session == nil)
    }

    static func checkViewerLaunch() throws {
        let device = Device(id: "976035642", name: "Windows", since: 0)
        let code = "ABCD2345"
        let pin = String(repeating: "b", count: 64)
        var signal = AssistSignal(custom: true, address: " wss://signal.example.test:8443/v1/ws ", pin: pin)
        guard let custom = signal.launch(code: code, builtin: true) else { fatalError("valid custom signal") }
        precondition(custom.address == "wss://signal.example.test:8443/v1/ws" && custom.pin == pin)
        for mode in [SessionMode.control, .watch] {
            let launch = try ViewerLaunch(device: device, mode: mode, assist: custom, rate: 40, codec: "hevc444")
            precondition(launch.arguments == ["assist-" + mode.rawValue, device.id, "40", "h264"])
            precondition(launch.preamble.last == 10 && launch.preamble.filter { $0 == 10 }.count == 1)
            let body = try JSONDecoder().decode([String: String].self, from: launch.preamble)
            precondition(body == ["code": code, "pin": pin, "address": custom.address])
        }
        signal.pin = "sha256:invalid"
        precondition(signal.launch(code: code, builtin: true) == nil)
        signal.pin = "sha256:" + pin
        precondition(signal.problem(builtin: true) == nil)
        for url in ["", "ws://host.test", "wss://user@host.test", "wss://host.test:0", "wss://host.test?query", "wss://host.test/misc"] {
            signal.address = url
            precondition(signal.launch(code: code, builtin: true) == nil)
        }
        signal.custom = false
        let builtin = signal.launch(code: code, builtin: true)
        precondition(builtin?.address == "" && builtin?.pin == "")
        let peer = Device(id: String(repeating: "f", count: 64), name: "paired", since: 0)
        let paired = try ViewerLaunch(device: peer, mode: .watch, assist: nil, rate: 20, codec: "hevc")
        precondition(paired.arguments == ["watch", "20", "hevc"] && paired.preamble == Data(peer.id.utf8))
        let bad = try? ViewerLaunch(device: peer, mode: .watch, assist: custom, rate: 20, codec: "h264")
        precondition(bad == nil)
        let error = Stream.failureMessage("viewer: assist_config " + code, assisting: true)
        precondition(error.contains("信令") && !error.contains(code))
    }

    static func checkPreferences() throws {
        precondition(Appearance.allCases.map(\.rawValue) == ["system", "light", "dark"])
        precondition(Appearance.system.scheme == nil && Appearance.light.scheme == .light && Appearance.dark.scheme == .dark)
        precondition([Theme.smallRadius, Theme.radius, Theme.cardRadius, Theme.largeRadius] == [5, 7, 10, 12])
        precondition(Set(LANQuality.choices.map { $0.0 }) == Set([0, 20, 40, 65]))
        for rate in [0, 20, 40, 65] { precondition(LANQuality.validated(rate) == rate) }
        precondition(LANQuality.validated(-1) == 20 && LANQuality.validated(35) == 20)
        precondition(VideoDecoder.offer(preference: "auto", best: "hevc444") == "hevc444")
        precondition(VideoDecoder.offer(preference: "hevc444", best: "hevc") == "hevc")
        precondition(VideoDecoder.offer(preference: "hevc", best: "hevc444") == "hevc")
        precondition(VideoDecoder.offer(preference: "hevc", best: "h264") == "h264")
        precondition(VideoDecoder.offer(preference: "h264", best: "hevc444") == "h264")
        let config = VideoConfig(configId: 1, epoch: "1", codec: "hevc", chroma: "4:4:4",
                                 framing: "annexb", bitDepth: 8, maxAU: 1024)
        precondition(config.accepted(by: "hevc444") && !config.accepted(by: "hevc") && !config.accepted(by: "h264"))
        let raw = """
            {"fps":59.9,"bitrateKbps":12300,"rttMs":18,"effectiveFpsCap":60,"requestedFpsCap":60,
             "requestedBitrateMbps":20,"droppedFrames":2,"pipeDrops":3,"capturePath":"WGC"}
            """
        var stats = try JSONDecoder().decode(LinkStats.self, from: Data(raw.utf8))
        stats.actualFormat = config.label
        let hud = stats.hudText(peakFPS: 60, renderMS: nil, queueDrops: 0, unavailableSwaps: 0)
        for field in ["60 FPS", "12.3 Mbps", "RTT 18 ms", "HEVC 4:4:4", "上游 2", "管道 3"] {
            precondition(hud.contains(field), field)
        }
    }

    static func checkDeviceSelection() {
        let first = Device(id: "a", name: "PC", since: 2)
        let second = Device(id: "b", name: "PC", since: 1)
        let replacement = Device(id: "c", name: "PC", since: 3)
        precondition(resolvedDevice(nil, in: [first, second])?.id == first.id)
        precondition(resolvedDevice(second.id, in: [first, second])?.id == second.id)
        precondition(resolvedDevice(second.id, in: [first])?.id == first.id)
        precondition(resolvedDevice(second.id, in: [replacement, first])?.id == replacement.id)
        precondition(resolvedDevice(first.id, in: []) == nil)
        var navigation = WorkspaceNavigation()
        navigation.refresh([first, second])
        precondition(navigation.page == .devices && navigation.selectedID == first.id)
        navigation.select(second.id)
        for page in [WorkspaceNavigation.Page.assist, .settings, .pairing] {
            navigation.page = page
            navigation.refresh([replacement, second])
            precondition(navigation.page == page && navigation.selectedID == second.id)
        }
        navigation.refresh([first])
        precondition(navigation.selectedID == first.id)
        navigation.refresh([])
        precondition(navigation.selectedID == nil)
    }

    static func checkSignalPairing() throws {
        let decoder = JSONDecoder()
        let oss = try decoder.decode(Response.self, from: Data(#"{"status":"ready","local":"mac"}"#.utf8))
        precondition(oss.builtinSignal == nil && oss.builtinSignalHost == nil)
        let beta = try decoder.decode(
            Response.self,
            from: Data(#"{"status":"ready","local":"mac","builtinSignal":true,"builtinSignalHost":"signal.example.test:8443"}"#.utf8)
        )
        precondition(beta.builtinSignal == true && beta.builtinSignalHost == "signal.example.test:8443")

        var form = PairingForm()
        precondition(form.mode == "direct" && !form.usesBuiltinSignal(true))
        form.mode = "wss"
        precondition(form.usesBuiltinSignal(true) && !form.usesBuiltinSignal(false))
        precondition(form.request(builtinSignal: true) == nil)
        form.code = "fixture"
        precondition(form.request(builtinSignal: true)?["address"] == "")
        precondition(form.request(builtinSignal: false) == nil)
        form.customSignal = true
        form.server = "   "
        precondition(form.request(builtinSignal: true) == nil)
        form.server = "wss://custom.example.test"
        form.pin = "custom-pin"
        form.token = "custom-token"
        let custom = form.request(builtinSignal: true)
        precondition(custom?["address"] == form.server && custom?["pin"] == form.pin && custom?["token"] == form.token)
        form.customSignal = false
        precondition(form.request(builtinSignal: false) == custom)
        let builtin = form.request(builtinSignal: true)
        precondition(builtin?["address"] == "" && builtin?["pin"] == "" && builtin?["token"] == "")
        form.mode = "direct"
        form.address = "192.0.2.1"
        let direct = form.request(builtinSignal: true)
        precondition(direct?["address"] == form.address && direct?["pin"] == "" && direct?["token"] == "")
        form.mode = "unknown"
        precondition(form.request(builtinSignal: false) == nil)
        form.mode = "direct"
        form.code = " \n"
        precondition(form.request(builtinSignal: false) == nil)
    }

    @MainActor static func main() throws {
        signal(SIGPIPE, SIG_IGN)
        try checkInvites()
        try checkViewerLaunch()
        try checkPreferences()
        let suite = "landremote.regression." + UUID().uuidString
        guard let defaults = UserDefaults(suiteName: suite) else { fatalError("test suite unavailable") }
        defer { defaults.removePersistentDomain(forName: suite) }
        checkRecents(defaults)
        checkAssistSession(defaults)
        let saved = defaults.persistentDomain(forName: suite) ?? [:]
        precondition(saved.count == 1 && saved[AssistRecentStore.key] as? [String] == ["976035642"])
        checkDeviceSelection()
        try checkSignalPairing()
        for mode in [SessionMode.watch, .control] {
            let d = Device(id: "fixture", name: "peer", since: 1)
            var windows = [TestWindow]()
            var modes = [SessionMode]()
            let controller = Controller { _, chosen in
                let window = TestWindow()
                windows.append(window)
                modes.append(chosen)
                return window
            }
            controller.busy = true
            controller.connect(d, mode: mode)
            controller.busy = false
            controller.pending = Response(status: "verify")
            controller.connect(d, mode: mode)
            precondition(windows.isEmpty)
            controller.pending = nil
            controller.connect(d, mode: mode)
            precondition(controller.session?.status == "连接中")
            windows[0].connectionChanged?(true)
            precondition(controller.session?.status == "查看中")
            windows[0].connectionChanged?(false)
            precondition(controller.session?.status == "连接中")
            controller.retry(d)
            windows[0].fail()
            precondition(controller.session?.status == "已断开")
            controller.busy = true
            controller.retry(d)
            controller.busy = false
            controller.pending = Response(status: "verify")
            controller.retry(d)
            controller.pending = nil
            controller.reveal()
            precondition(windows[0].reveals == 1 && modes == [mode])
            controller.retry(d)
            precondition(modes == [mode, mode])
            windows[0].connectionChanged?(true)
            windows[0].fail()
            precondition(controller.session?.status == "连接中")
            precondition(controller.session?.ended == false)
            windows[1].close()
            precondition(controller.viewing == nil)
            var session = ViewerSession(deviceID: "fixture", mode: mode)
            precondition(session.retryMode == nil)
            session.ended = true
            precondition(session.retryMode == mode)
            precondition(session.retryMode?.rawValue == (mode == .watch ? "watch" : "control"))
        }
        precondition(modifierUsages([.control, .option, .shift]) == [224, 225, 226])
        let right = NSEvent.ModifierFlags(rawValue: 0x2000 | 0x04 | 0x40)
        precondition(modifierUsages([right, .control, .option, .shift]) == [228, 229, 230])
        precondition(modifierUsages([.command, .control]).isEmpty)
        var state = DecodeRecovery()
        precondition(!state.complete(submitted: true, hasImage: false))
        precondition(state.waiting && state.failures == 1)
        precondition(!state.complete(submitted: false, hasImage: true))
        precondition(state.waiting && state.failures == 2)
        precondition(!state.complete(submitted: true, hasImage: false))
        precondition(state.failed)
        state = DecodeRecovery()
        precondition(state.complete(submitted: true, hasImage: true))
        precondition(!state.waiting && state.failures == 0)
        var timer = FirstFrameTimer()
        precondition(timer.tick(waiting: true, now: 1) == .none)
        precondition(timer.tick(waiting: true, now: 4) == .request)
        precondition(timer.tick(waiting: true, now: 5) == .none)
        precondition(timer.tick(waiting: false, now: 12) == .none)
        precondition(timer.tick(waiting: true, now: 15) == .none)
        precondition(timer.tick(waiting: true, now: 26) == .timeout)
        let pump = VideoPump(frame: { _ in }, request: {}, failure: { _ in })
        pump.setGeneration(1)
        var delivered = 0
        pump.ifCurrent(1) { delivered += 1 }
        pump.setGeneration(2)
        pump.ifCurrent(1) { fatalError("stale decode callback") }
        pump.ifCurrent(2) { delivered += 1 }
        precondition(delivered == 2)
        let queue = BoundedQueue("test.bounded", capacity: 1)
        let block = DispatchSemaphore(value: 0)
        let done = DispatchSemaphore(value: 0)
        precondition(queue.submit { block.wait() })
        precondition(!queue.submit { fatalError("overflow accepted") })
        queue.finish { done.signal() }
        block.signal()
        precondition(done.wait(timeout: .now() + 3) == .success)
        // A helper that writes more than a pipe buffer before exiting must
        // not deadlock receive(). Only the bounded diagnostic tail is needed.
        let stream = Stream()
        let drained = DispatchSemaphore(value: 0)
        stream.onFailure = { text in
            precondition(text.contains("正在共享"), "missing final diagnostic")
            drained.signal()
        }
        try stream.start(Device(id: String(repeating: "a", count: 64), name: "test", since: 1), mode: .watch)
        precondition(drained.wait(timeout: .now() + 8) == .success)
        stream.stop()
        stream.stop()
        for mode in [SessionMode.watch, .control] {
            let helper = Stream()
            let exited = DispatchSemaphore(value: 0)
            helper.onFailure = { text in
                precondition(text.contains("协助验证失败") && !text.contains("ABCD2345"))
                exited.signal()
            }
            let payload = AssistLaunch(code: "ABCD2345", address: "", pin: "")
            try helper.start(Device(id: "976035642", name: "test", since: 0), mode: mode, assist: payload)
            precondition(exited.wait(timeout: .now() + 8) == .success)
            helper.stop()
        }
        print("Workbench, assistance, viewer, decode recovery and bounded queue checks passed")
    }
}
