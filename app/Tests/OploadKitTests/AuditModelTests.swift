import Foundation
import Testing

@testable import OploadKit

private let utc = TimeZone(identifier: "UTC")!
private let now = RFC3339.date(from: "2026-12-30T18:36:00Z")!

private func record(
    _ mode: String = "get", item: String? = "GITLAB_TOKEN", cached: Bool? = true, error: String? = nil,
    source: String? = nil, cleared: Int? = nil, actor: String? = "claude", via: String? = nil,
    context: String? = nil, trace: String? = "traced", pname: String = "zsh", at: String = "2026-12-30T18:34:10Z"
) -> AuditRecord {
    let entry = AuditEntry(
        v: 2, ts: at, pid: 1, ppid: 1, pname: pname, user: "u", mode: mode, item: item, cached: cached,
        error: error, source: source, cleared: cleared, actor: actor, via: via, context: context, trace: trace)
    return AuditRecord(entry: entry, date: RFC3339.date(from: at)!)
}

private func model(
    _ records: [AuditRecord], _ filter: AuditModel.Filter = .all, secret: String? = nil, zone: TimeZone = utc
) -> AuditModel {
    AuditModel(
        snapshot: AuditSnapshot(records: records, undecodableLines: 0, timeZone: zone), filter: filter,
        secret: secret, now: now)
}

private let mixed = [
    record(cached: false, at: "2026-12-30T09:00:00Z"),
    record(item: "OTHER", cached: false, error: "not found", at: "2026-12-30T09:00:01Z"),
    record(cached: true, at: "2026-12-30T10:00:00Z"),
    record(item: "OTHER", cached: true, at: "2026-12-30T11:00:00Z"),
    record(cached: nil, error: "locked", at: "2026-12-30T12:00:00Z"),
]

@Test func filtersKeepNewestFirst() {
    #expect(model(mixed).records == mixed.reversed())
    #expect(model(mixed, .loaded).records == [mixed[0]])
    #expect(model(mixed, .failed).records == [mixed[4], mixed[1]])
    #expect(AuditModel.Filter.allCases.map(\.label) == ["All", "Reads", "Loaded", "Failed"])
}

@Test func theReadsAreWhatProgramsGot() {
    let app = [
        record("warm", cached: false), record("add", cached: nil), record("vaults", item: nil, cached: nil),
        record("clear", item: nil, cached: nil, source: "manual", cleared: 1),
    ]
    let export = record("export", at: "2026-12-30T12:30:00Z")
    #expect(model(mixed + app + [export], .reads).records == [export, mixed[3], mixed[2], mixed[0]])
}

// A visit to the add sheet asks for the vaults, then for the items and the
// fields of everything that is looked at.
@Test func aVisitToTheAddSheetIsOneRow() {
    func listing(_ mode: String, _ time: String, actor: String = "Opload", error: String? = nil) -> AuditRecord {
        record(mode, item: nil, cached: nil, error: error, actor: actor, at: "2026-12-30T\(time)Z")
    }
    let visit = [
        listing("vaults", "10:00:00"), listing("items", "10:00:05"), listing("fields", "10:04:00"),
    ]
    let later = listing("vaults", "10:09:01")
    let other = listing("vaults", "10:09:02", actor: "claude")
    let failed = listing("items", "10:09:03", actor: "claude", error: "op_failed")
    let after = listing("items", "10:09:04", actor: "claude")
    let read = record(at: "2026-12-30T10:09:05Z")
    let last = listing("fields", "10:09:06", actor: "claude")

    let shown = model(visit + [later, other, failed, after, read, last])

    // Neither a long pause, nor another caller, a failure or a read is folded over.
    #expect(shown.records == [last, read, after, failed, other, later, visit[2]])
    #expect(shown.row(visit[2]).answer.text == "browsed 1Password (3 requests)")
    #expect(shown.row(visit[2]).sentence.contains("browsed 1Password (3 requests)"))
    #expect(shown.row(later).answer.text == "listed vaults")
    #expect(shown.row(failed).answer.text == "failed: op_failed")
}

@Test func filtersCombineWithTheSecret() {
    #expect(model(mixed, secret: "GITLAB_TOKEN").records == [mixed[4], mixed[2], mixed[0]])
    #expect(model(mixed, .loaded, secret: "OTHER").records.isEmpty)
    #expect(model(mixed, .failed, secret: "OTHER").records == [mixed[1]])
}

@Test func scopeMatchesRawAndShowsNeutralized() {
    #expect(model(mixed).scope == "for all secrets")
    #expect(!model(mixed).isScoped)
    let hostile = "A\u{202E}B"
    let scoped = model([record(item: hostile), record(item: "A?B")], secret: hostile)
    #expect(scoped.records.count == 1)
    #expect(scoped.scope == "for A?B")
    #expect(scoped.isScoped)
}

