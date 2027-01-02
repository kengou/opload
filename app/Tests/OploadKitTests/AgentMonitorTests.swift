// The monitor's state machine against a fake agent, a fake starter and a clock
// the test moves; two cases run over the real `AgentClient` and
// `TestSocketServer`. No test starts or contacts an agent of the user's.
import Foundation
import Synchronization
import Testing

@testable import OploadKit

// MARK: - Shared fakes

/// A scripted `AgentTransport`: replies per op, recorded requests, failures and
/// held replies on demand. Used by the monitor and system-event tests and by the
/// add-secret and doctor tests.
///
/// Until scripted, `status` throws `notRunning` and everything else answers ok.
/// An answered `stop` ends the agent: see `afterStop`.
final class FakeTransport: AgentTransport {
    typealias Answer = Result<AgentReply, any Error>

    private struct Values {
        var script: [String: [Answer]] = [:]
        var requests: [AgentRequest] = []
        var timeouts: [Duration] = []
        var held: Set<String> = []
        var parked: [String: [CheckedContinuation<Void, Never>]] = [:]
        var watchers: [(op: String, count: Int, continuation: CheckedContinuation<Void, Never>)] = []
        var inFlight: [String: Int] = [:]
        var mostInFlight: [String: Int] = [:]
        var afterStop: [Answer] = [.failure(AgentError.notRunning)]
    }

    private let values = Mutex(Values())

    /// The request's name on the wire.
    static func op(_ request: AgentRequest) -> String {
        switch request {
        case .status: "status"
        case .warm: "warm"
        case .refresh: "refresh"
        case .clear: "clear"
        case .cancel: "cancel"
        case .vaults: "vaults"
        case .items: "items"
        case .fields: "fields"
        case .add: "add"
        case .remove: "remove"
        case .rename: "rename"
        case .useProfile: "use_profile"
        case .restoreProfile: "restore_profile"
        case .doctor: "doctor"
        case .stop: "stop"
        }
    }

    /// The answers to the next requests of `op`, in order; the last one repeats.
    func script(_ op: String, _ answers: Answer...) {
        values.withLock { $0.script[op] = answers }
    }

    /// What `status` answers once a `stop` was answered: at first, that no agent
    /// runs. Script more to have the old agent linger.
    func afterStop(_ answers: Answer...) {
        values.withLock { $0.afterStop = answers }
    }

    /// `status` answers with this from now on.
    func running(_ status: AgentStatus) {
        script("status", .success(Self.reply(status: status)))
    }

    /// `status` fails with `notRunning` from now on.
    func gone() {
        script("status", .failure(AgentError.notRunning))
    }

    /// Requests of `op` wait, once recorded, until `release(op)`.
    func hold(_ op: String) {
        values.withLock { _ = $0.held.insert(op) }
    }

    func release(_ op: String) {
        let parked = values.withLock { values in
            values.held.remove(op)
            return values.parked.removeValue(forKey: op) ?? []
        }
        parked.forEach { $0.resume() }
    }

    var requests: [AgentRequest] { values.withLock { $0.requests } }
    var ops: [String] { requests.map(Self.op) }
    var timeouts: [Duration] { values.withLock { $0.timeouts } }
    func count(_ op: String) -> Int { ops.count { $0 == op } }
    /// The most requests of `op` that were unanswered at one time.
    func mostInFlight(_ op: String) -> Int { values.withLock { $0.mostInFlight[op] ?? 0 } }

    /// Returns once `count` requests of `op` have arrived.
    func arrived(_ op: String, count: Int = 1) async {
        await withCheckedContinuation { continuation in
            let done = values.withLock { values in
                if values.requests.count(where: { Self.op($0) == op }) >= count { return true }
                values.watchers.append((op, count, continuation))
                return false
            }
            if done { continuation.resume() }
        }
    }

    func send(_ request: AgentRequest, timeout: Duration) async throws -> AgentReply {
        let op = Self.op(request)
        let ready = values.withLock { values in
            values.requests.append(request)
            values.timeouts.append(timeout)
            values.inFlight[op, default: 0] += 1
            values.mostInFlight[op] = max(values.mostInFlight[op] ?? 0, values.inFlight[op]!)
            let seen = values.requests.count { Self.op($0) == op }
            let ready = values.watchers.filter { $0.op == op && seen >= $0.count }
            values.watchers.removeAll { $0.op == op && seen >= $0.count }
            return ready
        }
        ready.forEach { $0.continuation.resume() }
        await withCheckedContinuation { (continuation: CheckedContinuation<Void, Never>) in
            let held = values.withLock { values in
                guard values.held.contains(op) else { return false }
                values.parked[op, default: []].append(continuation)
                return true
            }
            if !held { continuation.resume() }
        }
        // Read after the hold, so a test can script while the request waits.
        let answer: Answer = values.withLock { values in
            values.inFlight[op, default: 0] -= 1
            if op == "stop", (try? values.script[op]?.first?.get()) != nil || values.script[op] == nil {
                values.script["status"] = values.afterStop
            }
            guard var answers = values.script[op], let next = answers.first else {
                return op == "status" ? .failure(AgentError.notRunning) : .success(Self.reply())
            }
            if answers.count > 1 {
                answers.removeFirst()
                values.script[op] = answers
            }
            return next
        }
        return try answer.get()
    }

    static func reply(status: AgentStatus? = nil, warmed: Int = 0, failed: Int = 0) -> AgentReply {
        AgentReply(ok: true, proto: 2, warmed: warmed, failed: failed, status: status)
    }

    /// What `AgentClient` throws for `ok` false.
    static func refusal(_ code: AgentErrorCode, _ message: String) -> Answer {
        .failure(AgentError.agent(code: code, message: message))
    }

    static func status(
        pid: Int = 42, entries: [EntryStatus] = [], fetching: Fetching? = nil, auditDir: String = "",
        clearOn: String = "off", lockWatch: String = "active", profileError: String? = nil,
        profileErrorCode: AgentErrorCode? = nil, opAccount: String = "work", promptOpen: Bool = false
    ) -> AgentStatus {
        AgentStatus(
            pid: pid, startedAt: "2026-12-30T10:00:00Z", profile: "/nonexistent/profile.env",
            ttlSeconds: 3600, entries: entries, auditDir: auditDir, opAccount: opAccount, clearOn: clearOn,
            lockWatch: lockWatch, profileError: profileError, profileErrorCode: profileErrorCode,
            fetching: fetching, promptOpen: promptOpen)
    }

    static func entry(_ name: String, cachedAt: String? = nil) -> EntryStatus {
        EntryStatus(name: name, fresh: cachedAt != nil, vault: "v", cachedAt: cachedAt)
    }

    static let fetching = Fetching(since: "2026-12-30T10:00:00Z", kind: "load")
}

/// The embedded command: scripted start results and a record of the calls. Used by the monitor tests and by the settings and
/// doctor tests.
final class FakeStarter: AgentStarter {
    private struct Values {
        var results: [Result<StartResult, any Error>] = []
        var calls: [String] = []
        var onStart: (@Sendable () -> Void)?
        var held = false
        var parked: [CheckedContinuation<Void, Never>] = []
        var watchers: [CheckedContinuation<Void, Never>] = []
    }

    private let values = Mutex(Values())

    /// `onStart` runs at every start that succeeds: make the fake agent answer there.
    init(onStart: (@Sendable () -> Void)? = nil) {
        values.withLock { $0.onStart = onStart }
    }

    /// The results of the next starts, in order; the last one repeats. With
    /// none, a start succeeds.
    func script(_ results: Result<StartResult, any Error>...) {
        values.withLock { $0.results = results }
    }

    /// Starts wait, once recorded, until `release()`.
    func hold() {
        values.withLock { $0.held = true }
    }

    func release() {
        let parked = values.withLock { values in
            values.held = false
            defer { values.parked = [] }
            return values.parked
        }
        parked.forEach { $0.resume() }
    }

    /// Returns once a held start is out.
    func waiting() async {
        await withCheckedContinuation { continuation in
            let out = values.withLock { values in
                if !values.parked.isEmpty { return true }
                values.watchers.append(continuation)
                return false
            }
            if out { continuation.resume() }
        }
    }

    /// `start`, once for each.
    var calls: [String] { values.withLock { $0.calls } }
    var starts: Int { calls.count { $0 == "start" } }

    static func refusal(_ code: String, _ message: String) -> Result<StartResult, any Error> {
        .success(StartResult(ok: false, errorCode: AgentErrorCode(rawValue: code), error: message))
    }

    static let started: Result<StartResult, any Error> = .success(StartResult(ok: true, pid: 42, proto: 2))

    func startAgent() async throws -> StartResult {
        let (result, onStart) = values.withLock { values in
            values.calls.append("start")
            let result = values.results.first ?? Self.started
            if values.results.count > 1 { values.results.removeFirst() }
            return (result, values.onStart)
        }
        await withCheckedContinuation { (continuation: CheckedContinuation<Void, Never>) in
            let (held, watchers) = values.withLock { values in
                guard values.held else { return (false, [CheckedContinuation<Void, Never>]()) }
                values.parked.append(continuation)
                defer { values.watchers = [] }
                return (true, values.watchers)
            }
            watchers.forEach { $0.resume() }
            if !held { continuation.resume() }
        }
        let started = try result.get()
        if started.ok { onStart?() }
        return started
    }
}

/// A clock that moves only when told to. Used by the monitor tests and by
/// any later test of something that waits.
final class ManualClock: Clock {
    struct Instant: InstantProtocol {
        var offset: Duration

        func advanced(by duration: Duration) -> Instant { Instant(offset: offset + duration) }
        func duration(to other: Instant) -> Duration { other.offset - offset }
        static func < (lhs: Instant, rhs: Instant) -> Bool { lhs.offset < rhs.offset }
    }

    private struct Sleeper {
        var id: Int
        var deadline: Instant
        var continuation: CheckedContinuation<Void, any Error>
    }

    private struct Values {
        var now = Instant(offset: .zero)
        var nextID = 0
        var sleepers: [Sleeper] = []
        var cancelled: Set<Int> = []
        var watchers: [CheckedContinuation<Void, Never>] = []
    }

    private let values = Mutex(Values())

    var now: Instant { values.withLock { $0.now } }
    var minimumResolution: Duration { .zero }

