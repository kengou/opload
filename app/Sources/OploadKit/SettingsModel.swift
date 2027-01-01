// The Settings screen: three settings of agent.env, read and written through the
// embedded command, the login item and the running agent. The agent reads the
// file only when it starts, so the screen also says where the two differ.
import Foundation
import Observation

/// The agent's settings as the file has them.
struct FileSettings: Equatable, Sendable {
    var duration: String
    var clearOn: String
    var account: String

    var events: Set<String> { SettingsModel.events(clearOn) }

    /// Those the agent of `status` started without. None for a duration it would
    /// not take: a restart would not help.
    func waiting(for status: AgentStatus) -> Set<SettingsModel.Setting> {
        guard let seconds = SettingsModel.seconds(duration) else { return [] }
        let changed = events.symmetricDifference(SettingsModel.events(status.clearOn))
        var waiting: Set<SettingsModel.Setting> = []
        if seconds != status.ttlSeconds { waiting.insert(.duration) }
        if changed.contains("lock") { waiting.insert(.lock) }
        if changed.contains("sleep") { waiting.insert(.sleep) }
        // Without one in the file the agent may have `OP_ACCOUNT` of a shell.
        if !account.isEmpty && account != status.opAccount { waiting.insert(.account) }
        return waiting
    }
}

public enum LoginItemStatus: Sendable, Equatable {
    case enabled, notRegistered, notFound, requiresApproval
}

/// "Start at login", as the system keeps it.
@MainActor
public protocol LoginItem {
    var status: LoginItemStatus { get }
    /// The app runs from a bundle, so it can be registered at all.
    var isInstalled: Bool { get }
    func register() throws
    func unregister() throws
    func openSystemSettings()
}

@MainActor @Observable
public final class SettingsModel {
    /// One the agent reads only when it starts.
    public enum Setting: Sendable {
        case duration, lock, sleep, account
    }

    public struct Login: Equatable, Sendable {
        public var isOn = false
        public var enabled = false
        /// Waits for the user in System Settings.
        public var needsApproval = false
        public var note: String?
        public var error: String?
    }

    public struct Notifications: Equatable, Sendable {
        public var isOn = false
        public var enabled = false
        /// The system does not let the app notify.
        public var refused = false
        /// The last try to switch on ended without a decision.
        public var failed = false
    }

    public struct Screen: Equatable, Sendable {
        /// The account as the file has it, "" for none; nil while the file was
        /// not read.
        public var account: String?
        /// The agent has none: saving restarts it.
        public var restartsOnSave = false
        /// The choices; a fifth is the file's own value.
        public var durations = SettingsModel.durations
        /// Nil while the file was not read.
        public var duration: String?
        public var lock = false
        public var sleep = false
        /// A value of `OPLOAD_CLEAR_ON` the switches cannot say.
        public var unknownClearOn: String?
        /// Those the running agent does not use yet.
        public var waiting: Set<Setting> = []
        public var settingsEnabled = false
        public var readError: String?
        public var writeError: String?
        public var restartHint: String?
        public var login = Login()
        public var notifications = Notifications()
        /// What happens when the time under "Keep secrets in memory for" is up.
        public let expiryNote = "After that, the next use loads them again. Approve if 1Password asks."
        public var canStop = false
        public var stopError: String?
        /// The agent's message, where `stopError` stands in its place.
        public var stopErrorDetail: String?
        public var auditFolder: String?

        /// The screen before anything was read.
        public init() {}
    }

    public nonisolated static let durations = ["1h", "4h", "12h", "24h"]
    public nonisolated static let accountTitle = "1Password account"
    public nonisolated static let accountHelp = "The name at the top of 1Password's sidebar."
    /// Under a setting the running agent does not use yet.
    public nonisolated static let waitingNote = "Not in use yet: it applies after the agent restarts."
    /// What the agent does with an unset key: `defaultTTL` and no clearing.
    private static let defaultDuration = "24h"
    private static let defaultClearOn = "off"

