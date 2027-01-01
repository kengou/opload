// The Doctor screen: the agent's checks, run only when the user asks. The last
// results live in the router, which the side menu and Today read too. The
// details hold paths and fixed sentences, never a value.
import Foundation
import Observation

@MainActor @Observable
public final class DoctorModel {
    public enum Mark: Equatable, Sendable {
        case ok, warning, failed
    }

    public struct Row: Equatable, Sendable, Identifiable {
        public let id: Int
        public let name: String
        /// The status in words, so that colour is never alone.
        public let word: String
        public let mark: Mark
        public let detail: String
        /// The agent's text, where `detail` stands in its place.
        public var agentText: String? = nil
        /// The button to Settings belongs to this row.
        public var offersSettings = false

        public var help: String { agentText ?? detail }

        /// The row as one sentence, for accessibility.
        public var spoken: String { "\(name), \(word): \(detail)" }
    }

    /// What gets the user out of a problem. Running again is always offered.
    public enum Fix: Equatable, Sendable {
        case restartAgent
        /// A button of the popover.
        case agent(PopoverModel.TextButton)
    }

    /// Why the last run has no results.
    public struct Problem: Equatable, Sendable {
        public let title: String?
        public let message: String
        /// The agent's message, where `message` stands in its place.
        public let detail: String?
        public let fix: Fix?

        public var help: String { detail ?? message }

        public init(title: String?, message: String, detail: String? = nil, fix: Fix?) {
            self.title = title
            self.message = message
            self.detail = detail
            self.fix = fix
        }
    }

    public struct Screen: Equatable, Sendable {
        public var rows: [Row] = []
        /// The time of the last finished run.
        public var lastRun: String?
        /// What a run that is out waits for; nil when none is.
        public var progress: String?
        public var problem: Problem?
        /// What stands under the title.
        public var approvalNote = DoctorModel.approvalNote
        /// An earlier 1Password prompt is still open: `approvalNote` says so.
        public var isBlocked = false

        public var canRun: Bool { progress == nil && !isBlocked }
    }

    public nonisolated static let approvalNote = "This may ask for your approval in 1Password."

    /// The button of the row of the account check.
    public nonisolated static let openSettings = "Open Settings"

    private enum Failure: Equatable {
        /// The agent refused: the sentence is chosen by the code.
        case refused(AgentErrorCode, String)
        case timeout
        /// There is no agent to ask: the monitor knows why.
        case noAgent
        case other(String)
    }

    private var isRunning = false
    /// `perform` is out.
    private var isFixing = false
    private var failure: Failure?
    private var ranAt: Date?

    @ObservationIgnored public let router: ConsoleRouter
    @ObservationIgnored private let monitor: AgentMonitor
    @ObservationIgnored private let now: @Sendable () -> Date

    public init(monitor: AgentMonitor, router: ConsoleRouter, now: @escaping @Sendable () -> Date = { Date() }) {
        self.monitor = monitor
        self.router = router
        self.now = now
    }

    public nonisolated static func name(of id: String) -> String {
        switch id {
        case "app_library": "1Password app"
        case "account": "1Password account"
        case "op_session": "1Password sign-in"
        case "entitlement": "Library loading"
        case "settings": "Settings file"
        case "profile": "Profile"
        case "runtime_dir": "Runtime folder"
        case "audit_dir": "Audit log folder"
        case "audit_write": "Audit log writing"
        case "lock_watch": "Screen lock watch"
        case "code_signing": "Code signing"
        default: CallerLabel.clean(id)
        }
    }

    public var screen: Screen {
        var screen = Screen()
        screen.rows = Self.rows(of: router.lastChecks)
        screen.lastRun = router.lastChecks.isEmpty ? nil : ranAt.map(clockTime)
        if monitor.promptIsOpen {
            screen.isBlocked = true
            screen.approvalNote = ErrorText(code: .promptOpen, message: "").sentence
        }
        if isRunning {
            screen.progress =
                monitor.state == .waitingForApproval ? "Approve if 1Password asks" : "Running the checks"
        } else {
            screen.problem = problem
        }
        return screen
    }

    /// Asks the agent for its checks, starting one when none runs. Does nothing
    /// while a run is out.
    public func run() async {
        guard !isRunning, !monitor.promptIsOpen else { return }
        isRunning = true
        defer { isRunning = false }
        failure = nil
        await monitor.startAgent()
        guard agentIsThere else {
            failure = .noAgent
            return
        }
        do {
            let reply = try await monitor.transport.send(.doctor)
            guard let checks = reply.checks else { throw AgentError.badReply }
            router.lastChecks = checks
            router.checkedAgent = monitor.agentsSeen
            ranAt = now()
            if checks.contains(where: { $0.id == "account" && $0.status == "fail" }) {
                monitor.noteRefusal(.noAccount)
            }
        } catch {
            if case AgentError.agent(let code, _) = error {
                monitor.noteRefusal(code)
            }
            // Which text a refusal gets depends on what the agent says now.
            await monitor.poll()
            failure = Self.failure(of: error)
        }
    }

