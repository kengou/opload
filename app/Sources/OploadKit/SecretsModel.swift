// The Secrets screen: the profile's entries as the agent reports them, and the
// removal and the rename of one. `SecretsModel` is pure: the time is `now`, the
// time zone is the audit snapshot's. `EntryEdit` sends the two requests. Both
// hold names, never a value.
import Foundation
import Observation

public struct SecretsModel: Equatable, Sendable {
    public enum State: Equatable, Sendable {
        case inMemory, notLoaded, expired, failed
    }

    public struct Row: Equatable, Sendable, Identifiable {
        /// The name as written: for matching and filtering, never to be shown.
        public let rawName: String
        public let name: String
        /// The 1Password item's title, or `–`.
        public let title: String
        public let vault: String
        public let state: State
        /// The state in words; for a failed entry the sentence for its last
        /// error's code, or the agent's message.
        public let stateText: String
        /// The agent's message, where `stateText` stands in its place.
        public let stateDetail: String?
        /// Reads on the local day of `now`.
        public let reads: Int
        /// The agent's last error, whole and safe to display, also while the
        /// value is still in memory.
        public let lastError: String?
        /// The row above failed for the same reason: it is not said again.
        public internal(set) var repeatsReason = false

        public var id: Data { Data(rawName.utf8) }
        /// The tooltip: the whole name first, as the row may wrap it and there
        /// is no other place to read it.
        public var help: String {
            "\(name). \(state == .failed ? stateDetail ?? stateText : "Open to see or rename it"). Vault \(vault)"
        }

        /// The row in words, for accessibility.
        public var spoken: String {
            "\(name), item \(title), vault \(vault), \(state == .failed ? "failed: " : "")\(stateText), \(readsText)"
        }

        public var readsText: String { "\(reads) \(reads == 1 ? "read" : "reads") today" }

        /// The audit log of this entry, by the name as written.
        @MainActor public func showAudit(in router: ConsoleRouter) {
            router.showAudit(of: rawName)
        }
    }

    public struct Empty: Equatable, Sendable {
        public let title: String
        public let detail: String?
        /// `Load secrets` is the main button, `Add from 1Password` the second.
        public var offersLoad = false
        /// `Show profile in Finder` in place of both.
        public var offersShowProfile = false
    }

    /// The profile file differs from the list the agent keeps, which is `rows`.
    public struct Change: Equatable, Sendable {
        public static let title = "Your profile file was changed outside Opload"
        public static let note = "The change has no effect: Opload keeps using the list below."
        public static let putBack = "Put it back"
        public static let putBackHelp = "Write the file as Opload knows it; the changes in it are lost"
        public static let use = "Use the changed file"
        public static let useHelp =
            "Use the list in the file from now on; a new secret needs Touch ID or your password"
        private static let maxNamed = 5

        /// What differs, a line for each kind of difference.
        public let lines: [String]
        /// `use` is offered: the file can be read.
        public let canUse: Bool

        fileprivate init(_ change: ProfileChange) {
            canUse = change.usable
            guard change.usable else {
                lines = ["The file is missing, empty or cannot be read."]
                return
            }
            lines = [
                ("New in the file", change.added), ("Now for another secret", change.changed),
                ("Not in the file any more", change.removed),
            ].compactMap { what, names in
                guard let names, !names.isEmpty else { return nil }
                let more = names.count - Self.maxNamed
                let shown = names.prefix(Self.maxNamed).map(CallerLabel.neutralize).joined(separator: ", ")
                return "\(what): \(shown)" + (more > 0 ? " and \(more) more" : "")
            }
        }
    }

    public let rows: [Row]
    public let change: Change?
    /// Why there are no rows.
    public let empty: Empty?

    public init(
        status: AgentStatus?, state: MonitorState = .notRunning, snapshot: AuditSnapshot, now: Date,
        route: Route = .load
    ) {
        let reads = snapshot.readsByActor(on: now)
        // Matched scalar by scalar: `String` keys would take two spellings of an
        // accent for one name.
        let counts = Dictionary(
            reads.map { (Data($0.key.utf8), $0.value.values.reduce(0, +)) }, uniquingKeysWith: +)
        var rows = (status?.entries ?? []).map { entry in
            let (state, text, detail) = Self.state(of: entry)
            return Row(
                rawName: entry.name, name: CallerLabel.neutralize(entry.name), title: Self.shown(entry.title),
                vault: Self.shown(entry.vault), state: state, stateText: text, stateDetail: detail,
                reads: counts[Data(entry.name.utf8)] ?? 0,
                lastError: entry.lastError.flatMap { $0.isEmpty ? nil : ErrorText.oneLine($0) })
        }
        for index in rows.indices.dropFirst() where rows[index].state == .failed {
            let above = rows[index - 1]
            rows[index].repeatsReason = above.state == .failed && above.stateText == rows[index].stateText
        }
        self.rows = rows
        change = status?.profileChange.map(Change.init)
        empty = rows.isEmpty ? Self.empty(status, state, route) : nil
    }

