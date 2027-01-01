// The system notifications, posted only on centers these tests make. Nothing is
// posted on the workspace's or the distributed center of this Mac.
import AppKit
import Foundation
import Testing

@testable import OploadKit

private let screenLocked = Notification.Name("com.apple.screenIsLocked")

@MainActor
private struct Rig {
    let agent = FakeTransport()
    let starter = FakeStarter()
    let workspace = NotificationCenter()
    let distributed = NotificationCenter()
    let monitor: AgentMonitor
    let events: SystemEvents

    init(sleepLimit: Duration = .seconds(2)) {
        monitor = AgentMonitor(
            transport: agent, starter: starter,
            paths: Paths {
                PathsInfo(
                    runtimeDir: "/nonexistent", socket: "/nonexistent/agent.sock", agentLog: "",
                    profile: "", settings: "", auditDir: "/nonexistent/audit")
            },
            clock: ManualClock(), timeZone: .gmt, now: { Date() })
        events = SystemEvents(
            monitor: monitor, workspace: workspace, distributed: distributed, sleepLimit: sleepLimit)
    }

    func sleep() {
        workspace.post(name: NSWorkspace.willSleepNotification, object: nil)
    }
}

/// The clear is out when `post` returns: no `await` between the two lines.
@Test @MainActor func sleepSendsTheClearBeforeItReturns() {
    let rig = Rig(sleepLimit: .seconds(30))

    rig.sleep()

    #expect(rig.agent.requests == [.clear(source: .sleep)])
    #expect(rig.agent.timeouts == [.seconds(30)])
}

@Test @MainActor func aStuckAgentDelaysTheSleepOnlyByTheLimit() async {
    let rig = Rig(sleepLimit: .milliseconds(200))
    rig.agent.hold("clear")
    defer { rig.agent.release("clear") }
    let clock = ContinuousClock()
    let start = clock.now

    rig.sleep()

    #expect(clock.now - start >= .milliseconds(200))
    #expect(clock.now - start < .seconds(30))
    await rig.agent.arrived("clear")
    #expect(rig.agent.count("clear") == 1)
}

@Test @MainActor func lockAndSessionSwitchSendTheirSource() async {
    let rig = Rig()

    rig.distributed.post(name: screenLocked, object: nil)
    await rig.agent.arrived("clear")
    rig.workspace.post(name: NSWorkspace.sessionDidResignActiveNotification, object: nil)
    await rig.agent.arrived("clear", count: 2)

    #expect(rig.agent.requests.filter { FakeTransport.op($0) == "clear" }
        == [.clear(source: .screenLock), .clear(source: .session)])
}

@Test @MainActor func displaySleepAndTheWrongCenterSendNothing() async {
    let rig = Rig()

    rig.workspace.post(name: NSWorkspace.screensDidSleepNotification, object: nil)
    rig.distributed.post(name: NSWorkspace.willSleepNotification, object: nil)
    rig.workspace.post(name: screenLocked, object: nil)
    rig.workspace.post(name: NSWorkspace.sessionDidResignActiveNotification, object: nil)
    await rig.agent.arrived("clear")

    #expect(rig.agent.requests.filter { FakeTransport.op($0) == "clear" } == [.clear(source: .session)])
}

@Test(arguments: [AgentError.notRunning, .incompatible, .timeout])
@MainActor func anEventWithNoUsableAgentStartsNothingAndShowsNothing(_ error: AgentError) async {
    let rig = Rig()
    rig.agent.script("clear", .failure(error))

    rig.sleep()
    // The poll that follows the event.
    await rig.agent.arrived("status")
    await rig.monitor.poll()

    #expect(rig.starter.calls.isEmpty)
    #expect(rig.monitor.lastActionError == nil)
    #expect(rig.monitor.state == .notRunning)
}

@Test @MainActor func anIgnoredClearShowsNothing() async {
    let rig = Rig()
    rig.agent.running(FakeTransport.status())
    var ignored = FakeTransport.reply()
    ignored.ignored = "clear_on is off"
    rig.agent.script("clear", .success(ignored))

    rig.sleep()
    await rig.agent.arrived("status")

    #expect(rig.monitor.lastActionError == nil)
}

@Test @MainActor func theObserversGoWithTheObject() {
    let agent = FakeTransport()
    let center = NotificationCenter()
    var events: SystemEvents? = SystemEvents(transport: agent, workspace: center, distributed: center)
    _ = events
    events = nil

    center.post(name: NSWorkspace.willSleepNotification, object: nil)

    #expect(agent.requests.isEmpty)
}

/// Records how it is asked to observe, and observes nothing.
private final class RecordingCenter: DistributedNotificationCenter, @unchecked Sendable {
    nonisolated(unsafe) var observed: [(NSNotification.Name?, SuspensionBehavior)] = []

    override func addObserver(
        _ observer: Any, selector: Selector, name: NSNotification.Name?, object: String?,
        suspensionBehavior: SuspensionBehavior
    ) {
        observed.append((name, suspensionBehavior))
    }

    override func removeObserver(_ observer: Any) {}
}

/// A menu bar app is hardly ever active, and the distributed center holds back
/// what an inactive app is sent unless it is asked not to.
@Test func theScreenLockIsDeliveredAtOnce() {
    let center = RecordingCenter()

    let events = SystemEvents(transport: FakeTransport(), workspace: NotificationCenter(), distributed: center)

    withExtendedLifetime(events) {
        #expect(center.observed.map(\.0) == [screenLocked])
        #expect(center.observed.map(\.1) == [.deliverImmediately])
    }
}
