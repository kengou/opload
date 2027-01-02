// Off-screen pictures of the Secrets screen and of the add sheet's content, and
// their widths. The sheet's model runs against a fake that answers from fixed
// data. No agent, no window, no sheet.
import AppKit
import Foundation
import SwiftUI
import Synchronization
import Testing

@testable import OploadApp
@testable import OploadKit

private let now = RFC3339.date(from: "2026-12-30T18:36:00Z")!

private func entry(
    _ name: String, _ title: String?, vault: String = "Work", fresh: Bool = true, held: Bool = true,
    error: String? = nil
) -> EntryStatus {
    EntryStatus(
        name: name, fresh: fresh, vault: vault, cachedAt: held ? "2026-12-30T09:02:00Z" : nil, title: title,
        lastError: error)
}

private func status(_ entries: [EntryStatus], profileErrorCode: AgentErrorCode? = nil) -> AgentStatus {
    AgentStatus(
        pid: 1, startedAt: "2026-12-30T09:00:00Z", profile: "/nonexistent/profile.env", ttlSeconds: 86_400,
        entries: entries, auditDir: "",
        opAccount: "", clearOn: "lock", lockWatch: "active",
        profileError: profileErrorCode.map { _ in "no profile" }, profileErrorCode: profileErrorCode)
}

private let entries = [
    entry("GITLAB_TOKEN", "GitLab deploy token"), entry("JIRA_PAT", "Jira PAT"),
    entry("GH_TOKEN", "GitHub", vault: "Private"), entry("AWS_SECRET_ACCESS_KEY", "AWS Admin"),
    entry("NPM_TOKEN", "npm", fresh: false),
    entry("SENTRY_AUTH_TOKEN", nil, fresh: false, held: false),
    entry(
        "DB_PASSWORD", "Production DB", fresh: false, held: false,
        error: "\"Production DB\" isn't an item in the \"Work\" vault. Specify the item with its UUID, name, or domain."),
]

private let reads: [AuditRecord] = ["GITLAB_TOKEN", "GITLAB_TOKEN", "JIRA_PAT"].map {
    AuditRecord(
        entry: AuditEntry(v: 2, ts: "", pid: 1, ppid: 1, pname: "sh", user: "u", mode: "get", item: $0),
        date: now.addingTimeInterval(-60))
}

@MainActor
private func secrets(_ status: AgentStatus?) -> SecretsContent {
    SecretsContent(
        model: SecretsModel(
            status: status,
            snapshot: AuditSnapshot(records: reads, undecodableLines: 0, timeZone: TimeZone(identifier: "UTC")!),
            now: now))
}

private let screens: [(String, AgentStatus?)] = [
    ("secrets", status(entries)), ("secrets-no-profile", status([], profileErrorCode: .noProfile)),
    ("secrets-no-agent", nil),
]

/// The widths of the narrowest detail area, a middle one and the mockup's.
@MainActor
@Test(arguments: [440, 540, 700, 1050])
func secretsScreenIsNotCut(width: Int) throws {
    for (name, state) in screens {
        let content = secrets(state)
        let renderer = ImageRenderer(content: content)
        renderer.proposedSize = ProposedViewSize(width: CGFloat(width), height: nil)
        renderer.scale = 1
        let image = try #require(renderer.cgImage)
        #expect(image.width <= width, "\(name)")
        try snapshot(content.frame(width: CGFloat(width)), named: "\(name)-\(width)", scrolls: true)
    }
}

/// Answers from fixed data; `waits` never answers.
private struct SheetAgent: AgentTransport {
    var waits = ""
    var refuses: [String: AgentErrorCode] = [:]
    var there = false
    var timesOut = ""
    var title = "Stripe"
    var twins = false
    var account = "work"
    var vault = "Work"
    var label = "secret key"

