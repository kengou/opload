// The add sheet: vault, item, field, name. The agent asks 1Password; this holds ids,
// names and labels, never a value, and there is no request that returns one. It
// sends no `clear`, and starts an agent only through the monitor. An answer that
// arrives after a newer request, or after `close()`, is dropped.
import Foundation
import Observation

@MainActor @Observable
public final class AddSecretModel: Identifiable {
    public enum Phase: Equatable, Sendable {
        /// An agent is being looked for or started.
        case starting
        /// There is none to ask: see `startProblem`.
        case startFailed
        /// The agent does not know which 1Password account to use: the first use,
        /// or `changeAccount()`.
        case needsAccount
        case ready
    }

    /// Why there is no agent, in the popover's words.
    public struct StartProblem: Equatable, Sendable {
        public let title: String
        public let message: String?
        public let button: PopoverModel.TextButton
        /// Why the button did not help.
        public let errorLine: String?
        /// The agent's messages, where `message` or `errorLine` is a sentence.
        public let messageDetail: String?
        public let errorDetail: String?

        public var buttonHelp: String { button.help ?? button.label }
        public var messageHelp: String? { messageDetail ?? message }
        public var errorHelp: String? { errorDetail ?? errorLine }
    }

    /// A request that did not work.
    public struct Failure: Equatable, Sendable {
        public let text: String
        /// The agent's message, where `text` stands in its place.
        public let detail: String?
        public var help: String { detail ?? text }
        /// What `Try again` sends; nil when the same request cannot do better.
        public let retry: AgentRequest?
        /// What failed, whether or not it is worth repeating.
        fileprivate let request: AgentRequest
        /// The agent was not there: it is started before the request is repeated.
        fileprivate let needsAgent: Bool
    }

    public struct Vault: Equatable, Sendable, Identifiable {
        public let id: String
        public let name: String
        /// The end of the id, for vaults that would otherwise look alike.
        public fileprivate(set) var shortID: String?
    }

    public struct Item: Equatable, Sendable, Identifiable {
        public let id: String
        public let title: String
        /// The title as the summary names it: cut, and never empty.
        fileprivate let inSentence: String
        /// The category, as words.
        public let kind: String
        public let inProfile: Bool
        /// The end of the id, for items that would otherwise look alike.
        public fileprivate(set) var shortID: String?
        /// The row's second line.
        public var detail: String {
            [kind, shortID.map { "id \($0)" } ?? ""].filter { !$0.isEmpty }.joined(separator: " · ")
        }
    }

    public struct Field: Equatable, Sendable, Identifiable {
        public let id: String
        /// The field's id when it has no label.
        public let label: String
        fileprivate let inSentence: String
        /// The section and the type.
        public let detail: String
        public let suggested: Bool
        public let cacheable: Bool
    }

    public private(set) var phase = Phase.starting
    /// Each list is nil until its answer arrived.
    public private(set) var vaults: [Vault]?
    public private(set) var items: [Item]?
    public private(set) var fields: [Field]?
    public private(set) var vaultID: String?
    public private(set) var itemID: String?
    public private(set) var fieldID: String?
    /// The request that is out.
    public private(set) var pending: AgentRequest?
    public private(set) var failure: Failure?
    public private(set) var nameError: String?
    /// The entry was there already.
    public private(set) var notice: String?
    /// The entry was written: the sheet closes.
    public private(set) var isAdded = false

    /// What is typed as the account, and why it could not be used.
    public var account = ""
    public private(set) var accountError: String?
    /// The account step was asked for: one that is set does not end it.
    @ObservationIgnored private var changesAccount = false

    private var entryName = ""
    private var searchText = ""
    @ObservationIgnored private var nameEdited = false
    /// An `add` went out and no usable answer came: it may have been written.
    private var addUnanswered = false
    /// Counts the requests; only the answer to the last one counts.
    @ObservationIgnored private var generation = 0
    @ObservationIgnored private var closed = false
    @ObservationIgnored private var opened = false
    /// What to send once an agent is there again.
    @ObservationIgnored private var resume: AgentRequest?
    @ObservationIgnored private let monitor: AgentMonitor
    /// Writes the account to the settings; nil without the embedded command.
    @ObservationIgnored private let saveAccount: ((String) async throws -> Void)?

    public init(monitor: AgentMonitor, saveAccount: ((String) async throws -> Void)? = nil) {
        self.monitor = monitor
        self.saveAccount = saveAccount
    }

