// The add sheet's model against the fake agent and starter; one test runs over
// the real `AgentClient` and `TestSocketServer`. No test starts or contacts an
// agent of the user's.
import Foundation
import Synchronization
import Testing

@testable import OploadKit

private let paths = PathsInfo(
    runtimeDir: "/nonexistent", socket: "/nonexistent/agent.sock", agentLog: "/nonexistent/agent.log",
    profile: "/nonexistent/profile.env", settings: "/nonexistent/agent.env", auditDir: "/nonexistent/audit")

private let vaults = [VaultInfo(id: "v1", name: "Work"), VaultInfo(id: "v2", name: "Private")]
private let items = [
    ItemInfo(id: "i1", title: "Stripe", category: "API_CREDENTIAL", inProfile: false),
    ItemInfo(id: "i2", title: "Café login", category: "LOGIN", inProfile: true),
]

private func field(
    _ id: String, _ label: String, suggested: Bool = false, cacheable: Bool = true, type: String = "CONCEALED"
) -> FieldInfo {
    FieldInfo(id: id, label: label, section: "", type: type, suggested: suggested, cacheable: cacheable)
}

private let fields = [
    field("f1", "publishable key"), field("f2", "secret key", suggested: true),
    field("f3", "one-time password", cacheable: false, type: "OTP"),
]

private func ok(_ change: (inout AgentReply) -> Void = { _ in }) -> FakeTransport.Answer {
    var reply = FakeTransport.reply()
    change(&reply)
    return .success(reply)
}

private func added(_ added: Bool, _ name: String) -> FakeTransport.Answer {
    ok { $0.added = added; $0.name = name }
}

@MainActor
private struct Rig {
    let agent = FakeTransport()
    let starter: FakeStarter
    let monitor: AgentMonitor
    let model: AddSecretModel

    init(running: Bool = true) {
        let agent = agent
        starter = FakeStarter { agent.running(FakeTransport.status()) }
        monitor = AgentMonitor(
            transport: agent, starter: starter, paths: Paths { paths }, clock: ManualClock(), timeZone: .gmt)
        model = AddSecretModel(monitor: monitor)
        if running { agent.running(FakeTransport.status()) }
        agent.script("vaults", ok { $0.vaults = vaults })
        agent.script("items", ok { $0.items = items })
        agent.script("fields", ok { $0.fields = fields; $0.suggestedName = "STRIPE_SECRET_KEY" })
        agent.script("add", added(true, "STRIPE_SECRET_KEY"))
    }

    /// The requests of the sheet and of `warm`, without the monitor's polls.
    var sent: [AgentRequest] { agent.requests.filter { $0 != .status } }

    /// Open, with a field chosen.
    func ready() async {
        await model.open()
        await model.selectItem("i1")
    }
}

@Test @MainActor func openingStartsAnAgentAndListsTheFirstVault() async {
    let rig = Rig(running: false)
    await rig.model.open()
    #expect(rig.starter.calls == ["start"])
    #expect(rig.sent == [.vaults, .items(vault: "v1")])
    #expect(rig.model.phase == .ready)
    #expect(rig.model.vaultID == "v1")
    #expect(rig.model.items?.map(\.id) == ["i1", "i2"])
    #expect(rig.model.pending == nil)
    #expect(rig.model.startProblem == nil)
}

@Test @MainActor func openingWithARunningAgentStartsNone() async {
    let rig = Rig()
    await rig.model.open()
    #expect(rig.starter.calls.isEmpty)
    #expect(rig.sent == [.vaults, .items(vault: "v1")])
}

@Test @MainActor func theRealClientSendsTheProfileWithItemsFieldsAndAdd() async throws {
    let server = try TestSocketServer(replying: "")
    defer { server.stop() }
    func line(_ answer: FakeTransport.Answer) throws -> TestSocketServer.Reply {
        .line(String(decoding: try JSONEncoder().encode(answer.get()), as: UTF8.self))
    }
    let replies = [
        "status": try line(.success(FakeTransport.reply(status: FakeTransport.status()))),
        "vaults": try line(ok { $0.vaults = vaults }),
        "items": try line(ok { $0.items = items }),
        "fields": try line(ok { $0.fields = fields; $0.suggestedName = "STRIPE_SECRET_KEY" }),
        "add": try line(added(false, "STRIPE")),
    ]
    server.answer { replies[$0] ?? .close }
    let info = server.paths
    let monitor = AgentMonitor(
        transport: server.client(), starter: FakeStarter(), paths: Paths { info }, timeZone: .gmt)
    let model = AddSecretModel(monitor: monitor)
    await model.open()
    await model.selectItem("i1")
    await model.add()

    let requests = server.requests.filter { $0["op"] as? String != "status" }
    #expect(requests.map { $0["op"] as? String } == ["vaults", "items", "fields", "add"])
    #expect(requests.map { $0["profile"] as? String } == Array(repeating: server.profile, count: 4))
    #expect(requests.last?["field"] as? String == "f2")
    #expect(requests.last?["name"] as? String == "STRIPE_SECRET_KEY")
    #expect(requests.last?["vault"] as? String == "v1")
    #expect(requests.last?["item"] as? String == "i1")
    #expect(model.notice == "Already there as STRIPE")
}

private let startCodes = [
    "app_missing", "bad_settings", "lock_watch_unavailable", "start_failed",
    "op_failed", "made_up_code",
]

@Test(arguments: startCodes) @MainActor
func aFailedStartShowsWhatThePopoverShows(code: String) async throws {
    let rig = Rig(running: false)
    rig.starter.script(FakeStarter.refusal(code, "why \(code)"))
    await rig.model.open()
    #expect(rig.model.phase == .startFailed)
    #expect(rig.sent.isEmpty)

    let problem = try #require(rig.model.startProblem)
    let popover = PopoverModel(monitor: rig.monitor, now: Date())
    #expect(problem.title == popover.title)
    #expect(problem.message == popover.subtitle)
    #expect(problem.button == popover.button)
    let sentences = [
        "app_missing": "Opload cannot find the 1Password app in Applications.",
        "lock_watch_unavailable":
            "Opload cannot watch the screen lock, so no secret was given out. Open Doctor.",
    ]
    #expect(problem.message == sentences[code] ?? "why \(code)")
    #expect(problem.button.label == "Try again")
}

