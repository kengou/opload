// The app's one picture of the agent. It learns by polling and by the answers to
// what the user asked for; nothing tells it anything. It holds no secret and
// sends no request that would answer with one.
import Foundation
import Observation
import Synchronization

public enum MonitorState: Equatable, Sendable {
    case notRunning
    /// An agent is being started and does not answer yet.
    case starting
    case running(pid: Int)
    /// The agent waits for 1Password or for Touch ID: `status.fetching` says for
    /// what.
    case waitingForApproval
    /// The agent is from another opload version.
    case incompatible
    case failed(code: AgentErrorCode, message: String)
}

/// What the views offer to get out of a state.
public enum OfferedAction: Equatable, Sendable {
    /// `restartAgent()`.
    case restartAgent
    /// `tryAgain()`.
    case tryAgain
}

/// Where the "load secrets" button leads.
public enum Route: Equatable, Sendable {
    case load
    /// There is nothing to load yet.
    case addFromOnePassword
}

/// A part of the app that shows the agent while it is on screen.
public enum Surface: Hashable, Sendable {
    case popover
    case console
}

/// Why the last thing the user asked for did not work.
public struct ActionError: Equatable, Sendable {
    /// Empty when the failure has no code.
    public var code: AgentErrorCode
    public var message: String

    public init(code: AgentErrorCode, message: String) {
        self.code = code
        self.message = message
    }
}

/// What the monitor needs of the embedded command.
public protocol AgentStarter: Sendable {
    func startAgent() async throws -> StartResult
}

extension EmbeddedCLI: AgentStarter {}

extension Clock where Duration == Swift.Duration {
    /// Whether `limit` has passed since this call.
    fileprivate func expiry(after limit: Swift.Duration) -> () -> Bool {
        let deadline = now.advanced(by: limit)
        return { now >= deadline }
    }
}

/// The transport the monitor hands out. It knows which requests of this app are
/// out that make the agent ask 1Password for something else than a load, and counts
/// the clears and the cancels the user asked for.
///
/// It must never need the main thread: `SystemEvents` blocks that one until its
/// `clear` is sent through here, just before the Mac sleeps. So it is not on the
/// main actor, and every other request passes straight through.
private final class CountingTransport: AgentTransport {
    private let wrapped: any AgentTransport
    /// How many are out, by the kind the agent reports in `fetching.kind`; while
    /// the user is asked to confirm one, it reports `confirm` instead.
    private let out = Mutex<[String: Int]>([:])
    /// The `manual` clears sent and answered. The app's clears for a sleep, a
    /// lock or a user switch are not among them.
    private let clears = Mutex((sent: 0, answered: 0))
    private let cancels = Mutex((sent: 0, answered: 0))

    init(_ wrapped: any AgentTransport) {
        self.wrapped = wrapped
    }

    var kinds: Set<String> { out.withLock { Set($0.filter { $0.value > 0 }.keys) } }
    var clearsSent: Int { clears.withLock { $0.sent } }
    var clearsAnswered: Int { clears.withLock { $0.answered } }
    var cancelsSent: Int { cancels.withLock { $0.sent } }
    var cancelsAnswered: Int { cancels.withLock { $0.answered } }

    func send(_ request: AgentRequest, timeout: Duration) async throws -> AgentReply {
        let kind: String? =
            switch request {
            case .vaults: "vaults"
            case .items: "items"
            case .fields: "fields"
            case .add: "add"
            case .useProfile: "use_profile"
            case .doctor: "doctor"
            case .status, .warm, .refresh, .clear, .cancel, .stop, .remove, .rename, .restoreProfile: nil
            }
        let isClear = request == .clear(source: .manual)
        if let kind { out.withLock { $0[kind, default: 0] += 1 } }
        if isClear { clears.withLock { $0.sent += 1 } }
        if request == .cancel { cancels.withLock { $0.sent += 1 } }
        defer {
            if let kind { out.withLock { $0[kind, default: 0] -= 1 } }
            if isClear { clears.withLock { $0.answered += 1 } }
            if request == .cancel { cancels.withLock { $0.answered += 1 } }
        }
        return try await wrapped.send(request, timeout: timeout)
    }
}