    func sleep(until deadline: Instant, tolerance: Duration?) async throws {
        let id = values.withLock { values in
            values.nextID += 1
            return values.nextID
        }
        try await withTaskCancellationHandler {
            try await withCheckedThrowingContinuation { continuation in
                let (cancelled, watchers) = values.withLock { values in
                    if values.cancelled.remove(id) != nil {
                        return (true, [CheckedContinuation<Void, Never>]())
                    }
                    values.sleepers.append(Sleeper(id: id, deadline: deadline, continuation: continuation))
                    defer { values.watchers = [] }
                    return (false, values.watchers)
                }
                if cancelled { continuation.resume(throwing: CancellationError()) }
                watchers.forEach { $0.resume() }
            }
        } onCancel: {
            let sleeper: Sleeper? = values.withLock { values in
                guard let index = values.sleepers.firstIndex(where: { $0.id == id }) else {
                    values.cancelled.insert(id)
                    return nil
                }
                return values.sleepers.remove(at: index)
            }
            sleeper?.continuation.resume(throwing: CancellationError())
        }
    }

    /// Returns once something sleeps on this clock: whoever was woken is done.
    func idle() async {
        await withCheckedContinuation { continuation in
            let sleeping = values.withLock { values in
                if !values.sleepers.isEmpty { return true }
                values.watchers.append(continuation)
                return false
            }
            if sleeping { continuation.resume() }
        }
    }

    /// Moves the time on and wakes who is due.
    func advance(by duration: Duration) {
        let due = values.withLock { values in
            values.now = values.now.advanced(by: duration)
            let due = values.sleepers.filter { $0.deadline <= values.now }
            values.sleepers.removeAll { $0.deadline <= values.now }
            return due
        }
        due.forEach { $0.continuation.resume() }
    }
}

// MARK: - Helpers

/// Its profile is a file that is there: without one the app offers to add a secret.
private let unused = PathsInfo(
    runtimeDir: "/nonexistent", socket: "/nonexistent/agent.sock", agentLog: "/nonexistent/agent.log",
    profile: "/dev/null", settings: "/nonexistent/agent.env", auditDir: "/nonexistent/audit")

private let now = RFC3339.date(from: "2026-12-30T12:00:00Z")!

@MainActor
private struct Rig {
    let agent = FakeTransport()
    let starter: FakeStarter
    let clock = ManualClock()
    let monitor: AgentMonitor

    init(paths: PathsInfo = unused) {
        let agent = agent
        starter = FakeStarter { agent.running(FakeTransport.status()) }
        monitor = AgentMonitor(
            transport: agent, starter: starter, paths: Paths { paths }, clock: clock,
            timeZone: .gmt, now: { now })
    }
}

private func failedState(_ code: String, _ message: String) -> MonitorState {
    .failed(code: AgentErrorCode(rawValue: code), message: message)
}

// MARK: - States

@Test @MainActor func statusAnswersDriveTheState() async {
    let rig = Rig()
    #expect(rig.monitor.state == .notRunning)

    rig.agent.running(FakeTransport.status(pid: 7))
    await rig.monitor.poll()
    #expect(rig.monitor.state == .running(pid: 7))
    #expect(rig.monitor.status?.pid == 7)

    rig.agent.running(FakeTransport.status(pid: 7, fetching: FakeTransport.fetching))
    await rig.monitor.poll()
    #expect(rig.monitor.state == .waitingForApproval)

    rig.agent.running(FakeTransport.status(pid: 7))
    await rig.monitor.poll()
    #expect(rig.monitor.state == .running(pid: 7))

    rig.agent.gone()
    await rig.monitor.poll()
    #expect(rig.monitor.state == .notRunning)
    #expect(rig.monitor.status == nil)
}

@Test @MainActor func anOldAgentIsIncompatibleAndAsksForARestart() async {
    let rig = Rig()
    rig.agent.script("status", .failure(AgentError.incompatible))

    await rig.monitor.poll()

    #expect(rig.monitor.state == .incompatible)
    #expect(rig.monitor.offeredAction == .restartAgent)
}

@Test(arguments: [AgentError.timeout, .closed, .badReply])
@MainActor func aPassingFailureKeepsTheState(_ error: AgentError) async {
    let rig = Rig()
    rig.agent.running(FakeTransport.status(pid: 7))
    await rig.monitor.poll()

    rig.agent.script("status", .failure(error))
    await rig.monitor.poll()

    #expect(rig.monitor.state == .running(pid: 7))
    #expect(rig.monitor.status?.pid == 7)
}

@Test(arguments: [AgentError.insecureRuntimeDir, .unreachable("socket: no")])
@MainActor func aBrokenSocketIsAFailureUntilItIsGone(_ error: AgentError) async {
    let rig = Rig()
    rig.agent.script("status", .failure(error))
    await rig.monitor.poll()
    guard case .failed(.internal, _) = rig.monitor.state else {
        Issue.record("state \(rig.monitor.state)")
        return
    }

    rig.agent.gone()
    await rig.monitor.poll()

    #expect(rig.monitor.state == .notRunning)
}

@Test(arguments: [
    ("bad_settings", OfferedAction.tryAgain),
    ("lock_watch_unavailable", .tryAgain),
    ("app_missing", .tryAgain),
    ("something_new", .tryAgain),
    ("", .tryAgain),
])
@MainActor func eachStartErrorOffersItsAction(code: String, action: OfferedAction) async {
    let rig = Rig()
    rig.starter.script(FakeStarter.refusal(code, "why"))

    await rig.monitor.load()

    #expect(rig.monitor.state == failedState(code, "why"))
    #expect(rig.monitor.offeredAction == action)
    #expect(rig.agent.count("warm") == 0)

    // A later poll that finds no agent keeps the reason on screen.
    await rig.monitor.poll()
    #expect(rig.monitor.state == failedState(code, "why"))
}

@Test @MainActor func anAgentATerminalStartsEndsAFailure() async {
    let rig = Rig()
    rig.starter.script(FakeStarter.refusal("app_missing", "no op"))
    await rig.monitor.startAgent()

    rig.agent.running(FakeTransport.status(pid: 9))
    await rig.monitor.poll()

    #expect(rig.monitor.state == .running(pid: 9))
    #expect(rig.monitor.offeredAction == nil)
}

@Test @MainActor func aStartThatThrowsIsAFailure() async {
    struct Broken: Error, CustomStringConvertible { let description = "broken" }
    for error in [EmbeddedCLIError.missingBinary(path: "/x") as any Error, Broken()] {
        let rig = Rig()
        rig.starter.script(.failure(error))

        await rig.monitor.load()

        #expect(rig.monitor.state == failedState("internal", "\(error)"))
        #expect(rig.monitor.offeredAction == .tryAgain)
        #expect(rig.agent.count("warm") == 0)
    }
}

@Test @MainActor func aStartThatTimesOutAsksOnceForTheStatus() async {
    let rig = Rig()
    rig.starter.script(.failure(EmbeddedCLIError.timedOut(command: "agent start --detached")))
    rig.agent.script(
        "status", .failure(AgentError.notRunning), .success(FakeTransport.reply(status: FakeTransport.status())))

    await rig.monitor.load()

    #expect(rig.monitor.state == .running(pid: 42))
    #expect(rig.agent.count("warm") == 1)
    #expect(rig.monitor.lastActionError == nil)
}

@Test @MainActor func aStartThatTimesOutWithNoAgentIsATimeout() async {
    let rig = Rig()
    let error = EmbeddedCLIError.timedOut(command: "agent start --detached")
    rig.starter.script(.failure(error))

    await rig.monitor.load()

    #expect(rig.monitor.state == failedState("timeout", "\(error)"))
    #expect(rig.agent.count("warm") == 0)
    // Before the start, for the agent it may have brought up, and after the failure.
    #expect(rig.agent.count("status") == 3)
}

@Test @MainActor func aStartedAgentThatDoesNotAnswerIsAFailure() async {
    let rig = Rig()
    let silent = FakeStarter()
    let monitor = AgentMonitor(
        transport: rig.agent, starter: silent, paths: Paths { unused }, clock: rig.clock,
        timeZone: .gmt, now: { now })

    await monitor.load()

    guard case .failed(.internal, _) = monitor.state else {
        Issue.record("state \(monitor.state)")
        return
    }
    #expect(rig.agent.count("warm") == 0)
}

// MARK: - Actions

@Test @MainActor func startAgentStartsOneAndSendsNoWarm() async {
    let rig = Rig()

    await rig.monitor.startAgent()

    #expect(rig.starter.starts == 1)
    #expect(rig.monitor.state == .running(pid: 42))
    #expect(rig.agent.ops.allSatisfy { $0 == "status" })

    await rig.monitor.startAgent()
    #expect(rig.starter.starts == 1)
}

@Test @MainActor func loadStartsAnAgentThenWarms() async {
    let rig = Rig()
    rig.agent.hold("warm")

    let load = Task { await rig.monitor.load() }
    await rig.agent.arrived("warm")

    #expect(rig.starter.starts == 1)
    #expect(rig.monitor.isLoading)
    // A second press while the first one waits does nothing.
    await rig.monitor.load()
    rig.agent.release("warm")
    await load.value

    #expect(!rig.monitor.isLoading)
    #expect(rig.agent.count("warm") == 1)
    #expect(rig.agent.ops.last == "status")
    #expect(rig.monitor.lastActionError == nil)
}

@Test @MainActor func loadShowsStartingUntilTheSocketAnswers() async {
    let rig = Rig()
    rig.agent.hold("status")
    let load = Task { await rig.monitor.load() }
    // The first status finds nothing, the second one is asked of the started agent.
    await rig.agent.arrived("status")
    rig.agent.release("status")
    rig.agent.hold("status")
    await rig.agent.arrived("status", count: 2)

    #expect(rig.monitor.state == .starting)

    rig.agent.release("status")
    await load.value
    #expect(rig.monitor.state == .running(pid: 42))
}

@Test @MainActor func twoActionsStartOneAgent() async {
    let rig = Rig()
    rig.agent.hold("status")
    let start = Task { await rig.monitor.startAgent() }
    await rig.agent.arrived("status")
    let load = Task { await rig.monitor.load() }
    await Task.yield()

    rig.agent.release("status")
    await start.value
    await load.value

    #expect(rig.starter.starts == 1)
    #expect(rig.agent.count("warm") == 1)
}

