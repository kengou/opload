// The Settings screen's state against a fake `opload` script, a fake agent and a
// fake login item. No test runs a real `opload` or touches a real login item.
import Foundation
import Testing

@testable import OploadKit

// MARK: - Fakes

/// A bundle under /tmp whose helper keeps each key in a file beside it and
/// records its arguments, one call a line. `get` answers as the real command:
/// for an unset key exit 1, nothing on stdout, one line on stderr.
private struct FakeConfig {
    let root: URL
    let cli: EmbeddedCLI

    init(_ values: [String: String] = [:]) throws {
        root = URL(filePath: "/tmp/opl-\(UUID().uuidString.prefix(8)).app", directoryHint: .isDirectory)
        let helpers = root.appending(path: "Contents/Helpers")
        try FileManager.default.createDirectory(
            at: helpers, withIntermediateDirectories: true, attributes: [.posixPermissions: 0o700])
        let script = """
            #!/bin/sh
            cd '\(root.path(percentEncoded: false))' || exit 9
            echo "$*" >> calls
            while [ -e "hold-$2" ]; do sleep 0.01; done
            if [ -e "broken-$2" ]; then cat "broken-$2" >&2; exit 1; fi
            case "$2" in
            get) if [ -e "key-$3" ]; then cat "key-$3"; else echo "$3 is not set in /nonexistent/agent.env" >&2; exit 1; fi ;;
            set) printf '%s\\n' "$4" > "key-$3" ;;
            unset) rm -f "key-$3" ;;
            esac
            """
        let helper = helpers.appending(path: "opload")
        try Data(script.utf8).write(to: helper)
        try FileManager.default.setAttributes(
            [.posixPermissions: 0o700], ofItemAtPath: helper.path(percentEncoded: false))
        cli = EmbeddedCLI(bundle: try #require(Bundle(url: root)), timeout: .seconds(60))
        for (key, value) in values {
            try Data((value + "\n").utf8).write(to: root.appending(path: "key-\(key)"))
        }
    }

    /// Every later `get` or `set` fails with `message`.
    func fail(_ command: String, _ message: String) throws {
        try Data((message + "\n").utf8).write(to: root.appending(path: "broken-\(command)"))
    }

    func repair(_ command: String) throws {
        try FileManager.default.removeItem(at: root.appending(path: "broken-\(command)"))
    }

    /// `get` or `set` waits, once recorded, until `release`.
    func hold(_ command: String) throws {
        try Data().write(to: root.appending(path: "hold-\(command)"))
    }

    func release(_ command: String, after delay: Duration = .zero) {
        let file = root.appending(path: "hold-\(command)")
        Task {
            try? await Task.sleep(for: delay)
            try? FileManager.default.removeItem(at: file)
        }
    }

    /// Returns once `count` calls were recorded, or after half a minute.
    func called(_ count: Int) async throws {
        let limit = ContinuousClock.now + .seconds(30)
        while calls.count < count, ContinuousClock.now < limit {
            try await Task.sleep(for: .milliseconds(10))
        }
    }

    var calls: [String] {
        let text = (try? String(contentsOf: root.appending(path: "calls"), encoding: .utf8)) ?? ""
        return text.split(separator: "\n").map(String.init)
    }

    var writes: [String] { calls.filter { !$0.hasPrefix("config get ") } }

    func remove() {
        try? FileManager.default.removeItem(at: root)
    }
}

@MainActor
private final class FakeLoginItem: LoginItem {
    var status = LoginItemStatus.notRegistered
    var isInstalled = true
    var registerError: (any Error)?
    private(set) var calls: [String] = []

    func register() throws {
        calls.append("register")
        if let registerError { throw registerError }
        status = .enabled
    }

    func unregister() throws {
        calls.append("unregister")
        status = .notRegistered
    }

    func openSystemSettings() {
        calls.append("open")
    }
}

private struct Refused: LocalizedError {
    var errorDescription: String? { "not permitted" }
}

private let paths = PathsInfo(
    runtimeDir: "/nonexistent", socket: "/nonexistent/agent.sock", agentLog: "/nonexistent/agent.log",
    profile: "/nonexistent/profile.env", settings: "/nonexistent/agent.env", auditDir: "/nonexistent/audit")

@MainActor
private struct Rig {
    let agent = FakeTransport()
    let config: FakeConfig
    let login = FakeLoginItem()
    let monitor: AgentMonitor
    let model: SettingsModel