@Test @MainActor func tryAgainStartsAgain() async throws {
    let rig = Rig(running: false)
    rig.starter.script(FakeStarter.refusal("app_missing", "no op"), FakeStarter.started)
    await rig.model.open()
    await rig.model.perform(try #require(rig.model.startProblem).button.action)
    #expect(rig.starter.calls == ["start", "start"])
    #expect(rig.sent == [.vaults, .items(vault: "v1")])
}

@Test @MainActor func anAgentThatTurnsUpLetsTheSheetGoOn() async {
    let rig = Rig(running: false)
    rig.starter.script(FakeStarter.refusal("start_failed", "no"))
    await rig.model.open()
    rig.agent.running(FakeTransport.status())
    await rig.monitor.poll()
    await rig.model.agentChanged()
    #expect(rig.model.phase == .ready)
    #expect(rig.sent == [.vaults, .items(vault: "v1")])
}

@Test @MainActor func anOldAgentIsRestarted() async throws {
    let rig = Rig(running: false)
    rig.agent.script("status", .failure(AgentError.incompatible))
    await rig.model.open()
    let problem = try #require(rig.model.startProblem)
    #expect(problem.button.label == "Restart agent")
    #expect(rig.sent.isEmpty)

    await rig.model.perform(problem.button.action)
    #expect(rig.model.phase == .ready)
    #expect(rig.sent == [.stop, .vaults, .items(vault: "v1")])
}

@Test @MainActor func aPollThatFailsAtOpeningIsSaidWithTryAgain() async throws {
    let rig = Rig(running: false)
    rig.agent.script("status", .failure(AgentError.timeout))
    await rig.model.open()
    let problem = try #require(rig.model.startProblem)
    #expect(problem.message == "The agent did not answer in time.")
    #expect(problem.button.label == "Try again")
    #expect(rig.sent.isEmpty)

    rig.agent.gone()
    await rig.model.perform(problem.button.action)
    #expect(rig.model.phase == .ready)
}

@Test @MainActor func theLateAnswerOfAnotherVaultIsDropped() async {
    let gate = Gate()
    let model = AddSecretModel(
        monitor: AgentMonitor(
            transport: gate, starter: FakeStarter(), paths: Paths { paths }, clock: ManualClock(), timeZone: .gmt))
    let opening = Task { await model.open() }
    await gate.agent.arrived("items")
    #expect(model.pending == .items(vault: "v1"))

    await model.selectVault("v2")
    #expect(model.items?.map(\.id) == ["of-v2"])
    gate.agent.release("items")
    await opening.value
    #expect(model.vaultID == "v2")
    #expect(model.items?.map(\.id) == ["of-v2"])
    #expect(model.pending == nil)
}

/// Holds the items of `v1` only and names each vault's item after it.
private final class Gate: AgentTransport {
    let agent = FakeTransport()

    init() {
        agent.running(FakeTransport.status())
        agent.script("vaults", ok { $0.vaults = vaults })
        agent.hold("items")
    }

    func send(_ request: AgentRequest, timeout: Duration) async throws -> AgentReply {
        guard case .items(let vault) = request else { return try await agent.send(request, timeout: timeout) }
        if vault == "v1" {
            _ = try await agent.send(request, timeout: timeout)
        }
        var reply = FakeTransport.reply()
        reply.items = [ItemInfo(id: "of-\(vault)", title: vault, category: "LOGIN", inProfile: false)]
        return reply
    }
}

@Test @MainActor func searchFiltersTitlesAndCategoriesWithoutCaseOrAccents() async {
    let rig = Rig()
    await rig.model.open()
    for (text, ids) in [
        ("cafe", ["i2"]), ("STRIPE", ["i1"]), ("credential", ["i1"]), ("lógin", ["i2"]), ("  ", ["i1", "i2"]),
        ("zzz", []),
    ] {
        rig.model.search = text
        #expect(rig.model.visibleItems.map(\.id) == ids, "\(text)")
    }
}

@Test @MainActor func textsFromOnePasswordAreNeutralized() async {
    let rig = Rig()
    rig.agent.script("vaults", ok { $0.vaults = [VaultInfo(id: "v1", name: "Wo\u{202E}rk")] })
    rig.agent.script(
        "items", ok { $0.items = [ItemInfo(id: "i1", title: "a\nb", category: "SSH_KEY", inProfile: false)] })
    rig.agent.script(
        "fields",
        ok {
            $0.fields = [
                FieldInfo(
                    id: "f1", label: "x\u{200B}y", section: "s\tt", type: "STRING", suggested: false,
                    cacheable: true)
            ]
        })
    await rig.model.open()
    await rig.model.selectItem("i1")
    #expect(rig.model.vaults?.map(\.name) == ["Wo?rk"])
    #expect(rig.model.items?.map(\.title) == ["a?b"])
    #expect(rig.model.items?.map(\.kind) == ["SSH key"])
    #expect(rig.model.fields?.map(\.label) == ["x?y"])
    #expect(rig.model.fields?.map(\.detail) == ["s?t · text"])
    // Requests keep the raw ids.
    #expect(rig.sent.last == .fields(vault: "v1", item: "i1"))
}

@Test @MainActor func itemsInTheProfileAreMarkedAndTheSuggestedFieldIsChosen() async {
    let rig = Rig()
    await rig.ready()
    #expect(rig.model.items?.map(\.inProfile) == [false, true])
    #expect(rig.model.fieldID == "f2")
    #expect(rig.model.name == "STRIPE_SECRET_KEY")
    #expect(rig.model.fields?.map(\.cacheable) == [true, true, false])
    #expect(rig.model.summary == "Adds secret key of Stripe from the vault Work. " + alsoLoads)

    rig.model.selectField("f3")
    #expect(rig.model.fieldID == "f2")
    rig.model.selectField("f1")
    #expect(rig.model.fieldID == "f1")
    #expect(rig.model.name == "STRIPE_SECRET_KEY")
    rig.model.name = "MINE"
    rig.model.selectField("f2")
    #expect(rig.model.name == "MINE")
}

@Test @MainActor func withoutASuggestionNothingIsChosen() async {
    let rig = Rig()
    rig.agent.script("fields", ok { $0.fields = [field("f1", "a"), field("f3", "otp", suggested: true, cacheable: false)] })
    await rig.ready()
    #expect(rig.model.fieldID == nil)
    #expect(!rig.model.canAdd)
    #expect(rig.model.summary == "Choose a field.")
    await rig.model.add()
    #expect(rig.sent.last == .fields(vault: "v1", item: "i1"))
}

@Test @MainActor func addSendsTheFieldIDThenWarmsAndRefreshes() async {
    let rig = Rig()
    await rig.ready()
    rig.model.name = "  MINE "
    let entry = FakeTransport.entry("MINE")
    rig.agent.running(FakeTransport.status(entries: [entry]))
    await rig.model.add()
    #expect(rig.model.isAdded)
    #expect(
        Array(rig.sent.suffix(2)) == [.add(vault: "v1", item: "i1", field: "f2", name: "MINE"), .warm])
    #expect(rig.monitor.status?.entries == [entry])
}