    private static func shown(_ text: String?) -> String {
        let shown = CallerLabel.neutralize(text ?? "")
        return shown.isEmpty ? "–" : shown
    }

    /// `fresh` alone says whether the value can still be used.
    private static func state(of entry: EntryStatus) -> (State, String, String?) {
        if entry.fresh {
            return (.inMemory, "In memory", nil)
        }
        if let error = entry.lastError, !error.isEmpty {
            let shown = ErrorText(code: entry.lastErrorCode ?? AgentErrorCode(rawValue: ""), message: error)
            return (.failed, shown.sentence, shown.detail)
        }
        return entry.cachedAt == nil ? (.notLoaded, "Not loaded", nil) : (.expired, "Expired", nil)
    }

    private static func empty(_ status: AgentStatus?, _ state: MonitorState, _ route: Route) -> Empty {
        let first = Empty(title: "No secrets yet", detail: "Pick the first one from 1Password.")
        guard let status else {
            let unknown = "The list is not known"
            return switch state {
            case .starting:
                Empty(title: unknown, detail: "The agent is starting.")
            case .incompatible, .failed:
                Empty(title: "\(unknown) while the agent cannot be reached.", detail: nil)
            case .notRunning where route == .addFromOnePassword:
                first
            case .notRunning, .running, .waitingForApproval:
                Empty(
                    title: "The agent is not running", detail: "Load your secrets to see them here.",
                    offersLoad: true)
            }
        }
        if status.profileCannotBeRead {
            return Empty(
                title: "The profile cannot be read", detail: "Fix the file; the reason is shown above.",
                offersShowProfile: true)
        }
        return first
    }
}

/// The removal and the rename of one entry, and what to do with a changed profile
/// file. The first two act on the name captured when the user asked, whatever the
/// status says by then. After every answer the status is read once before the list
/// is shown again.
@MainActor @Observable
public final class EntryEdit {
    /// The removal that waits for its confirmation.
    public struct Removal: Equatable, Sendable {
        /// The name as written: what is sent, never shown.
        fileprivate let rawName: String
        public let title: String
        public let message: String

        fileprivate init(_ row: SecretsModel.Row) {
            rawName = row.rawName
            title = "Remove \(row.name) from Opload?"
            message =
                "\(row.name): its line is deleted from your profile file. The item in 1Password is not changed, "
                + "and you can add the secret again from 1Password. A shell that already exported the value "
                + "keeps it."
        }
    }

    /// The entry whose sheet is open, as it was when it was opened.
    public struct Entry: Identifiable, Equatable, Sendable {
        public let id = UUID()
        /// The name as written: what is sent, never shown.
        fileprivate let rawName: String
        public let name: String
        /// The 1Password item's title, or `–`.
        public let title: String
        public let vault: String
        public let state: String
        public let error: String?

        fileprivate init(_ row: SecretsModel.Row) {
            rawName = row.rawName
            name = row.name
            title = row.title
            vault = row.vault
            state =
                switch row.state {
                case .failed: "Failed"
                case .inMemory, .notLoaded, .expired: row.stateText
                }
            error = row.lastError
        }
    }

    /// What is said above the list.
    public struct Notice: Equatable, Sendable {
        public let text: String
        /// The agent's own message, where `text` stands in its place.
        public let detail: String?
        /// `Restart agent` goes with it.
        public let offersRestart: Bool

        public init(text: String, detail: String? = nil, offersRestart: Bool = false) {
            self.text = text
            self.detail = detail
            self.offersRestart = offersRestart
        }
    }

    public static let shellsNote =
        "Scripts that use the old name stop working until you change them. Shells that are open now keep a "
        + "value they already exported; to load it under the new name, open a new shell or run "
        + "eval \"$(opload env)\" again."

    public private(set) var removal: Removal?
    /// Whether the confirmation is up. The system sets it to false when it closes
    /// the dialog, which may be before the button's action runs: `removal` stays.
    public var isAsking = false
    /// Set to nil by the system when it closes the sheet.
    public var sheet: Entry?
    /// What the name field of the sheet holds.
    public var newName = "" {
        didSet {
            // It was about the name that was sent.
            if newName != oldValue { nameError = nil }
        }
    }
    /// Why the agent did not take the name, beside the field.
    public private(set) var nameError: String?
    /// What is said above the list. One about the connection is over once the
    /// monitor sees an agent run again.
    public var notice: Notice? {
        saidAt == nil || saidAt == monitor.agentsSeen ? said : nil
    }
    private var said: Notice?
    /// `monitor.agentsSeen` at a notice about the connection; nil for another one.
    private var saidAt: Int?
    /// A request is out, or the status after it: no other one is sent.
    public private(set) var isRunning = false

    @ObservationIgnored private let monitor: AgentMonitor

    public init(monitor: AgentMonitor) {
        self.monitor = monitor
    }

    public static let nameRule = AddSecretModel.nameRule

    /// Something is typed that the agent will not take.
    public var nameBreaksRule: Bool { !trimmedName.isEmpty && !AddSecretModel.isName(trimmedName) }