    init(_ values: [String: String] = [:]) throws {
        config = try FakeConfig(values)
        let agent = agent
        let starter = FakeStarter {
            agent.running(FakeTransport.status(clearOn: "lock"))
        }
        monitor = AgentMonitor(transport: agent, starter: starter, paths: Paths { paths }, timeZone: .gmt)
        model = SettingsModel(monitor: monitor, cli: config.cli, loginItem: login)
    }

    var screen: SettingsModel.Screen { model.screen(paths: paths) }
}

private let ttl = "OPLOAD_CACHE_TTL"
private let clearOn = "OPLOAD_CLEAR_ON"
private let account = "OPLOAD_ACCOUNT"

// MARK: - Reading

@Test @MainActor func nothingCanBeChangedBeforeTheFileWasRead() async throws {
    let rig = try Rig()
    defer { rig.config.remove() }

    #expect(!rig.screen.settingsEnabled)
    await rig.model.setLock(true)
    await rig.model.setDuration("1h")

    #expect(rig.config.calls.isEmpty)
}

@Test @MainActor func unsetKeysShowTheDefaults() async throws {
    let rig = try Rig()
    defer { rig.config.remove() }

    await rig.model.appear()

    #expect(rig.screen.settingsEnabled)
    #expect(rig.screen.duration == "24h")
    #expect(rig.screen.durations == ["1h", "4h", "12h", "24h"])
    #expect(!rig.screen.lock)
    #expect(!rig.screen.sleep)
    #expect(rig.screen.readError == nil)
    #expect(rig.config.calls == ["config get \(ttl)", "config get \(clearOn)", "config get \(account)"])
    #expect(rig.screen.account == "")
}

// The agent reads them when it starts, so a switch says more than is true until then.
@Test @MainActor func aSettingTheAgentDoesNotUseYetIsSaid() async throws {
    let rig = try Rig([ttl: "1h", clearOn: "lock", account: "work"])
    defer { rig.config.remove() }
    rig.agent.running(FakeTransport.status(clearOn: "off"))
    await rig.model.appear()
    await rig.monitor.poll()

    #expect(rig.screen.waiting == [.lock])
    #expect(rig.monitor.settingsWait)
    let warning = "Your settings apply after the agent restarts"
    #expect(PopoverModel(monitor: rig.monitor, now: Date()).warning == warning)
    // There the row itself says it, beside `Restart agent`.
    #expect(PopoverModel(monitor: rig.monitor, now: Date(), inSettings: true).warning == nil)

    rig.agent.running(FakeTransport.status(pid: 43, clearOn: "lock"))
    await rig.monitor.poll()
    #expect(rig.screen.waiting.isEmpty)
    #expect(PopoverModel(monitor: rig.monitor, now: Date()).warning == nil)
}

@Test(arguments: [
    ("1h", "off", "", []), ("60m", "off", "work", []), ("4h", "off", "", [.duration]),
    ("1h", "sleep,lock", "", [.lock, .sleep]), ("1h", "off", "home", [.account]),
    // The agent would not take it: a restart changes nothing.
    ("later", "lock", "home", []),
] as [(String, String, String, Set<SettingsModel.Setting>)])
func whatWaitsForARestart(
    duration: String, clearOn: String, account: String, waiting: Set<SettingsModel.Setting>
) {
    let file = FileSettings(duration: duration, clearOn: clearOn, account: account)
    #expect(file.waiting(for: FakeTransport.status(clearOn: "off", opAccount: "work")) == waiting)
}

@Test @MainActor func anotherDurationIsAFifthSelectedChoice() async throws {
    let rig = try Rig([ttl: "90m"])
    defer { rig.config.remove() }

    await rig.model.appear()

    #expect(rig.screen.durations == ["1h", "4h", "12h", "24h", "90m"])
    #expect(rig.screen.duration == "90m")
    #expect(rig.config.writes.isEmpty)
}

@Test @MainActor func anUnknownClearOnValueIsShownAsItIsAndKept() async throws {
    let rig = try Rig([clearOn: "sleep,lock"])
    defer { rig.config.remove() }

    await rig.model.appear()

    #expect(rig.screen.lock)
    #expect(rig.screen.sleep)
    #expect(rig.screen.unknownClearOn == "sleep,lock")
    #expect(rig.config.writes.isEmpty)

    await rig.model.setSleep(false)
    #expect(rig.config.writes == ["config set \(clearOn) lock"])
    #expect(rig.screen.unknownClearOn == nil)
}

@Test @MainActor func aFileThatCannotBeReadIsNeverWritten() async throws {
    let rig = try Rig()
    defer { rig.config.remove() }
    try rig.config.fail("get", "bad agent settings: /x/agent.env has mode 620")

    await rig.model.appear()

    #expect(rig.screen.readError == "bad agent settings: /x/agent.env has mode 620")
    #expect(!rig.screen.settingsEnabled)
    #expect(rig.screen.duration == nil)
    #expect(rig.screen.restartHint == nil)
    await rig.model.setLock(true)
    await rig.model.setSleep(true)
    await rig.model.setDuration("1h")
    #expect(rig.config.writes.isEmpty)

    try rig.config.repair("get")
    await rig.model.read()
    #expect(rig.screen.readError == nil)
    #expect(rig.screen.settingsEnabled)
}

@Test @MainActor func nothingIsWrittenDuringAReadOfTheFile() async throws {
    let rig = try Rig()
    defer { rig.config.remove() }

    // The first read, which makes three calls, then one over values that are already shown.
    for calls in [1, 4] {
        try rig.config.hold("get")
        let appear = Task { await rig.model.appear() }
        try await rig.config.called(calls)

        #expect(!rig.screen.settingsEnabled)
        rig.config.release("get", after: .milliseconds(200))
        await rig.model.setLock(true)
        await rig.model.setDuration("1h")
        await appear.value
    }

    #expect(rig.config.writes.isEmpty)
    #expect(!rig.screen.lock)
    #expect(rig.screen.duration == "24h")
}

@Test @MainActor func aChangeDuringAWriteIsDroppedAndNotShown() async throws {
    let rig = try Rig()
    defer { rig.config.remove() }
    await rig.model.appear()
    try rig.config.hold("set")
    let first = Task { await rig.model.setLock(true) }
    try await rig.config.called(4)

    #expect(!rig.screen.settingsEnabled)
    #expect(!rig.screen.lock)
    rig.config.release("set", after: .milliseconds(200))
    await rig.model.setSleep(true)
    await rig.model.setDuration("1h")
    await first.value

    #expect(rig.config.writes == ["config set \(clearOn) lock"])
    #expect(rig.screen.lock)
    #expect(!rig.screen.sleep)
    #expect(rig.screen.duration == "24h")
    #expect(rig.screen.settingsEnabled)
}

// MARK: - Writing

@Test(arguments: ["1h", "4h", "12h", "24h"]) @MainActor
func aDurationWritesTheTTL(duration: String) async throws {
    let rig = try Rig([ttl: "90m"])
    defer { rig.config.remove() }
    await rig.model.appear()

    await rig.model.setDuration(duration)

    #expect(rig.config.writes == ["config set \(ttl) \(duration)"])
    #expect(rig.screen.duration == duration)
    #expect(rig.screen.durations == ["1h", "4h", "12h", "24h"])
}

@Test @MainActor func lockWithSleepOnWritesBoth() async throws {
    let rig = try Rig([clearOn: "sleep"])
    defer { rig.config.remove() }
    await rig.model.appear()

    await rig.model.setLock(true)

    #expect(rig.config.writes == ["config set \(clearOn) lock,sleep"])
    #expect(rig.screen.lock && rig.screen.sleep)
}

@Test @MainActor func theSwitchesComposeTheFourValues() async throws {
    let rig = try Rig()
    defer { rig.config.remove() }
    await rig.model.appear()

    await rig.model.setLock(true)
    await rig.model.setSleep(true)
    await rig.model.setLock(false)
    await rig.model.setSleep(false)

    #expect(rig.config.writes == ["lock", "lock,sleep", "sleep", "off"].map { "config set \(clearOn) \($0)" })
}

@Test @MainActor func aFailedWriteShowsTheMessageAndKeepsTheOldValue() async throws {
    let rig = try Rig([ttl: "4h"])
    defer { rig.config.remove() }
    await rig.model.appear()
    try rig.config.fail("set", "write agent settings: disk full")

    await rig.model.setDuration("1h")
    #expect(rig.screen.duration == "4h")
    #expect(rig.screen.writeError == "write agent settings: disk full")

    await rig.model.setLock(true)
    #expect(!rig.screen.lock)

    try rig.config.repair("set")
    await rig.model.setLock(true)
    #expect(rig.screen.lock)
    #expect(rig.screen.writeError == nil)
}

// MARK: - The running agent

@Test @MainActor func theRestartHintGoesAfterTheAgentRestarted() async throws {
    let rig = try Rig([clearOn: "lock", ttl: "1h"])
    defer { rig.config.remove() }
    rig.agent.running(FakeTransport.status(clearOn: "off"))
    await rig.monitor.poll()
    await rig.model.appear()

    #expect(
        rig.screen.restartHint
            == "The running agent keeps secrets for 1h and does not forget them on lock or sleep. "
            + "The change applies after the agent restarts.")

