// The console in a real window that is never ordered in: what the pictures of
// single views cannot show is whether the split view fits its window.
import AppKit
import SwiftUI
import Testing

@testable import OploadApp
@testable import OploadKit

private struct NoAgent: AgentTransport, AgentStarter {
    func send(_ request: AgentRequest, timeout: Duration) async throws -> AgentReply { throw AgentError.notRunning }
    func startAgent() async throws -> StartResult {
        StartResult(ok: false, errorCode: .appMissing, error: "opload cannot find the 1Password app in Applications")
    }
}

@MainActor
private func splitView(in view: NSView) -> NSSplitView? {
    view as? NSSplitView ?? view.subviews.lazy.compactMap { splitView(in: $0) }.first
}

@MainActor
@Test(arguments: ConsoleScreen.allCases, [false, true])
func consoleFitsItsWindow(screen: ConsoleScreen, withBanner: Bool) async throws {
    let paths = Paths { throw AgentError.notRunning }
    let monitor = AgentMonitor(transport: NoAgent(), starter: NoAgent(), paths: paths)
    if withBanner { await monitor.load() }
    // Else three of the screens only say that the log is being read.
    monitor.setVisible(.console, true)
    await monitor.poll()
    #expect(monitor.hasFullAuditHistory)
    let router = ConsoleRouter()
    router.screen = screen
    let window = NSWindow(
        contentRect: .zero, styleMask: [.titled, .resizable, .fullSizeContentView], backing: .buffered, defer: false)
    window.isReleasedWhenClosed = false
    let models = ConsoleModels(monitor: monitor, router: router)
    window.contentViewController = NSHostingController(
        rootView: ConsoleView(models: models).environment(monitor).environment(router).environment(LoadedPaths(paths: paths)))
    defer { window.contentViewController = nil }
    window.setContentSize(NSSize(width: 1100, height: 800))
    // The split view takes its columns' least height a moment after the first layout.
    for _ in 0..<6 {
        window.layoutIfNeeded()
        try await Task.sleep(for: .milliseconds(50))
    }
    let content = try #require(window.contentView)
    let split = try #require(splitView(in: content))
    let frame = split.convert(split.bounds, to: content)
    #expect(frame.height <= content.bounds.height && frame.minY >= 0, "\(frame) in \(content.bounds)")
}