@Test(arguments: [AgentErrorCode.notSignedIn, .timeout, .cleared, .locked])
@MainActor func aRefusedWarmKeepsTheAgentAndAsksForTheStatus(_ code: AgentErrorCode) async {
    let rig = Rig()
    rig.agent.running(FakeTransport.status())
    rig.agent.script("warm", FakeTransport.refusal(code, "no luck"))

    await rig.monitor.load()

    #expect(rig.monitor.state == .running(pid: 42))
    #expect(rig.monitor.lastActionError == ActionError(code: code, message: "no luck"))
    #expect(rig.starter.starts == 0)
    #expect(rig.agent.ops == ["status", "warm", "status"])
}

/// A load that is out when `meanwhile` happens, and then ends with `cleared`.
@MainActor private func clearedLoad(_ meanwhile: @MainActor (Rig) async -> Void) async -> Rig {
    let rig = Rig()
    rig.agent.running(FakeTransport.status(fetching: FakeTransport.fetching))
    rig.agent.script("warm", FakeTransport.refusal(.cleared, "forgotten meanwhile"))
    rig.agent.hold("warm")
    let load = Task { await rig.monitor.load() }
    await rig.agent.arrived("warm")
    await rig.monitor.poll()
    await meanwhile(rig)
    rig.agent.running(FakeTransport.status())
    rig.agent.release("warm")
    await load.value
    return rig
}

private let sentenceForCleared =
    "This was stopped because secrets were forgotten or removed meanwhile, so no value was given out. Try again."

@Test(arguments: ["clear", "a clear that failed"])
@MainActor func aLoadTheAppsOwnClearEndedSaysNothing(_ how: String) async {
    let rig = await clearedLoad { rig in
        if how == "a clear that failed" {
            rig.agent.script("clear", .failure(AgentError.timeout))
        }
        await rig.monitor.clear()
    }

    // A clear that failed has its own reason to say; the load's is not added.
    #expect(rig.monitor.lastActionError?.code != .cleared)
    let shown = PopoverModel(monitor: rig.monitor, now: now)
    #expect(shown.errorLine != sentenceForCleared)
    if how != "a clear that failed" {
        #expect(shown.errorLine == nil)
        #expect(
            ConsoleBanner(
                state: rig.monitor.state, popover: shown, lastActionError: rig.monitor.lastActionError,
                status: rig.monitor.status) == nil)
        // There is nothing to do again.
        await rig.monitor.tryAgain()
        #expect(rig.agent.count("warm") == 1)
    }
}

@Test(arguments: ["a removal", "a screen lock", "a sleep", "a user switch"])
@MainActor func aLoadEndedByAnythingElseSaysWhyAndIsNotRepeated(_ how: String) async {
    let rig = await clearedLoad { rig in
        let request: AgentRequest =
            switch how {
            case "a removal": .remove(name: "A")
            case "a screen lock": .clear(source: .screenLock)
            case "a sleep": .clear(source: .sleep)
            default: .clear(source: .session)
            }
        _ = try? await rig.monitor.transport.send(request)
    }

    #expect(rig.monitor.lastActionError == ActionError(code: .cleared, message: "forgotten meanwhile"))
    let shown = PopoverModel(monitor: rig.monitor, now: now)
    #expect(shown.errorLine == sentenceForCleared)
    #expect(
        ConsoleBanner(
            state: rig.monitor.state, popover: shown, lastActionError: rig.monitor.lastActionError,
            status: rig.monitor.status)?.errorLine == sentenceForCleared)
    #expect(rig.agent.count("warm") == 1)
}

// The clear of an earlier load, or one answered before the `warm` was sent, ends
// nothing that comes after it.
@Test @MainActor func aClearBeforeTheLoadDoesNotHideItsReason() async {
    let rig = Rig()
    rig.agent.running(FakeTransport.status())
    rig.agent.script("warm", FakeTransport.refusal(.cleared, "forgotten meanwhile"))
    await rig.monitor.clear()

    await rig.monitor.load()

    #expect(rig.monitor.lastActionError?.code == .cleared)
}

// Also a clear that was sent before the `warm` and is not answered yet.
@Test @MainActor func aClearStillOutAtTheLoadCounts() async {
    let rig = Rig()
    rig.agent.running(FakeTransport.status())
    rig.agent.script("warm", FakeTransport.refusal(.cleared, "forgotten meanwhile"))
    rig.agent.hold("clear")
    let clear = Task { await rig.monitor.clear() }
    await rig.agent.arrived("clear")

    await rig.monitor.load()

    #expect(rig.monitor.lastActionError == nil)
    rig.agent.release("clear")
    await clear.value
}

@Test @MainActor func aLoadFromAnOldAgentStartsNothing() async {
    let rig = Rig()
    rig.agent.script("status", .failure(AgentError.incompatible))

    await rig.monitor.load()

    #expect(rig.monitor.state == .incompatible)
    #expect(rig.starter.starts == 0)
    #expect(rig.agent.count("warm") == 0)
}

// MARK: - Cancel

private let sentenceForCancelled = "This was stopped because the load was cancelled. Try again."

private let heldEntry = FakeTransport.entry("B", cachedAt: "2026-12-30T09:00:00Z")

/// A load whose `warm` is out, with `status` as the agent's picture.
@MainActor private func pendingLoad(
    _ status: AgentStatus = FakeTransport.status(fetching: FakeTransport.fetching)
) async -> (Rig, Task<Void, Never>) {
    let rig = Rig()
    rig.agent.running(status)
    rig.agent.script("warm", FakeTransport.refusal(.cancelled, "the load was cancelled"))
    rig.agent.hold("warm")
    let load = Task { await rig.monitor.load() }
    await rig.agent.arrived("warm")
    await rig.monitor.poll()
    return (rig, load)
}

@Test @MainActor func cancelSendsCancelAndNeverClearAndKeepsWhatWasHeld() async {
    var status = FakeTransport.status(
        entries: [FakeTransport.entry("A"), heldEntry], fetching: FakeTransport.fetching)
    status.cachedValues = 1
    let (rig, load) = await pendingLoad(status)

    await rig.monitor.cancel()
    // The status is asked right after it, so that "loaded" follows the agent.
    #expect(rig.agent.ops.suffix(2) == ["cancel", "status"])
    status.fetching = nil
    rig.agent.running(status)
    rig.agent.release("warm")
    await load.value

    #expect(rig.agent.count("cancel") == 1)
    #expect(rig.agent.count("clear") == 0)
    #expect(rig.monitor.lastActionError == nil)
    let shown = PopoverModel(monitor: rig.monitor, now: now)
    #expect(shown.title == "Loaded")
    #expect(shown.errorLine == nil)
    #expect(PopoverModel.menuBarSymbol(state: rig.monitor.state, status: rig.monitor.status) == "key.fill")
    #expect(!rig.monitor.canCancel)
    // There is nothing to do again.
    await rig.monitor.tryAgain()
    #expect(rig.agent.count("warm") == 1)
}

// The agent is still being asked for, or started: the app has nothing out.
@Test(arguments: ["a running agent", "no agent", "a start that is out"])
@MainActor func aCancelBeforeTheWarmEndsTheLoadInTheAppAlone(_ how: String) async {
    let rig = Rig()
    if how == "a running agent" { rig.agent.running(FakeTransport.status()) }
    if how == "a start that is out" { rig.starter.hold() } else { rig.agent.hold("status") }
    let load = Task { await rig.monitor.load() }
    if how == "a start that is out" {
        await rig.starter.waiting()
        #expect(rig.monitor.state == .starting)
    } else {
        await rig.agent.arrived("status")
    }
    #expect(rig.monitor.canCancel)

    await rig.monitor.cancel()

    #expect(!rig.monitor.canCancel)
    rig.starter.release()
    rig.agent.release("status")
    await load.value
    #expect(rig.agent.count("warm") == 0)
    #expect(rig.agent.count("cancel") == 0)
    #expect(rig.agent.count("clear") == 0)
    #expect(rig.monitor.lastActionError == nil)
    // The next load goes out again.
    await rig.monitor.load()
    #expect(rig.agent.count("warm") == 1)
}

@Test @MainActor func tryingAgainAfterAFailedStartOfACancelledLoadLoadsNothing() async {
    let rig = Rig()
    rig.starter.script(FakeStarter.refusal("app_missing", "no op"), FakeStarter.started)
    rig.agent.hold("status")
    let load = Task { await rig.monitor.load() }
    await rig.agent.arrived("status")
    await rig.monitor.cancel()
    rig.agent.release("status")
    await load.value

    await rig.monitor.tryAgain()

    #expect(rig.starter.starts == 2)
    #expect(rig.agent.count("warm") == 0)
}

@Test(arguments: ["starting", "running", "waiting"])
@MainActor func cancelIsOfferedWhileTheOwnLoadIsOut(_ how: String) async {
    let rig = Rig()
    let held = FakeTransport.status(
        entries: [heldEntry], fetching: how == "waiting" ? FakeTransport.fetching : nil)
    let load: Task<Void, Never>
    if how == "starting" {
        rig.starter.hold()
        load = Task { await rig.monitor.load() }
        await rig.starter.waiting()
        #expect(rig.monitor.state == .starting)
    } else {
        rig.agent.running(held)
        #expect(!rig.monitor.canCancel)
        rig.agent.hold("warm")
        load = Task { await rig.monitor.load() }
        await rig.agent.arrived("warm")
        await rig.monitor.poll()
        #expect(rig.monitor.state == (how == "waiting" ? .waitingForApproval : .running(pid: 42)))
    }

    #expect(rig.monitor.canCancel)
    let shown = PopoverModel(monitor: rig.monitor, now: now)
    #expect(shown.showsCancel)
    #expect(
        ConsoleBanner(
            state: rig.monitor.state, popover: shown, lastActionError: nil, status: rig.monitor.status)?.showsCancel
            == true)

    rig.starter.release()
    rig.agent.release("warm")
    await load.value
    #expect(!rig.monitor.canCancel)
    #expect(!PopoverModel(monitor: rig.monitor, now: now).showsCancel)
}