    public var canRename: Bool {
        guard !isRunning, let sheet else { return false }
        return AddSecretModel.isName(trimmedName) && !trimmedName.utf8.elementsEqual(sheet.rawName.utf8)
    }

    private var trimmedName: String { newName.trimmingCharacters(in: .whitespacesAndNewlines) }

    // MARK: - What the user does

    public func open(_ row: SecretsModel.Row) {
        newName = row.rawName
        nameError = nil
        forgetNotice()
        sheet = Entry(row)
    }

    public func askToRemove(_ row: SecretsModel.Row) {
        guard !isRunning else { return }
        forgetNotice()
        removal = Removal(row)
        isAsking = true
    }

    public func cancelRemoval() {
        removal = nil
        isAsking = false
    }

    /// The screen was left: its sheet and its question go, the notice stays.
    public func closeDialogs() {
        sheet = nil
        cancelRemoval()
    }

    public func confirmRemoval() async {
        guard !isRunning, let removal else { return }
        self.removal = nil
        isAsking = false
        let (answer, agentsBefore) = await send(.remove(name: removal.rawName))
        if case .failure(let error) = answer {
            say(error, agentsBefore: agentsBefore)
        }
        isRunning = false
    }

    public func rename() async {
        guard canRename, let entry = sheet else { return }
        let wanted = trimmedName
        nameError = nil
        let (answer, agentsBefore) = await send(.rename(name: entry.rawName, newName: wanted))
        isRunning = false
        // The user may have closed it meanwhile, and opened another.
        let isOpen = sheet?.id == entry.id
        if isOpen, case .failure(AgentError.agent(let code, let message)) = answer,
            code == .nameTaken || code == .badRequest
        {
            nameError = ErrorText(code: code, message: message).sentence
            return
        }
        if isOpen {
            sheet = nil
        }
        switch answer {
        case .success(let reply):
            if reply.renamed != true {
                say(
                    Notice(
                        text: "\(entry.name) was no longer in the profile, and \(CallerLabel.neutralize(wanted)) "
                            + "already exists. Nothing was changed."))
            }
        case .failure(let error):
            say(error, agentsBefore: agentsBefore)
        }
    }

    /// The profile file gets back what the agent knows.
    public func putProfileBack() async { await settle(.restoreProfile) }

    /// The changed profile file becomes the list. For a new secret macOS asks the
    /// user to confirm.
    public func useChangedProfile() async { await settle(.useProfile) }

    private func settle(_ request: AgentRequest) async {
        guard !isRunning else { return }
        let (answer, agentsBefore) = await send(request)
        if case .failure(let error) = answer {
            say(error, agentsBefore: agentsBefore)
        }
        isRunning = false
    }

    public func restartAgent() async {
        forgetNotice()
        await monitor.restartAgent()
    }

    // MARK: - Requests

    /// Sends and then reads the status. The caller ends `isRunning`. With the
    /// answer comes `monitor.agentsSeen` from before the request.
    private func send(_ request: AgentRequest) async -> (Result<AgentReply, any Error>, agentsBefore: Int) {
        isRunning = true
        forgetNotice()
        let agentsBefore = monitor.agentsSeen
        let answer: Result<AgentReply, any Error>
        do {
            answer = .success(try await monitor.transport.send(request))
        } catch {
            answer = .failure(error)
        }
        await monitor.poll()
        return (answer, agentsBefore)
    }

    private func say(_ notice: Notice, aboutConnection: Bool = false) {
        said = notice
        saidAt = aboutConnection ? monitor.agentsSeen : nil
    }

    /// What a failed removal or rename says. No word about the connection once
    /// an agent has come up since the request: it is no longer true.
    private func say(_ error: any Error, agentsBefore: Int) {
        let aboutConnection = Self.isAboutConnection(error)
        if aboutConnection, monitor.agentsSeen != agentsBefore {
            say(Notice(text: "That did not work. Try again."))
        } else {
            say(Self.notice(for: error), aboutConnection: aboutConnection)
        }
    }

    private func forgetNotice() {
        said = nil
        saidAt = nil
    }

    /// No agent to talk to, or one that is too old. Not a late or unreadable
    /// answer: that is about the request, which may have been done.
    private static func isAboutConnection(_ error: any Error) -> Bool {
        switch error {
        case AgentError.agent(.unknownOp, _), AgentError.incompatible, AgentError.notRunning,
            AgentError.insecureRuntimeDir, AgentError.unreachable:
            true
        default:
            false
        }
    }

    /// Branches on the code, never on the text.
    private static func notice(for error: any Error) -> Notice {
        switch error {
        case AgentError.agent(.unknownOp, _):
            return Notice(
                text: "The running agent is from an older Opload. Restart it, then try again.", offersRestart: true)
        case AgentError.agent(let code, let message):
            let shown = ErrorText(code: code, message: message)
            return Notice(text: shown.sentence, detail: shown.detail, offersRestart: code == .otherProfile)
        default:
            return Notice(
                text: ErrorText.transport(error) ?? CallerLabel.neutralize("\(error)"),
                offersRestart: error as? AgentError == .incompatible)
        }
    }
}