    await rig.model.restart()

    #expect(rig.screen.restartHint == nil)
    #expect(rig.agent.count("stop") == 1)
}

@Test @MainActor func clearOnComparesAsASet() async throws {
    let rig = try Rig([ttl: "1h", clearOn: "sleep,lock"])
    defer { rig.config.remove() }
    rig.agent.running(FakeTransport.status(clearOn: "lock,sleep"))
    await rig.monitor.poll()
    await rig.model.appear()

    #expect(rig.screen.restartHint == nil)
}

@Test(arguments: [
    ("60m", "off", false), ("1h0m0s", "off", false), ("3600s", "off", false), ("1.5h", "off", true),
    ("4h", "off", true), ("1h", "lock,sleep", true),
])
@MainActor
func durationsCompareAsSeconds(file: String, policy: String, differs: Bool) async throws {
    let rig = try Rig([ttl: file, clearOn: policy])
    defer { rig.config.remove() }
    // The fake's status has a TTL of 3600 seconds.
    rig.agent.running(FakeTransport.status(clearOn: "off"))
    await rig.monitor.poll()
    await rig.model.appear()

    #expect((rig.screen.restartHint != nil) == differs)
}

// `ttl_seconds` is the agent's duration in whole seconds, rounded up.
@Test(arguments: [
    ("1.5h", 5400, false), ("90m", 5400, false), ("0.5h", 1800, false), (".5h", 1800, false),
    // Not a whole number of seconds in binary floating point.
    ("1.1h", 3960, false), ("1h0.5s", 3601, false), ("1h0.5s", 3600, true), ("500ms", 1, false),
    ("1h0.0000000001s", 3600, false), ("1.5h", 3600, true), ("90m", 3600, true),
    // Not a duration: the agent would not start with it, so a restart is not offered.
    ("soon", 3600, false), ("1.2.3h", 3600, false), ("9999999999999h", 3600, false),
])
@MainActor
func aDurationWithAFractionComparesAsTheAgentRounds(file: String, seconds: Int, differs: Bool) async throws {
    let rig = try Rig([ttl: file])
    defer { rig.config.remove() }
    var status = FakeTransport.status()
    status.ttlSeconds = seconds
    rig.agent.running(status)
    await rig.monitor.poll()
    await rig.model.appear()

    #expect((rig.screen.restartHint != nil) == differs)
}