// Another caller's wait is not the app's to end.
@Test @MainActor func cancelIsNotOfferedWithoutAnOwnLoad() async {
    let rig = Rig()
    for status in [FakeTransport.status(fetching: FakeTransport.fetching), FakeTransport.status()] {
        rig.agent.running(status)
        await rig.monitor.poll()
        #expect(!rig.monitor.canCancel)
        await rig.monitor.cancel()
    }
    #expect(rig.agent.count("cancel") == 0)
    #expect(rig.agent.count("clear") == 0)
}

// Never by itself: a second request is a second click.
@Test @MainActor func aCancelIsNotSentAgainUnlessAskedFor() async {
    let (rig, load) = await pendingLoad()

    await rig.monitor.cancel()
    await rig.monitor.poll()
    await rig.monitor.poll()
    #expect(rig.agent.count("cancel") == 1)
    #expect(rig.monitor.canCancel)
    await rig.monitor.cancel()
    #expect(rig.agent.count("cancel") == 2)

    rig.agent.release("warm")
    await load.value
    #expect(rig.monitor.lastActionError == nil)
}

@Test @MainActor func aLoadAnotherClientCancelledSaysWhy() async {
    let (rig, load) = await pendingLoad()
    rig.agent.running(FakeTransport.status())
    rig.agent.release("warm")
    await load.value

    #expect(rig.monitor.lastActionError?.code == .cancelled)
    #expect(PopoverModel(monitor: rig.monitor, now: now).errorLine == sentenceForCancelled)
}

// The cancel of an earlier load ends nothing that comes after it.
@Test @MainActor func anEarlierCancelDoesNotHideTheReason() async {
    let (rig, load) = await pendingLoad()
    await rig.monitor.cancel()
    rig.agent.release("warm")
    await load.value

    await rig.monitor.load()

    #expect(rig.monitor.lastActionError?.code == .cancelled)
}

@Test @MainActor func anAgentThatCannotCancelIsOfferedARestartAndIsNeverAskedToClear() async {
    let (rig, load) = await pendingLoad()
    rig.agent.script("cancel", FakeTransport.refusal(.unknownOp, "unknown op"))

    await rig.monitor.cancel()

    let shown = PopoverModel(monitor: rig.monitor, now: now)
    #expect(shown.errorLine == "The running agent is from an older Opload and cannot cancel a load.")
    #expect(shown.errorHint == "Restarting the agent stops the load and forgets the loaded secrets.")
    #expect(shown.errorButton == .init(label: "Restart agent", action: .restartAgent))
    let banner = ConsoleBanner(
        state: rig.monitor.state, popover: shown, lastActionError: rig.monitor.lastActionError,
        status: rig.monitor.status)
    #expect(banner?.button?.action == .restartAgent)
    #expect(banner?.hint == shown.errorHint)
    #expect(rig.agent.count("clear") == 0)

    // The load ends by itself: there is nothing left to restart for.
    rig.agent.script("warm", .success(FakeTransport.reply()))
    rig.agent.release("warm")
    await load.value
    #expect(rig.monitor.lastActionError == nil)
}

// An agent that is ending closes the connection without a reply.
@Test @MainActor func aRestartOfAnEndingAgentStartsANewOne() async {
    let rig = Rig()
    rig.agent.running(FakeTransport.status())
    await rig.monitor.poll()
    rig.agent.script("stop", .failure(AgentError.closed))

    await rig.monitor.restartAgent()

    #expect(rig.starter.calls == ["start"])
    #expect(rig.monitor.lastActionError == nil)
}

@Test @MainActor func cancelSendsNothingWhileValuesAreHeld() async {
    let rig = Rig()
    let held = FakeTransport.entry("A", cachedAt: "2026-12-30T09:00:00Z")
    for status in [
        FakeTransport.status(entries: [held], fetching: FakeTransport.fetching),
        FakeTransport.status(entries: [held]),
        FakeTransport.status(),
    ] {
        rig.agent.running(status)
        await rig.monitor.poll()
        await rig.monitor.cancel()
    }

    #expect(rig.agent.count("clear") == 0)
}

@Test @MainActor func clearForgetsWhateverIsHeldAndPolls() async {
    let rig = Rig()
    rig.agent.running(
        FakeTransport.status(entries: [FakeTransport.entry("A", cachedAt: "2026-12-30T09:00:00Z")]))
    var none = FakeTransport.reply()
    none.cleared = 0
    rig.agent.script("clear", .success(none))
    await rig.monitor.poll()

    await rig.monitor.clear()

    #expect(rig.agent.requests.filter { FakeTransport.op($0) == "clear" } == [.clear(source: .manual)])
    #expect(rig.agent.ops == ["status", "clear", "status"])
    #expect(rig.monitor.lastActionError == nil)
}

@Test @MainActor func aRefusedClearIsShownAndTriedAgain() async {
    let rig = Rig()
    rig.agent.running(FakeTransport.status())
    rig.agent.script("clear", FakeTransport.refusal(.internal, "no"), .success(FakeTransport.reply()))
    await rig.monitor.clear()
    #expect(rig.monitor.lastActionError == ActionError(code: .internal, message: "no"))

    await rig.monitor.tryAgain()

    #expect(rig.agent.count("clear") == 2)
    #expect(rig.monitor.lastActionError == nil)
}

@Test @MainActor func clearWithNoAgentShowsNothing() async {
    let rig = Rig()
    rig.agent.script("clear", .failure(AgentError.notRunning))

    await rig.monitor.clear()

    #expect(rig.monitor.lastActionError == nil)
    #expect(rig.starter.calls.isEmpty)
}

@Test @MainActor func aRestartSendsOneStopAndOneStart() async {
    let rig = Rig()
    rig.agent.running(FakeTransport.status(pid: 1))

    await rig.monitor.restartAgent()

    // The one status is asked of the new agent.
    #expect(rig.agent.ops == ["stop", "status"])
    #expect(rig.starter.starts == 1)
    #expect(rig.monitor.state == .running(pid: 42))
}

@Test @MainActor func aRefusedStopStartsNothing() async {
    let rig = Rig()
    rig.agent.running(FakeTransport.status(pid: 1))
    await rig.monitor.poll()
    rig.agent.script("stop", .failure(AgentError.timeout))

    await rig.monitor.restartAgent()

    #expect(rig.starter.starts == 0)
    #expect(rig.monitor.state == .running(pid: 1))
    #expect(rig.monitor.lastActionError != nil)
}

private enum Action: CaseIterable, Sendable {
    case load, startAgent, restartAgent

    @MainActor func run(_ monitor: AgentMonitor) async {
        switch self {
        case .load: await monitor.load()
        case .startAgent: await monitor.startAgent()
        case .restartAgent: await monitor.restartAgent()
        }
    }

    var warms: Int { self == .load ? 1 : 0 }
    var stops: Int { self == .restartAgent ? 1 : 0 }
}

@Test(arguments: Action.allCases)
@MainActor private func tryingAgainRepeatsTheFailedAction(_ action: Action) async {
    let rig = Rig()
    rig.starter.script(FakeStarter.refusal("something_new", "no"), FakeStarter.started)
    await action.run(rig.monitor)

    await rig.monitor.tryAgain()

    #expect(rig.starter.starts == 2)
    #expect(rig.monitor.state == .running(pid: 42))
    #expect(rig.agent.count("warm") == action.warms)
    #expect(rig.agent.count("stop") == 2 * action.stops)
}

@Test @MainActor func tryingAgainAfterARefusedWarmWarmsAgain() async {
    let rig = Rig()
    rig.agent.running(FakeTransport.status())
    rig.agent.script("warm", FakeTransport.refusal(.notSignedIn, "sign in"), .success(FakeTransport.reply()))
    await rig.monitor.load()

    await rig.monitor.tryAgain()

    #expect(rig.agent.count("warm") == 2)
    #expect(rig.monitor.lastActionError == nil)
    // Nothing failed any more, so there is nothing to repeat.
    await rig.monitor.tryAgain()
    #expect(rig.agent.count("warm") == 2)
}

// MARK: - Trying again after a poll

@Test(arguments: [true, false])
@MainActor func tryingAgainAfterAFailedPollPollsAgain(agentRuns: Bool) async {
    let rig = Rig()
    rig.agent.script("status", .failure(AgentError.insecureRuntimeDir))
    await rig.monitor.poll()
    #expect(rig.monitor.offeredAction == .tryAgain)

    await rig.monitor.tryAgain()
    #expect(rig.agent.count("status") == 2)
    #expect(rig.monitor.offeredAction == .tryAgain)

    if agentRuns {
        rig.agent.running(FakeTransport.status(pid: 3))
    } else {
        rig.agent.gone()
    }
    await rig.monitor.tryAgain()

    #expect(rig.monitor.state == (agentRuns ? .running(pid: 3) : .notRunning))
    #expect(rig.starter.calls.isEmpty)
}

// MARK: - Restart

@Test(arguments: [true, false])
@MainActor func aRestartDuringALaunchStopsAndStartsOnItsOwn(load: Bool) async {
    let rig = Rig()
    rig.agent.running(FakeTransport.status(pid: 1))
    rig.agent.hold("status")
    let launch = Task { load ? await rig.monitor.load() : await rig.monitor.startAgent() }
    await rig.agent.arrived("status")
    let restart = Task { await rig.monitor.restartAgent() }
    await Task.yield()
    #expect(rig.agent.count("stop") == 0)

    rig.agent.release("status")
    await launch.value
    await restart.value

    #expect(rig.agent.count("stop") == 1)
    #expect(rig.starter.starts == 1)
    #expect(rig.monitor.state == .running(pid: 42))
    #expect(rig.monitor.lastActionError == nil)
}

@Test @MainActor func twoRestartsAtOnceStopAndStartOnce() async {
    let rig = Rig()
    rig.agent.running(FakeTransport.status(pid: 1))
    rig.agent.hold("stop")
    let first = Task { await rig.monitor.restartAgent() }
    await rig.agent.arrived("stop")
    let second = Task { await rig.monitor.restartAgent() }
    await Task.yield()

    rig.agent.release("stop")
    await first.value
    await second.value

    #expect(rig.agent.count("stop") == 1)
    #expect(rig.starter.starts == 1)
}