@MainActor @Observable
public final class AgentMonitor {
    private static let visibleInterval = Duration.seconds(2)
    private static let hiddenInterval = Duration.seconds(30)
    /// How often and how long a stop asks whether the old agent is gone.
    private static let exitInterval = Duration.milliseconds(100)
    private static let exitLimit = Duration.seconds(5)

    private enum Action {
        case load, startAgent, restartAgent, cancel, clear
    }

    /// How far the app's own load is, as long as the user can cancel it.
    private enum LoadStage {
        /// No load, an answered one, or one cancelled before its `warm`.
        case none
        /// The agent is asked for: no `warm` was sent yet.
        case preparing
        case sent
    }

    /// What one `status` request found.
    private enum Probe {
        /// `pid` is nil when the reply names none.
        case answered(pid: Int?)
        case notRunning
        case incompatible
        case failed(any Error)
    }

    public private(set) var state = MonitorState.notRunning
    /// What the agent last answered; nil when there is none to ask.
    public private(set) var status: AgentStatus? {
        didSet {
            guard status == nil else { return }
            promptIsOpen = false
            loadWasCancelled = false
        }
    }
    /// An abandoned call to 1Password is out and worth showing: until it is
    /// back, nothing that needs 1Password works. One `status` that says so does
    /// not count by itself, as the call may be back with the next one.
    public private(set) var promptIsOpen = false
    /// No agent runs and there is no profile file: where a new setup stands.
    public private(set) var hasNoProfile = false
    /// What the settings file says, as `SettingsModel` last read or wrote it.
    var fileSettings: FileSettings?
    /// This app's `Cancel` ended the load that left that call behind.
    public private(set) var loadWasCancelled = false
    /// The pid of the agent that refused a request for want of an account.
    private var agentWithoutAccount: Int?
    /// Goes up each time an agent answers that was not the one known before:
    /// after none could be asked, or with another pid.
    public private(set) var agentsSeen = 0
    /// The history needed by the visible screens, as of the last poll.
    public private(set) var snapshot: AuditSnapshot
    /// An empty snapshot before the first visible poll does not mean zero reads.
    private var loadedHistory = AuditStore.History.none
    public var hasFullAuditHistory: Bool {
        if case .all = loadedHistory { return true }
        return false
    }
    var hasPopoverHistory: Bool {
        if case .none = loadedHistory { return false }
        return true
    }
    public private(set) var lastActionError: ActionError?
    /// A `warm` is on its way or waiting.
    public private(set) var isLoading = false
    private var loadStage = LoadStage.none
    /// Goes up with each `warm` sent, which may make 1Password ask.
    @ObservationIgnored private var loadsSent = 0

    @ObservationIgnored let transport: any AgentTransport
    @ObservationIgnored private let counting: CountingTransport
    @ObservationIgnored private let starter: any AgentStarter
    @ObservationIgnored private let paths: Paths
    @ObservationIgnored private let clock: any Clock<Duration>
    @ObservationIgnored private let timeZone: TimeZone
    @ObservationIgnored private let now: @Sendable () -> Date

