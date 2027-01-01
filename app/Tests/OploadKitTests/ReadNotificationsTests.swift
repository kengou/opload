// The owner of the read notifications over a real monitor and real log files in
// a temp directory, with a fake notification centre, preferences of their own
// and a clock that only moves when told to. Nothing is posted to the system.
import Foundation
import Synchronization
import Testing

@testable import OploadKit

private struct Post: Equatable {
    let identifier: String
    let title: String
}

@MainActor
private final class FakeCenter: NotificationCenterItem {
    var isInstalled = true
    var posts: [Post] = []
    /// What the system says now, and what a request leads to.
    var now = NotificationPermission.notAsked
    var answer = NotificationPermission.allowed
    /// Every call of a method, in order.
    var calls: [String] = []
    var isGated = false
    private var gate: CheckedContinuation<Void, Never>?

    var requests: Int { calls.count { $0 == "request" } }
    var titles: [String] { posts.map(\.title) }
    var isAsking: Bool { gate != nil }

    func permission() async -> NotificationPermission {
        calls.append("permission")
        return now
    }

    func requestPermission() async -> NotificationPermission {
        calls.append("request")
        if isGated {
            await withCheckedContinuation { gate = $0 }
        }
        now = answer
        return answer
    }

    func decide() {
        gate?.resume()
        gate = nil
    }

    func post(identifier: String, title: String, body: String) {
        calls.append("post")
        posts.append(Post(identifier: identifier, title: title))
    }

    func openSystemSettings() {
        calls.append("open")
    }
}

private struct NoLogin: LoginItem {
    var status: LoginItemStatus { .notFound }
    var isInstalled: Bool { false }
    func register() throws {}
    func unregister() throws {}
    func openSystemSettings() {}
}

@MainActor private func allowedCenter() -> FakeCenter {
    let center = FakeCenter()
    center.now = .allowed
    return center
}

/// Waits for what happens on its own; the limit only catches a hang.
@MainActor private func until(_ done: () -> Bool) async {
    let limit = ContinuousClock.now + .seconds(30)
    while !done(), ContinuousClock.now < limit {
        try? await Task.sleep(for: .milliseconds(5))
    }
    #expect(done())
}

private let start = RFC3339.date(from: "2026-12-30T09:00:00Z")!

private final class Time: Sendable {
    private let value = Mutex(start)
    var now: Date { value.withLock { $0 } }
    func set(_ date: Date) { value.withLock { $0 = date } }
}

/// The log directory, the preferences and the time: what a restart of the app
/// finds again.
private final class Machine {
    let root = FileManager.default.temporaryDirectory.appending(
        path: "opload-notify-\(UUID().uuidString)", directoryHint: .isDirectory)
    let suite = "opload-tests-\(UUID().uuidString)"
    let defaults: UserDefaults
    let time = Time()

    var directory: URL { root.appending(path: "audit", directoryHint: .isDirectory) }

    init(directory exists: Bool = true) throws {
        defaults = try #require(UserDefaults(suiteName: suite))
        try FileManager.default.createDirectory(at: exists ? directory : root, withIntermediateDirectories: true)
    }

    func append(
        _ item: String, ts: String = "2026-12-30T09:00:01Z", actor: String = "claude", day: String = "2026-12-30"
    ) throws {
        let line =
            #"{"v":2,"ts":""# + ts + #"","pid":1,"ppid":1,"pname":"zsh","user":"u","mode":"get","item":""# + item
            + #"","cached":true,"actor":""# + actor + #"","trace":"traced"}"# + "\n"
        let file = directory.appending(path: "access-\(day).log")
        if !FileManager.default.fileExists(atPath: file.path(percentEncoded: false)) {
            try Data().write(to: file)
        }
        let handle = try FileHandle(forWritingTo: file)
        defer { try? handle.close() }
        try handle.seekToEnd()
        try handle.write(contentsOf: Data(line.utf8))
    }

    deinit {
        defaults.removePersistentDomain(forName: suite)
        try? FileManager.default.removeItem(at: root)
    }
}

/// One run of the app: no Settings screen and no timer of the monitor, so that
/// the only sleeper on the clock is a window of the notifier.
@MainActor
private struct App {
    let agent = FakeTransport()
    let center: FakeCenter
    let clock = ManualClock()
    let monitor: AgentMonitor
    let notifications: ReadNotifications