    /// The name the entry gets in the shell. What the user typed stays.
    public var name: String {
        get { entryName }
        set {
            guard newValue != entryName else { return }
            let before = trimmedName
            entryName = newValue
            nameEdited = true
            // A space around it is not another name. "Already there" stays:
            // the entry is found by its reference, whatever the name.
            if trimmedName != before {
                clearRefusal()
            }
        }
    }

    /// What the items are filtered by. An item it hides is no longer selected:
    /// Add sends nothing that is not in sight. It stays as it is while an `add`
    /// is out.
    public var search: String {
        get { searchText }
        set {
            guard !isAdding else { return }
            searchText = newValue
            dropHiddenSelection()
        }
    }

    /// The items whose title or category holds `search`, whatever the case and
    /// accents.
    public var visibleItems: [Item] {
        let wanted = search.trimmingCharacters(in: .whitespaces)
        let all = items ?? []
        guard !wanted.isEmpty else { return all }
        return all.filter { item in
            [item.title, item.kind].contains {
                $0.range(of: wanted, options: [.caseInsensitive, .diacriticInsensitive]) != nil
            }
        }
    }

    /// Something is typed that the agent will not take.
    public var nameBreaksRule: Bool { !trimmedName.isEmpty && !Self.isName(trimmedName) }

    public var isAdding: Bool {
        if case .add = pending { true } else { false }
    }

    /// An `add` was sent whose entry may be, or may yet be, in the profile:
    /// closing no longer means "without adding".
    private var mayBeAdded: Bool { isAdding || addUnanswered }

    private static let stillAdded = "The entry may still be added to the profile"

    public var cancelLabel: String { mayBeAdded ? "Close" : "Cancel" }
    public var cancelHelp: String { mayBeAdded ? Self.stillAdded : "Close without adding" }
    /// The same beside the buttons; nil while nothing was sent.
    public var cancelNote: String? { mayBeAdded ? Self.stillAdded : nil }

    public var canAdd: Bool {
        phase == .ready && pending == nil && !isAdded && fieldID != nil && Self.isName(trimmedName) && !isRefused
            && !monitor.promptIsOpen
    }

    /// Why Add and Try again are off; nil otherwise, and where the failure
    /// says it already.
    public var promptNote: String? {
        let sentence = ErrorText(code: .promptOpen, message: "").sentence
        return monitor.promptIsOpen && failure?.text != sentence ? sentence : nil
    }

    public var canRetry: Bool { !monitor.promptIsOpen }

    /// The failure's words. The one about an open prompt does not outlive it.
    public var failureText: String? {
        guard let failure else { return nil }
        let isOver = canRetry && failure.text == ErrorText(code: .promptOpen, message: "").sentence
        return isOver ? "The 1Password prompt is closed. Try again." : failure.text
    }

    public var canConnect: Bool { !trimmedAccount.isEmpty }

    /// The vaults could not be listed, which a wrong account may be the reason
    /// for. Not while the agent holds values: the restart would forget them.
    public var canChangeAccount: Bool {
        guard phase == .ready, vaults == nil, failure != nil, canRetry, let status = monitor.status else { return false }
        return TodayModel.holdsNothing(status)
    }

    /// The last `add` got an answer that the same request cannot get past.
    private var isRefused: Bool {
        if nameError != nil || notice != nil { return true }
        guard let failure, case .add = failure.request else { return false }
        return failure.retry == nil
    }

    /// What stands beside a spinner.
    public var waitingText: String { PopoverModel.waiting(for: isAdding ? monitor.status?.fetching : nil) }

    /// What the agent takes as a name, shown beside the field.
    public static let nameRule = "letters, digits and underscore, not starting with a digit, at most 128 characters"

    /// `nameRule`, for this sheet and the rename. The agent still has the last
    /// word.
    static func isName(_ text: String) -> Bool {
        text.utf8.count <= 128 && text.wholeMatch(of: /[A-Za-z_][A-Za-z0-9_]*/) != nil
    }

