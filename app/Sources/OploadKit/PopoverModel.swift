// What the popover shows: texts and controls for one state of the agent. Pure:
// the time is `now`, the time zone is the audit snapshot's. It holds names of
// secrets, never a value.
import Foundation

public struct PopoverModel: Equatable, Sendable {
    public enum Tone: Equatable, Sendable {
        case plain, accent, waiting, failure
    }

    /// What a control asks for.
    public enum Action: Equatable, Sendable {
        case load, addFromOnePassword, clear, cancel, restartAgent, tryAgain, showProfile, openSettings, openSecrets
    }

    /// A round button, or the sign of a pending approval.
    public enum Control: Equatable, Sendable {
        case load(enabled: Bool)
        /// Not a button: 1Password has the prompt.
        case waiting
        case clear
    }

    /// The text button of a state that cannot load.
    public struct TextButton: Equatable, Sendable {
        public let label: String
        public let action: Action
        /// Where the help text says more than the label.
        public let help: String?

        public init(label: String, action: Action, help: String? = nil) {
            self.label = label
            self.action = action
            self.help = help
        }
    }

    /// Why nothing that needs 1Password is offered now, and what helps.
    public struct Blocked: Equatable, Sendable {
        /// The title where nothing is loaded.
        public let title: String
        public let sentence: String
        public let button: TextButton?
    }

    /// Under a loaded title: what is not in memory all the same.
    public struct Missing: Equatable, Sendable {
        public let text: String
        /// `.waiting` when a load failed.
        public let tone: Tone
        /// There is an error to look at on the Secrets screen.
        public let showsShow: Bool
        /// `Load` can be pressed.
        public let canLoad: Bool
        /// `Load` is there at all.
        public var offersLoad = true
    }

    /// The `…` menu. `Settings…` and `Quit Opload` are always in it.
    public struct QuitMenu: Equatable, Sendable {
        public static let settingsTitle = "Settings…"
        public static let aboutTitle = "About Opload"
        public static let quitTitle = "Quit Opload"
        public static let forgetTitle = "Quit and forget secrets"
        public static let forgetNote = "Also stops the agent"
        public static let forgetHelp =
            "Forgets the secrets now. A shell that asks for one starts the agent again and loads them "
            + "through 1Password."

        /// The second line of `Quit Opload`; nil when no agent runs.
        public let quitNote: String?
        /// What quitting the app alone gives up.
        public let quitHelp: String?
        /// `Quit and forget secrets` is in the menu.
        public let offersForget: Bool
    }

    public struct Strip: Equatable, Sendable {
        /// 0 to 1.
        public let now: Double
        public let marks: [Double]
        public let loadedLabel: String
        public let readsLabel: String
        public let forgottenLabel: String
        /// The strip as one sentence, for accessibility.
        public let sentence: String
    }

    /// The last line. Callers come from `CallerLabel`, names are safe to display.
    public enum Footer: Equatable, Sendable {
        case note(String)
        /// Who the pending approval is for.
        case asked(caller: String)
        case lastRead(caller: String, name: String, ago: String, traced: Traced)
    }

    /// The name the agent gives this app as a caller: its bundle name.
    private static let appName = "Opload"
    private static let defaultKept = 86_400

    public private(set) var title = "Load secrets"
    public private(set) var titleTone = Tone.plain
    public private(set) var subtitle: String?
    /// The help and the spoken label of the sign of a pending approval.
    public private(set) var waitingHelp: String?
    /// The header's `Cancel`.
    public private(set) var showsCancel = false
    public private(set) var controls: [Control] = []
    public private(set) var button: TextButton?
    public private(set) var strip: Strip?
    public private(set) var footer: Footer?
    public private(set) var missing: Missing?
    public private(set) var menu: QuitMenu
    /// The lock watch is off, the profile file was changed by somebody else, or
    /// the settings are not in use yet.
    public private(set) var warning: String?
    /// What helps against it.
    public private(set) var warningButton: TextButton?
    /// Why the last action or the profile did not work.
    public private(set) var errorLine: String?
    /// The agent's own message, where `subtitle` or `errorLine` is a sentence
    /// in its place.
    public private(set) var subtitleDetail: String?
    public private(set) var errorDetail: String?
    /// What stands below `errorLine`, and what helps.
    public private(set) var errorHint: String?
    public private(set) var errorButton: TextButton?
    public private(set) var blocked: Blocked?
    /// `blocked`'s sentence as a second line, where the title says what is loaded.
    public private(set) var blockedLine: String?

