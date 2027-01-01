// The Secrets rows from a status and an audit snapshot, at a fixed time.
import Foundation
import Testing

@testable import OploadKit

private let now = RFC3339.date(from: "2026-12-30T12:00:00Z")!
private let zone = TimeZone(secondsFromGMT: 3600)!

private func read(_ name: String, at text: String, mode: String = "get", error: String? = nil) -> AuditRecord {
    let entry = AuditEntry(
        v: 2, ts: text, pid: 1, ppid: 1, pname: "sh", user: "u", mode: mode, item: name, cached: true,
        error: error)
    return AuditRecord(entry: entry, date: RFC3339.date(from: text)!)
}

private func model(_ status: AgentStatus?, records: [AuditRecord] = []) -> SecretsModel {
    SecretsModel(
        status: status, snapshot: AuditSnapshot(records: records, undecodableLines: 0, timeZone: zone), now: now)
}

private func status(
    _ entries: [EntryStatus], profileError: String? = nil, code: AgentErrorCode? = nil
) -> AgentStatus {
    FakeTransport.status(entries: entries, profileError: profileError, profileErrorCode: code)
}

@Test func rowsSayWhereEachValueIs() {
    let loaded = "2026-12-30T09:00:00Z"
    let rows = model(
        status([
            EntryStatus(name: "A", fresh: true, vault: "Work", cachedAt: loaded, title: "Item A"),
            EntryStatus(name: "B", fresh: false, vault: "Work"),
            // Past its expiry time and still fresh: `fresh` decides.
            EntryStatus(name: "C", fresh: true, vault: "Work", cachedAt: loaded, expiresAt: loaded),
            EntryStatus(name: "D", fresh: false, vault: "Work", cachedAt: loaded, title: ""),
            EntryStatus(name: "E", fresh: false, vault: "Wo\u{7}rk", title: "i\ntem", lastError: "not\nfound"),
            EntryStatus(name: "F", fresh: true, vault: "Work", cachedAt: loaded, lastError: "old"),
            EntryStatus(name: "G", fresh: false, vault: "", cachedAt: loaded, lastError: "gone"),
        ])
    ).rows
    #expect(
        rows.map(\.state) == [.inMemory, .notLoaded, .inMemory, .expired, .failed, .inMemory, .failed])
    #expect(
        rows.map(\.stateText)
            == ["In memory", "Not loaded", "In memory", "Expired", "not found", "In memory", "gone"])
    #expect(rows.map(\.title) == ["Item A", "–", "–", "–", "i?tem", "–", "–"])
    #expect(rows[4].vault == "Wo?rk")
    #expect(rows[6].vault == "–")
}

@Test func readsTodayCountTheLocalDayByRawName() {
    let name = "TO\u{202E}KEN"
    let rows = model(
        status([FakeTransport.entry(name), FakeTransport.entry("TO?KEN")]),
        records: [
            // 23:30 the day before in the zone of an hour east.
            read(name, at: "2026-12-30T22:30:00Z"),
            read(name, at: "2026-12-30T23:30:00Z"),
            read(name, at: "2026-12-30T10:00:00Z"),
            read(name, at: "2026-12-30T11:00:00Z", mode: "export"),
            read(name, at: "2026-12-30T11:00:00Z", error: "not_signed_in"),
            read(name, at: "2026-12-30T11:00:00Z", mode: "warm"),
        ]
    ).rows
    #expect(rows.map(\.reads) == [3, 0])
    #expect(rows.map(\.name) == ["TO?KEN", "TO?KEN"])
    #expect(rows.map(\.rawName) == [name, "TO?KEN"])
    #expect(Set(rows.map(\.id)).count == 2)
}

// A load that failed as a whole leaves its error on every entry.
@Test func aReasonIsSaidOnceInARow() {
    func failed(_ name: String, _ error: String) -> EntryStatus {
        EntryStatus(name: name, fresh: false, vault: "Work", lastError: error)
    }
    let rows = model(
        status([
            failed("A", "denied"), failed("B", "denied"), failed("C", "gone"), FakeTransport.entry("D"),
            failed("E", "gone"),
        ])
    ).rows
    #expect(rows.map(\.repeatsReason) == [false, true, false, false, false])
    #expect(rows[1].stateText == "denied")
}