    /// What the file says; nil until it was read.
    private var file: FileSettings? {
        didSet { monitor.fileSettings = file }
    }
    /// The agent, as `pid startedAt`, that had the account this screen removed.
    private var removedAccountOf: String?
    private var isBusy = false
    private var readError: String?
    private var writeError: String?
    private var loginStatus = LoginItemStatus.notRegistered
    private var loginError: String?
    private var stopError: ErrorText?

    @ObservationIgnored private let monitor: AgentMonitor
    @ObservationIgnored private let cli: EmbeddedCLI?
    @ObservationIgnored private let loginItem: any LoginItem
    @ObservationIgnored private let notifications: ReadNotifications?

    public init(monitor: AgentMonitor, cli: EmbeddedCLI?, loginItem: any LoginItem, notifications: ReadNotifications? = nil) {
        self.monitor = monitor
        self.cli = cli
        self.loginItem = loginItem
        self.notifications = notifications
    }

    /// Every time the screen appears.
    public func appear() async {
        loginError = nil
        stopError = nil
        loginStatus = loginItem.status
        await read()
        // After the settings: a slow notification service must not hold them back.
        await refreshNotifications()
    }

    /// The app became active: the login item may have been changed in System
    /// Settings. Nothing else is read, and no error goes.
    public func refreshLogin() {
        loginStatus = loginItem.status
    }

    /// Part of `appear()`. When the app becomes active, `AppServices` asks
    /// `ReadNotifications` itself.
    public func refreshNotifications() async {
        await notifications?.refreshPermission()
    }

    public func setNotifications(_ on: Bool) async {
        await notifications?.setOn(on)
    }

    public func openNotificationSettings() {
        notifications?.openSystemSettings()
    }

    /// Reads the file's values. Nothing can be written until that worked.
    public func read() async {
        guard let cli, !isBusy else { return }
        isBusy = true
        defer { isBusy = false }
        writeError = nil
        do {
            let duration = try await cli.getConfig(key: .cacheTTL)
            let clearOn = try await cli.getConfig(key: .clearOn)
            let account = try await cli.getConfig(key: .account)
            file = FileSettings(
                duration: duration ?? Self.defaultDuration, clearOn: clearOn ?? Self.defaultClearOn,
                account: account ?? "")
            readError = nil
        } catch {
            file = nil
            readError = Self.message(error)
        }
    }

    public func setDuration(_ duration: String) async {
        guard duration != file?.duration else { return }
        await write(.cacheTTL, duration) { $0.duration = duration }
    }

    public func setLock(_ lock: Bool) async {
        guard let file else { return }
        await setClearOn(lock: lock, sleep: Self.events(file.clearOn).contains("sleep"))
    }

    public func setSleep(_ sleep: Bool) async {
        guard let file else { return }
        await setClearOn(lock: Self.events(file.clearOn).contains("lock"), sleep: sleep)
    }

    /// Saves the account, "" for none. An agent that has none is restarted at
    /// once, which asks 1Password nothing and forgets nothing it could hold.
    public func saveAccount(_ text: String) async {
        let account = text.trimmingCharacters(in: .whitespacesAndNewlines)
        guard let file, !isBusy else { return }
        let restarts = restartsOnSave && !account.isEmpty
        if account != file.account {
            let agent = monitor.status.flatMap { $0.opAccount.isEmpty ? nil : "\($0.pid) \($0.startedAt)" }
            await write(.account, account) { $0.account = account }
            guard writeError == nil else { return }
            removedAccountOf = account.isEmpty ? agent : nil
        }
        if restarts {
            await monitor.restartForNewSettings()
        }
    }

    public func setStartAtLogin(_ on: Bool) {
        guard loginItem.isInstalled else { return }
        loginError = nil
        // Registered already: only the user can allow it.
        if on && loginItem.status == .requiresApproval {
            loginItem.openSystemSettings()
        } else {
            do {
                if on {
                    try loginItem.register()
                } else {
                    try loginItem.unregister()
                }
            } catch {
                loginError = error.localizedDescription
            }
        }
        loginStatus = loginItem.status
    }