@Test @MainActor func anEntryThatIsThereKeepsTheSheet() async {
    let rig = Rig()
    rig.agent.script("add", added(false, "OLD\u{7}NAME"))
    await rig.ready()
    await rig.model.add()
    #expect(!rig.model.isAdded)
    #expect(rig.model.notice == "Already there as OLD?NAME")
    #expect(rig.agent.count("warm") == 0)
}

@Test @MainActor func aTakenNameIsSaidAtTheNameField() async {
    let rig = Rig()
    rig.agent.script("add", FakeTransport.refusal(.nameTaken, "STRIPE is taken"))
    await rig.ready()
    await rig.model.add()
    #expect(rig.model.nameError == "STRIPE is taken")
    #expect(rig.model.failure == nil)
    #expect(!rig.model.isAdded)
    rig.model.name = "OTHER"
    #expect(rig.model.nameError == nil)
}

private let requestCodes = [
    "bad_request", "bad_profile", "not_signed_in", "timeout", "locked", "cleared", "internal", "app_missing",
    "op_failed", "made_up_code",
]

@Test(arguments: requestCodes) @MainActor
func everyRefusalHasATextAndTryAgainWhereItHelps(code: String) async {
    let rig = Rig()
    rig.agent.script("vaults", FakeTransport.refusal(AgentErrorCode(rawValue: code), "why\n\(code)"))
    await rig.model.open()
    // A code with a sentence of its own shows that one, with the message behind it.
    let sentences = [
        "not_signed_in": "1Password did not approve. Close any 1Password prompt that is still open, then try again.",
        "locked": "The Mac's screen is locked, so no secret was given out. Unlock it and try again.",
        "cleared": "This was stopped because secrets were forgotten or removed meanwhile, so no value was given out. "
            + "Try again.",
        "app_missing": "Opload cannot find the 1Password app in Applications.",
    ]
    #expect(rig.model.failure?.text == sentences[code] ?? "why \(code)")
    #expect(rig.model.failure?.help == "why \(code)")
    #expect(rig.model.failure?.retry == (code == "bad_request" ? nil : .vaults))
    #expect(rig.model.pending == nil)
}

@Test @MainActor func aRefusalWithoutATextStillSaysSomething() async {
    let rig = Rig()
    rig.agent.script("vaults", FakeTransport.refusal(.opFailed, ""))
    await rig.model.open()
    #expect(rig.model.failure?.text == "The request failed (op_failed)")
}

private let failing = ["vaults", "items", "fields", "add"]