    public init(
        state: MonitorState, status: AgentStatus?, snapshot: AuditSnapshot?, now: Date,
        canCancel: Bool = false, offeredAction: OfferedAction? = nil, needsRestart: Bool = false,
        route: Route = .load, lastActionError: ActionError? = nil, isLoading: Bool = false,
        ownRequests: Set<String> = [], promptOpen: Bool? = nil, loadWasCancelled: Bool = false,
        needsAccount: Bool = false, settingsWait: Bool = false, saysProfileChange: Bool = true
    ) {
        if needsRestart {
            warning = "Screen lock is not being watched"
            warningButton = TextButton(
                label: "Restart agent", action: .restartAgent,
                help: "Restart the agent so that it watches the screen lock again")
        } else if saysProfileChange, status?.profileChange != nil {
            warning = SecretsModel.Change.title
            warningButton = TextButton(
                label: "Show", action: .openSecrets, help: "See what differs, then put it back or use it")
        } else if settingsWait {
            warning = "Your settings apply after the agent restarts"
            warningButton = TextButton(
                label: "Restart agent", action: .restartAgent,
                help: "Restart the agent so that it uses your settings; loaded secrets are forgotten")
        }
        // No profile, or an empty one, is where a new setup stands: no error.
        if let lastActionError, ![.noProfile, .emptyProfile].contains(lastActionError.code) {
            let text = ErrorText(code: lastActionError.code, message: lastActionError.message)
            errorLine = text.sentence
            errorDetail = text.detail
            // Only `cancel` is new to an agent that answers `status` at all.
            if lastActionError.code == .unknownOp {
                errorLine = "The running agent is from an older Opload and cannot cancel a load."
                errorDetail = nil
                errorHint = "Restarting the agent stops the load and forgets the loaded secrets."
                errorButton = TextButton(label: "Restart agent", action: .restartAgent)
            } else if lastActionError.code == .otherProfile {
                errorHint = "Restarting the agent forgets the loaded secrets."
                errorButton = TextButton(label: "Restart agent", action: .restartAgent)
            }
        }
        let entries = status?.entries ?? []
        let held = entries.contains(where: \.fresh)
        let holds = status.map(Self.holds) ?? false
        menu = Self.menu(state: state, status: status, holds: holds)

        switch state {
        case .incompatible:
            fail("Restart the agent", reason: "It is from another Opload version")
            button = TextButton(label: "Restart agent", action: .restartAgent)
        case .failed(let code, let message):
            let text = ErrorText(code: code, message: message)
            fail("The agent did not start", reason: text.sentence)
            subtitleDetail = text.detail
            button = TextButton(label: "Try again", action: .tryAgain)
        case .starting:
            title = "Starting"
            subtitle = "The agent is starting"
            controls = [.load(enabled: false)]
        case .waitingForApproval:
            title = Self.approval
            waitingHelp = Self.waiting(for: status?.fetching)
            if status?.fetching?.isConfirmation == true {
                title = "Confirm it's you"
                subtitle = "With Touch ID or your password"
            }
            titleTone = .waiting
            // Forgetting stays in reach while a load waits.
            controls = holds ? [.waiting, .clear] : [.waiting]
            footer = status?.fetching.map { Self.asked($0, isLoading: isLoading, ownRequests: ownRequests) }
        case .notRunning, .running:
            if held {
                showLoaded(status: status, snapshot: snapshot, now: now, isLoading: isLoading)
            } else {
                showEmpty(status: status, route: route, isLoading: isLoading)
            }
            // After what either of them offers.
            controls.removeAll { $0 == .clear }
            if holds {
                controls.append(.clear)
            }
            if promptOpen ?? (status?.promptOpen == true) {
                block(
                    Blocked(
                        title: loadWasCancelled ? "Loading cancelled" : "1Password is still asking",
                        sentence: ErrorText(code: .promptOpen, message: "").sentence, button: nil),
                    held: held, status: status)
            } else if needsAccount {
                block(
                    Blocked(
                        title: "No account set", sentence: ErrorText(code: .noAccount, message: "").sentence,
                        button: TextButton(label: "Open Settings", action: .openSettings)),
                    held: held, status: status)
            }
            if status?.profileCannotBeRead == true {
                button = TextButton(label: "Show profile in Finder", action: .showProfile)
            }
        }

        // A cancelled load may still be on its way out.
        showsCancel = canCancel && blocked == nil

        // Such as a load that failed because no agent could be reached.
        if errorLine == subtitle || errorLine == blockedLine {
            errorLine = nil
            errorDetail = nil
        }
        // Not for no profile or an empty one, as above.
        let profileError = status?.profileCannotBeRead == true ? status?.profileError.map(Self.oneLine) : nil
        if errorLine == nil, profileError != subtitle {
            errorLine = profileError
        }
    }