    public func openLoginSettings() {
        loginItem.openSystemSettings()
    }

    public func restart() async {
        await monitor.restartAgent()
    }

    public func stopAgent() async {
        guard canStop else { return }
        stopError = nil
        if let error = await monitor.stopAgent() {
            stopError = ErrorText(code: error.code, message: error.message)
        }
    }

    /// `paths` names the audit folder while no agent does.
    public func screen(paths: PathsInfo?) -> Screen {
        var screen = Screen()
        screen.account = file?.account
        screen.restartsOnSave = restartsOnSave
        if let file {
            screen.duration = file.duration
            if !Self.durations.contains(file.duration) {
                screen.durations.append(file.duration)
            }
            screen.lock = Self.events(file.clearOn).contains("lock")
            screen.sleep = Self.events(file.clearOn).contains("sleep")
            if !["off", "lock", "sleep", "lock,sleep"].contains(file.clearOn) {
                screen.unknownClearOn = CallerLabel.clean(file.clearOn)
            }
            screen.waiting = monitor.status.map(file.waiting) ?? []
        }
        screen.settingsEnabled = file != nil && !isBusy
        screen.readError = readError
        screen.writeError = writeError
        screen.restartHint = restartHint
        screen.login = login
        if let notifications {
            screen.notifications = Notifications(
                isOn: notifications.isOn, enabled: notifications.isInstalled, refused: notifications.isRefused,
                failed: notifications.hasFailed)
        }
        screen.canStop = canStop
        screen.stopError = stopError?.sentence
        screen.stopErrorDetail = stopError?.detail
        let audit = monitor.status?.auditDir ?? ""
        screen.auditFolder = audit.isEmpty ? paths?.auditDir : audit
        return screen
    }

    private var login: Login {
        let installed = loginItem.isInstalled
        let needsApproval = installed && loginStatus == .requiresApproval
        var note: String?
        if !installed {
            note = "Available when Opload is installed in Applications."
        } else if needsApproval {
            note = "Allow Opload under Login Items in System Settings."
        }
        return Login(
            isOn: installed && loginStatus == .enabled, enabled: installed, needsApproval: needsApproval, note: note,
            error: loginError)
    }

    private var restartsOnSave: Bool {
        monitor.status?.opAccount.isEmpty ?? false
    }

    /// The running agent signs in with another account than the file says.
    private var accountDiffers: Bool {
        guard let file, let status = monitor.status else { return false }
        // Without one in the file the agent may have `OP_ACCOUNT` of a shell.
        if file.account.isEmpty { return removedAccountOf == "\(status.pid) \(status.startedAt)" }
        return file.account != status.opAccount
    }

    /// Also one of another version, which answers no `status`.
    private var canStop: Bool {
        monitor.status != nil || monitor.state == .incompatible
    }

    private var restartHint: String? {
        guard let file, let status = monitor.status, Self.seconds(file.duration) != nil else { return nil }
        let running = Self.events(status.clearOn)
        guard !file.waiting(for: status).isDisjoint(with: [.duration, .lock, .sleep]) else {
            return accountDiffers
                ? "The running agent does not use this account yet. The change applies after the agent restarts."
                : nil
        }
        let clears =
            switch (running.contains("lock"), running.contains("sleep")) {
            case (false, false): "does not forget them on lock or sleep"
            case (true, false): "forgets them when the screen locks"
            case (false, true): "forgets them when the Mac sleeps"
            case (true, true): "forgets them when the screen locks or the Mac sleeps"
            }
        return "The running agent keeps secrets for \(Self.span(status.ttlSeconds)) and \(clears). "
            + "The change applies after the agent restarts."
    }

