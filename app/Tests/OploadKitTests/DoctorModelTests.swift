// The Doctor screen's state against a fake agent; one case runs over the real
// `AgentClient` and `TestSocketServer`. No test starts or contacts an agent of
// the user's.
import Foundation
import Synchronization
import Testing

@testable import OploadKit

private let paths = PathsInfo(
    runtimeDir: "/nonexistent", socket: "/nonexistent/agent.sock", agentLog: "/nonexistent/agent.log",
    profile: "/nonexistent/profile.env", settings: "/nonexistent/agent.env", auditDir: "/nonexistent/audit")

private let checks = [
    DoctorCheck(id: "app_library", status: "ok", detail: "installed"),
    DoctorCheck(id: "op_session", status: "fail", detail: "1Password did not approve"),
    DoctorCheck(id: "entitlement", status: "warn", detail: "not\u{202E} signed"),
    DoctorCheck(id: "brand_new", status: "skipped", detail: "x"),
]

private func answer(_ checks: [DoctorCheck]) -> FakeTransport.Answer {
    var reply = FakeTransport.reply()
    reply.checks = checks
    return .success(reply)
}

@MainActor
private struct Rig {
    let agent = FakeTransport()
    let starter: FakeStarter
    let router = ConsoleRouter()
    let monitor: AgentMonitor
    let model: DoctorModel

    init(running: Bool = true, clearOn: String = "off", lockWatch: String = "active") {
        let agent = agent
        starter = FakeStarter { agent.running(FakeTransport.status()) }
        if running {
            agent.running(FakeTransport.status(clearOn: clearOn, lockWatch: lockWatch))
        }
        agent.script("doctor", answer(checks))
        monitor = AgentMonitor(transport: agent, starter: starter, paths: Paths { paths }, timeZone: .gmt)
        model = DoctorModel(monitor: monitor, router: router, now: { RFC3339.date(from: "2026-12-30T18:36:00Z")! })
    }
}

@Test @MainActor func nothingRunsByItself() async {
    let rig = Rig()
    // A run started by itself would have begun by now.
    await Task.yield()
    await Task.yield()

    let screen = rig.model.screen

    #expect(screen.rows.isEmpty)
    #expect(screen.lastRun == nil)
    #expect(screen.canRun)
    #expect(rig.agent.requests.isEmpty)
    #expect(rig.starter.calls.isEmpty)
}

@Test @MainActor func aFinishedRunStoresItsRowsAndTheTime() async {
    let rig = Rig()

    await rig.model.run()

    #expect(rig.router.lastChecks == checks)
    let screen = rig.model.screen
    // Failed first, then warnings in the agent's order, then what passed.
    #expect(screen.rows.map(\.name) == ["1Password sign-in", "Library loading", "brand_new", "1Password app"])
    #expect(screen.rows.map(\.word) == ["failed", "warning", "skipped", "ok"])
    #expect(screen.rows.map(\.mark) == [.failed, .warning, .warning, .ok])
    #expect(screen.rows[0].detail == "1Password did not approve")
    #expect(screen.rows[1].help == "not? signed")
    #expect(screen.rows[3].spoken == "1Password app, ok: installed")
    #expect(Set(screen.rows.map(\.id)).count == 4)
    #expect(screen.lastRun == "18:36")
    #expect(screen.problem == nil)
    #expect(rig.agent.count("doctor") == 1)
}

@Test(arguments: [
    ("app_library", "1Password app"), ("account", "1Password account"), ("op_session", "1Password sign-in"),
    ("entitlement", "Library loading"),
    ("settings", "Settings file"), ("profile", "Profile"), ("runtime_dir", "Runtime folder"),
    ("audit_dir", "Audit log folder"), ("audit_write", "Audit log writing"), ("lock_watch", "Screen lock watch"),
    ("code_signing", "Code signing"),
])
func everyCheckHasAName(id: String, name: String) {
    #expect(DoctorModel.name(of: id) == name)
}

@Test @MainActor func aSecondClickDoesNothingAndALateAnswerIsStored() async throws {
    let rig = Rig()
    rig.agent.hold("doctor")
    let first = Task { await rig.model.run() }
    await rig.agent.arrived("doctor")

    #expect(!rig.model.screen.canRun)
    #expect(rig.model.screen.progress == "Running the checks")
    // It returns at once; a second run would wait for the held answer.
    var returned = false
    let second = Task {
        await rig.model.run()
        returned = true
    }
    for _ in 0..<3000 where !returned {
        try await Task.sleep(for: .milliseconds(10))
    }
    #expect(returned)
    rig.agent.running(FakeTransport.status(fetching: FakeTransport.fetching))
    await rig.monitor.poll()
    #expect(rig.model.screen.progress == "Approve if 1Password asks")

    // Nobody looks at the screen any more.
    rig.router.choose(.settings)
    rig.agent.release("doctor")
    await first.value
    await second.value

    #expect(rig.agent.count("doctor") == 1)
    #expect(rig.router.lastChecks == checks)
    #expect(rig.model.screen.progress == nil)
    #expect(rig.model.screen.canRun)
}