    /// The button of `Problem.fix`. Does nothing while something is out. It may
    /// repeat a load that failed with the agent's start, which asks 1Password at
    /// most once; the checks, which ask too, are left for the user to run.
    public func perform(_ fix: Fix) async {
        guard !isRunning, !isFixing else { return }
        let action: PopoverModel.Action =
            switch fix {
            case .restartAgent: .restartAgent
            case .agent(let button): button.action
            }
        isFixing = true
        if action == .restartAgent {
            await monitor.restartAgent()
        } else {
            await monitor.tryAgain()
            // `tryAgain` only polls when the monitor has no failed action.
            if monitor.state == .notRunning {
                await monitor.startAgent()
            }
        }
        failure = agentIsThere ? nil : .noAgent
        isFixing = false
    }

    private var agentIsThere: Bool {
        switch monitor.state {
        case .running, .waitingForApproval: true
        case .notRunning, .starting, .incompatible, .failed: false
        }
    }

    private static func failure(of error: any Error) -> Failure {
        switch error {
        case AgentError.agent(let code, let message): .refused(code, message)
        case AgentError.timeout: .timeout
        case AgentError.notRunning, AgentError.incompatible: .noAgent
        default: .other(ErrorText.transport(error) ?? oneLine("\(error)"))
        }
    }

    private var problem: Problem? {
        let plain = { (message: String) in Problem(title: nil, message: message, fix: nil) }
        switch failure {
        case nil: return nil
        // The note under the title says it, for as long as it is so.
        case .refused(.promptOpen, _): return nil
        case .refused(let code, let message):
            let shown = ErrorText(code: code, message: message)
            // Not that the screen is locked: the agent cannot see whether it is.
            if code == .locked, monitor.needsRestart {
                return Problem(
                    title: nil, message: "The agent no longer notices the screen lock, so it refuses requests.",
                    detail: shown.detail, fix: .restartAgent)
            }
            // No message and no sentence for the code: nothing was said yet.
            if message.isEmpty, shown == ErrorText(code: .internal, message: "") {
                return plain("The checks did not work. Run them again.")
            }
            let here = Self.shown(code, message)
            return Problem(title: nil, message: here.sentence, detail: here.detail, fix: nil)
        case .timeout:
            return plain(
                "The checks did not finish in time. If 1Password asks for approval, answer it and run them again.")
        case .other(let message):
            return plain(message.isEmpty ? "The checks did not work. Run them again." : message)
        case .noAgent:
            // An agent may have turned up since.
            guard !agentIsThere else { return nil }
            let popover = PopoverModel(monitor: monitor, now: now())
            if let button = popover.button, monitor.offeredAction != nil {
                var message = popover.subtitle ?? popover.errorLine ?? ""
                if case .failed(let code, _) = monitor.state, let own = Self.onDoctor(code) {
                    message = own
                }
                return Problem(
                    title: popover.title, message: message,
                    detail: popover.subtitle == nil ? popover.errorDetail : popover.subtitleDetail,
                    fix: .agent(button))
            }
            return Problem(
                title: "The agent is not running",
                message: popover.errorLine ?? "Run the checks again: that starts one.",
                detail: popover.errorDetail, fix: nil)
        }
    }

    /// The sentences of `ErrorText` that send the user to this screen, as they
    /// read on it.
    private nonisolated static func onDoctor(_ code: AgentErrorCode) -> String? {
        switch code {
        case .notSignedIn:
            "1Password did not approve. Close any 1Password prompt that is still open, then run the checks again."
        case .lockWatchUnavailable: "Opload cannot watch the screen lock, so no secret was given out."
        default: nil
        }
    }

    private nonisolated static func shown(
        _ code: AgentErrorCode, _ message: String
    ) -> (sentence: String, detail: String?) {
        let text = ErrorText(code: code, message: message)
        return (onDoctor(code) ?? text.sentence, text.detail)
    }

    private func clockTime(_ date: Date) -> String {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = monitor.snapshot.timeZone
        let parts = calendar.dateComponents([.hour, .minute], from: date)
        return String(format: "%02d:%02d", parts.hour ?? 0, parts.minute ?? 0)
    }

    /// Failed checks first, then warnings, then what passed, each group in the
    /// agent's order.
    nonisolated static func rows(of checks: [DoctorCheck]) -> [Row] {
        let rank = { (mark: Mark) in
            switch mark {
            case .failed: 0
            case .warning: 1
            case .ok: 2
            }
        }
        // The sign-in fails for want of an account in words for a terminal.
        let noAccount = checks.contains { $0.id == "account" && $0.status == "fail" }
        return checks.enumerated().map { row($1, at: $0, noAccount: noAccount) }
            .sorted { (rank($0.mark), $0.id) < (rank($1.mark), $1.id) }
    }

    private nonisolated static func row(_ check: DoctorCheck, at index: Int, noAccount: Bool) -> Row {
        let (mark, word): (Mark, String) =
            switch check.status {
            case "ok": (.ok, "ok")
            case "warn": (.warning, "warning")
            case "fail": (.failed, "failed")
            default: (.warning, CallerLabel.clean(check.status))
            }
        let name = name(of: check.id)
        guard noAccount, ["account", "op_session"].contains(check.id), check.status == "fail" else {
            return Row(id: index, name: name, word: word, mark: mark, detail: oneLine(check.detail))
        }
        return Row(
            id: index, name: name, word: word, mark: mark,
            detail: ErrorText(code: .noAccount, message: "").sentence, agentText: oneLine(check.detail),
            offersSettings: check.id == "account")
    }

    /// `text` on one line and safe to display.
    private nonisolated static func oneLine(_ text: String) -> String {
        text.split(whereSeparator: \.isNewline).map { CallerLabel.neutralize(String($0)) }.joined(separator: " ")
    }
}