@Test func theEmptyScreenSaysWhy() {
    #expect(model(nil).empty?.title == "The agent is not running")
    #expect(model(status([])).empty?.title == "No secrets yet")
    #expect(model(status([], profileError: "no profile", code: .noProfile)).empty?.title == "No secrets yet")
    #expect(model(status([], profileError: "empty", code: .emptyProfile)).empty?.title == "No secrets yet")
    #expect(
        model(status([], profileError: "line 3", code: .badProfile)).empty?.title == "The profile cannot be read")
    #expect(model(status([FakeTransport.entry("A")])).empty == nil)
}

@Test func theEmptyScreenSaysWhatIsTrueOfTheAgent() {
    func empty(_ state: MonitorState, _ route: Route = .load) -> SecretsModel.Empty? {
        SecretsModel(
            status: nil, state: state,
            snapshot: AuditSnapshot(records: [], undecodableLines: 0, timeZone: zone), now: now, route: route
        ).empty
    }
    #expect(empty(.notRunning, .addFromOnePassword)?.title == "No secrets yet")
    #expect(empty(.notRunning, .addFromOnePassword)?.offersLoad == false)
    #expect(empty(.notRunning)?.title == "The agent is not running")
    #expect(empty(.notRunning)?.detail == "Load your secrets to see them here.")
    #expect(empty(.notRunning)?.offersLoad == true)
    #expect(empty(.starting)?.title == "The list is not known")
    #expect(empty(.starting)?.detail == "The agent is starting.")
    #expect(empty(.starting)?.offersLoad == false)
    for state in [MonitorState.incompatible, .failed(code: .internal, message: "why")] {
        #expect(empty(state)?.title == "The list is not known while the agent cannot be reached.")
        #expect(empty(state)?.detail == nil)
        #expect(empty(state)?.offersLoad == false)
    }
}

@Test func aFailedRowShowsTheSentenceForItsCode() {
    var locked = EntryStatus(name: "A", fresh: false, vault: "Work", lastError: "op said something else")
    locked.lastErrorCode = .locked
    var failed = EntryStatus(name: "B", fresh: false, vault: "Work", lastError: "[ERROR] 500")
    failed.lastErrorCode = .opFailed
    let rows = model(status([locked, failed])).rows
    let sentence = "The Mac's screen is locked, so no secret was given out. Unlock it and try again."
    #expect(rows[0].stateText == sentence)
    #expect(rows[0].stateDetail == "op said something else")
    #expect(rows[0].help == "A. op said something else. Vault Work")
    #expect(rows[0].spoken.contains("failed: \(sentence)"))
    // The sheet shows the agent's message as it is.
    #expect(rows[0].lastError == "op said something else")
    #expect(rows[1].stateText == "[ERROR] 500")
    #expect(rows[1].stateDetail == nil)
}

@Test @MainActor func aRowOpensTheAuditLogByTheNameAsWritten() throws {
    let name = "TO\u{202E}KEN"
    let row = try #require(model(status([FakeTransport.entry(name)])).rows.first)
    let router = ConsoleRouter()
    row.showAudit(in: router)
    #expect(router.screen == .audit)
    #expect(router.auditFilter?.unicodeScalars.elementsEqual(name.unicodeScalars) == true)
    #expect(row.name == "TO?KEN")
}

@Test func theHelpAndSpokenTextsStartWithTheWholeName() {
    let name = String(repeating: "LONG_NAME_", count: 12) + "END_1234"
    let rows = model(
        status([
            EntryStatus(name: name, fresh: true, vault: "Engineering"),
            EntryStatus(name: name + "\u{7}", fresh: false, vault: "Work", lastError: "not\nfound"),
        ])
    ).rows
    #expect(name.count == 128)
    #expect(rows[0].help == "\(name). Open to see or rename it. Vault Engineering")
    #expect(rows[1].help == "\(name)?. not found. Vault Work")
    #expect(rows[0].spoken == "\(name), item –, vault Engineering, In memory, 0 reads today")
    #expect(rows[1].spoken.hasPrefix("\(name)?, "))
    #expect(rows[1].spoken.contains("failed: not found"))
}