@Test @MainActor func lockedWithADeadWatchOffersARestart() async throws {
    let rig = Rig(clearOn: "lock", lockWatch: "inactive")
    rig.agent.script("doctor", FakeTransport.refusal(.locked, "locked"))

    await rig.model.run()

    let problem = try #require(rig.model.screen.problem)
    #expect(problem.message == "The agent no longer notices the screen lock, so it refuses requests.")
    #expect(problem.fix == .restartAgent)

    await rig.model.perform(.restartAgent)

    #expect(rig.agent.count("stop") == 1)
    #expect(rig.model.screen.problem == nil)
}

@Test(arguments: [("lock", "active"), ("off", "inactive")]) @MainActor
func lockedOtherwiseSaysTheScreenIsLocked(clearOn: String, lockWatch: String) async throws {
    let rig = Rig(clearOn: clearOn, lockWatch: lockWatch)
    rig.agent.script("doctor", FakeTransport.refusal(.locked, "locked"))

    await rig.model.run()

    let problem = try #require(rig.model.screen.problem)
    #expect(problem.message == "The Mac's screen is locked, so no secret was given out. Unlock it and try again.")
    #expect(problem.help == "locked")
    #expect(problem.fix == nil)
}

@Test(arguments: [
    (
        AgentErrorCode.cleared,
        "This was stopped because secrets were forgotten or removed meanwhile, so no value was given out. Try again."
    ),
    (
        .notSignedIn,
        "1Password did not approve. Close any 1Password prompt that is still open, then run the checks again."
    ),
    (.appMissing, "Opload cannot find the 1Password app in Applications."),
    (.lockWatchUnavailable, "Opload cannot watch the screen lock, so no secret was given out."),
    (.locked, "The Mac's screen is locked, so no secret was given out. Unlock it and try again."),
    (.opFailed, "the reason from the agent"),
    (.badRequest, "the reason from the agent"),
])
@MainActor
func anErrorReplyShowsItsText(code: AgentErrorCode, text: String) async {
    let rig = Rig()
    rig.router.lastChecks = checks
    rig.agent.script("doctor", FakeTransport.refusal(code, "the reason\nfrom the agent"))

    await rig.model.run()

    let detail = text == "the reason from the agent" ? nil : "the reason from the agent"
    #expect(rig.model.screen.problem == DoctorModel.Problem(title: nil, message: text, detail: detail, fix: nil))
    #expect(rig.router.lastChecks == checks)
    #expect(rig.model.screen.canRun)
}

@Test @MainActor func aTimeoutSaysSo() async {
    let rig = Rig()
    rig.agent.script("doctor", .failure(AgentError.timeout))

    await rig.model.run()

    #expect(
        rig.model.screen.problem?.message
            == "The checks did not finish in time. If 1Password asks for approval, answer it and run them again.")
}

@Test @MainActor func runStartsAnAgentWhenNoneRuns() async {
    let rig = Rig(running: false)

    await rig.model.run()

    #expect(rig.starter.calls == ["start"])
    #expect(rig.router.lastChecks == checks)
}

@Test @MainActor func aFailedStartShowsWhatThePopoverShows() async throws {
    let rig = Rig(running: false)
    rig.starter.script(FakeStarter.refusal("app_missing", "no op"), FakeStarter.started)

    await rig.model.run()

    #expect(rig.agent.count("doctor") == 0)
    let popover = PopoverModel(monitor: rig.monitor, now: Date())
    let problem = try #require(rig.model.screen.problem)
    #expect(problem.title == popover.title)
    #expect(problem.message == popover.subtitle)
    #expect(problem.help == popover.subtitleDetail)
    let button = try #require(popover.button)
    #expect(problem.fix == .agent(button))

    await rig.model.perform(.agent(button))

    #expect(rig.starter.starts == 2)
    #expect(rig.model.screen.problem == nil)
}

@Test @MainActor func anIncompatibleAgentOffersItsRestart() async throws {
    let rig = Rig(running: false)
    rig.agent.script("status", .failure(AgentError.incompatible))

    await rig.model.run()

    #expect(rig.agent.count("doctor") == 0)
    let problem = try #require(rig.model.screen.problem)
    #expect(problem.title == "Restart the agent")
    #expect(problem.fix == .agent(PopoverModel.TextButton(label: "Restart agent", action: .restartAgent)))
}