    func send(_ request: AgentRequest, timeout: Duration) async throws -> AgentReply {
        var reply = AgentReply(ok: true, proto: 2, warmed: 0, failed: 0)
        let op: String
        switch request {
        case .status:
            var running = status([])
            running.opAccount = account
            reply.status = running
            op = "status"
        case .vaults:
            reply.vaults = [
                VaultInfo(id: "v1", name: vault), VaultInfo(id: "v2", name: "Private"),
                VaultInfo(id: "v3", name: "Shared"),
            ]
            op = "vaults"
        case .items:
            reply.items = [
                ItemInfo(id: "i1", title: title, category: "API_CREDENTIAL", inProfile: false),
                ItemInfo(id: "i2", title: "GitLab deploy token", category: "API_CREDENTIAL", inProfile: true),
                ItemInfo(id: "i3", title: "AWS Admin", category: "LOGIN", inProfile: true),
                ItemInfo(id: "i4", title: "Production DB", category: "DATABASE", inProfile: false),
            ]
            if twins {
                reply.items?.append(
                    ItemInfo(id: "abcdWXYZ", title: title, category: "API_CREDENTIAL", inProfile: false))
            }
            op = "items"
        case .fields:
            reply.fields = [
                FieldInfo(
                    id: "f1", label: label, section: "", type: "CONCEALED", suggested: true, cacheable: true),
                FieldInfo(
                    id: "f2", label: "publishable key", section: "keys", type: "STRING", suggested: false,
                    cacheable: true),
                FieldInfo(
                    id: "f3", label: "one-time password", section: "", type: "OTP", suggested: false,
                    cacheable: false),
            ]
            reply.suggestedName = "STRIPE_SECRET_KEY"
            op = "fields"
        case .add:
            reply.added = !there
            reply.name = "STRIPE_KEY"
            op = "add"
        default:
            op = ""
        }
        if op == waits {
            try await Task.sleep(for: .seconds(3600))
        }
        if op == timesOut {
            throw AgentError.timeout
        }
        if let code = refuses[op] {
            let message = code == .nameTaken ? "STRIPE_SECRET_KEY is taken: choose another name" : "op failed: exit 1"
            throw AgentError.agent(code: code, message: message)
        }
        return reply
    }
}

private struct NoAgent: AgentTransport {
    func send(_ request: AgentRequest, timeout: Duration) async throws -> AgentReply {
        throw AgentError.notRunning
    }
}

private struct Refusing: AgentStarter {
    func startAgent() async throws -> StartResult {
        StartResult(
            ok: false, errorCode: .startFailed, error: "the agent ended before it answered")
    }
}

@MainActor
private func sheet(_ transport: any AgentTransport) -> AddSecretModel {
    let paths = PathsInfo(
        runtimeDir: "/nonexistent", socket: "/nonexistent/s", agentLog: "/nonexistent/log",
        profile: "/nonexistent/profile.env", settings: "/nonexistent/env", auditDir: "/nonexistent/audit")
    return AddSecretModel(
        monitor: AgentMonitor(transport: transport, starter: Refusing(), paths: Paths { paths }))
}

private let sheetStates = [
    "loading-vaults", "items", "fields", "waiting", "name-taken", "already-there", "failed", "start-failed",
    "unanswered", "account", "wrong-account",
]

@MainActor
@Test(picturesOnly, arguments: sheetStates)
func sheetRenders(state: String) async throws {
    let model: AddSecretModel
    var waiting: Task<Void, Never>?
    switch state {
    case "loading-vaults": model = sheet(SheetAgent(waits: "vaults"))
    case "waiting": model = sheet(SheetAgent(waits: "add"))
    case "name-taken": model = sheet(SheetAgent(refuses: ["add": .nameTaken]))
    case "already-there": model = sheet(SheetAgent(there: true))
    case "failed": model = sheet(SheetAgent(refuses: ["fields": .opFailed]))
    case "unanswered": model = sheet(SheetAgent(timesOut: "add"))
    case "account": model = sheet(SheetAgent(account: ""))
    case "wrong-account": model = sheet(SheetAgent(refuses: ["vaults": .opFailed]))
    case "start-failed": model = sheet(NoAgent())
    default: model = sheet(SheetAgent())
    }
    if state == "loading-vaults" {
        waiting = Task { await model.open() }
    } else {
        await model.open()
    }
    if ["fields", "waiting", "name-taken", "already-there", "failed", "unanswered"].contains(state) {
        await model.selectItem("i1")
    }
    if state == "waiting" {
        waiting = Task { await model.add() }
    } else if ["name-taken", "already-there", "unanswered"].contains(state) {
        await model.add()
    }
    while waiting != nil, model.pending == nil {
        await Task.yield()
    }
    for width in [620, 720] {
        try snapshot(
            AddSecretContent(model: model).frame(width: CGFloat(width), height: 600),
            named: "sheet-\(state)-\(width)", scrolls: true)
    }
    waiting?.cancel()
    await waiting?.value
}

