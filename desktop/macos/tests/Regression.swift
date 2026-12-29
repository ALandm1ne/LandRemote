import AppKit
import Foundation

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
    static func checkDeviceSelection() {
        let first = Device(id: "a", name: "PC", since: 2)
        let second = Device(id: "b", name: "PC", since: 1)
        let replacement = Device(id: "c", name: "PC", since: 3)
        precondition(resolvedDevice(nil, in: [first, second])?.id == first.id)
        precondition(resolvedDevice(second.id, in: [first, second])?.id == second.id)
        precondition(resolvedDevice(second.id, in: [first])?.id == first.id)
        precondition(resolvedDevice(second.id, in: [replacement, first])?.id == replacement.id)
        precondition(resolvedDevice(first.id, in: []) == nil)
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
    }

    @MainActor static func main() throws {
        signal(SIGPIPE, SIG_IGN)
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
        print("Session mode, decode recovery, first presentation timeout and bounded queue checks passed")
    }
}