    private func setClearOn(lock: Bool, sleep: Bool) async {
        let events = [lock ? "lock" : nil, sleep ? "sleep" : nil].compactMap { $0 }
        let value = events.isEmpty ? Self.defaultClearOn : events.joined(separator: ",")
        await write(.clearOn, value) { $0.clearOn = value }
    }

    /// The screen takes the new value only once the command has written it.
    private func write(
        _ key: ConfigKey, _ value: String,
        then apply: (inout FileSettings) -> Void
    ) async {
        guard let cli, !isBusy, file != nil else { return }
        isBusy = true
        defer { isBusy = false }
        writeError = nil
        do {
            // An empty value counts as not set.
            if value.isEmpty {
                try await cli.unsetConfig(key: key)
            } else {
                try await cli.setConfig(key: key, value: value)
            }
            if var written = file {
                apply(&written)
                file = written
            }
        } catch {
            writeError = Self.message(error)
        }
    }

    private static func message(_ error: any Error) -> String {
        "\(error)".split(whereSeparator: \.isNewline).map { CallerLabel.neutralize(String($0)) }
            .joined(separator: " ")
    }

    nonisolated static func events(_ clearOn: String) -> Set<String> {
        Set(clearOn.split(separator: ",").map { $0.trimmingCharacters(in: .whitespaces) }).subtracting(["off", ""])
    }

    /// A Go duration such as `1h30m` as the agent's `ttl_seconds` counts it:
    /// whole seconds, rounded up. Nil for text the agent would not take. Counted
    /// in nanoseconds as `time.ParseDuration` does: `1.1h` in binary floating
    /// point is a little over 3960 seconds and would round up to 3961.
    nonisolated static func seconds(_ text: String) -> Int? {
        let units = [
            "ns": 1, "us": 1_000, "µs": 1_000, "μs": 1_000, "ms": 1_000_000, "s": 1_000_000_000,
            "m": 60_000_000_000, "h": 3_600_000_000_000,
        ]
        let isDigit = { (c: Character) in c >= "0" && c <= "9" }
        var rest = Substring(text.hasPrefix("+") ? String(text.dropFirst()) : text)
        var total = 0
        guard !rest.isEmpty else { return nil }
        while !rest.isEmpty {
            let whole = rest.prefix(while: isDigit)
            rest = rest.dropFirst(whole.count)
            var fraction = Substring()
            if rest.first == "." {
                rest = rest.dropFirst()
                fraction = rest.prefix(while: isDigit)
                rest = rest.dropFirst(fraction.count)
            }
            let unit = rest.prefix { !(isDigit($0) || $0 == ".") }
            rest = rest.dropFirst(unit.count)
            guard !(whole.isEmpty && fraction.isEmpty), let factor = units[String(unit)],
                let count = whole.isEmpty ? 0 : Int(whole)
            else { return nil }
            // Digits past what an integer holds count for nothing, as in Go.
            var numerator = 0
            var scale = 1.0
            for digit in fraction {
                guard numerator <= (Int.max - 9) / 10 else { break }
                numerator = numerator * 10 + (digit.wholeNumberValue ?? 0)
                scale *= 10
            }
            let (nanoseconds, tooBig) = count.multipliedReportingOverflow(by: factor)
            let part = Int(Double(numerator) * (Double(factor) / scale))
            let (term, tooBigToo) = nanoseconds.addingReportingOverflow(part)
            let (sum, tooBigInAll) = total.addingReportingOverflow(term)
            guard !(tooBig || tooBigToo || tooBigInAll) else { return nil }
            total = sum
        }
        return total / 1_000_000_000 + (total % 1_000_000_000 == 0 ? 0 : 1)
    }

    private static func span(_ seconds: Int) -> String {
        let parts = [(seconds / 3600, "h"), (seconds % 3600 / 60, "m"), (seconds % 60, "s")]
            .filter { $0.0 > 0 }.map { "\($0.0)\($0.1)" }
        return parts.isEmpty ? "0s" : parts.joined(separator: " ")
    }
}