/// The text the sheet draws, read back from its picture: off screen there is no
/// accessibility tree and no button to ask. The tooltip is not drawn.
@MainActor
private func drawnText(_ model: AddSecretModel, named name: String) throws -> [String] {
    let images = try snapshot(
        AddSecretContent(model: model).frame(width: 620, height: 600), named: name, scrolls: true)
    let image = try #require(images[.light]?.cgImage)
    return try recognizedText(image)
}

@MainActor
@Test func theSheetSaysThatASentAddMayStillHappen() async throws {
    let model = sheet(SheetAgent(waits: "add"))
    await model.open()
    await model.selectItem("i1")
    let before = try drawnText(model, named: "sheet-cancel-before-620")
    #expect(before.contains("Cancel"))
    #expect(!before.contains { $0.contains("may still be added") })

    let adding = Task { await model.add() }
    while model.pending == nil {
        await Task.yield()
    }
    let after = try drawnText(model, named: "sheet-cancel-after-620")
    #expect(after.contains("Close"))
    #expect(!after.contains("Cancel"))
    #expect(after.contains { $0.contains("may still be added") })
    adding.cancel()
    await adding.value
}

/// Two items of one title and category: their rows and what VoiceOver says of
/// them differ.
@MainActor
@Test func itemsThatLookAlikeHaveDifferentRows() async throws {
    let model = sheet(SheetAgent(twins: true))
    await model.open()
    let items = try #require(model.items)
    let twins = items.filter { $0.title == "Stripe" }.map { PickerRow($0) }
    #expect(twins.map(\.whole) == ["Stripe, API credential · id i1", "Stripe, API credential · id wxyz"])
    let other = try #require(items.first { $0.title == "Production DB" })
    #expect(PickerRow(other).whole == "Production DB, Database")
    try snapshot(
        VStack(spacing: 4) { ForEach(items) { PickerRow($0) } }.font(.system(size: 13)).padding(8).frame(width: 250),
        named: "sheet-twin-rows")
}

/// Two vaults of one name: their rows and what VoiceOver says of them differ.
@MainActor
@Test func vaultsOfOneNameHaveDifferentRows() async throws {
    let model = sheet(SheetAgent(vault: "Private"))
    await model.open()
    let vaults = try #require(model.vaults)
    #expect(vaults.map { VaultRow(vault: $0).spoken } == ["Vault Private, id v1", "Vault Private, id v2", "Vault Shared"])
    func height(_ vault: AddSecretModel.Vault) throws -> Int {
        let renderer = ImageRenderer(content: VaultRow(vault: vault).frame(width: 150))
        return try #require(renderer.cgImage).height
    }
    // The id stands on a line of its own, where the name cannot cut it off.
    #expect(try height(vaults[0]) > height(vaults[2]))
    try snapshot(
        VStack(alignment: .leading, spacing: 4) { ForEach(vaults) { VaultRow(vault: $0) } }
            .font(.system(size: 13)).padding(8).frame(width: 150),
        named: "sheet-twin-vaults")
}

/// The words of the sheet while 1Password is asked, and the summary's end.
@MainActor
@Test(arguments: ["vaults", "add"])
func theSheetPromisesNoFingerprint(waits: String) async throws {
    let model = sheet(SheetAgent(waits: waits))
    let work = Task {
        await model.open()
        await model.selectItem("i1")
        await model.add()
    }
    while waits == "vaults" ? model.pending != .vaults : !model.isAdding {
        await Task.yield()
    }
    let drawn = try drawnText(model, named: "sheet-approval-\(waits)-620").joined(separator: " ")
    #expect(drawn.contains("Approve if 1Password asks"), "\(drawn)")
    for promise in ["Approve in", "fingerprint", "Touch ID"] {
        #expect(!drawn.contains(promise), "\(drawn)")
    }
    if waits == "add" {
        #expect(drawn.contains("missing secrets"), "\(drawn)")
    }
    work.cancel()
    await work.value
}