    /// The menu bar icon's SF Symbol.
    public static func menuBarSymbol(state: MonitorState, status: AgentStatus?) -> String {
        if state == .waitingForApproval { return "touchid" }
        return holding(state: state, status: status) == true ? "key.fill" : "key"
    }

    /// What VoiceOver says for the menu bar icon.
    public static func menuBarLabel(state: MonitorState, status: AgentStatus?) -> String {
        if state == .waitingForApproval {
            return status?.fetching?.isConfirmation == true
                ? "Opload, confirm with Touch ID or password" : "Opload, approve if 1Password asks"
        }
        return switch holding(state: state, status: status) {
        case true?: "Opload, secrets loaded"
        case false?: "Opload, nothing loaded"
        case nil: "Opload, state unknown"
        }
    }

    /// Nil where it is not known whether an agent holds something.
    private static func holding(state: MonitorState, status: AgentStatus?) -> Bool? {
        switch state {
        case .notRunning: false
        case .starting, .incompatible, .failed: nil
        case .running, .waitingForApproval: status.map(holds)
        }
    }

    /// The agent may hold values that this profile does not list. An older one
    /// sends no count: then only the profile's entries are known.
    private static func holds(_ status: AgentStatus) -> Bool {
        status.cachedValues.map { $0 > 0 } ?? status.entries.contains(where: \.fresh)
    }

    private static let approval = "Approve if 1Password asks"

    /// What the user has to do for `fetching`, on one line.
    static func waiting(for fetching: Fetching?) -> String {
        fetching?.isConfirmation == true ? "Confirm with Touch ID or password" : approval
    }

    /// Takes away everything that would ask 1Password, and says why.
    private mutating func block(_ blocked: Blocked, held: Bool, status: AgentStatus?) {
        self.blocked = blocked
        controls.removeAll { $0 == .load(enabled: true) || $0 == .load(enabled: false) }
        missing?.offersLoad = false
        button = blocked.button
        // With a profile that cannot be read, that stays the title.
        guard !held, status?.profileCannotBeRead != true else {
            blockedLine = blocked.sentence
            return
        }
        title = blocked.title
        titleTone = .waiting
        subtitle = blocked.sentence
        subtitleDetail = nil
    }

    private mutating func fail(_ title: String, reason: String) {
        self.title = title
        titleTone = .failure
        subtitle = reason
    }

    private mutating func showEmpty(status: AgentStatus?, route: Route, isLoading: Bool) {
        let failures = Self.failures(status)
        if let others = status?.otherValuesText {
            footer = .note(failures > 0 ? "\(others) \(failures) failed." : others)
        } else if failures > 0 {
            footer = .note("\(failures) failed")
        }
        if status?.profileCannotBeRead == true {
            title = "The profile cannot be read"
            titleTone = .failure
        } else if route == .addFromOnePassword {
            title = "No secrets yet"
            subtitle = "Add your first secret from 1Password"
            // What the agent says, such as how to do it in a terminal.
            subtitleDetail = status?.profileError.map(Self.oneLine)
            button = TextButton(label: "Add from 1Password", action: .addFromOnePassword)
        } else {
            subtitle = Self.loadPromise(status)
            controls = [.load(enabled: !isLoading)]
        }
    }

    /// Nothing about how long a value is kept before the agent has said it.
    private static func loadPromise(_ status: AgentStatus?) -> String {
        guard let status else { return approval }
        return "Kept \(kept(status.ttlSeconds > 0 ? status.ttlSeconds : defaultKept)). \(approval)"
    }