// MARK: - Removing and renaming

private let paths = PathsInfo(
    runtimeDir: "/nonexistent", socket: "/nonexistent/agent.sock", agentLog: "/nonexistent/agent.log",
    profile: "/nonexistent/profile.env", settings: "/nonexistent/agent.env", auditDir: "/nonexistent/audit")

private func reply(removed: Bool? = nil, renamed: Bool? = nil) -> FakeTransport.Answer {
    var reply = FakeTransport.reply()
    reply.removed = removed
    reply.renamed = renamed
    return .success(reply)
}

@MainActor
private struct Rig {
    let agent = FakeTransport()
    let monitor: AgentMonitor
    let edit: EntryEdit

    init() {
        agent.running(status([FakeTransport.entry("OLD"), FakeTransport.entry("OTHER")]))
        monitor = AgentMonitor(
            transport: agent, starter: FakeStarter(), paths: Paths { paths }, clock: ManualClock(), timeZone: .gmt)
        edit = EntryEdit(monitor: monitor)
        agent.script("remove", reply(removed: true))
        agent.script("rename", reply(renamed: true))
    }

    func row(_ name: String = "OLD") -> SecretsModel.Row {
        model(status([FakeTransport.entry(name)])).rows[0]
    }

    func remove(_ name: String = "OLD") async {
        edit.askToRemove(row(name))
        await edit.confirmRemoval()
    }

    func rename(_ name: String = "OLD", to newName: String = "NEW") async {
        edit.open(row(name))
        edit.newName = newName
        await edit.rename()
    }
}

@Test @MainActor func confirmingARemovalSendsTheCapturedRawNameOnceThenPolls() async {
    let name = "TO\u{202E}KEN"
    let rig = Rig()
    rig.edit.askToRemove(rig.row(name))
    #expect(rig.edit.removal?.title == "Remove TO?KEN from Opload?")
    #expect(
        rig.edit.removal?.message
            == "TO?KEN: its line is deleted from your profile file. The item in 1Password is not changed, and you "
            + "can add the secret again from 1Password. A shell that already exported the value keeps it.")
    #expect(rig.agent.requests.isEmpty)
    await rig.edit.confirmRemoval()
    #expect(rig.agent.requests == [.remove(name: name), .status])
    #expect(rig.agent.timeouts.first == .seconds(15))
    #expect(rig.edit.removal == nil)
    #expect(rig.edit.notice == nil)
    // Nothing is pending any more.
    await rig.edit.confirmRemoval()
    #expect(rig.agent.count("remove") == 1)
}

@Test @MainActor func cancellingOrConfirmingNothingSendsNothing() async {
    let rig = Rig()
    await rig.edit.confirmRemoval()
    rig.edit.askToRemove(rig.row())
    rig.edit.cancelRemoval()
    #expect(rig.edit.removal == nil)
    await rig.edit.confirmRemoval()
    #expect(rig.agent.requests.isEmpty)
}

@Test @MainActor func confirmingTwiceAtOnceSendsOneRequest() async {
    let rig = Rig()
    rig.agent.hold("remove")
    rig.edit.askToRemove(rig.row())
    let first = Task { await rig.edit.confirmRemoval() }
    await rig.agent.arrived("remove")
    #expect(rig.edit.isRunning)
    await rig.edit.confirmRemoval()
    rig.agent.release("remove")
    await first.value
    #expect(rig.agent.count("remove") == 1)
    #expect(!rig.edit.isRunning)
}

@Test @MainActor func aStatusUpdateDoesNotChangeWhatIsRemoved() async {
    let rig = Rig()
    await rig.monitor.poll()
    rig.edit.askToRemove(model(rig.monitor.status).rows[1])
    rig.agent.running(status([FakeTransport.entry("THIRD")]))
    await rig.monitor.poll()
    await rig.edit.confirmRemoval()
    #expect(rig.agent.requests.filter { $0 != .status } == [.remove(name: "OTHER")])
}

@Test(arguments: [true, false]) @MainActor
func aRemovalEndsWithoutAnError(removed: Bool) async {
    let rig = Rig()
    rig.agent.script("remove", reply(removed: removed))
    await rig.remove()
    #expect(rig.edit.notice == nil)
    #expect(rig.agent.ops == ["remove", "status"])
}