    @ObservationIgnored private var visible: Set<Surface> = []
    @ObservationIgnored private var timer: Task<Void, Never>?
    @ObservationIgnored private var polling: Task<Probe, Never>?
    @ObservationIgnored private var pollAgain = false
    @ObservationIgnored private var starting: Task<Bool, Never>?
    @ObservationIgnored private var restarting: Task<Bool, Never>?
    /// Restarts that ended with a new agent, and stops: a request sent before
    /// one of them was cut off by it.
    @ObservationIgnored private var restarts = 0
    /// The old agent is ending: what it still answers changes nothing.
    @ObservationIgnored private var awaitingExit = false
    /// Between stopping or starting and the answer to it.
    @ObservationIgnored private var launching = false
    /// A start failed and no agent was seen since, so the reason stays on screen.
    @ObservationIgnored private var startFailed = false
    @ObservationIgnored private var failedAction: Action?
    /// The user asked to forget and quit: nothing may bring an agent back.
    @ObservationIgnored private var isForgetting = false
    @ObservationIgnored private var auditStore: (directory: String, store: AuditStore)?
    /// For read notifications: a poll is about to read the log in this directory.
    @ObservationIgnored var beforeAuditPoll: ((URL) -> Void)?
    /// What that read found appended.
    @ObservationIgnored var afterAuditPoll: (([AuditRecord]) -> Void)?
    /// A popover or console came on screen. Opening the popover need not make
    /// the app active.
    @ObservationIgnored var surfaceOpened: (() -> Void)?
    /// Nil until the log was read once.
    var auditDirectory: URL? {
        auditStore.map { URL(filePath: $0.directory, directoryHint: .isDirectory) }
    }

    public init(
        transport: any AgentTransport, starter: any AgentStarter, paths: Paths,
        clock: any Clock<Duration> = ContinuousClock(), timeZone: TimeZone = .current,
        now: @escaping @Sendable () -> Date = { Date() }
    ) {
        counting = CountingTransport(transport)
        self.transport = counting
        self.starter = starter
        self.paths = paths
        self.clock = clock
        self.timeZone = timeZone
        self.now = now
        snapshot = AuditSnapshot(records: [], undecodableLines: 0, timeZone: timeZone)
    }

    // MARK: - What the views ask

    public var offeredAction: OfferedAction? {
        switch state {
        case .incompatible:
            .restartAgent
        case .failed:
            .tryAgain
        case .notRunning, .starting, .running, .waitingForApproval:
            nil
        }
    }

    /// The running agent has no account and said so when asked for something.
    public var needsAccount: Bool {
        guard let status, status.opAccount.isEmpty else { return false }
        return agentWithoutAccount == status.pid || status.entries.contains { $0.lastErrorCode == .noAccount }
    }

    /// For the refusal of a request of this app.
    func noteRefusal(_ code: AgentErrorCode) {
        if code == .noAccount {
            agentWithoutAccount = status?.pid
        }
        if code == .promptOpen {
            promptIsOpen = true
        }
    }

    /// While the app's own load is under way, in every state of the agent.
    public var canCancel: Bool { loadStage != .none }

    /// The agent was to forget on lock and cannot see the lock any more.
    public var needsRestart: Bool {
        guard let status else { return false }
        return status.clearOn.split(separator: ",").contains("lock") && status.lockWatch == "inactive"
    }

    /// The running agent does not use the settings of the file yet: it reads them
    /// when it starts.
    public var settingsWait: Bool {
        guard let fileSettings, let status else { return false }
        return !fileSettings.waiting(for: status).isEmpty
    }

    /// The kinds of the requests of this app, not its loads, that are out.
    public var ownRequests: Set<String> { counting.kinds }

    public var route: Route {
        switch status?.profileErrorCode {
        case .noProfile?, .emptyProfile?: .addFromOnePassword
        default: hasNoProfile ? .addFromOnePassword : .load
        }
    }

    // MARK: - Polling

    /// Polls now and then on the clock until `stop()`.
    public func start() {
        guard timer == nil else { return }
        schedule(pollingFirst: true)
    }

    public func stop() {
        timer?.cancel()
        timer = nil
    }

    public func setVisible(_ surface: Surface, _ isVisible: Bool) {
        let before = interval
        let opened = isVisible && visible.insert(surface).inserted
        if !isVisible {
            visible.remove(surface)
        }
        if opened {
            surfaceOpened?()
        }
        guard timer != nil, opened || interval != before else { return }
        schedule(pollingFirst: opened)
    }

    /// Asks the agent now. Never two requests at a time: who asks while one is
    /// out gets the answer to a new one, sent after it.
    public func poll() async {
        _ = await probe()
    }

    private var interval: Duration {
        visible.isEmpty ? Self.hiddenInterval : Self.visibleInterval
    }