/// The longest summary the model lets through: field, title and vault of 64 wide
/// letters each, and an id. It is drawn to its last word, and the name field and
/// the buttons stay, at the sheet's usual and at its smallest height.
@MainActor
@Test(arguments: [440, 600])
func theLongestSummaryIsNotCut(height: Int) async throws {
    let long = String(repeating: "WWWWWWW ", count: 8)
    let model = sheet(SheetAgent(title: long, twins: true, vault: long, label: long))
    await model.open()
    await model.selectItem("abcdWXYZ")
    #expect(model.summary.contains("(id wxyz)"))
    let images = try snapshot(
        AddSecretContent(model: model).frame(width: 620, height: CGFloat(height)),
        named: "sheet-longest-summary-620x\(height)", scrolls: true)
    let image = try #require(images[.light]?.cgImage)
    #expect(image.height == height * image.width / 620)
    // The buttons stand beside the summary: their words are not part of it.
    let drawn = try recognizedText(image)
    let text = drawn.filter { !["Cancel", "Add to Opload"].contains($0) }.joined(separator: " ")
    #expect(text.contains("Adding also loads any missing secrets of this profile."), "\(drawn)")
    #expect(text.contains("programs that should use it."), "\(drawn)")
    for expected in [
        "Add a secret from 1Password", "NAME IN YOUR SHELL", "STRIPE_SECRET_KEY", "at most 128 characters",
        "changes nothing here", "Cancel", "Add to Opload",
    ] {
        #expect(text.contains(expected) || drawn.contains(expected), "\(expected) in \(drawn)")
    }
}

/// Beside "already there" stands no sentence on what Add would do.
@MainActor
@Test func aRefusedAddShowsNoSummary() async throws {
    let model = sheet(SheetAgent(there: true))
    await model.open()
    await model.selectItem("i1")
    await model.add()
    let drawn = try drawnText(model, named: "sheet-refused-620").joined(separator: " ")
    #expect(drawn.contains("Already there as STRIPE_KEY"), "\(drawn)")
    #expect(!drawn.contains("Adds "), "\(drawn)")
    #expect(!drawn.contains("missing secrets"), "\(drawn)")
}

/// The lists themselves are drawn empty off screen; their rows are not.
@MainActor
@Test(picturesOnly) func pickerRowsRender() async throws {
    let model = sheet(SheetAgent())
    await model.open()
    await model.selectItem("i1")
    let items = try #require(model.items)
    let fields = try #require(model.fields)
    try snapshot(
        HStack(alignment: .top, spacing: 24) {
            VStack(spacing: 4) { ForEach(items) { PickerRow($0) } }.frame(width: 250)
            VStack(spacing: 4) { ForEach(fields) { PickerRow($0) } }.frame(width: 250)
        }
        .font(.system(size: 13))
        .padding(12),
        named: "sheet-rows")
}

/// Drawn by `ImageRenderer`, which leaves a scroll view blank: a changed state
/// shows only where the state is on screen without scrolling.
@MainActor
@Test(arguments: [440, 540, 700, 1050])
func theStateShowsWithoutScrolling(width: Int) throws {
    func picture(fresh: Bool) throws -> Data {
        let renderer = ImageRenderer(
            content: secrets(status([entry("GITLAB_TOKEN", "GitLab", fresh: fresh)])).frame(width: CGFloat(width)))
        let image = try #require(renderer.cgImage)
        return try #require(NSBitmapImageRep(cgImage: image).representation(using: .png, properties: [:]))
    }
    #expect(try picture(fresh: true) != picture(fresh: false))
}

/// A title of any length takes one line of a row.
@MainActor
@Test func aLongTitleTakesOneLine() throws {
    func height(_ text: String) throws -> Int {
        let renderer = ImageRenderer(content: PickerRow(title: text, detail: text, tag: "added").frame(width: 200))
        return try #require(renderer.cgImage).height
    }
    #expect(try height(String(repeating: "long title ", count: 500)) == height("short"))
}