/// The stop cuts the connection of a waiting load, before or after the new agent
/// is up.
@Test(arguments: [true, false])
@MainActor func aRestartLeavesNoErrorOfTheLoadItInterrupted(loadEndsFirst: Bool) async {
    let rig = Rig()
    rig.agent.running(FakeTransport.status(pid: 1))
    rig.agent.hold("warm")
    let load = Task { await rig.monitor.load() }
    await rig.agent.arrived("warm")
    rig.agent.script("warm", .failure(AgentError.closed))

    if loadEndsFirst {
        rig.agent.hold("stop")
        let restart = Task { await rig.monitor.restartAgent() }
        await rig.agent.arrived("stop")
        rig.agent.release("warm")
        await load.value
        rig.agent.release("stop")
        await restart.value
    } else {
        await rig.monitor.restartAgent()
        rig.agent.release("warm")
        await load.value
    }

    #expect(rig.monitor.state == .running(pid: 42))
    #expect(rig.monitor.lastActionError == nil)
    // Nothing is left to repeat.
    await rig.monitor.tryAgain()
    #expect(rig.agent.count("warm") == 1)
}

/// A start that returns when the test says so.
private struct GatedStarter: AgentStarter {
    let began = AsyncStream.makeStream(of: Void.self)
    let gate = AsyncStream.makeStream(of: Void.self)

    func startAgent() async throws -> StartResult {
        began.continuation.yield()
        for await _ in gate.stream { break }
        return StartResult(ok: true, pid: 42, proto: 2)
    }

}

@Test @MainActor func theOldAgentsLateAnswerIsDroppedDuringARestart() async {
    let agent = FakeTransport()
    let starter = GatedStarter()
    let monitor = AgentMonitor(
        transport: agent, starter: starter, paths: Paths { unused }, clock: ManualClock(),
        timeZone: .gmt, now: { now })
    agent.running(FakeTransport.status(pid: 1))
    await monitor.poll()
    agent.afterStop(.success(FakeTransport.reply(status: FakeTransport.status(pid: 1))))
    // Sent before the stop, answered while the start is under way.
    agent.hold("status")
    let late = Task { await monitor.poll() }
    await agent.arrived("status", count: 2)

    let restart = Task { await monitor.restartAgent() }
    for await _ in starter.began.stream { break }
    agent.release("status")
    await late.value

    #expect(monitor.state == .starting)

    agent.running(FakeTransport.status(pid: 42))
    starter.gate.continuation.yield()
    await restart.value
    #expect(monitor.state == .running(pid: 42))
}

// MARK: - What the status says

@Test(arguments: [
    ("off", "inactive", false), ("lock", "inactive", true), ("lock,sleep", "inactive", true),
    ("sleep", "inactive", false), ("lock", "active", false),
])
@MainActor func needsRestart(clearOn: String, lockWatch: String, expected: Bool) async {
    let rig = Rig()
    rig.agent.running(FakeTransport.status(clearOn: clearOn, lockWatch: lockWatch))

    await rig.monitor.poll()

    #expect(rig.monitor.needsRestart == expected)
}

@Test(arguments: [
    (AgentErrorCode?.some(.noProfile), Route.addFromOnePassword),
    (.some(.emptyProfile), .addFromOnePassword),
    (.some(.badProfile), .load), (.some(.opFailed), .load), (nil, .load),
])
@MainActor func route(code: AgentErrorCode?, expected: Route) async {
    let rig = Rig()
    rig.agent.running(FakeTransport.status(profileErrorCode: code))

    await rig.monitor.poll()

    #expect(rig.monitor.route == expected)
}

// Loading would only start an agent that has nothing to load.
@Test @MainActor func withoutAProfileFileTheFirstStepIsToAddASecret() async {
    var fresh = unused
    fresh.profile = "/nonexistent/profile.env"
    let rig = Rig(paths: fresh)
    await rig.monitor.poll()
    #expect(rig.monitor.state == .notRunning)
    #expect(rig.monitor.route == .addFromOnePassword)

    // An agent knows better: it may run with another profile.
    rig.agent.running(FakeTransport.status())
    await rig.monitor.poll()
    #expect(rig.monitor.route == .load)

    let known = Rig()
    await known.monitor.poll()
    #expect(known.monitor.route == .load)
}

// MARK: - Audit log

@Test @MainActor func theSnapshotComesFromTheAgentsAuditDirectory() async throws {
    var template = Array("/tmp/opl-XXXXXX".utf8CString)
    let made = try #require(template.withUnsafeMutableBufferPointer { mkdtemp($0.baseAddress!) })
    let root = URL(filePath: String(cString: made), directoryHint: .isDirectory)
    defer { try? FileManager.default.removeItem(at: root) }
    var paths = unused
    for (directory, item) in [("default", "FROM_PATHS"), ("agents", "FROM_STATUS")] {
        let url = root.appending(path: directory, directoryHint: .isDirectory)
        try FileManager.default.createDirectory(at: url, withIntermediateDirectories: false)
        let line = #"{"v":1,"ts":"2026-12-30T11:00:00Z","pid":1,"ppid":1,"pname":"zsh","user":"u","#
            + #""mode":"get","item":""# + item + "\"}\n"
        try Data(line.utf8).write(to: url.appending(path: "access-2026-12-30.log"))
    }
    paths.auditDir = root.appending(path: "default").path(percentEncoded: false)
    let rig = Rig(paths: paths)
    rig.monitor.setVisible(.console, true)

    await rig.monitor.poll()
    #expect(rig.monitor.snapshot.records.map(\.name) == ["FROM_PATHS"])

    rig.agent.running(
        FakeTransport.status(auditDir: root.appending(path: "agents").path(percentEncoded: false)))
    await rig.monitor.poll()
    #expect(rig.monitor.snapshot.records.map(\.name) == ["FROM_STATUS"])
}

// What read notifications are built on: each poll says where the log is before
// it reads it, and then what was appended.
@Test @MainActor func aPollSaysWhereTheLogIsAndThenWhatWasAppended() async throws {
    let directory = FileManager.default.temporaryDirectory.appending(
        path: "opload-hooks-\(UUID().uuidString)", directoryHint: .isDirectory)
    try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: false)
    defer { try? FileManager.default.removeItem(at: directory) }
    let file = directory.appending(path: "access-2026-12-30.log")
    let line = { (item: String) in
        #"{"v":1,"ts":"2026-12-30T11:00:00Z","pid":1,"ppid":1,"pname":"zsh","user":"u","#
            + #""mode":"get","item":""# + item + "\"}\n"
    }
    try Data(line("OLD").utf8).write(to: file)
    var paths = unused
    paths.auditDir = directory.path(percentEncoded: false)
    let rig = Rig(paths: paths)
    rig.monitor.setVisible(.console, true)
    var seen: [String] = []
    rig.monitor.beforeAuditPoll = { seen.append("before \($0.lastPathComponent)") }
    rig.monitor.afterAuditPoll = { seen.append("after \($0.compactMap(\.name))") }

    await rig.monitor.poll()
    #expect(seen == ["before \(directory.lastPathComponent)", "after []"])
    #expect(rig.monitor.auditDirectory?.lastPathComponent == directory.lastPathComponent)

    try Data((line("OLD") + line("NEW")).utf8).write(to: file, options: [])
    seen = []
    await rig.monitor.poll()
    #expect(seen.last == "after [\"NEW\"]")

    // A read between two polls is the caller's: the hooks say nothing.
    let handle = try FileHandle(forWritingTo: file)
    try handle.seekToEnd()
    try handle.write(contentsOf: Data(line("LATER").utf8))
    try handle.close()
    seen = []
    let appended = await rig.monitor.readAuditAppended()
    #expect(appended.compactMap(\.name) == ["LATER"])
    #expect(rig.monitor.snapshot.records.compactMap(\.name) == ["OLD", "NEW", "LATER"])
    #expect(seen == [])
    #expect(rig.agent.ops == ["status", "status"])
}

@Test @MainActor func onlyVisibleScreensKeepAuditHistory() async throws {
    let directory = FileManager.default.temporaryDirectory.appending(path: UUID().uuidString)
    try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: false)
    defer { try? FileManager.default.removeItem(at: directory) }
    for day in ["2026-12-29", "2026-12-30"] {
        let line = """
            {"v":1,"ts":"\(day)T11:00:00Z","pid":1,"ppid":1,"pname":"zsh","user":"u","mode":"get","item":"KEY"}

            """
        try Data(line.utf8).write(to: directory.appending(path: "access-\(day).log"))
    }
    let rig = Rig()
    let entry = FakeTransport.entry("KEY", cachedAt: "2026-12-30T10:00:00Z")
    rig.agent.running(FakeTransport.status(entries: [entry], auditDir: directory.path(percentEncoded: false)))
    await rig.monitor.poll()
    #expect(rig.monitor.snapshot.records.isEmpty)
    rig.monitor.setVisible(.popover, true)
    await rig.monitor.poll()
    #expect(rig.monitor.snapshot.records.count == 1)
    rig.monitor.setVisible(.console, true)
    await rig.monitor.poll()
    #expect(rig.monitor.snapshot.records.count == 2)
    let released = { [weak oldest = rig.monitor.snapshot.records.first] in oldest == nil }
    #expect(!released())
    rig.monitor.setVisible(.popover, false)
    rig.monitor.setVisible(.console, false)
    await rig.monitor.poll()
    #expect(rig.monitor.snapshot.records.isEmpty)
    #expect(released())
    rig.monitor.setVisible(.console, true)
    await rig.monitor.poll()
    #expect(rig.monitor.snapshot.records.count == 2)
}

/// A slow agent must not make a day with reads look like one without.
@Test @MainActor func openingTheWindowReadsTheLogBeforeTheAgentAnswers() async throws {
    let directory = FileManager.default.temporaryDirectory.appending(path: UUID().uuidString)
    try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: false)
    defer { try? FileManager.default.removeItem(at: directory) }
    let line = """
        {"v":1,"ts":"2026-12-30T11:00:00Z","pid":1,"ppid":1,"pname":"zsh","user":"u","mode":"get","item":"KEY"}

        """
    try Data(line.utf8).write(to: directory.appending(path: "access-2026-12-30.log"))
    let rig = Rig()
    rig.agent.running(FakeTransport.status(auditDir: directory.path(percentEncoded: false)))
    rig.monitor.start()
    defer { rig.monitor.stop() }
    await rig.clock.idle()
    #expect(!rig.monitor.hasFullAuditHistory)

    rig.agent.hold("status")
    defer { rig.agent.release("status") }
    rig.monitor.setVisible(.console, true)
    await rig.agent.arrived("status", count: 2)

    #expect(rig.monitor.hasFullAuditHistory)
    #expect(rig.monitor.snapshot.records.count == 1)
}