@Test @MainActor func withoutAnAgentThereIsNoHintAndNothingToStop() async throws {
    let rig = try Rig([clearOn: "lock"])
    defer { rig.config.remove() }
    await rig.model.appear()

    #expect(rig.screen.restartHint == nil)
    #expect(!rig.screen.canStop)
    #expect(rig.screen.auditFolder == "/nonexistent/audit")
    await rig.model.stopAgent()
    #expect(rig.agent.count("stop") == 0)
}

@Test @MainActor func stopAgentStopsAndLooksAgain() async throws {
    let rig = try Rig()
    defer { rig.config.remove() }
    rig.agent.running(FakeTransport.status(auditDir: "/nonexistent/other"))
    await rig.monitor.poll()
    #expect(rig.screen.canStop)
    #expect(rig.screen.auditFolder == "/nonexistent/other")

    await rig.model.stopAgent()

    #expect(rig.agent.count("stop") == 1)
    #expect(rig.monitor.state == .notRunning)
    #expect(!rig.screen.canStop)
    #expect(rig.screen.stopError == nil)
}

@Test @MainActor func aRefusedStopShowsWhy() async throws {
    let rig = try Rig()
    defer { rig.config.remove() }
    rig.agent.running(FakeTransport.status())
    await rig.monitor.poll()
    rig.agent.script("stop", FakeTransport.refusal(.internal, "no"))

    await rig.model.stopAgent()

    #expect(rig.screen.stopError == "no")
}