@Test(arguments: failing) @MainActor
func tryAgainRepeatsTheRequestThatFailed(op: String) async throws {
    let rig = Rig()
    let good: [String: FakeTransport.Answer] = [
        "vaults": ok { $0.vaults = vaults }, "items": ok { $0.items = items },
        "fields": ok { $0.fields = fields; $0.suggestedName = "N" }, "add": added(true, "N"),
    ]
    rig.agent.script(op, FakeTransport.refusal(.opFailed, "op said no"), try #require(good[op]))
    await rig.model.open()
    if op == "fields" || op == "add" { await rig.model.selectItem("i1") }
    if op == "add" { await rig.model.add() }
    let failed = try #require(rig.sent.last)
    #expect(rig.model.failure?.retry == failed)

    let before = rig.sent.count
    await rig.model.retry()
    #expect(rig.sent[before] == failed)
    #expect(rig.model.failure == nil)
    #expect(rig.agent.count(op) == 2)
}

@Test @MainActor func tryAgainAfterTheAgentIsGoneStartsItFirst() async {
    let rig = Rig()
    await rig.model.open()
    rig.agent.gone()
    rig.agent.script("items", .failure(AgentError.notRunning), ok { $0.items = items })
    await rig.model.selectVault("v2")
    #expect(rig.model.failure?.text == "The agent is not running.")

    await rig.model.retry()
    #expect(rig.starter.calls == ["start"])
    #expect(rig.sent.last == .items(vault: "v2"))
    #expect(rig.model.items?.count == 2)
}

@Test @MainActor func changingTheNameDropsTheFailureOfAdd() async {
    let rig = Rig()
    rig.agent.script("add", FakeTransport.refusal(.internal, "busy"))
    await rig.ready()
    await rig.model.add()
    #expect(rig.model.failure != nil)
    rig.model.name = "OTHER"
    #expect(rig.model.failure == nil)
}

@Test(arguments: failing) @MainActor
func closingDropsTheLateAnswerAndSendsNothing(op: String) async {
    let rig = Rig()
    rig.agent.hold(op)
    let work = Task {
        await rig.model.open()
        if op == "fields" || op == "add" { await rig.model.selectItem("i1") }
        if op == "add" { await rig.model.add() }
    }
    await rig.agent.arrived(op)
    #expect(rig.model.pending != nil)
    let before = rig.sent
    rig.model.close()
    rig.agent.release(op)
    await work.value
    #expect(rig.sent == before)
    #expect(!rig.model.isAdded)
    switch op {
    case "vaults": #expect(rig.model.vaults == nil)
    case "items": #expect(rig.model.items == nil)
    case "fields": #expect(rig.model.fields == nil)
    default: #expect(rig.agent.count("warm") == 0)
    }
}

@Test @MainActor func closingDuringTheStartSendsNoVaults() async {
    let rig = Rig(running: false)
    rig.agent.hold("status")
    let work = Task { await rig.model.open() }
    await rig.agent.arrived("status")
    rig.model.close()
    rig.agent.release("status")
    await work.value
    #expect(rig.sent.isEmpty)
}

@Test @MainActor func emptyListsAreNoFailure() async {
    let rig = Rig()
    rig.agent.script("vaults", ok { $0.vaults = [] })
    await rig.model.open()
    #expect(rig.model.vaults == [])
    #expect(rig.model.failure == nil)
    #expect(rig.sent == [.vaults])
}

@Test(arguments: [
    (String(repeating: "A", count: 128), true), (String(repeating: "A", count: 129), false), ("_a1", true),
    ("", false), ("1A", false), ("A-B", false), ("A B", false), ("É", false),
]) @MainActor
func onlyANameTheAgentTakesCanBeSent(name: String, allowed: Bool) async {
    let rig = Rig()
    await rig.ready()
    rig.model.name = name
    #expect(rig.model.canAdd == allowed)
    await rig.model.add()
    #expect(rig.agent.count("add") == (allowed ? 1 : 0))
}

// MARK: - Cancel once the add was sent

private let stillAdded = "The entry may still be added to the profile"

@Test @MainActor func onceAddIsSentTheButtonOnlyCloses() async {
    let rig = Rig()
    await rig.ready()
    func expectCancel() {
        #expect(rig.model.cancelLabel == "Cancel")
        #expect(rig.model.cancelHelp == "Close without adding")
        #expect(rig.model.cancelNote == nil)
    }
    expectCancel()
    rig.agent.hold("add")
    let adding = Task { await rig.model.add() }
    await rig.agent.arrived("add")

    #expect(rig.model.cancelLabel == "Close")
    #expect(rig.model.cancelHelp == stillAdded)
    #expect(rig.model.cancelNote == stillAdded)

    rig.agent.release("add")
    await adding.value
}

@Test @MainActor func aListRequestThatIsOutLeavesCancel() async {
    let rig = Rig()
    rig.agent.hold("fields")
    let work = Task { await rig.ready() }
    await rig.agent.arrived("fields")
    #expect(rig.model.cancelLabel == "Cancel")
    rig.agent.release("fields")
    await work.value
}

// An answer that did not arrive says nothing about what was written.
@Test(arguments: [
    (AgentError.timeout, true), (.closed, true), (.badReply, true), (.notRunning, false),
    (.agent(code: .opFailed, message: "no"), false),
]) @MainActor
func anUnansweredAddMayStillBeWritten(error: AgentError, mayBe: Bool) async {
    let rig = Rig()
    rig.agent.script("add", .failure(error))
    await rig.ready()
    await rig.model.add()

    #expect(rig.model.cancelLabel == (mayBe ? "Close" : "Cancel"))
    #expect(rig.model.cancelNote == (mayBe ? stillAdded : nil))
    // Also after the failure is gone from the screen.
    rig.model.name = "OTHER"
    #expect(rig.model.cancelLabel == (mayBe ? "Close" : "Cancel"))

    let polls = rig.agent.count("status")
    rig.model.close()
    rig.model.close()
    if mayBe { await rig.agent.arrived("status", count: polls + 1) }
    for _ in 0..<200 { await Task.yield() }
    #expect(rig.agent.count("status") == polls + (mayBe ? 1 : 0))
}

@Test @MainActor func anAnswerSettlesAnUnansweredAdd() async {
    let rig = Rig()
    rig.agent.script("add", .failure(AgentError.timeout), added(false, "OLD"))
    await rig.ready()
    await rig.model.add()
    #expect(rig.model.cancelNote == stillAdded)

    await rig.model.retry()

    #expect(rig.model.notice == "Already there as OLD")
    #expect(rig.model.cancelNote == nil)
    #expect(rig.model.cancelLabel == "Cancel")
}

@Test @MainActor func closingDuringAnAddRefreshesTheListOnce() async {
    let rig = Rig()
    await rig.ready()
    rig.agent.hold("add")
    let adding = Task { await rig.model.add() }
    await rig.agent.arrived("add")
    let polls = rig.agent.count("status")
    let sent = rig.sent
    let entry = FakeTransport.entry("STRIPE_SECRET_KEY")
    rig.model.close()
    // Written after the sheet was closed: the answer tells when to look.
    rig.agent.running(FakeTransport.status(entries: [entry]))
    rig.agent.release("add")
    await adding.value

    #expect(rig.agent.count("status") == polls + 1)
    #expect(rig.monitor.status?.entries == [entry])
    #expect(rig.sent == sent)
    #expect(!rig.model.isAdded)
}

@Test @MainActor func closingWithoutAnAddRefreshesNothing() async {
    let rig = Rig()
    await rig.ready()
    let requests = rig.agent.requests
    rig.model.close()
    for _ in 0..<200 { await Task.yield() }
    #expect(rig.agent.requests == requests)
}

// MARK: - An add's outcome goes with its request

private let outcomes = ["bad_request", "name_taken", "internal", "there"]
private let changes = ["name", "field", "item", "vault"]

@Test(arguments: outcomes, changes) @MainActor
func addStaysOffUntilWhatCausedTheOutcomeChanges(outcome: String, change: String) async {
    let rig = Rig()
    rig.agent.script(
        "add",
        outcome == "there"
            ? added(false, "OLD") : FakeTransport.refusal(AgentErrorCode(rawValue: outcome), "why"))
    await rig.ready()
    await rig.model.add()
    func said() -> String? { rig.model.failure?.text ?? rig.model.nameError ?? rig.model.notice }
    // Off, and the button, Return and `Try again` send nothing more. A refusal
    // that may pass next time leaves Add and `Try again`.
    let blocked = outcome != "internal"
    #expect(rig.model.canAdd == !blocked)
    #expect((rig.model.failure?.retry == nil) == blocked)
    // Choosing what is chosen already, and a space around the name, change nothing.
    rig.model.selectField("f2")
    rig.model.name = "STRIPE_SECRET_KEY "
    #expect(said() != nil)
    #expect(rig.model.canAdd == !blocked)
    // No sentence on what Add would do stands beside what says why it is off.
    #expect(rig.model.summary.isEmpty == blocked)
    if blocked {
        await rig.model.add()
        await rig.model.retry()
        #expect(rig.agent.count("add") == 1)
    }

    switch change {
    case "name": rig.model.name = "OTHER"
    case "field": rig.model.selectField("f1")
    case "item": await rig.model.selectItem("i2")
    default:
        await rig.model.selectVault("v2")
        #expect(said() == nil)
        await rig.model.selectItem("i1")
    }
    if outcome == "there", change == "name" {
        // The entry is found by its reference, whatever the name.
        #expect(rig.model.notice == "Already there as OLD")
        #expect(!rig.model.canAdd)
        #expect(rig.model.summary == "")
    } else {
        #expect(said() == nil)
        #expect(rig.model.canAdd)
        #expect(rig.model.summary.hasPrefix("Adds "))
    }
}

// MARK: - A search that hides the selection

@MainActor
private func expectNothingSelected(_ rig: Rig) {
    #expect(rig.model.itemID == nil)
    #expect(rig.model.fields == nil)
    #expect(rig.model.fieldID == nil)
    #expect(rig.model.name == "")
    #expect(!rig.model.canAdd)
}

@Test @MainActor func aSearchThatHidesTheSelectedItemDropsTheSelection() async {
    let rig = Rig()
    await rig.ready()
    rig.model.search = "strip"
    #expect(rig.model.itemID == "i1")
    #expect(rig.model.canAdd)

    let sent = rig.sent
    rig.model.search = "cafe"
    expectNothingSelected(rig)
    await rig.model.add()
    await rig.model.retry()
    #expect(rig.sent == sent)

    rig.model.search = ""
    expectNothingSelected(rig)
}

@Test @MainActor func tryAgainSendsNoAddForAnItemASearchHid() async {
    let rig = Rig()
    rig.agent.script("add", FakeTransport.refusal(.internal, "busy"))
    await rig.ready()
    await rig.model.add()
    #expect(rig.model.failure?.retry != nil)

    rig.model.search = "zzz"
    #expect(rig.model.failure == nil)
    await rig.model.retry()
    await rig.model.add()
    #expect(rig.agent.count("add") == 1)
}

@Test @MainActor func aSearchDuringTheRestartForTryAgainDropsTheAdd() async {
    let rig = Rig()
    rig.agent.script("add", .failure(AgentError.notRunning), added(true, "STRIPE_SECRET_KEY"))
    await rig.ready()
    await rig.model.add()
    rig.agent.gone()
    rig.agent.hold("status")
    let retrying = Task { await rig.model.retry() }
    await rig.agent.arrived("status")

    rig.model.search = "zzz"
    rig.agent.release("status")
    await retrying.value
    #expect(rig.agent.count("add") == 1)
    expectNothingSelected(rig)
}

@Test @MainActor func aLateFieldsAnswerSelectsNothingAfterASearchHidTheItem() async {
    let rig = Rig()
    await rig.model.open()
    rig.agent.hold("fields")
    let choosing = Task { await rig.model.selectItem("i1") }
    await rig.agent.arrived("fields")

    rig.model.search = "cafe"
    #expect(rig.model.pending == nil)
    rig.agent.release("fields")
    await choosing.value
    expectNothingSelected(rig)
    #expect(rig.model.failure == nil)
}

@Test @MainActor func aSearchTypedWhileAnAddIsOutChangesNothing() async {
    let rig = Rig()
    rig.agent.script("add", FakeTransport.refusal(.internal, "busy"))
    await rig.ready()
    rig.agent.hold("add")
    let adding = Task { await rig.model.add() }
    await rig.agent.arrived("add")

    rig.model.search = "cafe"
    #expect(rig.model.search == "")
    #expect(rig.model.itemID == "i1")
    #expect(rig.model.fieldID == "f2")
    rig.agent.release("add")
    await adding.value
    #expect(rig.model.visibleItems.map(\.id) == ["i1", "i2"])
    #expect(rig.model.failure?.retry != nil)
}

// MARK: - While the agent is started again for Try again

/// An `add` that found no agent, and a `Try again` whose start is under way.
@MainActor
private func retrying(_ rig: Rig) async -> Task<Void, Never> {
    rig.agent.script("add", .failure(AgentError.notRunning), added(true, "STRIPE_SECRET_KEY"))
    await rig.ready()
    await rig.model.add()
    rig.agent.gone()
    rig.agent.hold("status")
    let task = Task { await rig.model.retry() }
    await rig.agent.arrived("status")
    return task
}

private let edits = ["name", "field", "item", "vault"]

@Test(arguments: edits) @MainActor
func aChangeDuringTheRestartDropsTheAddThatWaits(change: String) async {
    let rig = Rig()
    let task = await retrying(rig)
    var choosing: Task<Void, Never>?
    switch change {
    case "name": rig.model.name = "OTHER"
    case "field": rig.model.selectField("f1")
    case "item": choosing = Task { await rig.model.selectItem("i2") }
    default: choosing = Task { await rig.model.selectVault("v2") }
    }
    for _ in 0..<50 { await Task.yield() }
    rig.agent.release("status")
    await task.value
    await choosing?.value
    #expect(rig.agent.count("add") == 1)
}

@Test @MainActor func aSpaceAroundTheNameDuringTheRestartKeepsTheAdd() async {
    let rig = Rig()
    let task = await retrying(rig)
    rig.model.name = "STRIPE_SECRET_KEY "
    rig.agent.release("status")
    await task.value
    #expect(rig.agent.count("add") == 2)
}

@Test @MainActor func addIsOffWhileTheAgentIsStarting() async {
    let rig = Rig()
    let task = await retrying(rig)
    #expect(rig.model.phase == .starting)
    #expect(!rig.model.canAdd)
    let click = Task { await rig.model.add() }
    for _ in 0..<50 { await Task.yield() }
    #expect(rig.agent.count("add") == 1)
    rig.agent.release("status")
    await task.value
    await click.value
    // The one that waited, and no other.
    #expect(rig.agent.count("add") == 2)
}

@Test @MainActor func addIsOffAfterAStartThatFailed() async {
    let rig = Rig()
    rig.agent.script("add", .failure(AgentError.notRunning))
    await rig.ready()
    await rig.model.add()
    rig.agent.gone()
    rig.starter.script(FakeStarter.refusal("start_failed", "no"))
    await rig.model.retry()
    #expect(rig.model.phase == .startFailed)
    #expect(!rig.model.canAdd)
    await rig.model.add()
    #expect(rig.agent.count("add") == 1)
}

// MARK: - The sheet never repeats a load

@Test @MainActor func tryAgainDoesNotRepeatALoadThatFailed() async throws {
    let rig = Rig(running: false)
    rig.agent.script("status", .failure(AgentError.timeout))
    await rig.model.open()
    // The popover's Load, which times out as well.
    await rig.monitor.load()
    rig.agent.running(FakeTransport.status())

    await rig.model.perform(try #require(rig.model.startProblem).button.action)
    #expect(rig.model.phase == .ready)
    #expect(rig.sent == [.vaults, .items(vault: "v1")])
}

// MARK: - Items that look alike

@Test @MainActor func onlyItemsThatShareTitleAndCategoryShowTheEndOfTheirId() async {
    let rig = Rig()
    func info(_ id: String, _ title: String, _ category: String = "LOGIN") -> ItemInfo {
        ItemInfo(id: id, title: title, category: category, inProfile: false)
    }
    rig.agent.script(
        "items",
        ok {
            $0.items = [
                info("abcdEFGH1234WXYZ", "Stripe"), info("abcdEFGH1234Q7RS", "Stripe"),
                info("aaaa1111", "Stripe", "API_CREDENTIAL"), info("bbbb2222", "GitHub"),
                info("cccc3333", ""), info("dddd4444", " "),
            ]
        })
    await rig.model.open()
    #expect(rig.model.items?.map(\.shortID) == ["wxyz", "q7rs", nil, nil, "3333", "4444"])
    #expect(
        rig.model.items?.map(\.detail)
            == ["Login · id wxyz", "Login · id q7rs", "API credential", "Login", "Login · id 3333", "Login · id 4444"])

    var summaries: [String] = []
    for id in ["abcdEFGH1234WXYZ", "abcdEFGH1234Q7RS", "bbbb2222"] {
        await rig.model.selectItem(id)
        summaries.append(rig.model.summary)
    }
    #expect(
        summaries == [
            "Adds secret key of Stripe (id wxyz) from the vault Work. " + alsoLoads,
            "Adds secret key of Stripe (id q7rs) from the vault Work. " + alsoLoads,
            "Adds secret key of GitHub from the vault Work. " + alsoLoads,
        ])
}