    /// What `Add to Opload` will do, or what is missing for it. Empty while an
    /// answer keeps Add off: the notice or the error says why.
    public var summary: String {
        if isRefused { return "" }
        guard let vault = vaults?.first(where: { $0.id == vaultID }),
            let item = items?.first(where: { $0.id == itemID }), let fields
        else { return "Pick a vault, an item and a field." }
        guard let field = fields.first(where: { $0.id == fieldID }) else {
            return fields.contains(where: \.cacheable) ? "Choose a field." : "No field of this item can be kept."
        }
        let id = { (shortID: String?) in shortID.map { " (id \($0))" } ?? "" }
        let named = CallerLabel.clean(vault.name) + id(vault.shortID)
        return "Adds \(field.inSentence) of \(item.inSentence)\(id(item.shortID)) from the vault \(named). "
            + "Adding also loads any missing secrets of this profile. "
            + "Then close and reopen the terminals and programs that should use it."
    }

    public var startProblem: StartProblem? {
        guard phase == .startFailed else { return nil }
        let popover = PopoverModel(monitor: monitor, now: Date())
        if let button = popover.button, monitor.offeredAction != nil {
            return StartProblem(
                title: popover.title, message: popover.subtitle, button: button, errorLine: popover.errorLine,
                messageDetail: popover.subtitleDetail, errorDetail: popover.errorDetail)
        }
        // The poll before the start failed: the monitor has no state for that.
        return StartProblem(
            title: "The agent did not start", message: popover.errorLine,
            button: PopoverModel.TextButton(label: "Try again", action: .tryAgain), errorLine: nil,
            messageDetail: popover.errorDetail, errorDetail: nil)
    }

    // MARK: - What the user does

    /// Starts an agent when none runs and lists the vaults.
    /// Once per sheet: a view may ask again.
    public func open() async {
        guard !opened else { return }
        opened = true
        phase = .starting
        await monitor.startAgent()
        await proceed()
    }

    /// The button of `startProblem`. It repeats no load of the monitor's: the
    /// sheet's own request is the only one that asks 1Password.
    public func perform(_ action: PopoverModel.Action) async {
        guard phase == .startFailed else { return }
        phase = .starting
        switch action {
        case .restartAgent: await monitor.restartAgent()
        default: await monitor.startAgent()
        }
        await proceed()
    }

    /// For the view: an agent may turn up by itself.
    public func agentChanged() async {
        guard agentIsThere else { return }
        // Such as an account that was set on the Settings screen.
        guard phase == .startFailed || (phase == .needsAccount && !changesAccount && !lacksAccount) else { return }
        await proceed()
    }

    /// Saves the account, restarts the agent, which reads it only then, and goes
    /// on with what was wanted: the first request that asks 1Password.
    public func connect() async {
        guard phase == .needsAccount, canConnect, !closed else { return }
        accountError = nil
        phase = .starting
        do {
            guard let saveAccount else { throw AgentError.badReply }
            try await saveAccount(trimmedAccount)
        } catch {
            accountError = "The account could not be saved: " + CallerLabel.neutralize("\(error)")
            phase = .needsAccount
            return
        }
        await monitor.restartForNewSettings()
        changesAccount = false
        await proceed()
        if phase == .needsAccount {
            accountError = "The agent did not take the account. Try again."
        }
    }

    public func changeAccount() {
        guard canChangeAccount else { return }
        account = monitor.status?.opAccount ?? ""
        accountError = nil
        failure = nil
        changesAccount = true
        phase = .needsAccount
    }

    public func selectVault(_ id: String) async {
        guard !isAdding, id != vaultID else { return }
        vaultID = id
        items = nil
        itemID = nil
        clearItem()
        await send(.items(vault: id))
    }

    public func selectItem(_ id: String) async {
        guard !isAdding, id != itemID, let vaultID else { return }
        itemID = id
        clearItem()
        await send(.fields(vault: vaultID, item: id))
    }

    public func selectField(_ id: String) {
        guard !isAdding, id != fieldID, fields?.contains(where: { $0.id == id && $0.cacheable }) == true else {
            return
        }
        fieldID = id
        notice = nil
        clearRefusal()
    }

    public func add() async {
        guard canAdd, let vaultID, let itemID, let fieldID else { return }
        await send(.add(vault: vaultID, item: itemID, field: fieldID, name: trimmedName))
    }

    /// Repeats the request that failed.
    public func retry() async {
        guard canRetry, let failure, let request = failure.retry else { return }
        if failure.needsAgent {
            phase = .starting
            resume = request
            self.failure = nil
            await monitor.startAgent()
            await proceed()
        } else {
            await send(request)
        }
    }

    /// The sheet is gone: nothing more is sent and no answer counts. After an
    /// `add` the list is read again, so that an entry that was written shows:
    /// for one that is still out, when its answer comes in.
    public func close() {
        if !closed, !isAdding, addUnanswered {
            Task { [monitor] in await monitor.poll() }
        }
        closed = true
        generation += 1
        pending = nil
    }

