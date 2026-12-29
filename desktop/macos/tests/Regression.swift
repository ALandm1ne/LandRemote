import AppKit
import Foundation

@MainActor final class TestWindow: ViewerWindow {
    var hasEnded = false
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
    @MainActor static func main() throws {
        signal(SIGPIPE, SIG_IGN)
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
            controller.retry(d)
            windows[0].fail()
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
            windows[0].fail()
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