private let shared = String(repeating: "n", count: 64)

@Test(arguments: [
    ("Stripe", "Stripe "), ("Stripe key", "Stripe  key"), ("Stripe key", "Stripe\u{A0}key"),
    ("Stripe", "Stripe\u{2800}"), ("Stripe key", "\u{2800} Stripe \u{2800}key"), ("Stripe", "STRIPE"),
    (shared + " one", shared + " two"),
]) @MainActor
func itemsWhoseDrawnTitlesAreEqualShowTheEndOfTheirId(first: String, second: String) async {
    let rig = Rig()
    let titles = [("item1111", first), ("item2222", second), ("item3333", "GitHub")]
    rig.agent.script(
        "items",
        ok { $0.items = titles.map { ItemInfo(id: $0.0, title: $0.1, category: "LOGIN", inProfile: false) } })
    await rig.model.open()
    #expect(rig.model.items?.map(\.shortID) == ["1111", "2222", nil])
    #expect(rig.model.items?.map(\.detail) == ["Login · id 1111", "Login · id 2222", "Login"])
    for (id, part) in [("item1111", " (id 1111)"), ("item2222", " (id 2222)"), ("item3333", "")] {
        await rig.model.selectItem(id)
        #expect(rig.model.summary.contains("\(part) from the vault Work."), "\(rig.model.summary)")
        #expect(rig.model.summary.contains("(id ") != part.isEmpty, "\(rig.model.summary)")
    }
}