    private func schedule(pollingFirst: Bool) {
        timer?.cancel()
        timer = Task { [weak self, clock, paths] in
            // Loaded before the first system event, which has no time for it.
            _ = try? await paths.info()
            guard !Task.isCancelled else { return }
            if pollingFirst {
                // The log first: a slow agent must not keep a screen from its history.
                await self?.readAuditLog()
                await self?.poll()
            }
            while !Task.isCancelled {
                guard let interval = self?.interval else { return }
                do {
                    try await clock.sleep(for: interval)
                } catch {
                    return
                }
                await self?.poll()
            }
        }
    }

    private func probe() async -> Probe {
        if let polling {
            pollAgain = true
            return await polling.value
        }
        let task = Task {
            var result: Probe
            repeat {
                pollAgain = false
                result = await ask()
                await readAuditLog()
            } while pollAgain
            polling = nil
            return result
        }
        polling = task
        return await task.value
    }

    private func ask() async -> Probe {
        do {
            let reply = try await transport.send(.status)
            // The old agent's last answers change nothing.
            if awaitingExit { return .answered(pid: reply.status?.pid) }
            guard let answered = reply.status else { return .failed(AgentError.badReply) }
            if status?.pid != answered.pid {
                agentsSeen += 1
            }
            let open = answered.promptOpen == true
            let shown = open && (promptIsOpen || loadWasCancelled || status?.promptOpen == true)
            if promptIsOpen && !shown {
                loadWasCancelled = false
            }
            promptIsOpen = shown
            hasNoProfile = false
            status = answered
            dropSettledError(answered)
            state = answered.fetching == nil ? .running(pid: answered.pid) : .waitingForApproval
            startFailed = false
            return .answered(pid: answered.pid)
        } catch AgentError.notRunning {
            status = nil
            if launching {
                state = .starting
            } else if !startFailed {
                state = .notRunning
            }
            if let profile = (try? await paths.info())?.profile {
                hasNoProfile = !FileManager.default.fileExists(atPath: profile)
            }
            return .notRunning
        } catch AgentError.incompatible {
            status = nil
            startFailed = false
            state = launching ? .starting : .incompatible
            return .incompatible
        } catch let error as AgentError where error == .timeout || error == .closed || error == .badReply {
            // A busy or ending agent: what was last known stands.
            return .failed(error)
        } catch {
            // Such as an unsafe runtime directory, or paths that cannot be read.
            status = nil
            if !launching && !startFailed {
                state = .failed(code: .internal, message: actionError(error).message)
            }
            return .failed(error)
        }
    }

    private func readAuditLog() async {
        guard let log = await auditLog() else {
            // There is no directory to read. The monitor reports the path error.
            loadedHistory = auditHistory
            return
        }
        beforeAuditPoll?(URL(filePath: log.directory, directoryHint: .isDirectory))
        let appended = await read(log.store)
        afterAuditPoll?(appended)
    }

    /// A read between two polls, such as after an event of the file system: it
    /// asks the agent nothing, and what it finds appended is only returned.
    func readAuditAppended() async -> [AuditRecord] {
        guard let log = await auditLog() else { return [] }
        return await read(log.store)
    }

    /// The store of the directory the agent writes to; nil when none is known.
    private func auditLog() async -> (directory: String, store: AuditStore)? {
        var directory = status?.auditDir ?? ""
        if directory.isEmpty {
            directory = (try? await paths.info())?.auditDir ?? ""
        }
        guard !directory.isEmpty else { return nil }
        if auditStore?.directory != directory {
            let url = URL(filePath: directory, directoryHint: .isDirectory)
            auditStore = (directory, AuditStore(directory: url, timeZone: timeZone, now: now))
        }
        return auditStore
    }

    /// The icon uses only status. Drop history on the next hidden poll so a
    /// quick close and reopen can still use the same records.
    private var auditHistory: AuditStore.History {
        if visible.contains(.console) { return .all }
        if visible.contains(.popover), let status, status.entries.contains(where: \.fresh),
            let start = status.entries.compactMap({ $0.cachedAt.flatMap(RFC3339.date) }).min()
        {
            return .since(start)
        }
        return .none
    }