@Test @MainActor func anAgentOfAnotherVersionCanBeStopped() async throws {
    let rig = try Rig()
    defer { rig.config.remove() }
    rig.agent.script("status", .failure(AgentError.incompatible))
    await rig.monitor.poll()

    #expect(rig.screen.canStop)
}

// MARK: - Start at login

@Test(arguments: [
    (LoginItemStatus.enabled, true), (.notRegistered, false), (.notFound, false), (.requiresApproval, false),
])
@MainActor
func theSwitchShowsTheStatus(status: LoginItemStatus, isOn: Bool) async throws {
    let rig = try Rig()
    defer { rig.config.remove() }
    rig.login.status = status

    await rig.model.appear()

    #expect(rig.screen.login.isOn == isOn)
    #expect(rig.screen.login.enabled)
    #expect(rig.screen.login.needsApproval == (status == .requiresApproval))
    #expect(rig.login.calls.isEmpty)
}

@Test @MainActor func requiresApprovalHintsAndOpensSystemSettings() async throws {
    let rig = try Rig()
    defer { rig.config.remove() }
    rig.login.status = .requiresApproval
    await rig.model.appear()

    #expect(rig.screen.login.note == "Allow Opload under Login Items in System Settings.")
    rig.model.openLoginSettings()
    rig.model.setStartAtLogin(true)

    #expect(rig.login.calls == ["open", "open"])
}

@Test @MainActor func outsideAnAppBundleTheSwitchIsDisabled() async throws {
    let rig = try Rig()
    defer { rig.config.remove() }
    rig.login.status = .notFound
    rig.login.isInstalled = false
    await rig.model.appear()

    #expect(!rig.screen.login.enabled)
    #expect(!rig.screen.login.isOn)
    #expect(rig.screen.login.note == "Available when Opload is installed in Applications.")
    rig.model.setStartAtLogin(true)
    #expect(rig.login.calls.isEmpty)
}

@Test @MainActor func outsideAnAppBundleTheSwitchIsOffWhateverTheStatus() async throws {
    let rig = try Rig()
    defer { rig.config.remove() }
    rig.login.status = .enabled
    rig.login.isInstalled = false
    await rig.model.appear()

    #expect(!rig.screen.login.isOn)
}

@Test @MainActor func theStatusIsReadOnEveryAppearance() async throws {
    let rig = try Rig()
    defer { rig.config.remove() }
    await rig.model.appear()
    #expect(!rig.screen.login.isOn)

    rig.login.status = .enabled
    await rig.model.appear()

    #expect(rig.screen.login.isOn)
}

// Such as after a change in System Settings, when the app becomes active.
@Test @MainActor func theSwitchFollowsAChangeMadeOutsideWithoutReadingTheFile() async throws {
    let rig = try Rig()
    defer { rig.config.remove() }
    await rig.model.appear()
    let calls = rig.config.calls

    rig.login.status = .enabled
    rig.model.refreshLogin()

    #expect(rig.screen.login.isOn)
    rig.login.status = .requiresApproval
    rig.model.refreshLogin()
    #expect(rig.screen.login.needsApproval)
    #expect(rig.config.calls == calls)
    #expect(rig.login.calls.isEmpty)
}