@Test func anAutomaticClearThatDroppedNothingIsNotListed() {
    func clear(_ source: String?, _ cleared: Int?) -> AuditRecord {
        record("clear", item: nil, cached: nil, source: source, cleared: cleared)
    }
    let hidden = [clear("screen_lock", 0), clear("sleep", 0), clear("session", 0), clear(nil, 0)]
    let listed = [clear("manual", 0), clear("screen_lock", 1), clear("sleep", nil), clear(nil, 3)]
    #expect(model(hidden + listed).records == listed.reversed())
    for filter in AuditModel.Filter.allCases {
        #expect(model(hidden, filter).records.isEmpty)
    }
    #expect(model(hidden).emptyText == "No requests yet.")
}

@Test(arguments: [
    (0, String?.none), (1, "1 line of the log could not be read."), (3, "3 lines of the log could not be read."),
])
func unreadableLinesAreSaid(count: Int, text: String?) {
    let snapshot = AuditSnapshot(records: [], undecodableLines: count, timeZone: utc)
    #expect(AuditModel(snapshot: snapshot, filter: .all, secret: nil, now: now).unreadableText == text)
    // It claims nothing about the terminal command, which reads some of these lines.
    #expect(!AuditModel.unreadableHelp.contains("opload audit"))
}

@Test func emptyTextSaysWhy() {
    #expect(model([]).emptyText == "No requests yet.")
    #expect(model(mixed, .loaded, secret: "OTHER").emptyText == "No requests match this filter.")
    #expect(model(mixed).emptyText == nil)
}

@Test(arguments: [
    (record(cached: true), "from memory"),
    (record(cached: false), "loaded from 1Password"),
    (record(cached: false, error: "no such item\nop said: x"), "failed: no such item"),
    (record(cached: false, error: "first\r\nsecond"), "failed: first"),
    (record(cached: false, error: "a\u{1B}[31m"), "failed: a?[31m"),
    (record(cached: false, error: String(repeating: "e", count: 300)), "failed: " + String(repeating: "e", count: 200)),
    (record(cached: nil, error: "not fetched — batch stopped at A: x"), "skipped"),
    (record("export", cached: nil, error: "locked"), "refused: the screen was locked"),
    (record(cached: nil, error: "cleared"), "stopped: secrets were forgotten or removed meanwhile"),
    (record("add", cached: nil, error: "bad_request"), "refused: the request was not valid"),
    (record("vaults", item: nil, cached: nil, error: "op_failed"), "failed: op_failed"),
    (record("clear", item: nil, cached: nil, source: "screen_lock", cleared: 2), "forgot 2 values (screen locked)"),
    (record("clear", item: nil, cached: nil, source: "sleep", cleared: 1), "forgot 1 value (sleep)"),
    (record("clear", item: nil, cached: nil, source: "session", cleared: 7), "forgot 7 values (session switched)"),
    (record("clear", item: nil, cached: nil, source: "manual", cleared: 0), "forgot nothing (by hand)"),
    (record("vaults", item: nil, cached: nil), "listed vaults"),
    (record("items", item: nil, cached: nil), "listed items"),
    (record("fields", item: nil, cached: nil), "listed fields"),
    (record("warm", cached: false), "loaded from 1Password"),
    (record("reload", cached: false), "loaded from 1Password"),
])
func answeredText(record: AuditRecord, text: String) {
    #expect(AuditModel.answered(record.entry).text == text)
}

@Test func theAppsOwnCancelReadsAsTheApps() {
    let own = record("cancel", item: nil, cached: nil, actor: "Opload")
    #expect(AuditModel.drawnActor(own.entry) == "Opload app")
    #expect(model([own]).row(own).callerName == "Opload app")
}

@Test func tonesFollowTheOutcome() {
    #expect(AuditModel.answered(record().entry).tone == .memory)
    #expect(AuditModel.answered(record(cached: false).entry).tone == .plain)
    #expect(AuditModel.answered(record(error: "x").entry).tone == .failed)
    #expect(AuditModel.answered(record("doctor", item: nil, cached: nil).entry).tone == .plain)
}