    /// The only call of the store: whatever reads, nothing appended is lost.
    private func read(_ store: AuditStore) async -> [AuditRecord] {
        let history = auditHistory
        let (read, appended) = await store.refresh(history: history, reportAppends: afterAuditPoll != nil)
        guard store === auditStore?.store else { return [] }
        if read != snapshot {
            snapshot = read
        }
        loadedHistory = history
        return appended
    }

    // MARK: - Actions

    /// Starts an agent when none runs. Nothing is loaded into it.
    public func startAgent() async {
        guard !isForgetting else { return }
        lastActionError = nil
        failedAction = await ensureAgent() ? nil : .startAgent
    }

    /// Starts an agent when none runs and has it load the secrets.
    public func load() async {
        guard !isLoading, !isForgetting else { return }
        isLoading = true
        loadStage = .preparing
        defer {
            isLoading = false
            loadStage = .none
        }
        lastActionError = nil
        failedAction = nil
        guard await ensureAgent() else {
            // Trying again must not load what was cancelled.
            failedAction = loadStage == .preparing ? .load : .startAgent
            return
        }
        // The click on `Cancel` or on `Quit and forget secrets` may have come
        // meanwhile.
        guard loadStage == .preparing, !isForgetting else { return }
        let restartsBefore = restarts
        // Every clear and cancel not answered by now can end this load.
        let clearsBefore = counting.clearsAnswered
        let cancelsBefore = counting.cancelsAnswered
        loadsSent += 1
        loadStage = .sent
        do {
            _ = try await transport.send(.warm)
            loadStage = .none
            dropCancelError()
        } catch {
            loadStage = .none
            dropCancelError()
            // Not one a restart or the user's own clear or cancel cut off: the
            // user asked for that. The reply does not say what ended it.
            let code = actionError(error).code
            let ownClear = code == .cleared && counting.clearsSent > clearsBefore
            let ownCancel = code == .cancelled && counting.cancelsSent > cancelsBefore
            if restarts == restartsBefore && !ownClear && !ownCancel {
                failedAction = .load
                lastActionError = actionError(error)
                noteRefusal(code)
            }
        }
        // Also after a refusal: the reasons per entry are in the status.
        await poll()
    }

    /// Ends the app's own load, while `canCancel`: otherwise it does nothing.
    /// Nothing is forgotten, and nothing is sent again unless asked for again.
    public func cancel() async {
        switch loadStage {
        case .none:
            return
        case .preparing:
            // The app has nothing out: a `cancel` could only end another's load.
            loadStage = .none
            return
        case .sent:
            break
        }
        let load = loadsSent
        lastActionError = nil
        failedAction = nil
        // Before the request: the load's own answer may poll first.
        loadWasCancelled = true
        do {
            if try await transport.send(.cancel).cancelled == false {
                loadWasCancelled = false
            }
        } catch AgentError.notRunning {
            // Nothing to cancel.
        } catch {
            loadWasCancelled = false
            // About a load that has ended meanwhile there is nothing to say.
            if loadStage == .sent, loadsSent == load {
                failedAction = .cancel
                lastActionError = actionError(error)
            }
        }
        await poll()
        // It left nothing behind, so it explains no later prompt.
        if status?.promptOpen != true {
            loadWasCancelled = false
        }
    }

    /// Makes the agent forget every value, which also ends a waiting load.
    public func clear() async {
        lastActionError = nil
        failedAction = nil
        do {
            _ = try await transport.send(.clear(source: .manual))
        } catch AgentError.notRunning {
            // Nothing to forget.
        } catch {
            failedAction = .clear
            lastActionError = actionError(error)
        }
        await poll()
    }