// MARK: - Polling

/// The polls of 60 seconds, moved on in steps of 2.
@MainActor private func pollsInAMinute(_ rig: Rig) async -> Int {
    await rig.clock.idle()
    let before = rig.agent.count("status")
    for _ in 0..<30 {
        rig.clock.advance(by: .seconds(2))
        await rig.clock.idle()
    }
    return rig.agent.count("status") - before
}

@Test @MainActor func pollsEvery30SecondsHiddenAndEvery2SecondsVisible() async {
    let rig = Rig()
    rig.monitor.start()
    defer { rig.monitor.stop() }

    #expect(await pollsInAMinute(rig) == 2)

    rig.monitor.setVisible(.console, true)
    #expect(await pollsInAMinute(rig) == 30)

    rig.monitor.setVisible(.popover, true)
    rig.monitor.setVisible(.console, false)
    #expect(await pollsInAMinute(rig) == 30)

    rig.monitor.setVisible(.popover, false)
    #expect(await pollsInAMinute(rig) == 2)
}

@Test @MainActor func openingASurfacePollsAtOnce() async {
    let rig = Rig()
    rig.monitor.start()
    defer { rig.monitor.stop() }
    await rig.clock.idle()
    #expect(rig.agent.count("status") == 1)

    rig.monitor.setVisible(.popover, true)
    await rig.agent.arrived("status", count: 2)
    await rig.clock.idle()

    #expect(rig.agent.count("status") == 2)
}

@Test @MainActor func neverTwoPollsAtATime() async {
    let rig = Rig()
    rig.agent.hold("status")
    let first = Task { await rig.monitor.poll() }
    await rig.agent.arrived("status")
    let second = Task { await rig.monitor.poll() }
    let third = Task { await rig.monitor.poll() }
    await Task.yield()
    #expect(rig.agent.count("status") == 1)

    rig.agent.release("status")
    await first.value
    await second.value
    await third.value

    // The two that waited share one new poll: theirs was asked after their reason.
    #expect(rig.agent.count("status") == 2)
    #expect(rig.agent.mostInFlight("status") == 1)
}

// MARK: - Over the real client

private let oldAgent = #"{"ok":true}"#

private func statusReply(pid: Int) throws -> String {
    let reply = FakeTransport.reply(status: FakeTransport.status(pid: pid))
    return String(decoding: try JSONEncoder().encode(reply), as: UTF8.self)
}

@MainActor private func monitor(over server: TestSocketServer, starter: FakeStarter) -> AgentMonitor {
    let info = server.paths
    let paths = Paths { info }
    return AgentMonitor(
        transport: AgentClient(paths: paths), starter: starter, paths: paths, clock: ManualClock(),
        timeZone: .gmt, now: { now })
}

@Test @MainActor func statusAndWarmCarryTheProfile() async throws {
    let reply = try statusReply(pid: 5)
    let server = try TestSocketServer(replying: reply)
    defer { server.stop() }
    let monitor = monitor(over: server, starter: FakeStarter())

    await monitor.load()

    let ops = server.requests.map { $0["op"] as? String ?? "" }
    #expect(Set(ops) == ["status", "warm"])
    #expect(server.requests.allSatisfy { $0["profile"] as? String == server.profile })
}

@Test @MainActor func restartReplacesAnOldAgent() async throws {
    let reply = try statusReply(pid: 6)
    let stopped = Mutex(false)
    let server = try TestSocketServer { op in
        stopped.withLock { stopped in
            if op == "status" && stopped { return .close }
            if op == "stop" { stopped = true }
            return .line(oldAgent)
        }
    }
    defer { server.stop() }
    let starter = FakeStarter { server.answer { _ in .line(reply) } }
    let monitor = monitor(over: server, starter: starter)
    await monitor.poll()
    #expect(monitor.state == .incompatible)

    await monitor.restartAgent()

    #expect(server.requests.count { $0["op"] as? String == "stop" } == 1)
    #expect(starter.starts == 1)
    #expect(monitor.lastActionError == nil)
    #expect(monitor.state == .running(pid: 6))
}

// MARK: - Stop

/// A monitor that knows its running agent.
@MainActor
private func running(fetching: Fetching? = nil) async -> Rig {
    let rig = Rig()
    rig.agent.running(FakeTransport.status(fetching: fetching))
    await rig.monitor.poll()
    return rig
}

@MainActor
private func expectStopped(_ rig: Rig) {
    #expect(rig.monitor.state == .notRunning)
    #expect(rig.monitor.status == nil)
    #expect(rig.monitor.lastActionError == nil)
    let popover = PopoverModel(monitor: rig.monitor, now: now)
    #expect(popover.errorLine == nil)
    #expect(popover.controls == [.load(enabled: true)])
}

@Test @MainActor func stopAgentWhileIdle() async {
    let rig = await running()

    #expect(await rig.monitor.stopAgent() == nil)

    #expect(rig.agent.count("stop") == 1)
    #expect(rig.starter.calls.isEmpty)
    expectStopped(rig)
}

// The app was replaced: once for each version, and not where no version is known.
@Test(
    arguments: [("1.0.0", "1.1.0", 1), ("1.1.0", "1.1.0", 0), (nil, "1.1.0", 1), ("1.0.0", nil, 0)]
        as [(String?, String?, Int)]) @MainActor
func anotherVersionStopsTheAgent(last: String?, version: String?, stops: Int) async throws {
    let rig = await running()
    let name = "opload-tests-\(UUID().uuidString)"
    let defaults = try #require(UserDefaults(suiteName: name))
    defer { defaults.removePersistentDomain(forName: name) }
    defaults.set(last, forKey: AgentMonitor.versionKey)

    await rig.monitor.stopAgentOfOtherVersion(than: version, defaults: defaults)
    await rig.monitor.stopAgentOfOtherVersion(than: version, defaults: defaults)

    #expect(rig.agent.count("stop") == stops)
    #expect(rig.starter.calls.isEmpty)
    #expect(defaults.string(forKey: AgentMonitor.versionKey) == version ?? last)
}

@Test @MainActor func anAgentThatDoesNotStopIsTriedAgain() async throws {
    let rig = await running()
    let name = "opload-tests-\(UUID().uuidString)"
    let defaults = try #require(UserDefaults(suiteName: name))
    defer { defaults.removePersistentDomain(forName: name) }
    rig.agent.script("stop", .failure(AgentError.timeout))

    await rig.monitor.stopAgentOfOtherVersion(than: "1.1.0", defaults: defaults)
    #expect(defaults.string(forKey: AgentMonitor.versionKey) == nil)
}

// The stop cuts the load's connection, before or after the stop is answered.
@Test(arguments: [true, false]) @MainActor
func stopAgentDuringALoadShowsNoError(stopAnsweredFirst: Bool) async {
    let rig = await running()
    rig.agent.hold("warm")
    rig.agent.hold("stop")
    rig.agent.script("warm", .failure(AgentError.closed))
    let load = Task { await rig.monitor.load() }
    await rig.agent.arrived("warm")
    let stop = Task { await rig.monitor.stopAgent() }
    await rig.agent.arrived("stop")

    if stopAnsweredFirst {
        rig.agent.release("stop")
        _ = await stop.value
        rig.agent.release("warm")
        await load.value
    } else {
        rig.agent.release("warm")
        await load.value
        rig.agent.release("stop")
        _ = await stop.value
    }

    expectStopped(rig)
    // Nothing is left to do again.
    await rig.monitor.tryAgain()
    #expect(rig.agent.count("warm") == 1)
}

@Test @MainActor func stopAgentDuringAPendingApproval() async {
    let rig = await running(fetching: FakeTransport.fetching)
    #expect(rig.monitor.state == .waitingForApproval)

    await rig.monitor.stopAgent()

    expectStopped(rig)
}

// A stopping agent closes connections without a reply.
@Test(arguments: [1, 2]) @MainActor
func stopAgentWhenThePollAfterItIsClosed(closed: Int) async {
    let rig = await running()
    let cut = FakeTransport.Answer.failure(AgentError.closed)
    if closed == 1 {
        rig.agent.afterStop(cut, .failure(AgentError.notRunning))
    } else {
        rig.agent.afterStop(cut)
    }

    await rig.monitor.stopAgent()

    expectStopped(rig)
}

@Test @MainActor func stopAgentWaitsForTheOldOneToEnd() async {
    let rig = await running()
    rig.agent.afterStop(.success(FakeTransport.reply(status: FakeTransport.status())), .failure(AgentError.notRunning))

    var stopped = false
    let stop = Task {
        await rig.monitor.stopAgent()
        stopped = true
    }
    await rig.clock.idle()
    #expect(!stopped)
    await advance(rig.clock, times: 1)
    await stop.value

    expectStopped(rig)
}

/// Moves the clock on until `count` more sleeps were ended.
@MainActor private func advance(_ clock: ManualClock, times count: Int) async {
    for _ in 0..<count {
        await clock.idle()
        clock.advance(by: .milliseconds(100))
    }
}

@Test @MainActor func theWaitForTheOldAgentEndsAfter5Seconds() async {
    let rig = await running()
    rig.agent.afterStop(.success(FakeTransport.reply(status: FakeTransport.status())))

    var stopped = false
    let stop = Task {
        await rig.monitor.stopAgent()
        stopped = true
    }
    await advance(rig.clock, times: 49)
    await rig.clock.idle()
    #expect(!stopped)
    await advance(rig.clock, times: 1)
    await stop.value

    #expect(rig.monitor.lastActionError == nil)
    // The old agent still answers: that is no stop.
    #expect(rig.monitor.state == .running(pid: 42))
}

private struct NoLoginItem: LoginItem {
    var status: LoginItemStatus { .notRegistered }
    var isInstalled: Bool { false }
    func register() throws {}
    func unregister() throws {}
    func openSystemSettings() {}
}

@Test @MainActor func stopInSettingsShowsAnAgentThatStillAnswers() async {
    let rig = await running()
    rig.agent.afterStop(.success(FakeTransport.reply(status: FakeTransport.status())))
    let settings = SettingsModel(monitor: rig.monitor, cli: nil, loginItem: NoLoginItem())

    let stop = Task { await settings.stopAgent() }
    await advance(rig.clock, times: 50)
    await stop.value

    #expect(settings.screen(paths: nil).stopError == "The agent still answers after the stop")
}