    // MARK: - Requests

    private var trimmedName: String { entryName.trimmingCharacters(in: .whitespacesAndNewlines) }

    private var trimmedAccount: String { account.trimmingCharacters(in: .whitespacesAndNewlines) }

    private var lacksAccount: Bool {
        monitor.status?.opAccount.isEmpty ?? false
    }

    private var agentIsThere: Bool {
        switch monitor.state {
        case .running, .waitingForApproval: true
        case .notRunning, .starting, .incompatible, .failed: false
        }
    }

    private func proceed() async {
        guard agentIsThere else {
            phase = .startFailed
            return
        }
        // Asked for before the first request, which could only be refused.
        guard !lacksAccount else {
            phase = .needsAccount
            return
        }
        phase = .ready
        let request = resume ?? (vaults == nil ? .vaults : nil)
        resume = nil
        if let request {
            await send(request)
        }
    }

    private func clearItem() {
        fields = nil
        fieldID = nil
        entryName = ""
        nameEdited = false
        nameError = nil
        failure = nil
        notice = nil
        // What waits for the agent was for the selection that is gone.
        resume = nil
    }

    private func dropHiddenSelection() {
        guard let itemID, !visibleItems.contains(where: { $0.id == itemID }) else { return }
        self.itemID = nil
        clearItem()
        // Its fields must not come back.
        if case .fields = pending {
            generation += 1
            pending = nil
        }
    }

    /// The last `add`, refused or waiting for the agent, is no longer the
    /// request the button would send.
    private func clearRefusal() {
        nameError = nil
        if case .add = failure?.request {
            failure = nil
        }
        if case .add = resume {
            resume = nil
        }
    }

    private func send(_ request: AgentRequest) async {
        guard !closed else { return }
        generation += 1
        let sent = generation
        pending = request
        failure = nil
        let answer: Result<AgentReply, any Error>
        do {
            answer = .success(try await monitor.transport.send(request))
        } catch {
            answer = .failure(error)
        }
        guard sent == generation else {
            // Only `close()` overtakes an `add`.
            if case .add = request { await monitor.poll() }
            return
        }
        pending = nil
        switch answer {
        case .success(let reply): await take(reply, to: request)
        case .failure(let error): take(error, of: request)
        }
    }

    private func take(_ reply: AgentReply, to request: AgentRequest) async {
        switch request {
        case .vaults:
            vaults = Self.toldApart((reply.vaults ?? []).map { Vault(id: $0.id, name: CallerLabel.neutralize($0.name)) })
            if let first = vaults?.first {
                await selectVault(first.id)
            }
        case .items:
            items = Self.toldApart((reply.items ?? []).map(Self.item))
        case .fields:
            let found = reply.fields ?? []
            fields = found.map(Self.field)
            fieldID = found.first { $0.suggested && $0.cacheable }?.id
            if !nameEdited {
                let suggested = reply.suggestedName ?? ""
                entryName = Self.isName(suggested) ? suggested : ""
            }
        case .add:
            // Added or there already: nothing is open any more.
            addUnanswered = false
            if reply.added == true {
                isAdded = true
                // A load under way may have read the profile before the entry
                // was in it, and `load()` does nothing beside one.
                while monitor.isLoading {
                    await loadingChanges()
                }
                // Has the agent load the new entry and refreshes the list.
                await monitor.load()
            } else {
                notice = "Already there as \(CallerLabel.neutralize(reply.name ?? trimmedName))"
            }
        case .status, .warm, .refresh, .clear, .cancel, .remove, .rename, .useProfile, .restoreProfile, .doctor, .stop:
            break
        }
    }

    private func loadingChanges() async {
        await withCheckedContinuation { changed in
            withObservationTracking {
                _ = monitor.isLoading
            } onChange: {
                changed.resume()
            }
        }
    }