    /// An error about 1Password goes once the agent shows that it is over: the
    /// prompt is closed, there is an account, or everything was loaded by
    /// another request.
    private func dropSettledError(_ status: AgentStatus) {
        let isOver =
            switch lastActionError?.code {
            case .promptOpen?: status.promptOpen != true
            case .noAccount?: !status.opAccount.isEmpty
            case .notSignedIn?, .timeout?, .appMissing?, .appUnreachable?:
                failedAction == .load && !status.entries.isEmpty && status.entries.allSatisfy(\.fresh)
            default: false
            }
        guard isOver else { return }
        lastActionError = nil
        failedAction = nil
    }

    /// An error of the load's `Cancel` ends with the load, whose own outcome is
    /// what is shown: also the offer to restart an agent that cannot cancel,
    /// which would only forget what was loaded.
    private func dropCancelError() {
        guard failedAction == .cancel else { return }
        lastActionError = nil
        failedAction = nil
    }

    /// Stops the agent, also one of another version, and starts a new one. It
    /// does so after a start that is under way, which may have read old settings.
    public func restartAgent() async {
        guard !isForgetting else { return }
        lastActionError = nil
        // Or the end of a load would take this restart's error for the Cancel's.
        failedAction = nil
        failedAction = await restartOnce() ? nil : .restartAgent
    }

    /// Stops the agent, also one of another version. What the stop cuts off
    /// ends without an error. Returns why the agent would not stop.
    @discardableResult
    public func stopAgent() async -> ActionError? {
        // Also one that is only now coming up.
        while let underWay = restarting ?? starting {
            _ = await underWay.value
        }
        // Asked now, not taken from `status`, which may be old: with it an agent
        // that answers after the stop can be told from the one that was stopped.
        let before = (try? await transport.send(.status))?.status?.pid
        do {
            _ = try await transport.send(.stop)
        } catch AgentError.notRunning, AgentError.closed {
            // Gone, or going.
        } catch {
            await poll()
            return actionError(error)
        }
        restarts += 1
        guard await awaitExit(of: before) else {
            await poll()
            return ActionError(code: AgentErrorCode(rawValue: ""), message: "The agent still answers after the stop")
        }
        // Such as that of a load the stop cut before it was answered.
        lastActionError = nil
        failedAction = nil
        startFailed = false
        status = nil
        state = .notRunning
        await poll()
        return nil
    }

    /// `Quit and forget secrets`: stops the agent and calls `quit` once that is
    /// confirmed. After a failure `tryAgain` gets the reason and says whether to
    /// stop once more. A second call while one is under way does nothing.
    ///
    /// A `quit` that ends the app does not return. One that returns was refused,
    /// and the app goes on as before.
    public func quitAndForget(quit: () -> Void, tryAgain: (String) -> Bool) async {
        guard !isForgetting else { return }
        while true {
            isForgetting = true
            guard let error = await stopAgent() else {
                // Set until here, so that nothing starts an agent before the end.
                quit()
                isForgetting = false
                return
            }
            isForgetting = false
            if !tryAgain(ErrorText(code: error.code, message: error.message).sentence) { return }
        }
    }

    /// Restarts the agent so that it reads a setting that was just written: a
    /// restart under way may have read the file before the write.
    public func restartForNewSettings() async {
        while let restarting {
            _ = await restarting.value
        }
        await restartAgent()
    }

    /// Does the action that failed once more. When a poll found the failure
    /// there is none, and it polls again.
    public func tryAgain() async {
        switch failedAction {
        case .load: await load()
        case .startAgent: await startAgent()
        case .restartAgent: await restartAgent()
        // Nothing to cancel any more: look again, as below.
        case .cancel: canCancel ? await cancel() : await poll()
        case .clear: await clear()
        case nil: await poll()
        }
    }

    /// Gives `reveal` the path of the profile file, as the app's own command
    /// reports it: never one from a reply on the socket.
    public func showProfile(reveal: @MainActor (String) -> Void) async {
        lastActionError = nil
        failedAction = nil
        do {
            reveal(try await paths.info().profile)
        } catch {
            lastActionError = ActionError(
                code: AgentErrorCode(rawValue: ""), message: "The profile could not be found.")
        }
    }

    private func ensureAgent() async -> Bool {
        await launch { await self.startIfNoneRuns() }
    }