// MARK: - Quit and forget secrets

/// What `quitAndForget` asked of the app.
@MainActor
private final class Quitting {
    private(set) var quits = 0
    private(set) var reasons: [String] = []
    /// The answers of the alert, in order; then `Cancel`.
    var again: [Bool] = []

    func run(_ monitor: AgentMonitor) async {
        await monitor.quitAndForget(
            quit: { quits += 1 },
            tryAgain: { reason in
                reasons.append(reason)
                return again.isEmpty ? false : again.removeFirst()
            })
    }
}

@Test(arguments: ["stopped", "another agent", "closed", "no agent", "incompatible"])
@MainActor func aConfirmedStopQuitsAndAQuitThatReturnsBlocksNothing(_ outcome: String) async {
    let rig = Rig()
    rig.agent.running(FakeTransport.status())
    switch outcome {
    case "another agent": rig.agent.afterStop(.success(FakeTransport.reply(status: FakeTransport.status(pid: 43))))
    case "closed": rig.agent.afterStop(.failure(AgentError.closed))
    case "no agent":
        rig.agent.gone()
        rig.agent.script("stop", .failure(AgentError.notRunning))
    case "incompatible": rig.agent.script("status", .failure(AgentError.incompatible))
    default: break
    }
    let app = Quitting()

    await app.run(rig.monitor)

    #expect(app.quits == 1)
    #expect(app.reasons.isEmpty)
    #expect(rig.agent.count("stop") == 1)
    #expect(rig.starter.calls.isEmpty)
    // `quit` returned, so the app is still there: it loads, starts and restarts.
    rig.agent.running(FakeTransport.status())
    await rig.monitor.load()
    #expect(rig.agent.count("warm") == 1)
    rig.agent.gone()
    await rig.monitor.startAgent()
    #expect(rig.starter.starts == 1)
    rig.agent.running(FakeTransport.status())
    await rig.monitor.restartAgent()
    #expect(rig.starter.starts == 2)
    // And it quits a second time.
    rig.agent.running(FakeTransport.status())
    rig.agent.script("stop", .success(FakeTransport.reply()))
    rig.agent.afterStop(.failure(AgentError.notRunning))
    await app.run(rig.monitor)
    #expect(app.quits == 2)
}

@Test(arguments: [
    (AgentError.agent(code: .internal, message: "no"), "no"),
    (.timeout, "The agent did not answer in time."),
    (.unreachable("connect: no"), "The agent cannot be reached (connect: no)."),
    (.insecureRuntimeDir, "The agent's runtime directory is not private."),
])
@MainActor func aFailedStopDoesNotQuit(error: AgentError, reason: String) async {
    let rig = await running()
    rig.agent.script("stop", .failure(error))
    let app = Quitting()

    await app.run(rig.monitor)

    #expect(app.quits == 0)
    #expect(app.reasons == [reason])
    // The flag is lifted: the app loads again.
    await rig.monitor.load()
    #expect(rig.agent.count("warm") == 1)
}

@Test @MainActor func tryingToForgetAgainStopsAgain() async {
    let rig = await running()
    rig.agent.script("stop", FakeTransport.refusal(.internal, "no"), .success(FakeTransport.reply()))
    let app = Quitting()
    app.again = [true]

    await app.run(rig.monitor)

    #expect(rig.agent.count("stop") == 2)
    #expect(app.reasons == ["no"])
    #expect(app.quits == 1)
}

@Test(arguments: ["the same agent", "an unknown pid"])
@MainActor func anAgentThatStillAnswersDoesNotQuit(_ before: String) async {
    let rig = await running()
    if before == "an unknown pid" {
        rig.agent.script("status", .failure(AgentError.timeout))
    }
    rig.agent.afterStop(.success(FakeTransport.reply(status: FakeTransport.status())))
    let app = Quitting()

    let quitting = Task { await app.run(rig.monitor) }
    await advance(rig.clock, times: 50)
    await quitting.value

    #expect(app.quits == 0)
    #expect(app.reasons == ["The agent still answers after the stop"])
}

// The restart's new agent is on its way at the click. The pid that counts is
// read after the restart, so that agent is not another one.
@Test @MainActor func aRestartUnderWayDoesNotMakeItsAgentAnotherOne() async {
    let agent = FakeTransport()
    let starter = GatedStarter()
    let clock = ManualClock()
    let monitor = AgentMonitor(
        transport: agent, starter: starter, paths: Paths { unused }, clock: clock, timeZone: .gmt, now: { now })
    agent.running(FakeTransport.status(pid: 1))
    await monitor.poll()
    agent.afterStop(.success(FakeTransport.reply(status: FakeTransport.status())))
    let restart = Task { await monitor.restartAgent() }
    for await _ in starter.began.stream { break }
    let app = Quitting()
    let quitting = Task { await app.run(monitor) }
    for _ in 0..<50 { await Task.yield() }

    agent.running(FakeTransport.status())
    starter.gate.continuation.yield()
    await restart.value
    await advance(clock, times: 50)
    await quitting.value

    #expect(app.quits == 0)
    #expect(agent.count("stop") == 2)
}

@Test @MainActor func aSecondClickDoesNothing() async {
    let rig = await running()
    rig.agent.hold("stop")
    let app = Quitting()
    let first = Task { await app.run(rig.monitor) }
    await rig.agent.arrived("stop")

    await app.run(rig.monitor)
    #expect(app.quits == 0)
    await rig.monitor.load()

    rig.agent.release("stop")
    await first.value
    #expect(app.quits == 1)
    #expect(rig.agent.count("stop") == 1)
    #expect(rig.agent.count("warm") == 0)
}

// The load asked for the status before the click and hears of it after.
@Test(arguments: ["no agent", "a running agent"])
@MainActor func aLoadUnderWayAtTheClickStartsAndLoadsNothing(_ agent: String) async {
    let rig = Rig()
    if agent == "a running agent" {
        rig.agent.running(FakeTransport.status())
    }
    rig.agent.hold("status")
    let load = Task { await rig.monitor.load() }
    await rig.agent.arrived("status")
    let app = Quitting()
    let quitting = Task { await app.run(rig.monitor) }
    for _ in 0..<50 { await Task.yield() }

    rig.agent.release("status")
    await load.value
    await quitting.value

    #expect(rig.starter.calls.isEmpty)
    #expect(rig.agent.count("warm") == 0)
    #expect(rig.monitor.lastActionError == nil)
    #expect(app.quits == 1)
}

// A restart that has only sent its stop at the click starts nothing after it.
@Test @MainActor func aRestartStoppingAtTheClickStartsNothing() async {
    let rig = await running()
    rig.agent.hold("stop")
    let restart = Task { await rig.monitor.restartAgent() }
    await rig.agent.arrived("stop")
    let app = Quitting()
    let quitting = Task { await app.run(rig.monitor) }
    for _ in 0..<50 { await Task.yield() }

    rig.agent.release("stop")
    await restart.value
    await quitting.value

    #expect(rig.starter.calls.isEmpty)
    #expect(rig.monitor.lastActionError == nil)
    #expect(app.quits == 1)
}

// Only a request of the same kind makes a waiting one the app's own.
@Test(arguments: [
    (AgentRequest?.some(.doctor), "vaults", "A program named Opload asked for a secret"),
    (.some(.vaults), "vaults", "You are choosing a secret from 1Password"),
    (.some(.doctor), "doctor", "Opload is checking 1Password"),
    (nil, "doctor", "A program named Opload asked for a secret"),
    (.some(.vaults), "fields", "A program named Opload asked for a secret"),
    (.some(.useProfile), "confirm", "You asked to use your changed profile file"),
    (.some(.useProfile), "use_profile", "You asked to use your changed profile file"),
    (nil, "use_profile", "A program named Opload asked for a secret"),
    (.some(.add(vault: "v", item: "i", field: "f", name: "N")), "confirm", "You are adding a secret from 1Password"),
    (.some(.doctor), "confirm", "A program named Opload asked for a secret"),
])
@MainActor func theKindOfTheAppsOwnRequestCounts(out: AgentRequest?, kind: String, sentence: String) async {
    let rig = Rig()
    rig.agent.running(FakeTransport.status(fetching: Fetching(since: "x", kind: kind, actor: "Opload")))
    await rig.monitor.poll()
    var sent: Task<Void, Never>?
    if let out {
        let op = FakeTransport.op(out)
        rig.agent.hold(op)
        sent = Task { _ = try? await rig.monitor.transport.send(out) }
        await rig.agent.arrived(op)
    }

    #expect(PopoverModel(monitor: rig.monitor, now: now).footer == .note(sentence))

    if let out { rig.agent.release(FakeTransport.op(out)) }
    await sent?.value
}

// The monitor's own words, which the popover shows as they are.
@Test(arguments: [
    (AgentError.timeout, "The agent did not answer in time."),
    (.notRunning, "The agent is not running."),
    (.closed, "The agent's answer cannot be read."),
    (.badReply, "The agent's answer cannot be read."),
    (.incompatible, "The running agent is from another Opload version."),
    (.insecureRuntimeDir, "The agent's runtime directory is not private."),
    (.unreachable("socket: no"), "The agent cannot be reached (socket: no)."),
])
@MainActor func theMonitorsOwnSentences(error: AgentError, sentence: String) async {
    let rig = await running()
    rig.agent.script("warm", .failure(error))

    await rig.monitor.load()

    #expect(rig.monitor.lastActionError?.message == sentence)
}

@Test @MainActor func anAgentThatDoesNotAnswerAfterItsStartIsASentence() async {
    let rig = Rig()
    let monitor = AgentMonitor(
        transport: rig.agent, starter: FakeStarter(), paths: Paths { unused }, clock: rig.clock,
        timeZone: .gmt, now: { now })

    await monitor.load()

    #expect(monitor.state == failedState("internal", "The agent started and does not answer"))
}

@Test @MainActor func stopAgentWithoutAnAgentIsQuiet() async {
    let rig = Rig()
    rig.agent.script("stop", .failure(AgentError.notRunning))

    #expect(await rig.monitor.stopAgent() == nil)

    #expect(rig.starter.calls.isEmpty)
    expectStopped(rig)
}