@Test(arguments: [AgentErrorCode.badProfile, .internal, AgentErrorCode(rawValue: "made_up")]) @MainActor
func aRefusedRemovalShowsTheAgentsMessage(code: AgentErrorCode) async {
    let rig = Rig()
    rig.agent.script("remove", FakeTransport.refusal(code, "line 3:\nbad \u{202E}entry"))
    await rig.remove()
    #expect(rig.edit.notice == EntryEdit.Notice(text: "line 3: bad ?entry"))
    #expect(rig.agent.ops == ["remove", "status"])
}

@Test(arguments: ["remove", "rename"]) @MainActor
func anOlderAgentIsNamedWithRestart(op: String) async {
    let rig = Rig()
    // As the app, which has its rows from a status.
    await rig.monitor.poll()
    rig.agent.script(op, FakeTransport.refusal(.unknownOp, "unknown op"))
    if op == "remove" { await rig.remove() } else { await rig.rename() }
    #expect(
        rig.edit.notice
            == EntryEdit.Notice(
                text: "The running agent is from an older Opload. Restart it, then try again.", offersRestart: true))
    #expect(rig.edit.sheet == nil)
    #expect(rig.agent.ops == ["status", op, "status"])
    await rig.edit.restartAgent()
    #expect(rig.agent.count("stop") == 1)
    #expect(rig.edit.notice == nil)
}

// What a notice about the connection said is over once an agent runs again.
@Test(arguments: [
    (AgentError.notRunning, "The agent is not running."),
    (.unreachable("connect: no"), "The agent cannot be reached (connect: no)."),
    (.insecureRuntimeDir, "The agent's runtime directory is not private."),
]) @MainActor
func aConnectionNoticeGoesWhenAnAgentRunsAgain(error: AgentError, text: String) async {
    let rig = Rig()
    rig.agent.script("remove", .failure(error))
    rig.agent.script("status", .failure(error))
    await rig.remove()
    await rig.monitor.poll()
    #expect(rig.edit.notice?.text == text)

    rig.agent.running(status([FakeTransport.entry("OLD")]))
    await rig.monitor.poll()

    #expect(rig.edit.notice == nil)
}

// An older agent runs, so it takes another one: a restart from the popover.
@Test(arguments: [
    FakeTransport.refusal(.unknownOp, "unknown op"), .failure(AgentError.incompatible),
]) @MainActor
func aNoticeAboutAnOlderAgentStaysUntilAnotherOneRuns(answer: FakeTransport.Answer) async {
    let rig = Rig()
    await rig.monitor.poll()
    rig.agent.script("remove", answer)
    await rig.remove()
    await rig.monitor.poll()
    #expect(rig.edit.notice?.offersRestart == true)

    rig.agent.running(FakeTransport.status(pid: 43))
    await rig.monitor.poll()

    #expect(rig.edit.notice == nil)
}

// The other order: the agent came up before the failure was handled, seen by a
// poll while the request was out or by the one after it.
@Test(
    arguments: [
        AgentError.notRunning, .unreachable("connect: no"), .insecureRuntimeDir, .incompatible,
        .agent(code: .unknownOp, message: "unknown op"),
    ], [true, false])
@MainActor
func anAgentThatCameUpSinceTheRequestIsNotSaidToBeGone(error: AgentError, whileItIsOut: Bool) async {
    for op in ["remove", "rename"] {
        let rig = Rig()
        await rig.monitor.poll()
        rig.agent.script(op, .failure(error))
        rig.agent.hold(op)
        let request = Task { if op == "remove" { await rig.remove() } else { await rig.rename() } }
        await rig.agent.arrived(op)
        rig.agent.running(FakeTransport.status(pid: 43))
        if whileItIsOut { await rig.monitor.poll() }
        rig.agent.release(op)
        await request.value

        #expect(rig.edit.notice == EntryEdit.Notice(text: "That did not work. Try again."), "\(op)")
        // The next action clears it.
        rig.edit.askToRemove(rig.row())
        #expect(rig.edit.notice == nil)
    }
}