    /// One start at a time: who asks during one shares its outcome.
    private func launch(_ work: @escaping @MainActor () async -> Bool) async -> Bool {
        if let starting {
            return await starting.value
        }
        let task = Task {
            let up = await work()
            starting = nil
            return up
        }
        starting = task
        return await task.value
    }

    /// Restarts asked for while one is under way share it.
    private func restartOnce() async -> Bool {
        if let restarting {
            return await restarting.value
        }
        let task = Task {
            while let starting {
                _ = await starting.value
            }
            let up = await launch {
                let up = await self.stopThenStart()
                if up {
                    self.restarts += 1
                    // Such as that of a load whose connection the stop cut.
                    self.lastActionError = nil
                }
                return up
            }
            restarting = nil
            return up
        }
        restarting = task
        return await task.value
    }

    private func startIfNoneRuns() async -> Bool {
        switch await probe() {
        case .answered:
            return true
        case .notRunning:
            return isForgetting ? false : await startNew()
        case .incompatible:
            return false
        case .failed(let error):
            if !isForgetting {
                lastActionError = actionError(error)
            }
            return false
        }
    }

    private func stopThenStart() async -> Bool {
        let before = state
        launching = true
        startFailed = false
        state = .starting
        do {
            _ = try await transport.send(.stop)
        } catch AgentError.notRunning, AgentError.closed {
            // Gone already, or going.
        } catch {
            launching = false
            state = before
            lastActionError = actionError(error)
            await poll()
            return false
        }
        // Forgetting was asked for while the stop was out: the agent stays stopped.
        if isForgetting {
            launching = false
            state = .notRunning
            await poll()
            return false
        }
        // The start command waits for the old agent to end.
        awaitingExit = true
        return await startNew()
    }

    /// Returns true once the stopped agent does not answer any more: nothing
    /// does, or an agent with another pid than `before`. A stopped agent closes
    /// later connections without a reply, and one of protocol 1 may answer for a
    /// moment yet. False when the wait for that expires.
    private func awaitExit(of before: Int?) async -> Bool {
        awaitingExit = true
        defer { awaitingExit = false }
        let expired = clock.expiry(after: Self.exitLimit)
        while true {
            switch await probe() {
            case .notRunning, .failed(AgentError.closed): return true
            case .answered(let pid?) where before != nil && pid != before: return true
            default: break
            }
            guard !expired() else { return false }
            do {
                try await clock.sleep(for: Self.exitInterval)
            } catch {
                return false
            }
        }
    }

    private func startNew() async -> Bool {
        launching = true
        startFailed = false
        state = .starting
        var failure: (code: AgentErrorCode, message: String)?
        var mayRun = true
        do {
            let result = try await starter.startAgent()
            if !result.ok {
                failure = (result.errorCode ?? AgentErrorCode(rawValue: ""), result.error ?? "")
                mayRun = false
            }
        } catch let error as EmbeddedCLIError {
            if case .timedOut = error {
                failure = (.timeout, error.description)
            } else {
                failure = (.internal, error.description)
                mayRun = false
            }
        } catch {
            failure = (.internal, actionError(error).message)
            mayRun = false
        }
        // What answers from here on is the agent of this start.
        awaitingExit = false

        // A start that did not finish in time may still have brought one up.
        if mayRun, case .answered = await probe() {
            launching = false
            return true
        }
        launching = false
        startFailed = true
        let reason = failure ?? (.internal, "The agent started and does not answer")
        state = .failed(code: reason.code, message: reason.message)
        // An agent from a terminal may be there by now.
        if case .answered = await probe() {
            return true
        }
        return false
    }

    private func actionError(_ error: any Error) -> ActionError {
        if case AgentError.agent(let code, let message) = error {
            return ActionError(code: code, message: message)
        }
        let code: AgentErrorCode = error as? AgentError == .timeout ? .timeout : AgentErrorCode(rawValue: "")
        return ActionError(code: code, message: ErrorText.transport(error) ?? "\(error)")
    }
}