    init(_ machine: Machine, center: FakeCenter = FakeCenter()) {
        self.center = center
        let paths = PathsInfo(
            runtimeDir: "/nonexistent", socket: "/nonexistent/agent.sock", agentLog: "/nonexistent/agent.log",
            profile: "/nonexistent/profile.env", settings: "/nonexistent/agent.env",
            auditDir: machine.directory.path(percentEncoded: false))
        let time: @Sendable () -> Date = { [clock = machine.time] in clock.now }
        monitor = AgentMonitor(
            transport: agent, starter: FakeStarter(), paths: Paths { paths }, clock: clock, timeZone: .gmt,
            now: time)
        notifications = ReadNotifications(
            center: center, monitor: monitor, defaults: machine.defaults, clock: clock, now: time)
    }

    /// The window that is running ends; its posts are there on return.
    func endWindow(posting count: Int) async {
        await clock.idle()
        clock.advance(by: .seconds(2))
        await until { center.posts.count >= count }
    }

    func switchOn() async {
        await notifications.setOn(true)
    }
}

@MainActor @Suite(.timeLimit(.minutes(1))) struct ReadNotificationsTests {
    @Test func offAtFirstNothingIsPostedAndNothingWatched() async throws {
        let machine = try Machine()
        try machine.append("BEFORE")
        let app = App(machine)
        await app.monitor.poll()
        try machine.append("WHILE_OFF")
        await app.monitor.poll()
        app.clock.advance(by: .seconds(5))
        #expect(!app.notifications.isOn)
        #expect(!app.notifications.isWatching)
        #expect(app.center.requests == 0)

        // Only what comes after the switch is named.
        machine.time.set(start.addingTimeInterval(10))
        await app.switchOn()
        #expect(app.notifications.isOn)
        #expect(app.notifications.isWatching)
        try machine.append("AFTER", ts: "2026-12-30T09:00:11Z")
        await app.monitor.poll()
        await app.endWindow(posting: 1)
        #expect(app.center.titles == ["claude read AFTER"])
    }

    @Test func switchingOnAsksOnce() async throws {
        let machine = try Machine()
        let app = App(machine)
        await app.switchOn()
        await app.switchOn()
        #expect(app.center.requests == 1)
        #expect(app.notifications.isOn)
        #expect(!app.notifications.isRefused)
        #expect(machine.defaults.bool(forKey: ReadNotifications.preferenceKey))
    }

    @Test(arguments: [NotificationPermission.refused, .notAsked])
    func withoutPermissionTheSwitchGoesBackOff(answer: NotificationPermission) async throws {
        let machine = try Machine()
        let app = App(machine)
        app.center.answer = answer
        await app.switchOn()
        #expect(!app.notifications.isOn)
        #expect(app.notifications.isRefused == (answer == .refused))
        #expect(!app.notifications.isWatching)
        #expect(!machine.defaults.bool(forKey: ReadNotifications.preferenceKey))
        app.notifications.openSystemSettings()
        #expect(app.center.calls.last == "open")
    }

    @Test func theSwitchShowsOnWhileTheUserIsAskedAndCanBeTakenBack() async throws {
        let machine = try Machine()
        let app = App(machine)
        app.center.isGated = true
        let asking = Task { await app.switchOn() }
        await until { app.center.isAsking }
        #expect(app.notifications.isOn)
        await app.notifications.setOn(false)
        app.center.decide()
        await asking.value
        #expect(!app.notifications.isOn)
        #expect(!app.notifications.isWatching)
        #expect(!machine.defaults.bool(forKey: ReadNotifications.preferenceKey))
    }

    // By the watch alone: nothing polls after the append.
    @Test func anAppendedReadIsPostedOnceAfterTheWindow() async throws {
        let machine = try Machine()
        try machine.append("BEFORE")
        let app = App(machine)
        await app.switchOn()
        await app.monitor.poll()
        try machine.append("NEW")
        await app.clock.idle()
        app.clock.advance(by: .milliseconds(1_999))
        for _ in 0..<100 { await Task.yield() }
        #expect(app.center.posts == [])
        app.clock.advance(by: .milliseconds(1))
        await until { !app.center.posts.isEmpty }
        #expect(app.center.posts == [Post(identifier: "reader.traced.claude", title: "claude read NEW")])
        await app.monitor.poll()
        app.clock.advance(by: .seconds(5))
        for _ in 0..<100 { await Task.yield() }
        #expect(app.center.posts.count == 1)
        #expect(app.agent.ops == ["status", "status"])
    }

    // Also the proof that no Settings screen is needed.
    @Test func afterARestartWithTheSwitchOnOnlyNewReadsArePosted() async throws {
        let machine = try Machine()
        let first = App(machine)
        await first.switchOn()
        await first.monitor.poll()
        try machine.append("FIRST_RUN")
        await first.monitor.poll()
        await first.endWindow(posting: 1)
        await first.notifications.setOn(false)
        machine.defaults.set(true, forKey: ReadNotifications.preferenceKey)

        // The same second as the old lines: only the baseline keeps them out.
        let second = App(machine, center: allowedCenter())
        #expect(second.notifications.isOn)
        await second.monitor.poll()
        #expect(second.notifications.isWatching)
        try machine.append("SECOND_RUN")
        await second.monitor.poll()
        await second.endWindow(posting: 1)
        #expect(second.center.titles == ["claude read SECOND_RUN"])
        #expect(second.center.requests == 0)
    }

    @Test func aLineAPollFindsWithoutAWatchIsPostedAndTheWatchSetUp() async throws {
        let machine = try Machine(directory: false)
        machine.defaults.set(true, forKey: ReadNotifications.preferenceKey)
        let app = App(machine, center: allowedCenter())
        await app.monitor.poll()
        #expect(!app.notifications.isWatching)
        try FileManager.default.createDirectory(at: machine.directory, withIntermediateDirectories: false)
        try machine.append("FOUND")
        await app.monitor.poll()
        #expect(app.notifications.isWatching)
        await app.endWindow(posting: 1)
        #expect(app.center.titles == ["claude read FOUND"])
    }

    @Test func thePollMovesTheWatchToTheNewDay() async throws {
        let machine = try Machine()
        try machine.append("OLD")
        let app = App(machine)
        await app.switchOn()
        await app.monitor.poll()
        machine.time.set(start.addingTimeInterval(86_400))
        try machine.append("A", ts: "2026-12-31T09:00:00Z", day: "2026-12-31")
        await app.monitor.poll()
        await app.endWindow(posting: 1)
        // No poll from here on: the event of the new day's file alone.
        try machine.append("B", ts: "2026-12-31T09:00:00Z", day: "2026-12-31")
        await app.endWindow(posting: 2)
        #expect(app.center.titles == ["claude read A", "claude read B"])
    }

    @Test func switchingOffDropsWhatWasCollected() async throws {
        let machine = try Machine()
        let app = App(machine)
        await app.switchOn()
        await app.monitor.poll()
        try machine.append("HELD")
        await app.monitor.poll()
        await app.clock.idle()
        await app.notifications.setOn(false)
        app.clock.advance(by: .seconds(10))
        for _ in 0..<100 { await Task.yield() }
        #expect(app.center.posts == [])
        #expect(!app.notifications.isWatching)
        #expect(!machine.defaults.bool(forKey: ReadNotifications.preferenceKey))
    }

    @Test func switchingOffDropsAPendingSummary() async throws {
        let machine = try Machine()
        let app = App(machine)
        await app.switchOn()
        await app.monitor.poll()
        // Ten notifications, then the first summary; the next one has to wait.
        for n in 1...11 {
            try machine.append("A", actor: "p\(n)")
            await app.monitor.poll()
            await app.endWindow(posting: n)
        }
        try machine.append("A", actor: "late")
        await app.monitor.poll()
        await app.clock.idle()
        app.clock.advance(by: .seconds(2))
        // What sleeps now is the next summary's timer.
        await app.clock.idle()
        #expect(app.center.posts.count == 11)
        app.center.posts = []
        await app.notifications.setOn(false)
        app.clock.advance(by: .seconds(60))
        for _ in 0..<100 { await Task.yield() }
        #expect(app.center.posts == [])
    }

    @Test func outsideABundleTheCentreIsNotAsked() async throws {
        let machine = try Machine()
        machine.defaults.set(true, forKey: ReadNotifications.preferenceKey)
        let center = FakeCenter()
        center.isInstalled = false
        let app = App(machine, center: center)
        await app.notifications.refreshPermission()
        await app.switchOn()
        app.notifications.openSystemSettings()
        await app.monitor.poll()
        try machine.append("A")
        await app.monitor.poll()
        app.clock.advance(by: .seconds(5))
        #expect(!app.notifications.isInstalled)
        #expect(!app.notifications.isOn)
        #expect(!app.notifications.isWatching)
        let settings = SettingsModel(
            monitor: app.monitor, cli: nil, loginItem: NoLogin(), notifications: app.notifications)
        #expect(!settings.screen(paths: nil).notifications.enabled)
        #expect(center.calls == [])
    }

    @Test func thePermissionIsReadAtStartAndAWithdrawalIsSaid() async throws {
        let machine = try Machine()
        machine.defaults.set(true, forKey: ReadNotifications.preferenceKey)
        let center = FakeCenter()
        center.now = .refused
        let app = App(machine, center: center)
        // Not read yet: the switch shows what was chosen, so it does not flicker.
        #expect(app.notifications.isOn)
        await until { app.notifications.isRefused }
        #expect(!app.notifications.isOn)
        #expect(!app.notifications.isWatching)

        // Allowed in System Settings: the choice was kept.
        center.now = .allowed
        await app.notifications.refreshPermission()
        #expect(!app.notifications.isRefused)
        #expect(app.notifications.isOn)
        await app.monitor.poll()
        #expect(app.notifications.isOn)
        center.now = .refused
        await app.notifications.refreshPermission()
        #expect(app.notifications.isRefused)
        #expect(!app.notifications.isOn)
        #expect(!app.notifications.isWatching)
        #expect(center.requests == 0)
    }

    // Allowed again in System Settings while no Settings screen exists.
    @Test(arguments: ["the app becomes active", "the popover opens"])
    func aPermissionGivenAgainResumesWithoutTheSettingsScreen(how: String) async throws {
        let machine = try Machine()
        try machine.append("BEFORE")
        machine.defaults.set(true, forKey: ReadNotifications.preferenceKey)
        let center = FakeCenter()
        center.now = .refused
        let app = App(machine, center: center)
        await until { app.notifications.isRefused }
        await app.monitor.poll()
        #expect(!app.notifications.isWatching)
        try machine.append("IN_THE_GAP")

        machine.time.set(start.addingTimeInterval(10))
        center.now = .allowed
        if how == "the popover opens" {
            app.monitor.setVisible(.popover, true)
        } else {
            await app.notifications.refreshPermission()
        }
        await until { app.notifications.isWatching }
        try #require(app.notifications.isWatching)
        try machine.append("LATER", ts: "2026-12-30T09:00:11Z")
        await app.monitor.poll()
        await app.endWindow(posting: 1)

        #expect(app.center.titles == ["claude read LATER"])
        #expect(app.center.requests == 0)
    }

    // Such as after the permission was reset: nothing can be posted.
    @Test func aSavedSwitchWithoutAPermissionShowsOffAndAsksNothing() async throws {
        let machine = try Machine()
        machine.defaults.set(true, forKey: ReadNotifications.preferenceKey)
        let app = App(machine)
        await until { !app.notifications.isOn }
        #expect(!app.notifications.isRefused)
        #expect(!app.notifications.hasFailed)
        #expect(!app.notifications.isWatching)
        #expect(app.center.requests == 0)

        await app.switchOn()
        #expect(app.center.requests == 1)
        #expect(app.notifications.isOn)
    }

    @Test func aRequestThatDecidesNothingSaysSo() async throws {
        let machine = try Machine()
        let app = App(machine)
        app.center.answer = .notAsked
        await app.switchOn()
        #expect(!app.notifications.isOn)
        #expect(app.notifications.hasFailed)
        #expect(!app.notifications.isRefused)
        // Becoming active does not take the sentence away.
        await app.notifications.refreshPermission()
        #expect(app.notifications.hasFailed)

        app.center.answer = .allowed
        await app.switchOn()
        #expect(app.notifications.isOn)
        #expect(!app.notifications.hasFailed)
    }

    // The directory event alone sets up the watch of the day's new file.
    @Test func aDirectoryEventSetsTheWatchUpAgain() async throws {
        let machine = try Machine()
        let app = App(machine)
        await app.switchOn()
        await app.monitor.poll()
        #expect(!app.notifications.isWatching)

        try machine.append("A")
        await app.endWindow(posting: 1)
        // Required: without the watch the next window would never open.
        try #require(app.notifications.isWatching)
        try machine.append("B")
        await app.endWindow(posting: 2)

        #expect(app.center.titles == ["claude read A", "claude read B"])
        #expect(app.agent.ops == ["status"])
    }

    @Test func theTextsSayWhatItIsNot() {
        #expect(ReadNotifications.title == "Notify when a secret is read")
        #expect(ReadNotifications.help.contains("not protection"))
        #expect(
            ReadNotifications.help
                == "One notification per program and burst, only while the app runs. The Audit log is the complete "
                + "list. This is a convenience, not protection: a program of yours can prevent it.")
        #expect(ReadNotifications.failedText == "Notifications could not be switched on. Try again.")
        #expect(
            ReadNotifications.refusedText
                == "Notifications are switched off for Opload in System Settings.")
    }
}