    private mutating func showLoaded(status: AgentStatus?, snapshot: AuditSnapshot?, now: Date, isLoading: Bool) {
        title = "Loaded"
        // With a profile that cannot be read there is nothing to load it from.
        missing = Self.missing(status, isLoading: isLoading || status?.profileCannotBeRead == true)
        titleTone = .accent
        // Of what is loaded now: not of what failed, expired or was not loaded.
        let expiries = (status?.entries ?? []).filter(\.fresh)
            .compactMap { $0.expiresAt.flatMap(RFC3339.date(from:)) }.sorted()
        // Within a minute of each other they are one time.
        let differ = expiries.count > 1 && expiries[expiries.count - 1].timeIntervalSince(expiries[0]) > 60
        if let next = expiries.first {
            subtitle = "\(differ ? "Next one forgets" : "Forgets") in \(Self.left(next.timeIntervalSince(now)))"
        }
        guard let snapshot else {
            footer = .note("Reading audit log…")
            return
        }
        guard let model = StripModel(status: status, snapshot: snapshot, now: now) else { return }

        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = snapshot.timeZone
        let loaded = Self.clock(model.start, calendar)
        let forgotten = Self.clock(model.end, calendar)
        let count = model.marks.count
        let days = calendar.dateComponents(
            [.day], from: calendar.startOfDay(for: now), to: calendar.startOfDay(for: model.end)
        ).day ?? 0
        let day = days <= 0 ? "" : days == 1 ? " tomorrow" : " in \(days) days"
        strip = Strip(
            now: model.now, marks: model.marks, loadedLabel: "loaded \(loaded)",
            readsLabel: count == 1 ? "1 read so far" : "\(count) reads so far",
            forgottenLabel: "\(differ ? "last expiry" : "forgets") \(forgotten)\(day)",
            sentence: "Loaded at \(loaded), read \(count == 1 ? "1 time" : "\(count) times") since, "
                + "\(differ ? "last expiry" : "forgets") at \(forgotten)\(day)")

        // Only a read the strip counts, so that the two agree.
        if let last = model.lastRead, let name = last.displayName {
            footer = .lastRead(
                caller: last.caller.name, name: name, ago: Self.ago(now.timeIntervalSince(last.date)),
                traced: last.caller.traced)
        } else {
            footer = .note("No reads yet")
        }
    }

    /// The caller is the app itself when no program or script stands between:
    /// the agent labels it with the bundle name and no `via`. Another program may
    /// have that name, so a request is the user's only while this app has one of
    /// its kind out: a load, one for the add sheet or Doctor, or one to confirm.
    private static func asked(_ fetching: Fetching, isLoading: Bool, ownRequests: Set<String>) -> Footer {
        let caller = CallerLabel(fetching: fetching).name
        if caller == appName {
            if fetching.kind == "load" {
                if isLoading { return .note("You asked to load secrets") }
            } else if fetching.isConfirmation, ownRequests.contains("add") {
                return .note("You are adding a secret from 1Password")
            } else if fetching.isConfirmation || fetching.kind == "use_profile", ownRequests.contains("use_profile") {
                return .note("You asked to use your changed profile file")
            } else if ownRequests.contains(fetching.kind) {
                return .note(
                    fetching.kind == "doctor"
                        ? "Opload is checking 1Password" : "You are choosing a secret from 1Password")
            }
        }
        // Never as the app itself.
        if caller.lowercased() == "opload" {
            return .note("A program named Opload asked for a secret")
        }
        if fetching.isConfirmation { return .note("Asked by \(caller)") }
        return .asked(caller: caller)
    }

