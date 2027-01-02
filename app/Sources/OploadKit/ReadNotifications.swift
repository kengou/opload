// The switch "Notify when a secret is read" and all that lives with it for as
// long as the app does: the preference, the permission, the notifier and the
// watch of the audit log. It asks the agent nothing.
import Foundation
import Observation

@MainActor @Observable
public final class ReadNotifications {
    public static let title = "Notify when a secret is read"
    public static let help =
        "One notification per program and burst, only while the app runs. The Audit log is the complete list. "
        + "This is a convenience, not protection: a program of yours can prevent it."
    public static let refusedText = "Notifications are switched off for Opload in System Settings."
    public static let failedText = "Notifications could not be switched on. Try again."
    static let preferenceKey = "notifyOnRead"

    /// As the system said it last; nil until it was read.
    private var permission: NotificationPermission?
    /// The preference.
    private var isWanted = false
    /// The user switched it on and the system asks.
    private var isAsking = false
    /// The last request ended without a decision.
    public private(set) var hasFailed = false
    /// Goes up with every flip of the switch: an older answer counts for nothing.
    @ObservationIgnored private var flips = 0

    @ObservationIgnored private let center: any NotificationCenterItem
    @ObservationIgnored private let monitor: AgentMonitor
    @ObservationIgnored private let defaults: UserDefaults
    @ObservationIgnored private let now: @Sendable () -> Date
    @ObservationIgnored private let notifier: ReadNotifier
    /// Exists while the switch is on; the notifier runs as long as it does.
    @ObservationIgnored private var watch: AuditWatch?

    public init(
        center: any NotificationCenterItem, monitor: AgentMonitor, defaults: UserDefaults,
        clock: any Clock<Duration> = ContinuousClock(), now: @escaping @Sendable () -> Date = { Date() }
    ) {
        self.center = center
        self.monitor = monitor
        self.defaults = defaults
        self.now = now
        notifier = ReadNotifier(center: center, clock: clock) { [weak monitor] in
            await monitor?.readAuditAppended() ?? []
        }
        monitor.beforeAuditPoll = { [weak self] in self?.follow($0) }
        monitor.surfaceOpened = { [weak self] in
            Task { await self?.refreshPermission() }
        }
        guard center.isInstalled else { return }
        isWanted = defaults.bool(forKey: Self.preferenceKey)
        apply()
        Task { await refreshPermission() }
    }

    /// The app runs from a bundle, so the switch can be used.
    public var isInstalled: Bool { center.isInstalled }
    /// On only where a notification can be posted, or while the user is asked.
    /// Until the permission is read it shows the choice, so as not to flicker.
    public var isOn: Bool { isAsking || isPosting }
    private var isPosting: Bool { isWanted && (permission ?? .allowed) == .allowed }
    /// The system does not let this app notify.
    public var isRefused: Bool { isInstalled && permission == .refused }
    var isWatching: Bool { watch?.isWatching == true }

    /// Switching on asks for the permission, and stays on only when it is given.
    public func setOn(_ on: Bool) async {
        guard isInstalled, on ? !isOn : (isOn || isWanted) else { return }
        flips += 1
        hasFailed = false
        guard on else {
            isAsking = false
            isWanted = false
            defaults.set(false, forKey: Self.preferenceKey)
            apply()
            return
        }
        let flip = flips
        isAsking = true
        let answer = await center.requestPermission()
        guard flip == flips else { return }
        isAsking = false
        permission = answer
        hasFailed = answer == .notAsked
        if answer == .allowed {
            isWanted = true
            defaults.set(true, forKey: Self.preferenceKey)
        }
        apply()
    }

    /// At start, whenever the app becomes active and when the popover or the
    /// console opens: it can be changed in System Settings. Never asks the user.
    public func refreshPermission() async {
        guard isInstalled, !isAsking else { return }
        let flip = flips
        let read = await center.permission()
        guard flip == flips else { return }
        permission = read
        if read != .notAsked { hasFailed = false }
        apply()
    }

    public func openSystemSettings() {
        guard isInstalled else { return }
        center.openSystemSettings()
    }

    /// Watches and announces while the switch is on, and only then.
    private func apply() {
        if !isPosting {
            stop()
        } else if watch == nil {
            start()
        }
    }

    /// Nothing read before now is told of.
    private func start() {
        notifier.start(at: now())
        monitor.afterAuditPoll = { [weak self] in self?.notifier.received($0) }
        watch = AuditWatch { [weak self] in
            guard let self else { return }
            notifier.hint()
            if let directory = monitor.auditDirectory { follow(directory) }
        }
        if let directory = monitor.auditDirectory { follow(directory) }
    }

    private func stop() {
        monitor.afterAuditPoll = nil
        notifier.stop()
        watch?.stop()
        watch = nil
    }

    /// Check each time: the directory, the file or the day may be another.
    private func follow(_ directory: URL) {
        watch?.watch(directory: directory, day: now())
    }
}