@Test @MainActor func aNoticeAboutTheRequestItselfStays() async {
    let rig = Rig()
    rig.agent.script("remove", FakeTransport.refusal(.internal, "why"))
    await rig.remove()

    rig.agent.gone()
    await rig.monitor.poll()
    rig.agent.running(FakeTransport.status(pid: 43))
    await rig.monitor.poll()

    #expect(rig.edit.notice == EntryEdit.Notice(text: "why"))
}

@Test @MainActor func leavingTheScreenClosesItsDialogsAndKeepsTheNotice() async {
    let rig = Rig()
    rig.agent.script("remove", FakeTransport.refusal(.internal, "why"))
    await rig.remove()
    rig.edit.closeDialogs()
    #expect(rig.edit.notice == EntryEdit.Notice(text: "why"))

    rig.edit.open(rig.row())
    rig.edit.askToRemove(rig.row())
    rig.edit.closeDialogs()

    #expect(rig.edit.sheet == nil)
    #expect(rig.edit.removal == nil)
    #expect(!rig.edit.isAsking)
}

@Test @MainActor func twoLongNamesGiveDifferentConfirmations() throws {
    let rig = Rig()
    func message(_ end: String) throws -> String {
        let name = String(repeating: "N", count: 127) + end
        rig.edit.askToRemove(rig.row(name))
        let removal = try #require(rig.edit.removal)
        #expect(removal.title == "Remove \(name) from Opload?")
        return removal.message
    }
    #expect(try message("B") != message("C"))
}

@Test @MainActor func aRenameSendsTheCapturedNameAndTheTypedOneThenPolls() async {
    let old = "O\u{202E}LD"
    let rig = Rig()
    rig.edit.open(rig.row(old))
    #expect(rig.edit.newName == old)
    #expect(rig.agent.requests.isEmpty)
    // The entry is gone from the status by now.
    rig.agent.running(status([]))
    await rig.monitor.poll()
    rig.edit.newName = " NEW\n"
    #expect(rig.edit.canRename)
    await rig.edit.rename()
    #expect(rig.agent.requests == [.status, .rename(name: old, newName: "NEW"), .status])
    #expect(rig.agent.timeouts[1] == .seconds(15))
    #expect(rig.edit.sheet == nil)
    #expect(rig.edit.notice == nil)
}

@Test(arguments: ["OLD", " OLD ", "", "9A", "A B", String(repeating: "N", count: 129)]) @MainActor
func anInvalidOrUnchangedNameCannotBeSent(name: String) async {
    let rig = Rig()
    await rig.rename(to: name)
    #expect(!rig.edit.canRename)
    #expect(rig.agent.requests.isEmpty)
    #expect(rig.edit.sheet != nil)
}

@Test(arguments: [AgentErrorCode.nameTaken, .badRequest]) @MainActor
func aRefusedNameStaysBesideTheField(code: AgentErrorCode) async {
    let rig = Rig()
    rig.agent.script("rename", FakeTransport.refusal(code, "choose another name"))
    await rig.rename()
    #expect(rig.edit.sheet != nil)
    #expect(rig.edit.nameError == "choose another name")
    #expect(rig.edit.notice == nil)
    #expect(rig.agent.ops == ["rename", "status"])
    // It was about the name that was sent.
    rig.edit.newName = "NEWER"
    #expect(rig.edit.nameError == nil)
}

@Test @MainActor func aRenameThatChangedNothingSaysSo() async {
    let rig = Rig()
    rig.agent.script("rename", reply(renamed: false))
    await rig.rename()
    #expect(rig.edit.sheet == nil)
    #expect(
        rig.edit.notice?.text == "OLD was no longer in the profile, and NEW already exists. Nothing was changed.")
    #expect(rig.agent.ops == ["rename", "status"])
}

@Test(arguments: [AgentErrorCode.badProfile, .internal, .unknownName]) @MainActor
func anyOtherRefusalClosesTheSheet(code: AgentErrorCode) async {
    let rig = Rig()
    rig.agent.script("rename", FakeTransport.refusal(code, "why"))
    await rig.rename()
    #expect(rig.edit.sheet == nil)
    #expect(rig.edit.nameError == nil)
    #expect(rig.edit.notice == EntryEdit.Notice(text: "why"))
}