@Test @MainActor func theRealClientSendsTheProfileWithDoctor() async throws {
    let server = try TestSocketServer(replying: "")
    defer { server.stop() }
    func line(_ reply: AgentReply) throws -> TestSocketServer.Reply {
        .line(String(decoding: try JSONEncoder().encode(reply), as: UTF8.self))
    }
    var result = FakeTransport.reply()
    result.checks = checks
    let replies = [
        "status": try line(FakeTransport.reply(status: FakeTransport.status())), "doctor": try line(result),
    ]
    server.answer { replies[$0] ?? .close }
    let info = server.paths
    let monitor = AgentMonitor(
        transport: server.client(), starter: FakeStarter(), paths: Paths { info }, timeZone: .gmt)
    let router = ConsoleRouter()

    await DoctorModel(monitor: monitor, router: router).run()

    let sent = server.requests.filter { $0["op"] as? String == "doctor" }
    #expect(sent.count == 1)
    #expect(sent.first?["profile"] as? String == server.profile)
    #expect(router.lastChecks == checks)
}

// MARK: - Rows and buttons

@Test func failedChecksComeFirstWhateverTheAgentsOrder() {
    let checks = ["ok", "warn", "fail", "ok", "fail", "warn"].enumerated().map {
        DoctorCheck(id: "c\($0.offset)", status: $0.element, detail: "")
    }
    #expect(DoctorModel.rows(of: checks).map(\.name) == ["c2", "c4", "c1", "c5", "c0", "c3"])
}

private let terminalAdvice = "no 1Password account is set; run `opload config set OPLOAD_ACCOUNT NAME`"

@Test func aMissingAccountIsSaidForTheAppAndItsRowLeadsToSettings() throws {
    let rows = DoctorModel.rows(of: [
        DoctorCheck(id: "account", status: "fail", detail: terminalAdvice),
        DoctorCheck(id: "op_session", status: "fail", detail: terminalAdvice),
    ])
    #expect(rows.map(\.detail) == Array(repeating: "Tell Opload which 1Password account to use.", count: 2))
    #expect(rows.map(\.help) == [terminalAdvice, terminalAdvice])
    #expect(rows.map(\.offersSettings) == [true, false])
}

@Test func anAccountThatIsSetKeepsTheAgentsTexts() {
    let rows = DoctorModel.rows(of: [
        DoctorCheck(id: "account", status: "ok", detail: "an account is set"),
        DoctorCheck(id: "op_session", status: "fail", detail: "1Password did not approve"),
    ])
    #expect(rows.map(\.detail) == ["1Password did not approve", "an account is set"])
    #expect(rows.allSatisfy { !$0.offersSettings })
}

@Test @MainActor func aFailedAccountCheckReachesThePopover() async {
    let rig = Rig(running: false)
    var status = FakeTransport.status(opAccount: "")
    status.opAccount = ""
    rig.agent.running(status)
    rig.agent.script("doctor", answer([DoctorCheck(id: "account", status: "fail", detail: terminalAdvice)]))

    await rig.model.run()

    #expect(rig.monitor.needsAccount)
    #expect(PopoverModel(monitor: rig.monitor, now: Date()).button?.action == .openSettings)
    #expect(rig.agent.count("warm") == 0)
}

@Test @MainActor func nothingRunsWhileAPromptIsOpen() async {
    let rig = Rig()
    rig.agent.script("doctor", FakeTransport.refusal(.promptOpen, "close it"))
    rig.agent.running(FakeTransport.status(promptOpen: true))

    await rig.model.run()

    let sentence = "Close the remaining 1Password prompt to continue."
    var screen = rig.model.screen
    #expect(!screen.canRun)
    #expect(screen.approvalNote == sentence)
    #expect(screen.problem == nil)
    await rig.model.run()
    #expect(rig.agent.count("doctor") == 1)

    rig.agent.running(FakeTransport.status())
    await rig.monitor.poll()
    screen = rig.model.screen
    #expect(screen.canRun)
    #expect(screen.approvalNote == DoctorModel.approvalNote)
    #expect(screen.problem == nil)
    #expect(rig.agent.count("doctor") == 1)
}

// `doctor` can make 1Password ask: the button of a problem sends none.
@Test @MainActor func theButtonOfAProblemRunsNoChecks() async throws {
    let rig = Rig(running: false)
    rig.starter.script(FakeStarter.refusal("app_missing", "no app"), FakeStarter.started)
    await rig.model.run()
    let fix = try #require(rig.model.screen.problem?.fix)

    await rig.model.perform(fix)

    #expect(rig.monitor.state == .running(pid: 42))
    #expect(rig.model.screen.problem == nil)
    #expect(rig.agent.count("doctor") == 0)
}