@Test @MainActor func vaultsOfOneDrawnNameShowTheEndOfTheirId() async {
    let rig = Rig()
    rig.agent.script(
        "vaults",
        ok {
            $0.vaults = [
                VaultInfo(id: "vaultAAAA", name: "Work"), VaultInfo(id: "vaultBBBB", name: "work\u{A0}"),
                VaultInfo(id: "vaultCCCC", name: "Private"),
            ]
        })
    await rig.model.open()
    #expect(rig.model.vaults?.map(\.shortID) == ["aaaa", "bbbb", nil])
    for (vault, named) in [("vaultAAAA", "Work (id aaaa)"), ("vaultBBBB", "work\u{A0} (id bbbb)"), ("vaultCCCC", "Private")] {
        await rig.model.selectVault(vault)
        await rig.model.selectItem("i1")
        #expect(rig.model.summary.contains(" from the vault \(named). "), "\(rig.model.summary)")
    }
}

// MARK: - The sentence

private let alsoLoads =
    "Adding also loads any missing secrets of this profile. "
    + "Then close and reopen the terminals and programs that should use it."
private let long = String(repeating: "x", count: 5000)

@Test(arguments: [
    ("Stripe", "key", "Adds key of Stripe from the vault Work."),
    ("", "key", "Adds key of an untitled item from the vault Work."),
    ("Stripe", "", "Adds the field f9 of Stripe from the vault Work."),
    (" \t", "", "Adds the field f9 of an untitled item from the vault Work."),
    (
        long, long,
        "Adds \(String(long.prefix(64))) of \(String(long.prefix(64))) from the vault Work."
    ),
]) @MainActor
func theSummaryIsASentence(title: String, label: String, sentence: String) async {
    let rig = Rig()
    rig.agent.script("items", ok { $0.items = [ItemInfo(id: "i1", title: title, category: "LOGIN", inProfile: false)] })
    rig.agent.script("fields", ok { $0.fields = [field("f9", label, suggested: true)] })
    await rig.ready()
    #expect(rig.model.summary == "\(sentence) \(alsoLoads)")
    #expect(rig.model.items?.first?.title.isEmpty == false)
    if title.trimmingCharacters(in: .whitespaces).isEmpty {
        #expect(rig.model.items?.first?.title == "Untitled item")
    }
    #expect(rig.model.fields?.first?.label == (label.isEmpty ? "f9" : label))
}

// MARK: - The request for the sheet

@MainActor
private func present(_ sheet: AddSheet, _ router: ConsoleRouter, _ rig: Rig) {
    sheet.answer(router, monitor: rig.monitor)
}

@Test @MainActor func aRequestMadeBeforeTheScreenExistedOpensTheSheet() {
    let rig = Rig()
    let router = ConsoleRouter()
    router.addFromOnePassword()
    let sheet = AddSheet()
    present(sheet, router, rig)
    #expect(sheet.model != nil)
    #expect(!router.wantsAddSheet)
}

@Test(arguments: [ConsoleScreen.secrets, .today]) @MainActor
func aRequestOpensTheSheetOnSecrets(from screen: ConsoleScreen) {
    let rig = Rig()
    let router = ConsoleRouter()
    router.screen = screen
    let sheet = AddSheet()
    present(sheet, router, rig)
    #expect(sheet.model == nil)

    router.addFromOnePassword()
    #expect(router.screen == .secrets)
    #expect(router.wantsAddSheet)
    present(sheet, router, rig)
    let first = sheet.model
    #expect(first != nil)
    #expect(!router.wantsAddSheet)

    // A second request while it is open keeps it.
    router.addFromOnePassword()
    present(sheet, router, rig)
    #expect(sheet.model === first)
    #expect(!router.wantsAddSheet)

    // The system closes it; the next request opens a new one.
    sheet.model = nil
    router.addFromOnePassword()
    present(sheet, router, rig)
    #expect(sheet.model != nil)
    #expect(sheet.model !== first)
}

// MARK: - A load beside the add

@Test @MainActor func anAddDuringALoadLoadsOnceMoreAfterIt() async {
    let rig = Rig()
    await rig.ready()
    rig.agent.hold("warm")
    let loading = Task { await rig.monitor.load() }
    await rig.agent.arrived("warm")
    let adding = Task { await rig.model.add() }
    while !rig.model.isAdded { await Task.yield() }
    for _ in 0..<50 { await Task.yield() }
    #expect(rig.agent.count("warm") == 1)
    // The sheet is gone by now.
    rig.model.close()
    rig.agent.release("warm")
    await loading.value
    await adding.value
    #expect(rig.sent.map(FakeTransport.op).suffix(3) == ["warm", "add", "warm"])
    #expect(rig.agent.count("warm") == 2)
}