@Test(arguments: [
    (#""mode":"add","item":"GITLAB_TOKEN","vault":"vlt1","item_id":"itm1""#, "added GITLAB_TOKEN"),
    (#""mode":"add","item":"GITLAB_TOKEN","existing":true"#, "already there as GITLAB_TOKEN"),
    (#""mode":"add","item":"GITLAB_TOKEN","existing":false"#, "added GITLAB_TOKEN"),
    (#""mode":"doctor""#, "ran the checks"),
    (#""mode":"cancel","cancelled":true"#, "cancelled a load"),
    (#""mode":"cancel","cancelled":false"#, "found no load to cancel"),
    (#""mode":"warm","item":"A","cached":false,"error":"cancelled""#, "not sent: the load was cancelled"),
    (#""mode":"get","item":"A","error":"cancelled""#, "not sent: the load was cancelled"),
])
func literalEntries(fields: String, text: String) throws {
    let json = #"{"v":2,"ts":"2026-01-02T03:04:05Z","pid":1,"ppid":1,"pname":"x","user":"u",\#(fields)}"#
    let entry = try JSONDecoder().decode(AuditEntry.self, from: Data(json.utf8))
    #expect(AuditModel.answered(entry).text == text)
}

@Test func everyAuditGoldenHasAnAnswer() throws {
    let directory = URL(filePath: #filePath)
        .deletingLastPathComponent()
        .appending(path: "../../../cli/testdata/wire")
        .standardizedFileURL
    let names = try FileManager.default.contentsOfDirectory(atPath: directory.path(percentEncoded: false))
        .filter { $0.hasPrefix("audit_") && $0.hasSuffix(".json") }
    #expect(names.count >= 10)
    for name in names {
        let entry = try JSONDecoder().decode(
            AuditEntry.self, from: Data(contentsOf: directory.appending(path: name)))
        #expect(!AuditModel.answered(entry).text.isEmpty, "\(name)")
    }
}

@Test func agentsOwnClearIsAskedByOpload() {
    let own = record("clear", item: nil, cached: nil, source: "sleep", cleared: 1, actor: nil, trace: nil, pname: "")
    let caller = AuditModel.caller(own)
    #expect(AuditModel.isAgentsOwn(own.entry))
    #expect(caller.name == "opload")
    #expect(!caller.isUntraced)
    #expect(!caller.isPerson)
    let asked = record("clear", item: nil, cached: nil, source: "manual", cleared: 1)
    #expect(!AuditModel.isAgentsOwn(asked.entry))
    #expect(AuditModel.caller(asked).name == "claude")
    // Only a clear: an old entry of another mode without a caller stays unknown.
    let old = record(actor: nil, trace: nil, pname: "")
    #expect(AuditModel.caller(old).name == "unknown")
    #expect(AuditModel.caller(old).isUntraced)
}

@Test(arguments: [
    ("traced", "macOS confirmed the whole chain."),
    ("partly", "A program in between had already exited, so the chain is incomplete."),
])
func traceText(trace: String, text: String) {
    #expect(AuditModel.traceText(record(trace: trace).entry) == text)
}

/// Go writes an actor on most rows it could not trace (decideCaller).
@Test(arguments: [String?.some("untraceable"), nil])
func untracedWithAnActorNamesWhatMacOSFound(trace: String?) {
    let entry = record(actor: "release.sh", trace: trace, pname: "bash").entry
    #expect(
        AuditModel.traceText(entry)
            == "The chain could not be followed to its end (a parent had exited, or the system gave no answer). The "
            + "name shown is the furthest program macOS could still find, or a known coding agent among them.")
    #expect(AuditModel.selfClaim(entry) == nil)
}

@Test(arguments: [String?.none, ""])
func untracedWithoutAnActorShowsTheClaim(actor: String?) {
    let entry = record(actor: actor, trace: "untraceable", pname: "a\u{1B}b").entry
    #expect(
        AuditModel.traceText(entry)
            == "The process could not be traced (the system gave no answer, or the entry is from an older Opload). "
            + "The name is what the client said about itself.")
    #expect(AuditModel.selfClaim(entry) == "a?b")
}

/// `unknown` is what Go writes when there was no program to name.
@Test(arguments: [("unknown", "bash"), ("", "")])
func untracedWithNoNameAtAllSaysSo(actor: String, pname: String) {
    let entry = record(actor: actor, trace: "untraceable", pname: pname).entry
    #expect(
        AuditModel.traceText(entry)
            == "No program could be named: the chain broke off, or it held only shells and a session.")
    #expect(AuditModel.selfClaim(entry) == nil)
}

@Test func traceTextForTheAgentItself() {
    let own = record("clear", item: nil, cached: nil, source: "sleep", actor: nil, trace: nil)
    #expect(AuditModel.traceText(own.entry) == "Opload did this by itself; no other program asked.")
}

@Test func selfClaimIsNotShownForTracedEntries() {
    #expect(AuditModel.selfClaim(record(actor: nil, trace: "traced", pname: "evil").entry) == nil)
    #expect(AuditModel.selfClaim(record(actor: nil, trace: "partly", pname: "evil").entry) == nil)
    #expect(AuditModel.selfClaim(record(actor: nil, trace: nil, pname: "").entry) == nil)
}

@Test func ruleAndLimitsAreAllThere() {
    #expect(
        AuditModel.rule == [
            "Opload asks macOS which process is on the other end of the connection and walks up its parents.",
            "If a known coding agent is among them (claude, codex and a few others), the agent is shown as the caller.",
            "Otherwise: \"you\" when the shell of your terminal still controls the command, else the program that ran "
                + "it by itself. Shells, the opload command and the login session are skipped; a script or program "
                + "in between is shown after \"via\".",
            "When a program in between has already exited, Opload goes on with the program or app that macOS "
                + "says the rest belongs to. Such a caller is marked \"partly traced\".",
        ])
    #expect(
        AuditModel.limits == [
            "A script typed inside an attached screen session is shown under its own name.",
            "A program that merely calls itself \"you\" is shown as \"you (program)\".",
            "Names can be faked by any program of yours; for processes owned by root no script name is shown.",
            "The label never decides who may read a secret.",
            "A program that types into your terminal, or a tool that is not on the list and runs commands on it, is "
                + "shown as \"you\" or \"you via\" that program.",
            "Another program can carry the app's name; only requests the app can send are shown as Opload app.",
            "A program that finds the value already set in its shell does not ask Opload, so it is not listed.",
        ])
}

/// The detail of an entry lists every reader, whatever the screen's filter hides.
@Test func readersAreCountedLatestFirst() {
    let load = record("warm", cached: false, actor: "Opload", at: "2026-12-30T08:00:00Z")
    let records = [
        record(at: "2026-12-29T09:00:00Z"),
        load,
        record("export", actor: "you", via: "release.sh", at: "2026-12-30T09:00:00Z"),
        record(at: "2026-12-30T10:00:00Z"),
        record(trace: "partly", at: "2026-12-30T10:30:00Z"),
        record(item: "OTHER", actor: "node", at: "2026-12-30T11:00:00Z"),
        record(cached: nil, error: "locked", actor: "make", at: "2026-12-30T12:00:00Z"),
    ]
    let readers = model(records, .loaded).readers(of: load)
    #expect(
        readers == [
            .init(name: "claude", traced: .partly, text: "1 read, last 10:30:00"),
            .init(name: "claude", traced: .fully, text: "2 reads, last 10:00:00"),
            .init(name: "you via release.sh", traced: .fully, text: "1 read, last 09:00:00"),
        ])
}

@Test func withoutReadersTheDetailSaysSo() {
    let load = record("warm", cached: false, actor: "Opload")
    let none = "No program has read this secret in the last 14 days."
    #expect(model([load]).readers(of: load) == [])
    #expect(
        AuditModel.noReadersText(load.entry)
            == none + " Loading only puts it in memory, ready for your programs.")
    #expect(AuditModel.noReadersText(record("add", cached: nil).entry) == none)
    #expect(AuditModel.noReadersText(record("warm", cached: false, error: "not found").entry) == none)
    let vaults = record("vaults", item: nil, cached: nil)
    #expect(model([vaults]).readers(of: vaults) == nil)
}

@Test(arguments: [("partly", "(partly traced)"), ("untraceable", "(not traced)")])
func untracedCallerRowIsAmberAndMarked(trace: String, mark: String) {
    let untraced = model([]).row(record(trace: trace))
    #expect(untraced.callerTone == .untraced)
    #expect(untraced.callerMark == mark)
    let traced = model([]).row(record())
    #expect(traced.callerTone == .plain)
    #expect(traced.callerMark == nil)
}

@Test func timeHasTheDateWhenNotToday() {
    let today = record(at: "2026-12-30T00:30:00Z")
    let before = record(at: "2026-12-29T09:02:07Z")
    #expect(model([]).time(today) == "00:30:00")
    #expect(model([]).time(before) == "29 Dec 09:02:07")
    // The zone decides what today is.
    let west = TimeZone(secondsFromGMT: -3600)!
    #expect(model([], zone: west).time(today) == "29 Dec 23:30:00")
}

@Test func rowSaysEverythingInOneSentence() {
    let row = model([]).row(record(via: "release.sh", context: "in iTerm2", trace: "partly"))
    #expect(row.sentence == "18:34:10, GITLAB_TOKEN, from memory, asked by claude via release.sh, in iTerm2, partly traced")
    let own = model([]).row(record("clear", item: nil, cached: nil, source: "sleep", cleared: 1, actor: nil, trace: nil))
    #expect(own.secret == nil)
    #expect(own.sentence == "18:34:10, forgot 1 value (sleep), asked by Opload agent")
}

@Test func filtering50000EntriesIsCheap() {
    let records = (0..<50_000).map { index in
        record(item: "S\(index % 20)", cached: index % 100 != 0, error: index % 97 == 0 ? "x" : nil)
    }
    let snapshot = AuditSnapshot(records: records, undecodableLines: 0, timeZone: utc)
    for (filter, secret) in [(AuditModel.Filter.all, String?.none), (.failed, nil), (.loaded, "S0")] {
        // The thread's own computing time: on a busy machine it also waits for its turn.
        let began = clock_gettime_nsec_np(CLOCK_THREAD_CPUTIME_ID)
        let count = AuditModel(snapshot: snapshot, filter: filter, secret: secret, now: now).records.count
        let used = Duration.nanoseconds(clock_gettime_nsec_np(CLOCK_THREAD_CPUTIME_ID) - began)
        print("AuditModel 50000 \(filter) \(secret ?? "all"): \(count) rows in \(used)")
        #expect(count > 0)
        #expect(used < .milliseconds(500))
    }
}

// MARK: - Removals and renames

private func edit(
    _ mode: String, item: String? = "NEW", removed: Bool? = nil, renamed: Bool? = nil, old: String? = nil,
    error: String? = nil
) -> AuditRecord {
    var entry = record(mode, item: item, cached: nil, error: error, actor: "Opload").entry
    entry.removed = removed
    entry.renamed = renamed
    entry.oldName = old
    return AuditRecord(entry: entry, date: now)
}

@Test(arguments: [
    (edit("remove", removed: true), "removed NEW"),
    (edit("remove"), "NEW was not in the profile"),
    (edit("remove", removed: false), "NEW was not in the profile"),
    (edit("remove", error: "bad_profile"), "failed: bad_profile"),
    (edit("remove", error: "bad_request"), "refused: the request was not valid"),
    (edit("rename", renamed: true, old: "OLD"), "renamed OLD to NEW"),
    (edit("rename", old: "OLD"), "already named NEW"),
    (edit("rename", renamed: false, old: "OLD"), "already named NEW"),
    (edit("rename", old: "OLD", error: "name_taken"), "failed: name_taken"),
])
func removalsAndRenamesRead(record: AuditRecord, text: String) {
    #expect(AuditModel.answered(record.entry).text == text)
}

@Test func aFailedRenameNamesBothAsTheEntry() {
    let list = model([])
    #expect(list.row(edit("rename", old: "OLD", error: "name_taken")).secret == "OLD → NEW")
    #expect(list.row(edit("rename", old: "OLD", error: "name_taken")).sentence.contains(", OLD → NEW, "))
    #expect(list.row(edit("rename", error: "internal")).secret == "NEW")
    #expect(list.row(edit("rename", renamed: true, old: "OLD")).secret == "NEW")
}

@Test func anOldNameIsDrawnSafelyAndUncut() {
    let old = String(repeating: "O", count: 100) + "\u{202E}END"
    let safe = String(repeating: "O", count: 100) + "?END"
    #expect(AuditModel.answered(edit("rename", renamed: true, old: old).entry).text == "renamed \(safe) to NEW")
    let failed = model([]).row(edit("rename", old: old, error: "internal"))
    #expect(failed.secret == "\(safe) → NEW")
    #expect(!failed.sentence.unicodeScalars.contains("\u{202E}"))
}

@Test func theFilterForANameAlsoFindsTheRenameByTheOldName() {
    let old = "O\u{202E}LD"
    let renamed = edit("rename", renamed: true, old: old)
    let records = [record(item: old), renamed, record(item: "OTHER"), edit("remove", item: "NEW", removed: true)]
    #expect(model(records, secret: old).records == [renamed, records[0]])
    #expect(model(records, secret: "NEW").records == [records[3], renamed])
    // Raw: what is drawn for it is not its name.
    #expect(model(records, secret: "O?LD").records.isEmpty)
    // Only a rename row has an old name that counts.
    var stray = record(item: "OTHER").entry
    stray.oldName = "OLD"
    #expect(model([AuditRecord(entry: stray, date: now)], secret: "OLD").records.isEmpty)
}

// MARK: - What needs a look

@Test func aNormalLoadIsPlainAndAnUntracedCallerAmber() {
    let load = model([]).row(record("warm", cached: false))
    #expect(load.answer.tone == .plain)
    #expect(load.callerTone == .plain)
    let untraced = model([]).row(record("warm", cached: false, trace: "partly"))
    #expect(untraced.answer.tone == .plain)
    #expect(untraced.callerTone == .untraced)
}

// MARK: - The app's own rows

private func drawn(
    _ mode: String, actor: String? = "Opload", via: String? = nil, trace: String? = "traced", pname: String = "zsh"
) -> String {
    model([]).row(record(mode, actor: actor, via: via, trace: trace, pname: pname)).callerName
}

@Test(arguments: ["warm", "clear", "vaults", "items", "fields", "add", "remove", "rename", "doctor"])
func theAppsOwnRequestsAreDrawnAsTheApp(mode: String) {
    #expect(drawn(mode) == "Opload app")
}

@Test func whatTheAppCannotHaveSentKeepsItsLabel() {
    #expect(drawn("get") == "Opload")
    #expect(drawn("export") == "Opload")
    #expect(drawn("reload") == "Opload")
    #expect(drawn("warm", via: "release.sh") == "Opload via release.sh")
    #expect(drawn("warm", trace: "partly") == "Opload")
    #expect(drawn("warm", trace: nil) == "Opload")
    #expect(drawn("warm", actor: "opload") == "opload")
    // Claimed by an untraced client.
    #expect(drawn("warm", actor: nil, trace: "untraceable", pname: "Opload") == "Opload")
}

@Test(arguments: ["agent", "Agent", "opload agent", "Opload agent", "Opload app", "OPLOAD APP"])
func aProgramWithOneOfTheseNamesIsMarked(name: String) {
    #expect(drawn("get", actor: name) == "\(name) (program)")
    #expect(drawn("warm", actor: name, via: "x.sh") == "\(name) (program) via x.sh")
    #expect(drawn("warm", actor: nil, trace: "untraceable", pname: name) == "\(name) (program)")
}

private let padding = String(repeating: " ", count: 70) + "x"

private let lookAlikes: [(String, String)] = [
    ("\u{A0}agent", "agent"), ("agent  ", "agent"), ("agent\t", "agent?"), ("aGeNt", "aGeNt"),
    ("Opload\u{A0}agent", "Opload\u{A0}agent"), ("Opload  agent", "Opload  agent"), ("Opload\tagent", "Opload?agent"),
    ("oPLOAD AgEnT", "oPLOAD AgEnT"),
    ("Opload\u{A0}app", "Opload\u{A0}app"), ("Opload  app", "Opload  app"), ("Opload\tapp", "Opload?app"),
    ("oPLOAD ApP", "oPLOAD ApP"), ("Opload \u{A0}\u{3000}app", "Opload \u{A0}\u{3000}app"),
    // Padded past the cut of a label: what is drawn is the name alone.
    ("Opload app" + padding, "Opload app"),
    ("Opload agent" + padding, "Opload agent"),
    ("agent" + padding, "agent"),
]

/// Spelled with other whitespace or in other case a name still reads as one of
/// the drawn ones. What is drawn is the logged name: a tab shows as `?`.
@Test(arguments: lookAlikes)
func aLookAlikeIsMarkedInEveryMode(logged: String, shown: String) {
    for mode in ["get", "export", "warm", "doctor"] {
        #expect(drawn(mode, actor: logged) == "\(shown) (program)", "\(mode)")
    }
    #expect(drawn("warm", actor: logged, via: "x.sh") == "\(shown) (program) via x.sh")
    #expect(drawn("warm", actor: nil, trace: "untraceable", pname: logged) == "\(shown) (program)")
}

// One of these names with more behind it reads as the app all the same.
@Test(arguments: [
    "Opload app via helper", "agent 2", "Opload agent (old)", "AGENT\u{A0}x", "Opload  app  via  x",
])
func aNameThatBeginsWithOneOfTheseIsMarked(name: String) {
    #expect(drawn("get", actor: name) == "\(name) (program)")
    #expect(drawn("warm", actor: nil, trace: "untraceable", pname: name) == "\(name) (program)")
}

@Test(arguments: [
    ("Opload app", "Opload app (program)"), ("agent", "agent (program)"),
    ("Opload  agent", "Opload  agent (program)"), ("Opload\tapp", "Opload?app (program)"),
    ("agent 2", "agent 2 (program)"), ("Opload app (program)", "Opload app (program)"),
    ("my agent", "my agent"), ("Oploadapp", "Oploadapp"),
])
func theViaPartIsMarkedToo(via: String, shown: String) {
    #expect(drawn("get", actor: "you", via: via) == "you via \(shown)")
    let row = record("get", actor: "you", via: via)
    #expect(model([row]).row(row).callerName == "you via \(shown)")
    #expect(row.caller.via == shown)
    #expect(row.caller.key == "you")
}

@Test(arguments: ["my agent", "agent-x", "Oploadapp", "agents", "Opload apps"])
func aNameThatOnlyResemblesOneIsNotMarked(name: String) {
    #expect(drawn("get", actor: name) == name)
    #expect(drawn("warm", actor: nil, trace: "untraceable", pname: name) == name)
}

@Test func theAgentsOwnRowsAreDrawnAsTheAgent() {
    let own = record("clear", item: nil, cached: nil, source: "sleep", cleared: 1, actor: nil, trace: nil, pname: "")
    #expect(model([]).row(own).callerName == "Opload agent")
    #expect(AuditModel.drawnActor(own.entry) == "Opload agent")
}

@Test func theKeyAndTheFiltersKeepTheLoggedName() {
    let app = record("warm", cached: false, actor: "Opload")
    #expect(model([app]).row(app).caller.key == "Opload")
    #expect(CallerLabel(entry: record(actor: "agent").entry).key == "agent")
    #expect(model([app], .loaded).records == [app])
    let today = TodayModel(
        state: .notRunning, status: nil,
        snapshot: AuditSnapshot(records: [record(actor: "agent")], undecodableLines: 0, timeZone: utc), now: now)
    // The column's head is drawn text, so it has the mark.
    #expect(today.columns.map(\.title) == ["agent (program)"])
}

// MARK: - The wording of the five screens

@Test @MainActor func theFiveScreensNameOploadAndStartTheirSentencesWithACapital() {
    let locked = ErrorText(code: .locked, message: "x").sentence
    let answers = [
        record("clear", item: nil, cached: nil, source: "manual", cleared: 2),
        record("clear", item: nil, cached: nil, cleared: nil),
        record(cached: nil, error: "cleared"),
    ].map { AuditModel.answered($0.entry).text }
    let traces = [
        record("clear", item: nil, cached: nil, actor: nil, trace: nil), record(), record(trace: "partly"),
        record(actor: nil, trace: "untraceable"), record(actor: "unknown", trace: "untraceable"),
        record(trace: "untraceable"),
    ].map { AuditModel.traceText($0.entry) }
    let checks = [DoctorCheck(id: "entitlement", status: "warn", detail: "The agent's own words")]
    let secrets = SecretsModel(
        status: nil, snapshot: AuditSnapshot(records: [], undecodableLines: 0, timeZone: utc), now: now
    ).empty
    let sentences: [String] =
        AuditModel.rule + AuditModel.limits + traces
        + [
            AuditModel.unreadableHelp, model([]).emptyText ?? "",
            model(mixed, .loaded, secret: "OTHER").emptyText ?? "",
            DoctorModel.rows(of: checks).first?.detail ?? "",
            secrets?.title ?? "", secrets?.detail ?? "", EntryEdit.shellsNote, locked,
            TodayModel(
                state: .notRunning, status: nil,
                snapshot: AuditSnapshot(records: [], undecodableLines: 0, timeZone: utc), now: now
            ).sentence,
            AddSecretModel(
                monitor: AgentMonitor(
                    transport: FakeTransport(), starter: FakeStarter(),
                    paths: Paths { throw AgentError.notRunning })
            ).summary,
        ]
    for text in sentences {
        // `macOS` is written so wherever it stands.
        #expect(text.first?.isUppercase == true || text.hasPrefix("macOS "), "\(text)")
    }
    for text in sentences + answers {
        // Where a command is meant.
        let prose = text.replacingOccurrences(of: "eval \"$(opload env)\"", with: "")
            .replacingOccurrences(of: "the opload command", with: "")
        #expect(!prose.contains("opload"), "\(text)")
        #expect(!prose.contains("cleared"), "\(text)")
        #expect(!prose.contains("Clear memory"), "\(text)")
    }
}

/// The filter a click on a notification sets.
@Suite struct AuditModelReaderTests {
    private static func record(
        _ item: String, actor: String = "claude", via: String? = nil, trace: String = "traced",
        mode: String = "get", error: String? = nil
    ) -> AuditRecord {
        let entry = AuditEntry(
            v: 2, ts: "2026-12-30T09:00:00Z", pid: 1, ppid: 1, pname: "zsh", user: "u", mode: mode, item: item,
            cached: true, error: error, actor: actor, via: via, trace: trace)
        return AuditRecord(entry: entry, date: RFC3339.date(from: "2026-12-30T09:00:00Z")!)
    }

    private let records = [
        record("MINE"), record("VIA", via: "deploy.sh"), record("UNTRACED", trace: "untraceable"),
        record("OTHER", actor: "codex"), record("REFUSED", error: "locked"), record("LOADED", mode: "warm"),
        record("EXPORTED", mode: "export"),
    ]

    private func model(_ reader: ReaderKey?) -> AuditModel {
        AuditModel(
            snapshot: AuditSnapshot(records: records, undecodableLines: 0, timeZone: .gmt), filter: .all,
            secret: nil, reader: reader, now: RFC3339.date(from: "2026-12-30T10:00:00Z")!)
    }

    @Test func itListsTheReadsOfThatKeyAlone() {
        let key = ReaderKey(entry: records[0].entry)
        // As a click brings it back.
        let shown = model(ReaderKey(identifier: key.identifier))
        #expect(shown.records.compactMap(\.name) == ["EXPORTED", "MINE"])
        #expect(shown.isScoped)
        #expect(shown.isReaderScoped)
        #expect(shown.scope == "Reads by claude")
        #expect(shown.heading == "Reads by claude. Kept for 14 days.")

        #expect(model(ReaderKey(entry: records[1].entry)).records.compactMap(\.name) == ["VIA"])
        let untraced = model(ReaderKey(entry: records[2].entry))
        #expect(untraced.records.compactMap(\.name) == ["UNTRACED"])
        #expect(untraced.scope == "Reads by claude (not traced)")
    }

    @Test func withoutAReaderTheHeadingIsAsBefore() {
        let shown = model(nil)
        #expect(shown.records.count == records.count)
        #expect(!shown.isReaderScoped)
        #expect(shown.heading == "Requests the agent handled, for all secrets. Kept for 14 days.")
    }

    // The filter builds its key from the record, the notification from the entry.
    @Test(arguments: ["get", "export", "warm", "clear", "add"])
    func bothWaysToAKeyGiveTheSameOne(mode: String) {
        let names: [String?] = [
            nil, "", "  ", "claude", "you", "You", "you ", "unknown", "Opload", "Opload app", "opload agent",
            "agent", "cl\u{202E}au\u{1B}de", "you" + String(repeating: " ", count: 70) + "x",
            String(repeating: "n", count: 80),
        ]
        for actor in names {
            for via in [nil, "", "deploy.sh", "you", "Opload app"] as [String?] {
                for trace in [nil, "traced", "partly", "untraceable"] as [String?] {
                    for pname in ["", "zsh", "you"] {
                        let entry = AuditEntry(
                            v: 2, ts: "2026-12-30T09:00:00Z", pid: 1, ppid: 1, pname: pname, user: "u", mode: mode,
                            actor: actor, via: via, trace: trace)
                        let record = AuditRecord(entry: entry, date: .now)
                        #expect(ReaderKey(record: record) == ReaderKey(entry: entry), "\(entry)")
                    }
                }
            }
        }
    }

    @Test func aReaderWithoutReadsSaysSo() {
        let none = model(ReaderKey(identifier: "reader.traced.nobody"))
        #expect(none.records.isEmpty)
        #expect(none.emptyText == "No requests match this filter.")
    }
}

// MARK: - The profile file

@Test(arguments: [
    (edit("use_profile", item: "X"), "used the changed profile, which adds X"),
    (edit("use_profile", item: nil), "used the changed profile"),
    (edit("use_profile", item: nil, error: "not_confirmed"), "not confirmed with Touch ID or password"),
    (edit("add", error: "not_confirmed"), "not confirmed with Touch ID or password"),
    (edit("add", error: "profile_changed"), "refused: the profile was changed outside Opload"),
    (record(cached: nil, error: "other_profile"), "refused: the agent uses another profile"),
    (edit("restore_profile", item: nil), "put the profile back"),
])
func whatWasDoneWithTheProfileReads(record: AuditRecord, text: String) {
    #expect(AuditModel.answered(record.entry).text == text)
    if record.entry.mode != "get" {
        #expect(AuditModel.drawnActor(record.entry) == "Opload app")
    }
}

@Test func aChangeOfTheProfileIsTheAgentsOwnFinding() {
    var entry = record("profile_changed", item: nil, cached: nil, actor: nil, trace: nil, pname: "launchd").entry
    entry.change = "added X\u{202E}; removed B"
    let row = model([]).row(AuditRecord(entry: entry, date: now))
    #expect(row.answer.text == "the profile was changed outside Opload and is not used: added X?; removed B")
    #expect(row.callerName == "Opload agent")
    #expect(row.secret == nil)
    #expect(
        AuditModel.traceText(entry)
            == "Opload noticed this by itself. macOS does not tell which program changed the file.")
}