@Test @MainActor func theSwitchRegistersAndUnregisters() async throws {
    let rig = try Rig()
    defer { rig.config.remove() }
    await rig.model.appear()

    rig.model.setStartAtLogin(true)
    #expect(rig.screen.login.isOn)
    rig.model.setStartAtLogin(false)
    #expect(!rig.screen.login.isOn)

    #expect(rig.login.calls == ["register", "unregister"])
}

@Test @MainActor func aFailedRegisterShowsWhyAndStaysOff() async throws {
    let rig = try Rig()
    defer { rig.config.remove() }
    rig.login.registerError = Refused()
    await rig.model.appear()

    rig.model.setStartAtLogin(true)

    #expect(!rig.screen.login.isOn)
    #expect(rig.screen.login.error == "not permitted")
}

@Test(arguments: [
    (
        AgentErrorCode.locked, "The Mac's screen is locked, so no secret was given out. Unlock it and try again.",
        String?.some("something else")
    ),
    (.opFailed, "something else", nil),
])
@MainActor
func aRefusedStopIsShownByItsCode(code: AgentErrorCode, text: String, detail: String?) async throws {
    let rig = try Rig()
    defer { rig.config.remove() }
    rig.agent.running(FakeTransport.status())
    await rig.monitor.poll()
    rig.agent.script("stop", FakeTransport.refusal(code, "something else"))

    await rig.model.stopAgent()

    #expect(rig.screen.stopError == text)
    #expect(rig.screen.stopErrorDetail == detail)
}

// MARK: - Read notifications

@MainActor
private final class SettingsCenter: NotificationCenterItem {
    var now = NotificationPermission.notAsked
    var answer = NotificationPermission.allowed
    var opened = 0
    var isGated = false
    private(set) var gate: CheckedContinuation<Void, Never>?
    func answerPermission() {
        isGated = false
        gate?.resume()
        gate = nil
    }
    var isInstalled: Bool { true }
    func permission() async -> NotificationPermission {
        if isGated { await withCheckedContinuation { gate = $0 } }
        return now
    }
    func requestPermission() async -> NotificationPermission {
        now = answer
        return answer
    }
    func post(identifier: String, title: String, body: String) {}
    func openSystemSettings() { opened += 1 }
}

@Test @MainActor func theScreenShowsAndSetsTheNotificationSwitch() async throws {
    let suite = "opload-tests-\(UUID().uuidString)"
    let defaults = try #require(UserDefaults(suiteName: suite))
    defer { defaults.removePersistentDomain(forName: suite) }
    let center = SettingsCenter()
    let monitor = AgentMonitor(transport: FakeTransport(), starter: FakeStarter(), paths: Paths { paths })
    let notifications = ReadNotifications(center: center, monitor: monitor, defaults: defaults)
    let model = SettingsModel(monitor: monitor, cli: nil, loginItem: FakeLoginItem(), notifications: notifications)
    var shown: SettingsModel.Notifications { model.screen(paths: nil).notifications }
    #expect(shown == .init(isOn: false, enabled: true, refused: false))

    center.answer = .refused
    await model.setNotifications(true)
    #expect(shown == .init(isOn: false, enabled: true, refused: true))
    model.openNotificationSettings()
    #expect(center.opened == 1)

    // Allowed in System Settings meanwhile: the sentence goes, the switch stays off.
    center.now = .allowed
    await model.refreshNotifications()
    #expect(shown == .init(isOn: false, enabled: true, refused: false))

    center.answer = .allowed
    await model.setNotifications(true)
    #expect(shown == .init(isOn: true, enabled: true, refused: false))

    center.now = .refused
    await model.appear()
    #expect(shown == .init(isOn: false, enabled: true, refused: true))

    await model.setNotifications(false)
    #expect(shown == .init(isOn: false, enabled: true, refused: true))

    center.answer = .notAsked
    center.now = .notAsked
    await model.setNotifications(true)
    #expect(shown == .init(isOn: false, enabled: true, refused: false, failed: true))
}