/// Off screen nothing is presented; that the screen takes the request shows in
/// the flag.
@MainActor
@Test func theScreenTakesTheRequestForTheSheet() throws {
    let router = ConsoleRouter()
    router.addFromOnePassword()
    let paths = Paths { throw AgentError.notRunning }
    let monitor = AgentMonitor(transport: NoAgent(), starter: Refusing(), paths: paths)
    try snapshot(
        SecretsView(edit: EntryEdit(monitor: monitor)).environment(monitor).environment(router)
            .frame(width: 700, height: 300),
        named: "secrets-view", scrolls: true)
    #expect(!router.wantsAddSheet)
}

@MainActor
@Test(picturesOnly) func aLongTitleKeepsTheSheetTogether() async throws {
    let model = sheet(SheetAgent(title: String(repeating: "very long title ", count: 320)))
    await model.open()
    await model.selectItem("i1")
    try snapshot(
        AddSecretContent(model: model).frame(width: 620, height: 600), named: "sheet-long-title-620",
        scrolls: true)
    let items = try #require(model.items)
    try snapshot(
        VStack(spacing: 4) { ForEach(items) { PickerRow($0) } }.font(.system(size: 13)).padding(8).frame(width: 220),
        named: "sheet-long-title-rows")
}

@MainActor
private func picture(_ entry: EntryStatus, width: Int) throws -> (data: Data, height: Int) {
    let renderer = ImageRenderer(content: secrets(status([entry])).frame(width: CGFloat(width)))
    let image = try #require(renderer.cgImage)
    #expect(image.width <= width)
    return (try #require(NSBitmapImageRep(cgImage: image).representation(using: .png, properties: [:])), image.height)
}

/// 128 characters, the last one `end`.
private func longName(_ end: String) -> String {
    String(String(repeating: "LONG_NAME_", count: 13).prefix(127)) + end
}

/// The last character of the longest name is drawn: two names that differ only
/// there make different pictures.
@MainActor
@Test(arguments: [440, 700, 1050], [nil, "\"Production DB\" isn't an item in the \"Work\" vault."])
func theLongestNameIsNotCut(width: Int, error: String?) throws {
    func row(_ end: String) -> EntryStatus {
        entry(longName(end), "Production DB", fresh: error == nil, error: error)
    }
    #expect(try picture(row("B"), width: width).data != picture(row("C"), width: width).data)
    let failed = error == nil ? "" : "-failed"
    try snapshot(
        secrets(status([row("B")])).frame(width: CGFloat(width)), named: "secrets-long-name\(failed)-\(width)",
        scrolls: true)
}

@MainActor
@Test(arguments: [700, 1050])
func anOrdinaryVaultNameTakesOneLine(width: Int) throws {
    func row(_ vault: String) -> EntryStatus { entry("A", "B", vault: vault) }
    #expect(try picture(row("Engineering"), width: width).height == picture(row("Work"), width: width).height)
    // A very long one is cut at the end of its one line.
    let long = String(repeating: "Engineering ", count: 20)
    #expect(try picture(row(long), width: width).height == picture(row("Work"), width: width).height)
    try snapshot(
        secrets(status([row("Engineering"), entry("C", "D", vault: long)])).frame(width: CGFloat(width)),
        named: "secrets-vault-\(width)", scrolls: true)
}

/// What the screen hands its content: the monitor's state for the empty screen,
/// a click that opens the entry's sheet and sends nothing, and the menu's ways
/// to the audit log, by the name as written, and to the removal.
@MainActor
@Test func aClickOpensTheSheetAndOnlyTheMenuOpensTheAuditLog() async throws {
    let monitor = AgentMonitor(
        transport: OldAgent(), starter: Refusing(), paths: Paths { throw AgentError.notRunning })
    await monitor.poll()
    let router = ConsoleRouter()
    router.screen = .secrets
    let agent = Recording()
    let edit = EntryEdit(
        monitor: AgentMonitor(transport: agent, starter: Refusing(), paths: Paths { throw AgentError.notRunning }))
    let content = SecretsView.content(monitor: monitor, router: router, edit: edit, now: now)
    #expect(content.model.empty?.title == "The list is not known while the agent cannot be reached.")

    let name = "TO\u{202E}KEN"
    let row = try #require(
        SecretsModel(
            status: status([entry(name, nil)]),
            snapshot: AuditSnapshot(records: [], undecodableLines: 0, timeZone: .gmt), now: now
        ).rows.first)
    content.open(row)
    #expect(edit.sheet?.name == "TO?KEN")
    #expect(router.screen == .secrets)
    content.remove(row)
    #expect(edit.removal?.title == "Remove TO?KEN from Opload?")
    #expect(agent.sent.isEmpty)
    content.showAudit(row)
    #expect(router.screen == .audit)
    #expect(router.auditFilter?.unicodeScalars.elementsEqual(name.unicodeScalars) == true)
}