// Nothing may bring an agent back once the user asked to forget and quit.
@Test @MainActor func anAddAnsweredDuringAStopStartsNoAgent() async {
    let rig = Rig()
    await rig.ready()
    rig.agent.hold("add")
    rig.agent.hold("stop")
    let adding = Task { await rig.model.add() }
    await rig.agent.arrived("add")
    var quits = 0
    let quitting = Task { await rig.monitor.quitAndForget(quit: { quits += 1 }, tryAgain: { _ in false }) }
    await rig.agent.arrived("stop")
    // The stopping agent answers no more: a load now would start a new one.
    rig.agent.gone()

    rig.agent.release("add")
    await adding.value

    #expect(rig.model.isAdded)
    #expect(rig.starter.calls.isEmpty)
    #expect(rig.agent.count("warm") == 0)
    #expect(quits == 0)
    rig.agent.release("stop")
    await quitting.value
    #expect(quits == 1)
    #expect(rig.starter.calls.isEmpty)
}

// The add sheet's listings are the app's own, which the popover has to know.
@Test(arguments: ["vaults", "items", "fields", "add"]) @MainActor
func theMonitorKnowsTheSheetsRequests(op: String) async {
    let rig = Rig()
    rig.agent.hold(op)
    let sheet = Task {
        await rig.ready()
        await rig.model.add()
    }
    await rig.agent.arrived(op)
    #expect(rig.monitor.ownRequests == [op])
    rig.agent.running(FakeTransport.status(fetching: Fetching(since: "2026-12-30T10:00:00Z", kind: op, actor: "Opload")))
    await rig.monitor.poll()
    #expect(
        PopoverModel(monitor: rig.monitor, now: Date()).footer
            == .note("You are choosing a secret from 1Password"))

    rig.agent.release(op)
    await sheet.value
    #expect(rig.monitor.ownRequests.isEmpty)
    #expect(
        PopoverModel(monitor: rig.monitor, now: Date()).footer
            == .note("A program named Opload asked for a secret"))
}

// MARK: - Guards

@Test @MainActor func nothingChangesWhileAnAddIsOut() async {
    let rig = Rig()
    await rig.ready()
    rig.agent.hold("add")
    let adding = Task { await rig.model.add() }
    await rig.agent.arrived("add")
    let before = rig.sent
    // A second click: it must send nothing, and not wait for a reply either.
    let again = Task { await rig.model.add() }
    for _ in 0..<50 { await Task.yield() }
    #expect(rig.agent.count("add") == 1)
    await rig.model.selectVault("v2")
    #expect(rig.model.vaultID == "v1")
    await rig.model.selectItem("i2")
    #expect(rig.model.itemID == "i1")
    rig.model.selectField("f1")
    #expect(rig.model.fieldID == "f2")
    #expect(rig.sent == before)
    rig.agent.release("add")
    await adding.value
    await again.value
    #expect(rig.agent.count("add") == 1)
}

@Test @MainActor func aTypedNameStaysForAnotherFieldAndNotForAnotherItem() async {
    let rig = Rig()
    await rig.ready()
    rig.model.name = "MINE"
    rig.model.selectField("f1")
    #expect(rig.model.name == "MINE")
    await rig.model.selectItem("i2")
    #expect(rig.model.name == "STRIPE_SECRET_KEY")
}

@Test @MainActor func tryAgainStartsEvenWhenTheMonitorOnlyPolls() async {
    let rig = Rig(running: false)
    rig.agent.script("status", .failure(AgentError.timeout))
    await rig.model.open()
    // Something else took the monitor's failed action.
    rig.agent.gone()
    await rig.monitor.clear()
    await rig.model.perform(.tryAgain)
    #expect(rig.starter.calls == ["start"])
    #expect(rig.model.phase == .ready)
}

@Test @MainActor func aClosedSheetSendsNothing() async {
    let rig = Rig()
    await rig.model.open()
    let before = rig.sent
    rig.model.close()
    await rig.model.selectItem("i1")
    await rig.model.selectVault("v2")
    #expect(rig.sent == before)
}

@Test @MainActor func aSecondOpenOfAnOpenSheetSendsNothing() async {
    let rig = Rig()
    await rig.model.open()
    let before = rig.agent.requests
    await rig.model.open()
    #expect(rig.agent.requests == before)
}

// MARK: - The suggested name

@Test(arguments: [
    "1PASSWORD_KEY", "A-B", "A\u{7}B", "A B", String(repeating: "A", count: 129),
]) @MainActor
func aSuggestionThatBreaksTheRuleIsNotUsed(suggestion: String) async {
    let rig = Rig()
    rig.agent.script("fields", ok { $0.fields = fields; $0.suggestedName = suggestion })
    await rig.ready()
    #expect(rig.model.name == "")
    #expect(!rig.model.canAdd)
}

// MARK: - The name rule, shared with the rename

@Test(arguments: ["A", "_a9", String(repeating: "N", count: 128), "9A", "A-B", "Ä", String(repeating: "N", count: 129)])
@MainActor func theAddAndTheRenameSheetTakeTheSameNames(name: String) async {
    let rig = Rig()
    await rig.ready()
    rig.model.name = name
    let edit = EntryEdit(monitor: rig.monitor)
    let row = SecretsModel(
        status: FakeTransport.status(entries: [FakeTransport.entry("BEFORE")]),
        snapshot: AuditSnapshot(records: [], undecodableLines: 0, timeZone: .gmt), now: Date()
    ).rows[0]
    edit.open(row)
    edit.newName = name
    #expect(edit.canRename == rig.model.canAdd)
    #expect(edit.nameBreaksRule == rig.model.nameBreaksRule)
}

// MARK: - Sentences by code, and the help texts

@Test @MainActor func aRefusalIsShownByItsCode() async {
    let rig = Rig()
    rig.agent.script("vaults", FakeTransport.refusal(.locked, "something else"))
    await rig.model.open()
    #expect(
        rig.model.failure?.text
            == "The Mac's screen is locked, so no secret was given out. Unlock it and try again.")
    #expect(rig.model.failure?.help == "something else")

    rig.agent.script("vaults", FakeTransport.refusal(.opFailed, "[ERROR]\n500"))
    await rig.model.retry()
    #expect(rig.model.failure?.text == "[ERROR] 500")
    #expect(rig.model.failure?.help == "[ERROR] 500")
}

@Test @MainActor func aStartProblemCarriesTheDetailOfItsLine() async throws {
    let rig = Rig(running: false)
    rig.starter.script(FakeStarter.refusal("app_missing", "no op at all"))
    await rig.model.open()
    let problem = try #require(rig.model.startProblem)
    #expect(problem.message == "Opload cannot find the 1Password app in Applications.")
    #expect(problem.messageHelp == "no op at all")
    #expect(problem.buttonHelp == problem.button.label)
}