@Test(.timeLimit(.minutes(1))) @MainActor func aSlowPermissionDoesNotHoldTheSettingsBack() async throws {
    let suite = "opload-tests-\(UUID().uuidString)"
    let defaults = try #require(UserDefaults(suiteName: suite))
    defer { defaults.removePersistentDomain(forName: suite) }
    let config = try FakeConfig()
    defer { config.remove() }
    let center = SettingsCenter()
    let monitor = AgentMonitor(transport: FakeTransport(), starter: FakeStarter(), paths: Paths { paths })
    let notifications = ReadNotifications(center: center, monitor: monitor, defaults: defaults)
    // The read at start is over before the gate goes up.
    for _ in 0..<100 { await Task.yield() }
    center.isGated = true
    let model = SettingsModel(
        monitor: monitor, cli: config.cli, loginItem: FakeLoginItem(), notifications: notifications)

    let appearing = Task { await model.appear() }
    let limit = ContinuousClock.now + .seconds(30)
    while center.gate == nil, ContinuousClock.now < limit {
        try await Task.sleep(for: .milliseconds(5))
    }

    #expect(center.gate != nil)
    #expect(model.screen(paths: nil).duration == "24h")
    center.answerPermission()
    await appearing.value
}

@Test @MainActor func withoutNotificationsTheSwitchIsDisabled() {
    let monitor = AgentMonitor(transport: FakeTransport(), starter: FakeStarter(), paths: Paths { paths })
    let model = SettingsModel(monitor: monitor, cli: nil, loginItem: FakeLoginItem())
    #expect(model.screen(paths: nil).notifications == .init(isOn: false, enabled: false, refused: false))
}

// MARK: - The account

private let unused = "The running agent does not use this account yet. The change applies after the agent restarts."

/// A running agent with `opAccount`, the screen read and polled.
@MainActor
private func accountRig(_ file: String?, opAccount: String) async throws -> Rig {
    let rig = try Rig(file.map { [account: $0] } ?? [:])
    var status = FakeTransport.status(opAccount: opAccount)
    status.ttlSeconds = 86_400
    rig.agent.running(status)
    await rig.monitor.poll()
    await rig.model.appear()
    return rig
}

@Test @MainActor func theFirstAccountIsSavedAndTheAgentRestartedByOneClick() async throws {
    let rig = try await accountRig(nil, opAccount: "")
    defer { rig.config.remove() }
    #expect(rig.screen.restartsOnSave)

    await rig.model.saveAccount("  My Team \n")

    #expect(rig.config.writes == ["config set \(account) My Team"])
    #expect(rig.screen.account == "My Team")
    // A restart, and nothing that asks 1Password.
    #expect(rig.agent.ops.filter { $0 != "status" } == ["stop"])
}

@Test @MainActor func anotherAccountIsSavedAndLeftToTheRestartHint() async throws {
    let rig = try await accountRig("old", opAccount: "old")
    defer { rig.config.remove() }
    #expect(!rig.screen.restartsOnSave)
    #expect(rig.screen.restartHint == nil)

    await rig.model.saveAccount("new")

    #expect(rig.screen.restartHint == unused)
    #expect(rig.agent.ops.allSatisfy { $0 == "status" })
}

@Test @MainActor func anEmptyAccountUnsetsTheKey() async throws {
    let rig = try await accountRig("old", opAccount: "old")
    defer { rig.config.remove() }

    await rig.model.saveAccount("   ")

    #expect(rig.config.writes == ["config unset \(account)"])
    #expect(rig.screen.account == "")
    #expect(rig.screen.restartHint == unused)
}

// The agent has `OP_ACCOUNT` of the shell that started it.
@Test @MainActor func anAgentWithAnAccountOfItsOwnGetsNoHint() async throws {
    let rig = try await accountRig(nil, opAccount: "from-a-shell")
    defer { rig.config.remove() }

    #expect(rig.screen.restartHint == nil)
}

@Test @MainActor func anAccountThatCannotBeWrittenRestartsNothing() async throws {
    let rig = try await accountRig(nil, opAccount: "")
    defer { rig.config.remove() }
    try rig.config.fail("set", "disk full")

    await rig.model.saveAccount("x")

    #expect(rig.screen.writeError == "disk full")
    #expect(rig.screen.account == "")
    #expect(rig.agent.count("stop") == 0)
}