private struct TakenName: AgentTransport {
    func send(_ request: AgentRequest, timeout: Duration) async throws -> AgentReply {
        throw AgentError.agent(
            code: .nameTaken, message: "the profile has another entry with the new name; choose another name")
    }
}

private struct OldAgent: AgentTransport {
    func send(_ request: AgentRequest, timeout: Duration) async throws -> AgentReply {
        throw AgentError.incompatible
    }
}

private final class Recording: AgentTransport {
    private let requests = Mutex<[AgentRequest]>([])
    var sent: [AgentRequest] { requests.withLock { $0 } }

    func send(_ request: AgentRequest, timeout: Duration) async throws -> AgentReply {
        requests.withLock { $0.append(request) }
        return AgentReply(ok: true, proto: 2, warmed: 0, failed: 0)
    }
}

/// An open entry's sheet whose error is `sentences` sentences long and ends in
/// `LASTWORD`.
@MainActor
private func entrySheet(sentences: Int) throws -> (EntryEdit, EntryEdit.Entry) {
    let error =
        String(repeating: "\"Production DB\" isn't an item in the \"Work\" vault of this account. ", count: sentences)
        + "LASTWORD"
    let edit = EntryEdit(
        monitor: AgentMonitor(transport: NoAgent(), starter: Refusing(), paths: Paths { throw AgentError.notRunning }))
    let row = try #require(
        SecretsModel(
            status: status([entry("DB_PASSWORD", "Production DB", fresh: false, held: false, error: error)]),
            snapshot: AuditSnapshot(records: [], undecodableLines: 0, timeZone: .gmt), now: now
        ).rows.first)
    edit.open(row)
    return (edit, try #require(edit.sheet))
}

/// Read back from the picture: the end of the error is there, so nothing of it
/// is cut. Two and ten sentences: about two and ten lines or more.
@MainActor
@Test(arguments: [440, 700, 1050], [2, 10])
func theEntrySheetFitsAndDrawsTheWholeError(width: Int, sentences: Int) throws {
    let (edit, open) = try entrySheet(sentences: sentences)
    let content = EntrySheetContent(edit: edit, entry: open).frame(width: CGFloat(width))
    let renderer = ImageRenderer(content: content)
    renderer.scale = 1
    #expect(try #require(renderer.cgImage).width <= width)
    let images = try snapshot(content, named: "entry-sheet-\(sentences)-\(width)", scrolls: true)
    let image = try #require(images[.light]?.cgImage)
    let drawn = try recognizedText(image)
    for expected in ["LASTWORD", "Rename", "Cancel", "Production DB", "Scripts that use the old name"] {
        #expect(drawn.contains { $0.contains(expected) }, "\(expected) in \(drawn)")
    }
}