@Test(arguments: ["remove", "rename"]) @MainActor
func aTimeoutStillShowsTheListAsTheAgentReportsIt(op: String) async {
    let rig = Rig()
    await rig.monitor.poll()
    rig.agent.script(op, .failure(AgentError.timeout))
    rig.agent.running(status([FakeTransport.entry("NEW")]))
    if op == "remove" { await rig.remove() } else { await rig.rename() }
    #expect(rig.agent.ops == ["status", op, "status"])
    #expect(model(rig.monitor.status).rows.map(\.name) == ["NEW"])
    #expect(rig.edit.notice?.text == "The agent did not answer in time.")
    #expect(rig.edit.sheet == nil)
}

@Test @MainActor func theSheetStaysUntilTheStatusWasRead() async {
    let rig = Rig()
    rig.agent.hold("status")
    let renaming = Task { await rig.rename() }
    await rig.agent.arrived("status")
    #expect(rig.edit.sheet != nil)
    #expect(rig.edit.isRunning)
    #expect(!rig.edit.canRename)
    rig.agent.release("status")
    await renaming.value
    #expect(rig.edit.sheet == nil)
}

@Test @MainActor func aSecondRequestWhileOneRunsDoesNothing() async {
    let rig = Rig()
    rig.agent.hold("rename")
    let renaming = Task { await rig.rename() }
    await rig.agent.arrived("rename")
    await rig.edit.rename()
    await rig.remove("OTHER")
    #expect(rig.edit.removal == nil)
    rig.agent.release("rename")
    await renaming.value
    #expect(rig.agent.ops == ["rename", "status"])
}

/// The answer is about the closed sheet, not about the one open now.
@Test @MainActor func aRefusalForAClosedSheetIsShownAboveTheList() async {
    let rig = Rig()
    rig.agent.script("rename", FakeTransport.refusal(.nameTaken, "taken"))
    rig.agent.hold("rename")
    let renaming = Task { await rig.rename() }
    await rig.agent.arrived("rename")
    rig.edit.sheet = nil
    rig.edit.open(rig.row("OTHER"))
    rig.agent.release("rename")
    await renaming.value
    #expect(rig.edit.sheet?.name == "OTHER")
    #expect(rig.edit.nameError == nil)
    #expect(rig.edit.notice?.text == "taken")
}

@Test @MainActor func theSheetShowsTheEntryAndItsWholeError() throws {
    let rig = Rig()
    let error = "first\n" + String(repeating: "e", count: 300) + "\u{202E}end"
    let rows = model(
        status([
            EntryStatus(name: "A", fresh: false, vault: "Work", title: "Item A", lastError: error),
            EntryStatus(name: "B", fresh: true, vault: "Work", cachedAt: "2026-12-30T09:00:00Z"),
        ])
    ).rows
    rig.edit.open(rows[0])
    let failed = try #require(rig.edit.sheet)
    #expect([failed.name, failed.title, failed.vault, failed.state] == ["A", "Item A", "Work", "Failed"])
    #expect(failed.error == "first " + String(repeating: "e", count: 300) + "?end")
    rig.edit.open(rows[1])
    #expect(rig.edit.sheet?.state == "In memory")
    #expect(rig.edit.sheet?.error == nil)
    #expect(rig.edit.sheet?.id != failed.id)
}

@Test @MainActor func theNoteOfTheSheetSaysWhatTheShellsDo() {
    #expect(
        EntryEdit.shellsNote
            == "Scripts that use the old name stop working until you change them. Shells that are open now keep a "
            + "value they already exported; to load it under the new name, open a new shell or run "
            + "eval \"$(opload env)\" again.")
}