@Test @MainActor func aRefusedStopIsReturned() async {
    let rig = await running()
    rig.agent.script("stop", FakeTransport.refusal(.internal, "no"))

    let error = await rig.monitor.stopAgent()

    #expect(error == ActionError(code: .internal, message: "no"))
    #expect(rig.monitor.state == .running(pid: 42))
    #expect(rig.monitor.lastActionError == nil)
}

// Its failure says nothing any more once the load has ended.
@Test(arguments: [AgentError.timeout, .unreachable("connect: no")], [true, false])
@MainActor func theErrorOfACancelEndsWithItsLoad(error: AgentError, loads: Bool) async {
    let (rig, load) = await pendingLoad()
    rig.agent.script("cancel", .failure(error))
    await rig.monitor.cancel()
    #expect(rig.monitor.lastActionError != nil)

    rig.agent.script(
        "warm", loads ? .success(FakeTransport.reply()) : FakeTransport.refusal(.notSignedIn, "sign in"))
    rig.agent.release("warm")
    await load.value

    // Only the load's own outcome is shown.
    #expect(rig.monitor.lastActionError?.code == (loads ? nil : .notSignedIn))
}

// A failed `Cancel` must not take the error of a later restart with it.
@Test @MainActor func theErrorOfARestartOutlivesTheLoadOfAFailedCancel() async {
    let (rig, load) = await pendingLoad()
    rig.agent.script("cancel", FakeTransport.refusal(.internal, "no cancel"))
    await rig.monitor.cancel()
    rig.agent.script("stop", FakeTransport.refusal(.internal, "will not stop"))
    rig.agent.script("warm", .success(FakeTransport.reply()))

    // The load ends during the poll that follows the refused stop.
    rig.agent.hold("status")
    let polls = rig.agent.count("status")
    let restart = Task { await rig.monitor.restartAgent() }
    await rig.agent.arrived("status", count: polls + 1)
    rig.agent.release("warm")
    while rig.monitor.canCancel { await Task.yield() }
    rig.agent.release("status")
    await restart.value
    await load.value

    #expect(rig.monitor.lastActionError?.message == "will not stop")
}

// MARK: - Show profile in Finder

// The path is the one of the app's own command, not the one the agent says.
@Test @MainActor func theRevealedProfileIsTheOneOfTheAppsOwnCommand() async {
    var own = unused
    own.profile = "/nonexistent/own/profile.env"
    let rig = Rig(paths: own)
    var status = FakeTransport.status(profileError: "line 3: bad", profileErrorCode: .badProfile)
    status.profile = "/nonexistent/from-the-socket.env"
    rig.agent.running(status)
    await rig.monitor.poll()
    var revealed: [String] = []

    await rig.monitor.showProfile { revealed.append($0) }

    #expect(revealed == ["/nonexistent/own/profile.env"])
    #expect(rig.monitor.lastActionError == nil)
}

private struct NoPaths: Error {}

@Test @MainActor func aProfilePathThatIsNotKnownIsSaid() async {
    let agent = FakeTransport()
    let monitor = AgentMonitor(
        transport: agent, starter: FakeStarter(), paths: Paths { throw NoPaths() }, clock: ManualClock())
    var revealed: [String] = []

    await monitor.showProfile { revealed.append($0) }

    #expect(revealed.isEmpty)
    #expect(PopoverModel(monitor: monitor, now: now).errorLine == "The profile could not be found.")
    #expect(agent.requests.isEmpty)
}

// MARK: - An open 1Password prompt

@MainActor private func poll(_ rig: Rig, _ status: AgentStatus) async {
    rig.agent.running(status)
    await rig.monitor.poll()
}

// The call may be back with the next answer: one alone shows nothing.
@Test @MainActor func aPromptShowsWithTheSecondAnswerThatSaysSoAndGoesWithOneThatDoesNot() async {
    let rig = Rig()
    let open = FakeTransport.status(promptOpen: true)

    await poll(rig, open)
    #expect(!rig.monitor.promptIsOpen)
    await poll(rig, FakeTransport.status())
    await poll(rig, open)
    #expect(!rig.monitor.promptIsOpen)
    await poll(rig, open)
    #expect(rig.monitor.promptIsOpen)
    #expect(PopoverModel(monitor: rig.monitor, now: now).title == "1Password is still asking")

    await poll(rig, FakeTransport.status())
    #expect(!rig.monitor.promptIsOpen)
    #expect(PopoverModel(monitor: rig.monitor, now: now).controls == [.load(enabled: true)])
    #expect(rig.agent.ops.allSatisfy { $0 == "status" })
}

@Test @MainActor func theAppsOwnCancelShowsThePromptAtOnceAndNothingIsRetried() async {
    let rig = Rig()
    rig.agent.running(FakeTransport.status())
    await rig.monitor.poll()
    rig.agent.hold("warm")
    rig.agent.script("warm", FakeTransport.refusal(.cancelled, "cancelled"))
    let load = Task { await rig.monitor.load() }
    await rig.agent.arrived("warm")
    rig.agent.running(FakeTransport.status(promptOpen: true))

    await rig.monitor.cancel()
    rig.agent.release("warm")
    await load.value

    var popover = PopoverModel(monitor: rig.monitor, now: now)
    #expect(popover.title == "Loading cancelled")
    #expect(popover.subtitle == "Close the remaining 1Password prompt to continue.")
    #expect(popover.controls.isEmpty)
    #expect(popover.button == nil)
    #expect(!popover.showsCancel)
    #expect(popover.errorLine == nil)

    await poll(rig, FakeTransport.status())
    popover = PopoverModel(monitor: rig.monitor, now: now)
    #expect(popover.title == "Load secrets")
    #expect(!rig.monitor.loadWasCancelled)
    #expect(rig.agent.count("warm") == 1)

    // A later prompt is not the cancelled load's.
    await poll(rig, FakeTransport.status(promptOpen: true))
    await rig.monitor.poll()
    #expect(PopoverModel(monitor: rig.monitor, now: now).title == "1Password is still asking")
}

@Test @MainActor func aCancelThatLeftNoPromptExplainsNoLaterOne() async {
    let rig = Rig()
    rig.agent.running(FakeTransport.status())
    rig.agent.hold("warm")
    let load = Task { await rig.monitor.load() }
    await rig.agent.arrived("warm")

    await rig.monitor.cancel()
    rig.agent.release("warm")
    await load.value

    #expect(!rig.monitor.loadWasCancelled)
}

@Test @MainActor func aRefusalForAnOpenPromptShowsItAtOnce() async {
    let rig = Rig()
    rig.agent.running(FakeTransport.status(promptOpen: true))
    rig.agent.script("warm", FakeTransport.refusal(.promptOpen, "close it"))

    await rig.monitor.load()

    #expect(rig.monitor.promptIsOpen)
    let popover = PopoverModel(monitor: rig.monitor, now: now)
    #expect(popover.title == "1Password is still asking")
    #expect(popover.errorLine == nil)
}

// MARK: - No account

@Test(arguments: ["load", "entry"])
@MainActor func aRefusalForWantOfAnAccountLeadsToSettings(from: String) async {
    let rig = Rig()
    var entry = FakeTransport.entry("A")
    if from == "entry" {
        entry.lastErrorCode = .noAccount
        entry.lastError = "no account"
    }
    rig.agent.running(FakeTransport.status(entries: [entry], opAccount: ""))
    rig.agent.script("warm", FakeTransport.refusal(.noAccount, "no 1Password account is set"))
    await rig.monitor.poll()
    #expect(rig.monitor.needsAccount == (from == "entry"))

    if from == "load" { await rig.monitor.load() }

    #expect(rig.monitor.needsAccount)
    let popover = PopoverModel(monitor: rig.monitor, now: now)
    #expect(popover.title == "No account set")
    #expect(popover.subtitle == "Tell Opload which 1Password account to use.")
    #expect(popover.button == .init(label: "Open Settings", action: .openSettings))
    #expect(popover.controls.isEmpty)
    #expect(popover.errorLine == nil)

    // The agent that was restarted with an account says nothing of it.
    await poll(rig, FakeTransport.status(pid: 43))
    #expect(!rig.monitor.needsAccount)
    #expect(rig.agent.count("warm") == (from == "load" ? 1 : 0))
}

// MARK: - Errors that are over

@Test(arguments: [AgentErrorCode.promptOpen, .noAccount, .notSignedIn, .timeout])
@MainActor func anErrorAbout1PasswordGoesOnceItIsOver(code: AgentErrorCode) async {
    let rig = Rig()
    let before = FakeTransport.status(
        entries: [FakeTransport.entry("A")], opAccount: code == .noAccount ? "" : "work",
        promptOpen: code == .promptOpen)
    rig.agent.running(before)
    rig.agent.script("warm", FakeTransport.refusal(code, "no luck"))
    await rig.monitor.load()
    await rig.monitor.poll()
    #expect(rig.monitor.lastActionError?.code == code)

    // Loaded by a terminal, the prompt closed, an account set there.
    await poll(rig, FakeTransport.status(entries: [FakeTransport.entry("A", cachedAt: "2026-12-30T10:00:00Z")]))

    #expect(rig.monitor.lastActionError == nil)
    #expect(PopoverModel(monitor: rig.monitor, now: now).errorLine == nil)
}

@Test(arguments: [AgentErrorCode.notSignedIn, .opFailed])
@MainActor func anErrorThatIsNotOverStays(code: AgentErrorCode) async {
    let rig = Rig()
    rig.agent.running(FakeTransport.status(entries: [FakeTransport.entry("A")]))
    rig.agent.script("warm", FakeTransport.refusal(code, "no luck"))
    await rig.monitor.load()
    await rig.monitor.poll()
    #expect(rig.monitor.lastActionError?.code == code)
}

@Test @MainActor func doctorsResultsGoWithTheirAgent() {
    let router = ConsoleRouter()
    router.lastChecks = [DoctorCheck(id: "account", status: "fail", detail: "none")]
    router.checkedAgent = 1
    router.dropOldChecks(agentsSeen: 1)
    #expect(router.doctorNumber == 1)
    router.dropOldChecks(agentsSeen: 2)
    #expect(router.lastChecks.isEmpty)
    #expect(router.doctorNumber == nil)
}