    private static func menu(state: MonitorState, status: AgentStatus?, holds: Bool) -> QuitMenu {
        let unknown = QuitMenu(quitNote: "Secrets may stay loaded", quitHelp: nil, offersForget: true)
        switch state {
        case .notRunning:
            return QuitMenu(quitNote: nil, quitHelp: nil, offersForget: false)
        case .starting, .incompatible, .failed:
            return unknown
        case .running, .waitingForApproval:
            guard let status else { return unknown }
            // The app sends what only it can see: sleep, and a user switch.
            let events = status.clearOn.split(separator: ",")
            let help = [
                events.contains("sleep")
                    ? "Without the app, secrets are forgotten after waking instead of before sleep." : nil,
                events.contains("lock")
                    ? "Without the app, a user switch that does not lock the screen does not forget the secrets." : nil,
            ].compactMap { $0 }.joined(separator: " ")
            return QuitMenu(
                quitNote: holds ? "Secrets stay loaded for your shells" : "The agent keeps running",
                quitHelp: help.isEmpty ? nil : help, offersForget: true)
        }
    }

    private static func missing(_ status: AgentStatus?, isLoading: Bool) -> Missing? {
        let stale = (status?.entries ?? []).filter { !$0.fresh }
        let failed = stale.filter { $0.lastError != nil }
        guard !stale.isEmpty else { return nil }
        let text =
            if failed.count == 1 {
                "\(CallerLabel.clean(failed[0].name)) could not be loaded"
            } else if !failed.isEmpty {
                "\(failed.count) secrets could not be loaded"
            } else {
                stale.count == 1 ? "1 secret is not loaded" : "\(stale.count) secrets are not loaded"
            }
        return Missing(
            text: text, tone: failed.isEmpty ? .plain : .waiting, showsShow: !failed.isEmpty, canLoad: !isLoading)
    }

    private static func failures(_ status: AgentStatus?) -> Int {
        (status?.entries ?? []).count { !$0.fresh && $0.lastError != nil }
    }

    /// `text` on one line and safe to display.
    private static func oneLine(_ text: String) -> String {
        ErrorText.oneLine(text)
    }

    private static func clock(_ date: Date, _ calendar: Calendar) -> String {
        let parts = calendar.dateComponents([.hour, .minute], from: date)
        return String(format: "%02d:%02d", parts.hour ?? 0, parts.minute ?? 0)
    }

    private static func kept(_ seconds: Int) -> String {
        if seconds % 3600 == 0 {
            return seconds == 3600 ? "1 hour" : "\(seconds / 3600) hours"
        }
        if seconds < 3600 {
            let minutes = max(seconds / 60, 1)
            return minutes == 1 ? "1 minute" : "\(minutes) minutes"
        }
        return "\(seconds / 3600)h \(seconds % 3600 / 60)m"
    }

    private static func left(_ seconds: TimeInterval) -> String {
        let minutes = Int(seconds) / 60
        if minutes < 1 { return "under a minute" }
        if minutes < 60 { return "\(minutes)m" }
        // More than a day is counted in days.
        return minutes <= 24 * 60
            ? "\(minutes / 60)h \(minutes % 60)m" : "\(minutes / (24 * 60))d \(minutes / 60 % 24)h"
    }

    private static func ago(_ seconds: TimeInterval) -> String {
        let minutes = Int(seconds) / 60
        if minutes < 1 { return "just now" }
        if minutes < 60 { return "\(minutes) min ago" }
        if minutes < 24 * 60 { return "\(minutes / 60) h ago" }
        let days = minutes / (24 * 60)
        return days == 1 ? "1 day ago" : "\(days) days ago"
    }
}

extension PopoverModel {
    /// What the popover of `monitor` shows at `now`. The Settings screen says
    /// itself which settings are not in use yet: `inSettings` leaves that out. So
    /// does `inSecrets` with a changed profile file.
    @MainActor
    public init(
        monitor: AgentMonitor, now: Date, inSettings: Bool = false, inSecrets: Bool = false,
        includeActivity: Bool = true
    ) {
        self.init(
            state: monitor.state, status: monitor.status,
            snapshot: includeActivity && monitor.hasPopoverHistory ? monitor.snapshot : nil, now: now,
            canCancel: monitor.canCancel, offeredAction: monitor.offeredAction, needsRestart: monitor.needsRestart,
            route: monitor.route, lastActionError: monitor.lastActionError, isLoading: monitor.isLoading,
            ownRequests: monitor.ownRequests, promptOpen: monitor.promptIsOpen,
            loadWasCancelled: monitor.loadWasCancelled, needsAccount: monitor.needsAccount,
            settingsWait: monitor.settingsWait && !inSettings, saysProfileChange: !inSecrets)
    }
}