/// The system may close the dialog before the button's action runs, or without
/// any button.
@Test @MainActor func theSystemClosingTheDialogNeitherLosesNorBlocksTheQuestion() async {
    let rig = Rig()
    #expect(!rig.edit.isAsking)
    rig.edit.askToRemove(rig.row())
    #expect(rig.edit.isAsking)
    rig.edit.isAsking = false
    await rig.edit.confirmRemoval()
    #expect(rig.agent.requests.filter { $0 != .status } == [.remove(name: "OLD")])
    rig.edit.askToRemove(rig.row("OTHER"))
    rig.edit.isAsking = false
    rig.edit.askToRemove(rig.row("OTHER"))
    #expect(rig.edit.isAsking)
    rig.edit.cancelRemoval()
    #expect(!rig.edit.isAsking)
}

@Test func anUnreadableProfileOffersToShowItAndNothingElse() {
    var status = FakeTransport.status(profileError: "line 3: bad", profileErrorCode: .badProfile)
    let empty = SecretsModel(
        status: status, snapshot: AuditSnapshot(records: [], undecodableLines: 0, timeZone: .gmt), now: Date()
    ).empty
    #expect(empty?.offersShowProfile == true)
    #expect(empty?.offersLoad == false)

    status.profileErrorCode = .emptyProfile
    let none = SecretsModel(
        status: status, snapshot: AuditSnapshot(records: [], undecodableLines: 0, timeZone: .gmt), now: Date()
    ).empty
    #expect(none?.offersShowProfile == false)
}

// MARK: - A profile file that somebody else changed

private func changed(_ change: ProfileChange?) -> AgentStatus {
    var status = status([FakeTransport.entry("OLD")])
    status.profileChange = change
    return status
}

@Test func aChangedProfileSaysWhatDiffers() {
    #expect(model(changed(nil)).change == nil)
    let all = model(
        changed(ProfileChange(added: ["X", "a\u{202E}b"], removed: ["GONE"], changed: ["TOKEN"], usable: true))
    ).change
    #expect(
        all?.lines == ["New in the file: X, a?b", "Now for another secret: TOKEN", "Not in the file any more: GONE"])
    #expect(all?.canUse == true)
    let many = model(changed(ProfileChange(added: (1...7).map { "N\($0)" }, usable: true))).change
    #expect(many?.lines == ["New in the file: N1, N2, N3, N4, N5 and 2 more"])
    // The rows stay the agent's.
    #expect(model(changed(ProfileChange(removed: ["OLD"], usable: false))).rows.map(\.name) == ["OLD"])
}

@Test func aFileThatCannotBeReadIsNotOffered() {
    let change = model(changed(ProfileChange(removed: ["OLD"], usable: false))).change
    #expect(change?.lines == ["The file is missing, empty or cannot be read."])
    #expect(change?.canUse == false)
}

@Test(arguments: [true, false]) @MainActor
func theTwoWaysOnSendOneRequestAndPoll(putsBack: Bool) async {
    let rig = Rig()
    let op = putsBack ? "restore_profile" : "use_profile"
    rig.agent.script(op, reply())
    rig.agent.hold(op)
    let first = Task { putsBack ? await rig.edit.putProfileBack() : await rig.edit.useChangedProfile() }
    await rig.agent.arrived(op)
    #expect(rig.edit.isRunning)
    // Neither the same nor the other one goes out beside it.
    await rig.edit.putProfileBack()
    await rig.edit.useChangedProfile()
    rig.agent.release(op)
    await first.value
    #expect(rig.agent.ops == [op, "status"])
    #expect(rig.agent.timeouts.first == .seconds(putsBack ? 15 : 300))
    #expect(rig.edit.notice == nil)
    #expect(!rig.edit.isRunning)
}

@Test @MainActor func aChangedProfileThatIsNotConfirmedSaysSo() async {
    let rig = Rig()
    rig.agent.script("use_profile", FakeTransport.refusal(.notConfirmed, "you did not confirm it"))
    await rig.edit.useChangedProfile()
    #expect(
        rig.edit.notice
            == EntryEdit.Notice(
                text: "Nothing was changed, because it was not confirmed with Touch ID or your password.",
                detail: "you did not confirm it"))
}

@Test @MainActor func anotherProfileOffersARestart() async {
    let rig = Rig()
    rig.agent.script("remove", FakeTransport.refusal(.otherProfile, "another profile"))
    await rig.remove()
    #expect(rig.edit.notice?.offersRestart == true)
    await rig.edit.restartAgent()
    #expect(rig.edit.notice == nil)
}