/// What a refusal looks like, in the sheet and above the list.
@MainActor
@Test(picturesOnly) func refusalsRender() async throws {
    let monitor = AgentMonitor(
        transport: TakenName(), starter: Refusing(),
        paths: Paths { throw AgentError.notRunning })
    let edit = EntryEdit(monitor: monitor)
    let row = try #require(secrets(status([entry("JIRA_PAT", "Jira PAT")])).model.rows.first)
    edit.open(row)
    edit.newName = "GH_TOKEN"
    await edit.rename()
    try snapshot(
        EntrySheetContent(edit: edit, entry: try #require(edit.sheet)).frame(width: 520),
        named: "entry-sheet-refused", scrolls: true)
    var content = secrets(status(entries))
    content.notice = EntryEdit.Notice(
        text: "The running agent is from an older Opload. Restart it, then try again.", offersRestart: true)
    for width in [440, 700] {
        try snapshot(content.frame(width: CGFloat(width)), named: "secrets-notice-\(width)", scrolls: true)
    }
}

/// The model of the screen outlives it: what it says is there when the screen is
/// shown again. Another monitor, as only a test has one, gets its own.
@MainActor
@Test func theScreensNoticeIsStillThereWhenItIsShownAgain() async throws {
    let monitor = AgentMonitor(transport: NoAgent(), starter: Refusing(), paths: Paths { throw AgentError.notRunning })
    let router = ConsoleRouter()
    let models = ConsoleModels(monitor: monitor, router: router)
    let edit = models.edit
    let row = try #require(secrets(status([entry("JIRA_PAT", "Jira PAT")])).model.rows.first)
    edit.askToRemove(row)
    await edit.confirmRemoval()

    let images = try snapshot(
        SecretsView(edit: models.edit).environment(monitor).environment(router).frame(width: 700, height: 400),
        named: "secrets-kept-notice", scrolls: true)
    let drawn = try recognizedText(try #require(images[.light]?.cgImage))
    #expect(drawn.contains { $0.contains("The agent is not running.") }, "\(drawn)")
    #expect(models.edit === edit)

    let other = AgentMonitor(transport: NoAgent(), starter: Refusing(), paths: Paths { throw AgentError.notRunning })
    #expect(ConsoleModels(monitor: other, router: ConsoleRouter()).edit !== edit)
}

/// With no agent the screen offers both ways on, and both are drawn.
@MainActor
@Test(arguments: [440, 1050])
func theScreenWithoutAnAgentOffersToLoadOrAdd(width: Int) throws {
    let images = try snapshot(
        secrets(nil).frame(width: CGFloat(width)), named: "secrets-no-agent-\(width)", scrolls: true)
    let drawn = try recognizedText(try #require(images[.light]?.cgImage))
    for expected in ["The agent is not running", "Load your secrets", "Load secrets", "Add from 1Password"] {
        #expect(drawn.contains { $0.contains(expected) }, "\(expected) in \(drawn)")
    }
}

private final class Running: AgentTransport {
    private let requests = Mutex<[AgentRequest]>([])
    var sent: [AgentRequest] { requests.withLock { $0 } }

    func send(_ request: AgentRequest, timeout: Duration) async throws -> AgentReply {
        requests.withLock { $0.append(request) }
        return AgentReply(ok: true, proto: 2, warmed: 0, failed: 0, status: status([]))
    }
}

/// `Load secrets` on the screen loads as the popover's button does.
@MainActor
@Test func theScreensLoadButtonLoads() async throws {
    let agent = Running()
    let monitor = AgentMonitor(transport: agent, starter: Refusing(), paths: Paths { throw AgentError.notRunning })
    let content = SecretsView.content(
        monitor: monitor, router: ConsoleRouter(), edit: EntryEdit(monitor: monitor), now: now)
    content.load()
    for _ in 0..<3000 where !agent.sent.contains(.warm) {
        try await Task.sleep(for: .milliseconds(10))
    }
    #expect(agent.sent.contains(.warm))
}

/// A failed row's sentence for its code, and a long one is whole.
@MainActor
@Test(picturesOnly, arguments: [440, 700, 1050])
func aFailedRowWithASentenceRenders(width: Int) throws {
    var locked = entry("DB_PASSWORD", "Production DB", fresh: false, held: false, error: "the screen is locked")
    locked.lastErrorCode = .locked
    try snapshot(
        secrets(status([locked, entry("GITLAB_TOKEN", "GitLab")])).frame(width: CGFloat(width)),
        named: "secrets-locked-\(width)", scrolls: true)
}

/// A failed row's sentence is on a line of its own, across the table, and takes
/// one line or two of it: read back from the picture. The widths beside the side
/// menu of a window of 720 pt (440, 510) and of 1100 pt (820, 890).
@MainActor
@Test(arguments: [440, 510, 820, 890])
func aFailedRowsSentenceTakesAtMostTwoLines(width: Int) throws {
    var locked = entry("DB_PASSWORD", "Production DB", fresh: false, held: false, error: "the screen is locked")
    locked.lastErrorCode = .locked
    let images = try snapshot(
        secrets(status([locked, entry("GITLAB_TOKEN", "GitLab")])).frame(width: CGFloat(width)),
        named: "secrets-failed-sentence-\(width)", scrolls: true)
    let drawn = try recognizedText(try #require(images[.light]?.cgImage))
    let lines = drawn.filter { line in
        ["screen is", "secret was", "given out", "Unlock it", "try again"].contains { line.contains($0) }
    }
    #expect((1...2).contains(lines.count), "\(drawn)")
    // From its first word to its last: nothing of it is cut.
    let sentence = lines.joined(separator: " ")
    #expect(sentence.contains("screen is locked") && sentence.contains("try again"), "\(drawn)")
    #expect(drawn.contains { $0.contains("Failed") }, "\(drawn)")
}

/// The command in the sheet's note is set as one; the note says what the model
/// says.
@MainActor
@Test func theCommandInTheSheetsNoteIsMonospaced() {
    let note = EntrySheetContent.note
    #expect(String(note.characters) == EntryEdit.shellsNote)
    let monospaced = note.runs.filter { $0.font != nil }
    #expect(monospaced.map { String(note[$0.range].characters) } == ["eval \"$(opload env)\""])
    #expect(monospaced.first?.font == .system(size: 13, design: .monospaced))
}

/// Until the terminal is connected the screen has the way to it, but not while
/// there is nothing to use there.
@MainActor
@Test(arguments: [440, 540, 700, 1050])
func theScreenOffersToConnectTheTerminal(width: Int) throws {
    var content = secrets(status(entries))
    content.connect = {}
    let renderer = ImageRenderer(content: content)
    renderer.proposedSize = ProposedViewSize(width: CGFloat(width), height: nil)
    renderer.scale = 1
    #expect(try #require(renderer.cgImage).width <= width)
    let images = try snapshot(content.frame(width: CGFloat(width)), named: "secrets-connect-\(width)", scrolls: true)
    let text = try recognizedText(try #require(images[.light]?.cgImage)).joined(separator: " ")
    #expect(text.contains("Connect your terminal"))

    var empty = secrets(status([], profileErrorCode: .noProfile))
    empty.connect = {}
    let none = try snapshot(empty.frame(width: CGFloat(width)), named: "secrets-connect-none-\(width)", scrolls: true)
    #expect(!(try recognizedText(try #require(none[.light]?.cgImage)).joined(separator: " ").contains("Connect your")))
}

/// What differs and the ways on are drawn at every width; a file that cannot be
/// read is not offered.
@MainActor
@Test(arguments: [440, 700, 1050], [true, false])
func aChangedProfileFileIsShown(width: Int, usable: Bool) throws {
    var changed = status(entries)
    changed.profileChange = ProfileChange(
        added: ["STRIPE_SECRET_KEY"], removed: ["NPM_TOKEN"], changed: ["GITLAB_TOKEN"], usable: usable)
    let images = try snapshot(
        secrets(changed).frame(width: CGFloat(width)), named: "secrets-changed\(usable ? "" : "-broken")-\(width)",
        scrolls: true)
    let drawn = try recognizedText(try #require(images[.light]?.cgImage))
    var expected = ["Your profile file was changed", "Put it back", "The change has no effect"]
    expected += usable ? ["STRIPE_SECRET_KEY", "Use the changed file"] : ["The file is missing"]
    for text in expected {
        #expect(drawn.contains { $0.contains(text) }, "\(text) in \(drawn)")
    }
    #expect(usable || !drawn.contains { $0.contains("Use the changed") })
}

@MainActor
@Test func theButtonsOfAChangedProfileSendTheirRequests() async throws {
    let agent = Running()
    let monitor = AgentMonitor(transport: agent, starter: Refusing(), paths: Paths { throw AgentError.notRunning })
    let edit = EntryEdit(monitor: monitor)
    let content = SecretsView.content(monitor: monitor, router: ConsoleRouter(), edit: edit, now: now)
    for (press, request) in [(content.putBack, AgentRequest.restoreProfile), (content.useChanged, .useProfile)] {
        press()
        for _ in 0..<3000 where !agent.sent.contains(request) || edit.isRunning {
            try await Task.sleep(for: .milliseconds(10))
        }
        #expect(agent.sent.contains(request))
    }
}
