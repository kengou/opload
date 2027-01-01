// The documented system notifications after which the agent should forget: screen
// lock, another user's session, sleep. Display sleep alone is none of them. The
// app is the only one that can send this before a sleep.
import AppKit
import Foundation

/// Keep the one instance for the app's lifetime: the observers go with it.
public final class SystemEvents: NSObject, Sendable {
    private static let screenIsLocked = Notification.Name("com.apple.screenIsLocked")

    private let transport: any AgentTransport
    private let sleepLimit: Duration
    private let onSent: @Sendable () -> Void

    /// `onSent` runs after each event's request, however that went.
    public init(
        transport: any AgentTransport,
        workspace: NotificationCenter = NSWorkspace.shared.notificationCenter,
        distributed: NotificationCenter = DistributedNotificationCenter.default(),
        sleepLimit: Duration = .seconds(2),
        onSent: @escaping @Sendable () -> Void = {}
    ) {
        self.transport = transport
        self.sleepLimit = sleepLimit
        self.onSent = onSent
        super.init()

        workspace.addObserver(
            self, selector: #selector(willSleep), name: NSWorkspace.willSleepNotification, object: nil)
        workspace.addObserver(
            self, selector: #selector(sessionResigned), name: NSWorkspace.sessionDidResignActiveNotification,
            object: nil)
        if let center = distributed as? DistributedNotificationCenter {
            // Otherwise it waits until the app is active, which a menu bar app
            // hardly ever is.
            center.addObserver(
                self, selector: #selector(screenLocked), name: Self.screenIsLocked, object: nil,
                suspensionBehavior: .deliverImmediately)
        } else {
            distributed.addObserver(self, selector: #selector(screenLocked), name: Self.screenIsLocked, object: nil)
        }
    }

    /// Sends through the monitor's transport and has it poll afterwards.
    @MainActor
    public convenience init(
        monitor: AgentMonitor,
        workspace: NotificationCenter = NSWorkspace.shared.notificationCenter,
        distributed: NotificationCenter = DistributedNotificationCenter.default(),
        sleepLimit: Duration = .seconds(2)
    ) {
        self.init(
            transport: monitor.transport, workspace: workspace, distributed: distributed, sleepLimit: sleepLimit
        ) { [weak monitor] in
            Task { @MainActor in await monitor?.poll() }
        }
    }

    /// The Mac sleeps once this returns, so it waits for the request, but never
    /// longer than the limit. Nothing here may need the main thread: it is this one.
    @objc private func willSleep() {
        let done = DispatchSemaphore(value: 0)
        let transport = transport
        let limit = sleepLimit
        Task.detached(priority: .userInitiated) {
            _ = try? await transport.send(.clear(source: .sleep), timeout: limit)
            done.signal()
        }
        _ = done.wait(timeout: .now() + limit / .seconds(1))
        onSent()
    }

    @objc private func sessionResigned() {
        forget(.session)
    }

    @objc private func screenLocked() {
        forget(.screenLock)
    }

    private func forget(_ source: ClearSource) {
        Task { [transport, onSent] in
            _ = try? await transport.send(.clear(source: source))
            onSent()
        }
    }
}