// MARK: - An open prompt, no account

@Test @MainActor func anOpenPromptTurnsAddAndTryAgainOffAndSendsNothingByItself() async {
    let rig = Rig()
    let sentence = "Close the remaining 1Password prompt to continue."
    rig.agent.running(FakeTransport.status(promptOpen: true))
    rig.agent.script("vaults", FakeTransport.refusal(.promptOpen, "close it"))

    await rig.model.open()

    #expect(rig.model.failure?.text == sentence)
    // Said once, by the failure.
    #expect(rig.model.promptNote == nil)
    #expect(!rig.model.canRetry)
    #expect(!rig.model.canAdd)
    await rig.model.retry()
    #expect(rig.agent.count("vaults") == 1)

    rig.agent.running(FakeTransport.status())
    await rig.monitor.poll()
    #expect(rig.model.canRetry)
    #expect(rig.model.failureText == "The 1Password prompt is closed. Try again.")
    #expect(rig.agent.count("vaults") == 1)
}

private struct NotWritten: Error {}

/// A model whose account goes to `save`, with an agent that has none until it is
/// started again.
@MainActor private func firstUse(_ rig: Rig, save: @escaping (String) async throws -> Void) -> AddSecretModel {
    rig.agent.running(FakeTransport.status(opAccount: ""))
    return AddSecretModel(monitor: rig.monitor, saveAccount: save)
}

@Test @MainActor func theFirstUseAsksForTheAccountAndGoesOnToTheVaults() async {
    let rig = Rig()
    var saved: [String] = []
    let model = firstUse(rig) { saved.append($0) }

    await model.open()
    #expect(model.phase == .needsAccount)
    #expect(model.failure == nil)
    #expect(rig.sent.isEmpty)
    #expect(!model.canConnect)
    await model.connect()
    #expect(saved.isEmpty)

    model.account = " my team "
    await model.connect()

    #expect(saved == ["my team"])
    #expect(rig.starter.calls == ["start"])
    #expect(rig.sent == [.stop, .vaults, .items(vault: "v1")])
    #expect(model.phase == .ready)
    #expect(model.vaultID == "v1")
}

@Test @MainActor func anAccountThatIsNotSavedOrNotTakenIsSaid() async {
    let rig = Rig()
    let unsaved = firstUse(rig) { _ in throw NotWritten() }
    await unsaved.open()
    unsaved.account = "team"
    await unsaved.connect()
    #expect(unsaved.phase == .needsAccount)
    #expect(unsaved.accountError?.hasPrefix("The account could not be saved") == true)
    #expect(rig.sent.isEmpty)

    rig.starter.script(FakeStarter.started)
    let agent = rig.agent
    let other = FakeStarter { agent.running(FakeTransport.status(opAccount: "")) }
    let monitor = AgentMonitor(
        transport: agent, starter: other, paths: Paths { paths }, clock: ManualClock(), timeZone: .gmt)
    let untaken = AddSecretModel(monitor: monitor, saveAccount: { _ in })
    await untaken.open()
    untaken.account = "team"
    await untaken.connect()
    #expect(untaken.phase == .needsAccount)
    #expect(untaken.accountError == "The agent did not take the account. Try again.")
    #expect(rig.agent.count("vaults") == 0)
}

@Test @MainActor func anAccountSetElsewhereEndsTheStep() async {
    let rig = Rig()
    let model = firstUse(rig) { _ in }
    await model.open()
    await model.agentChanged()
    #expect(model.phase == .needsAccount)

    rig.agent.running(FakeTransport.status(pid: 43))
    await rig.monitor.poll()
    await model.agentChanged()
    #expect(model.phase == .ready)
    #expect(model.vaultID == "v1")
}

@Test @MainActor func aWrongAccountCanBeChangedWhereTheVaultsFail() async {
    let rig = Rig()
    var saved: [String] = []
    let model = AddSecretModel(monitor: rig.monitor, saveAccount: { saved.append($0) })
    rig.agent.script("vaults", FakeTransport.refusal(.opFailed, "no such account"))
    await model.open()
    #expect(model.canChangeAccount)

    model.changeAccount()
    #expect(model.phase == .needsAccount)
    #expect(model.account == "work")
    // The agent has an account: that alone does not end the step.
    await model.agentChanged()
    #expect(model.phase == .needsAccount)

    model.account = "home"
    rig.agent.script("vaults", ok { $0.vaults = vaults })
    await model.connect()
    #expect(saved == ["home"])
    #expect(model.phase == .ready)
    #expect(!model.canChangeAccount)
}

/// The restart would forget what the agent holds.
@Test @MainActor func theAccountIsNotChangedHereWhileValuesAreHeld() async {
    let rig = Rig()
    rig.agent.running(FakeTransport.status(entries: [FakeTransport.entry("A", cachedAt: "2026-12-30T10:00:00Z")]))
    rig.agent.script("vaults", FakeTransport.refusal(.notSignedIn, "denied"))
    await rig.model.open()
    #expect(rig.model.failure != nil)
    #expect(!rig.model.canChangeAccount)
}

@Test @MainActor func aRefusalForWantOfAnAccountLeadsToTheAccountStep() async {
    let rig = Rig()
    // Its status says otherwise.
    rig.agent.script("vaults", FakeTransport.refusal(.noAccount, "no account"))

    await rig.model.open()

    #expect(rig.model.phase == .needsAccount)
    #expect(rig.model.failure == nil)
}

@Test @MainActor func theSheetSaysWhenTheUserIsToConfirm() async {
    let rig = Rig()
    await rig.ready()
    rig.agent.script("add", FakeTransport.refusal(.notConfirmed, "you did not confirm it"))
    rig.agent.hold("add")
    let adding = Task { await rig.model.add() }
    await rig.agent.arrived("add")
    #expect(rig.model.waitingText == "Approve if 1Password asks")
    rig.agent.running(FakeTransport.status(fetching: Fetching(since: "x", kind: "confirm", actor: "Opload")))
    await rig.monitor.poll()
    #expect(rig.model.waitingText == "Confirm with Touch ID or password")

    rig.agent.running(FakeTransport.status())
    rig.agent.release("add")
    await adding.value
    #expect(
        rig.model.failureText == "Nothing was changed, because it was not confirmed with Touch ID or your password.")
    // Asked again only by another click.
    #expect(rig.model.failure?.retry != nil)
    #expect(!rig.model.isAdded)
    #expect(rig.agent.count("add") == 1)
}