    /// Branches on the code, never on the text.
    private func take(_ error: any Error, of request: AgentRequest) {
        var retry: AgentRequest? = request
        var needsAgent = false
        let text: String
        var detail: String?
        switch error {
        case AgentError.agent(let code, let message):
            let shown = ErrorText(code: code, message: message)
            // No message and no sentence for the code: it says at least itself.
            let unsaid = message.isEmpty && !code.rawValue.isEmpty && shown == ErrorText(code: .internal, message: "")
            text = unsaid ? "The request failed (\(CallerLabel.clean(code.rawValue)))" : shown.sentence
            detail = shown.detail
            if code == .nameTaken {
                nameError = text
                return
            }
            monitor.noteRefusal(code)
            if code == .noAccount {
                // An `add` is left to another click.
                if case .add = request {} else { resume = request }
                phase = .needsAccount
                return
            }
            if code == .badRequest {
                retry = nil
            }
        default:
            switch error {
            case AgentError.timeout, AgentError.closed, AgentError.badReply: noteUnanswered(request)
            case AgentError.notRunning, AgentError.incompatible: needsAgent = true
            default: break
            }
            text = ErrorText.transport(error) ?? CallerLabel.neutralize("\(error)")
        }
        failure = Failure(text: text, detail: detail, retry: retry, request: request, needsAgent: needsAgent)
    }

    private func noteUnanswered(_ request: AgentRequest) {
        if case .add = request { addUnanswered = true }
    }

    // MARK: - Words

    private static func item(_ info: ItemInfo) -> Item {
        let untitled = info.title.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
        return Item(
            id: info.id, title: untitled ? "Untitled item" : CallerLabel.neutralize(info.title),
            inSentence: untitled ? "an untitled item" : CallerLabel.clean(info.title),
            kind: words(CallerLabel.neutralize(info.category)), inProfile: info.inProfile)
    }

    /// Items that are drawn with the same title and category get the end of
    /// their id.
    private static func toldApart(_ items: [Item]) -> [Item] {
        let alike = Dictionary(grouping: items) { [drawn($0.title), $0.kind] }
        return items.map { item in
            guard alike[[drawn(item.title), item.kind], default: []].count > 1 else { return item }
            var item = item
            item.shortID = shortID(item.id)
            return item
        }
    }

    /// The same for vaults that are drawn with the same name.
    private static func toldApart(_ vaults: [Vault]) -> [Vault] {
        let alike = Dictionary(grouping: vaults) { drawn($0.name) }
        return vaults.map { vault in
            guard alike[drawn(vault.name), default: []].count > 1 else { return vault }
            var vault = vault
            vault.shortID = shortID(vault.id)
            return vault
        }
    }

    /// What the eye gets of a title or a name: the 64 characters the summary
    /// shows, whatever their case, their blanks (the braille one too) as single
    /// spaces and none at the ends.
    private static func drawn(_ text: String) -> String {
        text.unicodeScalars.prefix(64)
            .split { $0.properties.isWhitespace || $0 == "\u{2800}" }
            .map { String($0).lowercased() }
            .joined(separator: " ")
    }

    private static func shortID(_ id: String) -> String {
        CallerLabel.neutralize(String(id.suffix(4)).lowercased())
    }

    private static func field(_ info: FieldInfo) -> Field {
        let unlabelled = info.label.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty
        let type =
            switch info.type {
            case "STRING": "text"
            case "OTP": "one-time password"
            default: words(CallerLabel.neutralize(info.type)).lowercased()
            }
        return Field(
            id: info.id, label: CallerLabel.neutralize(unlabelled ? info.id : info.label),
            inSentence: unlabelled ? "the field \(CallerLabel.clean(info.id))" : CallerLabel.clean(info.label),
            detail: [CallerLabel.neutralize(info.section), type].filter { !$0.isEmpty }.joined(separator: " · "),
            suggested: info.suggested, cacheable: info.cacheable)
    }

    /// `API_CREDENTIAL` as `API credential`.
    private static func words(_ code: String) -> String {
        let words = code.split(separator: "_").map { word in
            ["API", "SSH", "ID", "URL"].contains(String(word)) ? String(word) : word.lowercased()
        }
        let joined = words.joined(separator: " ")
        return joined.prefix(1).uppercased() + joined.dropFirst()
    }
}

/// Whether the add sheet is up, and with which model. The system sets `model`
/// back to nil when it closes the sheet.
@MainActor @Observable
public final class AddSheet {
    public var model: AddSecretModel?

    public init() {}

    /// Takes the router's request for the sheet, if there is one.
    public func answer(
        _ router: ConsoleRouter, monitor: AgentMonitor, saveAccount: ((String) async throws -> Void)? = nil
    ) {
        guard router.wantsAddSheet else { return }
        router.wantsAddSheet = false
        if model == nil {
            model = AddSecretModel(monitor: monitor, saveAccount: saveAccount)
        }
    }
}
