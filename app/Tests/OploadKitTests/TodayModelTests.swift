// The Today screen's model, the console router and the banner: pure values with
// a fixed clock and zone. No files, no agent.
import Foundation
import Testing

@testable import OploadKit

private func instant(_ text: String) -> Date { RFC3339.date(from: text)! }

/// Two hours east of UTC, so that a local time differs from the log's.
private let zone = TimeZone(secondsFromGMT: 7200)!
/// 18:36 local.
private let now = instant("2026-12-30T16:36:00Z")
/// 09:02 local.
private let loaded = "2026-12-30T07:02:00Z"
private let expires = "2026-12-31T07:02:00Z"

private func entry(
    _ name: String, cachedAt: String? = loaded, expiresAt: String? = expires, fresh: Bool? = nil,
    lastError: String? = nil
) -> EntryStatus {
    EntryStatus(
        name: name, fresh: fresh ?? (cachedAt != nil), vault: "Work", cachedAt: cachedAt,
        expiresAt: cachedAt == nil ? nil : expiresAt, lastError: lastError)
}

private func status(_ entries: [EntryStatus]) -> AgentStatus {
    AgentStatus(
        pid: 1, startedAt: loaded, profile: "/nonexistent/profile.env", ttlSeconds: 86_400, entries: entries,
        auditDir: "",
        opAccount: "", clearOn: "off", lockWatch: "active")
}

private func record(
    _ name: String, _ at: String, mode: String = "get", cached: Bool? = true, actor: String = "claude",
    trace: String = "traced", error: String? = nil
) -> AuditRecord {
    AuditRecord(
        entry: AuditEntry(
            v: 2, ts: at, pid: 7, ppid: 1, pname: "sh", user: "u", mode: mode, item: name, cached: cached,
            error: error, actor: actor, trace: trace),
        date: instant(at))
}

private func load(_ name: String, _ at: String) -> AuditRecord {
    record(name, at, mode: "warm", cached: false)
}

private func failedLoad(_ name: String, _ at: String) -> AuditRecord {
    record(name, at, mode: "warm", cached: false, error: "not signed in")
}

private func model(
    _ status: AgentStatus?, _ records: [AuditRecord] = [], at: Date = now, state: MonitorState? = nil
) -> TodayModel {
    TodayModel(
        state: state ?? (status == nil ? .notRunning : .running(pid: 1)), status: status,
        snapshot: AuditSnapshot(
            records: records.sorted { $0.date < $1.date }, undecodableLines: 0, timeZone: zone),
        now: at)
}

private func reads(_ name: String, _ count: Int, actor: String = "claude") -> [AuditRecord] {
    (0..<count).map { record(name, "2026-12-30T08:00:\(String(format: "%02d", $0))Z", actor: actor) }
}

@Suite struct TodayModelSentenceTests {
    @Test func readsAndOneLoad() {
        // One request reads its secrets one after another.
        let records = [load("A", loaded), load("B", "2026-12-30T07:02:09Z")] + reads("A", 50) + reads("B", 36)
        #expect(model(nil, records).sentence == "86 reads answered from memory. Last loaded at 09:02.")
    }

    @Test func oneReadAndNoRead() {
        #expect(model(nil, [load("A", loaded)] + reads("A", 1)).sentence == "1 read answered from memory. Last loaded at 09:02.")
        #expect(model(nil, [load("A", loaded)]).sentence == "No reads answered from memory yet. Last loaded at 09:02.")
    }

    @Test func theNewestLoadIsNamed() {
        // Two secrets by one process.
        let records = [load("A", loaded), load("B", "2026-12-30T09:40:00Z")]
        #expect(model(nil, records).sentence == "No reads answered from memory yet. Last loaded at 11:40.")
        let retry = [failedLoad("A", loaded), load("A", "2026-12-30T09:40:00Z")]
        #expect(model(nil, retry).sentence == "No reads answered from memory yet. Last loaded at 11:40.")
        // A later failure does not hide it.
        let later = [load("A", loaded), failedLoad("B", "2026-12-30T09:40:00Z")]
        #expect(model(nil, later).sentence == "No reads answered from memory yet. Last loaded at 09:02.")
    }

    @Test func onlyReadsFromMemoryAreCounted() {
        let records = [
            load("A", loaded), record("A", "2026-12-30T08:00:00Z", cached: false),
            record("A", "2026-12-30T08:00:01Z", error: "locked"), record("A", "2026-12-30T08:00:02Z"),
        ]
        #expect(model(nil, records).sentence.hasPrefix("1 read answered"))
    }

    @Test func onlyFailedAttempts() {
        let failed = [failedLoad("A", loaded), failedLoad("B", "2026-12-30T07:30:00Z")]
        #expect(model(nil, failed).sentence == "Nothing loaded yet today. The last attempt failed at 09:30.")
        // Refused without asking 1Password: no attempt.
        let refused = [record("A", loaded, cached: nil, error: "locked")]
        #expect(model(nil, refused).sentence == "Nothing loaded yet today.")
        // Ended by the user: by `Cancel`, or by `Forget`.
        for code in ["cancelled", "cleared"] {
            let ended = record("A", "2026-12-30T08:00:00Z", mode: "warm", cached: false, error: code)
            #expect(model(nil, [ended]).sentence == "Nothing loaded yet today.")
            // A failure before it stays the last attempt.
            #expect(
                model(nil, failed + [ended]).sentence
                    == "Nothing loaded yet today. The last attempt failed at 09:30.")
        }
    }

    @Test func nothingLoadedToday() {
        #expect(model(nil).sentence == "Nothing loaded yet today.")
        // 23:30 local yesterday.
        let yesterday = [load("A", "2026-12-29T21:30:00Z")] + reads("A", 3)
        #expect(model(nil, yesterday).sentence == "Nothing loaded yet today.")
        // 00:30 local today, which is yesterday in the log.
        let early = [load("A", "2026-12-29T22:30:00Z")]
        #expect(model(nil, early).sentence.hasSuffix("at 00:30."))
    }
}

@Suite struct TodayModelLaneTests {
    @Test func failedFirstAndThenByReads() {
        let status = status([
            entry("few"), entry("broken", cachedAt: nil, lastError: "no such\nitem\u{202E}"), entry("many"),
            entry("none"), entry("also-none"),
        ])
        let lanes = model(status, reads("few", 1) + reads("many", 3)).lanes
        #expect(lanes.map(\.name) == ["broken", "many", "few", "none", "also-none"])
        #expect(lanes.map(\.reads) == [0, 3, 1, 0, 0])
        #expect(lanes[1].state == .fresh)
        #expect(lanes[1].remaining == "14h 26m")
        #expect(lanes[1].readsText == "3")
        #expect(lanes[0].state == .failed)
        #expect(lanes[0].remaining == "failed")
        #expect(lanes[0].readsText == "–")
        #expect(lanes[0].note == "no such item?")
        #expect(lanes[0].sentence == "broken, failed: no such item?")
        #expect(lanes[1].sentence == "many, 3 reads since loading, 14h 26m left")
    }

    // A load that failed as a whole leaves its error on every entry.
    @Test func aReasonIsSaidOnceInARow() {
        let lanes = model(
            status([
                entry("a", cachedAt: nil, lastError: "denied"), entry("held"),
                entry("b", cachedAt: nil, lastError: "denied"), entry("c", cachedAt: nil, lastError: "gone"),
                entry("d", cachedAt: nil, lastError: "denied"), entry("held too"),
            ])
        ).lanes
        #expect(lanes.map(\.name) == ["a", "b", "c", "d", "held", "held too"])
        #expect(lanes.map(\.repeatsNote) == [false, true, false, false, false, false])
        #expect(lanes[1].sentence == "b, failed: denied")
    }

    @Test func expiredNotLoadedAndAFreshValueWithAnError() {
        let status = status([
            entry("stale", expiresAt: "2026-12-30T10:00:00Z", fresh: false),
            entry("stale-broken", fresh: false, lastError: "gone"), entry("cold", cachedAt: nil),
            entry("kept", lastError: "could not reload"),
        ])
        let lanes = Dictionary(uniqueKeysWithValues: model(status).lanes.map { ($0.name, $0) })
        #expect(lanes["stale"]?.state == .expired)
        #expect(lanes["stale"]?.remaining == "expired")
        #expect(lanes["stale-broken"]?.state == .failed)
        #expect(lanes["cold"]?.state == .notLoaded)
        #expect(lanes["cold"]?.remaining == "not loaded")
        #expect(lanes["cold"]?.held == nil)
        #expect(lanes["kept"]?.state == .fresh)
        #expect(lanes["kept"]?.note == nil)
    }

    /// Lanes count since the load, the table counts today.
    @Test func lanesSinceTheLoadTableOfToday() {
        // Loaded at 20:00 local yesterday.
        let status = status([entry("A", cachedAt: "2026-12-29T18:00:00Z", expiresAt: "2026-12-30T18:00:00Z")])
        let today = model(status, [record("A", "2026-12-29T20:00:00Z"), record("A", "2026-12-30T08:00:00Z")])
        #expect(today.lanes[0].reads == 2)
        #expect(today.rows.map(\.counts) == [[1]])
    }

    @Test func axisIsEvenOverTheWindowInLocalTime() {
        let today = model(status([entry("A")]))
        #expect(today.nowLabel == "18:36")
        #expect(abs(today.now! - 574.0 / 1440) < 1e-9)
        // The label under the present one is left out.
        #expect(today.axis.map(\.label) == ["09:02", "12:02", "15:02", "21:02", "00:02", "03:02", "06:02"])
        #expect(today.axis.map(\.position) == [0, 1, 2, 4, 5, 6, 7].map { Double($0) / 8 })
    }

    @Test func noWindowNoAxis() {
        let today = model(status([entry("A", cachedAt: nil)]))
        #expect(today.axis.isEmpty)
        #expect(today.now == nil)
        #expect(today.nowLabel == nil)
    }

    @Test func emptyStates() {
        let without = model(nil, reads("A", 2))
        #expect(without.lanes.isEmpty)
        #expect(without.empty?.title == "No agent is running")
        // The log is there without an agent.
        #expect(without.rows.count == 1)
        let first = TodayModel(
            state: .notRunning, status: nil,
            snapshot: AuditSnapshot(records: [], undecodableLines: 0, timeZone: zone), now: now,
            route: .addFromOnePassword)
        #expect(first.empty?.title == "No secrets yet")
        #expect(first.empty?.detail == "Add the first one from 1Password.")
        #expect(first.mainButton == .addFromOnePassword)
        #expect(model(status([])).empty?.title == "No secrets in the profile")
        #expect(model(status([entry("A")])).empty == nil)
    }

    @Test func theEmptyTextFollowsTheState() {
        #expect(model(nil, state: .notRunning).empty?.title == "No agent is running")
        #expect(model(nil, state: .starting).empty?.title == "The agent is starting")
        for state in [MonitorState.incompatible, .failed(code: .internal, message: "boom")] {
            let empty = model(nil, state: state).empty
            #expect(empty?.title == "Nothing to show")
            #expect(empty?.detail == nil)
        }
    }

    @Test(arguments: [AgentErrorCode.badProfile, AgentErrorCode(rawValue: "later_code")])
    func aProfileThatCannotBeReadIsNotEmpty(code: AgentErrorCode) {
        var broken = status([])
        broken.profileError = "line 3: no '='"
        broken.profileErrorCode = code
        let empty = model(broken).empty
        #expect(empty?.title == "The profile cannot be read")
        #expect(empty?.detail == nil)
        for fine in [AgentErrorCode.noProfile, .emptyProfile] {
            broken.profileErrorCode = fine
            #expect(model(broken).empty?.title == "No secrets in the profile")
        }
    }

    @Test func whatThereIsToForget() {
        #expect(TodayModel.holdsNothing(nil))
        #expect(TodayModel.holdsNothing(status([entry("A", cachedAt: nil)])))
        #expect(!TodayModel.holdsNothing(status([entry("A", fresh: false)])))
    }
}

@Suite struct TodayModelTableTests {
    @Test func secretsAsRowsCallersAsColumnsMostActiveFirst() {
        let records =
            reads("quiet", 1, actor: "make") + reads("busy", 3) + reads("busy", 1, actor: "make")
            + [record("unread", "2026-12-30T08:00:00Z", error: "locked"), load("loaded-only", loaded)]
        let today = model(nil, records)
        #expect(today.columns.map(\.title) == ["claude", "make"])
        #expect(today.rows.map(\.name) == ["busy", "quiet"])
        #expect(today.rows.map(\.counts) == [[3, 1], [0, 1]])
    }

    @Test func fiveCallersAndThenOthers() {
        let callers = ["a", "b", "c", "d", "e", "f", "others"]
        let records = callers.enumerated().flatMap { index, name in reads("S", 10 - index, actor: name) }
        let today = model(nil, records)
        #expect(today.columns.map(\.title) == ["a", "b", "c", "d", "e", "others"])
        #expect(today.columns.map(\.isOthers) == [false, false, false, false, false, true])
        #expect(today.rows[0].counts == [10, 9, 8, 7, 6, 9])
    }

    @Test func aCallerNamedOthersIsNotTheRest() {
        let callers = ["others", "b", "c", "d", "e", "f", "g"]
        let records = callers.enumerated().flatMap { index, name in reads("S", 10 - index, actor: name) }
        let columns = model(nil, records).columns
        #expect(columns.map(\.title) == ["others", "b", "c", "d", "e", "others"])
        #expect(columns.map(\.isOthers) == [false, false, false, false, false, true])
        #expect(columns[0].help == "others")
        #expect(columns[5].help == "Everybody else: f, g")
    }

    // One caller that was not traced says nothing about the rest.
    @Test(arguments: [("traced", Traced.partly), ("untraceable", .not)])
    func theOthersThatWereNotTracedHaveTheirOwnColumn(worst: String, traced: Traced) {
        let callers = ["a", "b", "c", "d", "e", "f", "g", "h"]
        let records = callers.enumerated().flatMap { index, name in
            (0..<(10 - index)).map {
                record("S", "2026-12-30T08:00:0\($0)Z", actor: name, trace: name == "g" ? "partly" : name == "h" ? worst : "traced")
            }
        }
        let today = model(nil, records)
        #expect(today.columns.map(\.title) == ["a", "b", "c", "d", "e", "others", "others"])
        #expect(today.columns.map(\.isOthers) == [false, false, false, false, false, true, true])
        #expect(today.columns.map(\.traced) == [.fully, .fully, .fully, .fully, .fully, .fully, traced])
        let isFull = worst == "traced"
        #expect(today.columns[5].help == (isFull ? "Everybody else: f, h" : "Everybody else: f"))
        #expect(today.columns[6].help == (isFull ? "Everybody else: g" : "Everybody else: g, h"))
        #expect(today.rows[0].counts == [10, 9, 8, 7, 6] + (isFull ? [8, 4] : [5, 7]))
    }

    @Test func aHeaderKeepsItsMarksWhole() {
        let long = "you " + String(repeating: "x", count: 56)
        let callers = [("you", "traced"), ("you (program)", "traced"), (long, "traced"), ("helper", "partly")]
        let records = callers.enumerated().flatMap { index, caller in
            (0..<(9 - index)).map { record("S", "2026-12-30T08:00:0\($0)Z", actor: caller.0, trace: caller.1) }
        }
        let headers = model(nil, records).columns.map(\.header)
        #expect(headers.map(\.name) == ["you", "you", "you " + String(repeating: "x", count: 50), "helper"])
        #expect(headers.map(\.mark) == [nil, "(program)", "(program)", nil])
        #expect(headers.map(\.untracedMark) == [nil, nil, nil, "(partly traced)"])
    }

    @Test func aColumnOfALookAlikeIsMarked() {
        let callers = ["Opload app via helper", "agent 2", "Opload  agent", "Opload\tapp", "Oploadapp", "my agent",
            "Opload app"]
        let records = callers.enumerated().flatMap { index, name in reads("S", 10 - index, actor: name) }
        let columns = model(nil, records).columns
        #expect(
            columns.map(\.title) == [
                "Opload app via helper (program)", "agent 2 (program)", "Opload  agent (program)",
                "Opload?app (program)", "Oploadapp", "others",
            ])
        #expect(columns[0].help == columns[0].title)
        #expect(columns[0].header.name == "Opload app via helper")
        #expect(columns[0].header.mark == "(program)")
        #expect(columns[4].header.mark == nil)
        // Also among the others.
        #expect(columns[5].help == "Everybody else: my agent, Opload app (program)")
    }

    @Test func theRestIsShownAsNoCallerIs() {
        let callers = ["others", "b", "c", "d", "e", "f", "g"]
        let records = callers.enumerated().flatMap { index, name in reads("S", 10 - index, actor: name) }
        let columns = model(nil, records).columns
        let real = columns[0].header
        let rest = columns[5].header
        let label = CallerLabel(actor: "others", via: nil, context: nil, trace: "traced", pname: "sh")
        #expect(real.name == label.key)
        #expect(!real.isItalic)
        #expect(real.isUppercased)
        #expect(rest.name == "others")
        #expect(rest.isItalic)
        #expect(!rest.isUppercased)
    }

    @Test func callersAreLabelledByCallerLabel() {
        let records = [
            record("A\u{202E}B", "2026-12-30T08:00:00Z", actor: "you"),
            record("A\u{202E}B", "2026-12-30T08:00:01Z", actor: "You"),
            record("A\u{202E}B", "2026-12-30T08:00:02Z", actor: "helper", trace: "partly"),
        ]
        let today = model(nil, records)
        #expect(today.rows[0].name == "A\u{202E}B")
        #expect(today.rows[0].displayName == "A?B")
        let columns = Dictionary(uniqueKeysWithValues: today.columns.map { ($0.title, $0) })
        #expect(columns["you"]?.isPerson == true)
        #expect(columns["You (program)"]?.isPerson == false)
        #expect(columns["helper"]?.isUntraced == true)
        #expect(columns["you"]?.isUntraced == false)
    }

    @Test func yesterdayIsLeftOut() {
        #expect(model(nil, [record("A", "2026-12-29T21:59:00Z")]).rows.isEmpty)
        #expect(model(nil, [record("A", "2026-12-29T22:00:00Z")]).rows.count == 1)
    }
}

@MainActor
@Suite struct TodayModelRouterTests {
    private func check(_ status: String) -> DoctorCheck { DoctorCheck(id: status, status: status, detail: "") }

    @Test func doctorNumberFollowsTheLastChecks() {
        let router = ConsoleRouter()
        #expect(router.doctorNumber == nil)
        router.lastChecks = [check("warn"), check("fail"), check("ok")]
        #expect(router.doctorNumber == 2)
        router.lastChecks = [check("ok")]
        #expect(router.doctorNumber == nil)
    }

    @Test func choosingALaneFiltersTheAuditLog() {
        let router = ConsoleRouter()
        router.showAudit(of: "A\u{202E}B")
        #expect(router.screen == .audit)
        #expect(router.auditFilter == "A\u{202E}B")
    }

    /// The popover's "Open console" changes nothing.
    @Test func theConsoleOpensOnTheCurrentScreen() {
        let router = ConsoleRouter()
        #expect(router.screen == .today)
        router.screen = .doctor
        #expect(router.screen == .doctor)
        #expect(!router.wantsAddSheet)
    }

    @Test func addFromOnePasswordOpensSecretsWithTheSheet() {
        let router = ConsoleRouter()
        router.addFromOnePassword()
        #expect(router.screen == .secrets)
        #expect(router.wantsAddSheet)
    }

    @Test func theLastReadOpensTheAuditLogOfThatSecret() {
        let router = ConsoleRouter()
        let snapshot = AuditSnapshot(records: reads("A", 1), undecodableLines: 0, timeZone: zone)
        router.showLastRead(in: snapshot)
        #expect(router.screen == .audit)
        #expect(router.auditFilter == "A")
    }

    @Test(arguments: ["the side menu", "Show in audit log", "the last read"])
    func everyWayToTheAuditLogListsAllRequests(how: String) {
        let router = ConsoleRouter()
        router.auditShows = .failed
        switch how {
        case "the side menu": router.choose(.audit)
        case "Show in audit log": router.showAudit(of: "A")
        default:
            router.showLastRead(
                in: AuditSnapshot(records: reads("A", 1), undecodableLines: 0, timeZone: zone))
        }
        #expect(router.screen == .audit)
        #expect(router.auditShows == .all)
    }

    // Also when the audit log is the screen already.
    @Test func openingItAgainResetsTheFilter() {
        let router = ConsoleRouter()
        router.showAudit(of: "A")
        router.auditShows = .loaded
        router.showLastRead(in: AuditSnapshot(records: reads("B", 1), undecodableLines: 0, timeZone: zone))
        #expect(router.auditFilter == "B")
        #expect(router.auditShows == .all)
    }

    @Test func choosingAScreenInTheSideMenuDropsTheFilter() {
        let router = ConsoleRouter()
        router.showAudit(of: "A")
        router.choose(.audit)
        #expect(router.auditFilter == "A")
        router.choose(.today)
        router.choose(.audit)
        #expect(router.auditFilter == nil)
        router.addFromOnePassword()
        router.choose(.today)
        #expect(!router.wantsAddSheet)
    }
}

/// What a click on a notification asks of the console.
@MainActor @Suite struct TodayModelNotificationTests {
    private func reader(_ actor: String, trace: String = "traced") -> ReaderKey {
        ReaderKey(
            entry: AuditEntry(
                v: 2, ts: "2026-12-30T09:00:00Z", pid: 1, ppid: 1, pname: "zsh", user: "u", mode: "get",
                actor: actor, trace: trace))
    }

    @Test func aReaderOpensTheAuditLogFilteredToIt() {
        let router = ConsoleRouter()
        router.showAudit(of: "A")
        router.auditShows = .failed
        router.screen = .doctor
        router.wantsAddSheet = true
        #expect(!router.wantsConsole)

        router.openFromNotification(reader("claude").identifier)

        #expect(router.screen == .audit)
        #expect(router.auditReader == reader("claude"))
        #expect(router.auditFilter == nil)
        #expect(router.auditShows == .all)
        #expect(!router.wantsAddSheet)
        #expect(router.wantsConsole)
    }

    @Test(arguments: ["summary", nil])
    func theSummaryOpensItUnfiltered(identifier: String?) {
        let router = ConsoleRouter()
        router.openFromNotification(reader("claude").identifier)
        router.wantsConsole = false
        router.auditShows = .loaded

        router.openFromNotification(identifier)

        #expect(router.screen == .audit)
        #expect(router.auditReader == nil)
        #expect(router.auditFilter == nil)
        #expect(router.auditShows == .all)
        #expect(router.wantsConsole)
    }

    @Test func theSecretAndTheReaderFilterReplaceEachOther() {
        let router = ConsoleRouter()
        router.showAudit(of: "A")
        router.auditReader = reader("claude")
        #expect(router.auditFilter == nil)
        router.auditFilter = "B"
        #expect(router.auditReader == nil)

        router.openFromNotification(reader("claude").identifier)
        router.showAudit(of: "A")
        #expect(router.auditReader == nil)

        router.openFromNotification(reader("claude").identifier)
        router.choose(.today)
        #expect(router.auditReader == nil)
    }
}

@Suite struct TodayModelSidebarTests {
    private func footer(_ state: MonitorState, _ status: AgentStatus?, _ at: Date = now) -> String {
        ConsoleRouter.footer(state: state, status: status, now: at)
    }

    @Test func theAgentsRunningTime() {
        let running = MonitorState.running(pid: 1)
        #expect(footer(running, status([])) == "agent up 9h 34m")
        #expect(footer(.waitingForApproval, status([])) == "agent up 9h 34m")
        #expect(footer(running, status([]), instant("2026-12-30T07:02:30Z")) == "agent up under 1m")
        #expect(footer(running, status([]), instant("2027-01-01T10:02:00Z")) == "agent up 2d 3h")
    }

    @Test func theFooterFollowsTheState() {
        #expect(footer(.notRunning, nil) == "agent not running")
        #expect(footer(.starting, nil) == "agent starting")
        #expect(footer(.incompatible, nil) == "agent needs attention")
        #expect(footer(.failed(code: .internal, message: "x"), status([])) == "agent needs attention")
    }
}

@Suite struct TodayModelBannerTests {
    private func banner(
        _ state: MonitorState, error: ActionError? = nil, status: AgentStatus? = nil, needsRestart: Bool = false
    ) -> ConsoleBanner? {
        ConsoleBanner(
            state: state,
            popover: PopoverModel(
                state: state, status: status,
                snapshot: AuditSnapshot(records: [], undecodableLines: 0, timeZone: zone), now: now,
                offeredAction: .restartAgent, needsRestart: needsRestart, lastActionError: error),
            lastActionError: error, status: status)
    }

    @Test func theStatesThatNeedOne() {
        #expect(banner(.notRunning) == nil)
        #expect(banner(.starting) == nil)
        #expect(banner(.running(pid: 1)) == nil)
        #expect(banner(.incompatible)?.title == "Restart the agent")
        #expect(banner(.incompatible)?.button?.action == .restartAgent)
        #expect(banner(.waitingForApproval)?.title == "Approve if 1Password asks")
        #expect(banner(.failed(code: .internal, message: "boom"))?.subtitle == "boom")
    }

    @Test func aProfileThatCannotBeReadShowsItsText() {
        var broken = status([])
        broken.profileError = "line 3: no '='"
        broken.profileErrorCode = .badProfile
        #expect(banner(.running(pid: 1), status: broken)?.errorLine == "line 3: no '='")
        broken.profileErrorCode = .emptyProfile
        #expect(banner(.running(pid: 1), status: broken) == nil)
    }

    @Test func theLockWatchWarning() {
        let warned = banner(.running(pid: 1), status: status([]), needsRestart: true)
        #expect(warned?.warning == "Screen lock is not being watched")
        #expect(warned?.title == nil)
        #expect(warned?.errorLine == nil)
        let both = banner(.waitingForApproval, status: status([]), needsRestart: true)
        #expect(both?.warning != nil)
        #expect(both?.title == "Approve if 1Password asks")
    }

    private static let signedOut =
        "1Password did not approve. Close any 1Password prompt that is still open, then try again."

    @Test func notSignedInCarriesNoButton() {
        let shown = banner(
            .running(pid: 1), error: ActionError(code: .notSignedIn, message: "not signed in"), status: status([]))
        #expect(shown?.errorLine == Self.signedOut)
        #expect(shown?.errorDetail == "not signed in")
        #expect(shown?.hint == nil)
        #expect(shown?.button == nil)
    }

    @Test func anOpenPromptIsSaidAboveTheScreensAndLoadIsNotOffered() {
        var running = status([])
        running.promptOpen = true
        let shown = banner(.running(pid: 1), error: nil, status: running)
        #expect(shown?.title == "1Password is still asking")
        #expect(shown?.subtitle == "Close the remaining 1Password prompt to continue.")
        #expect(shown?.button == nil)
        #expect(shown?.showsCancel == false)
        #expect(TodayModel.mainButton(for: nil, promptOpen: true) == nil)
    }

    @Test func aMissingAppIsASentenceWithTheMessageAsDetail() {
        let shown = banner(.failed(code: .appMissing, message: "op not found"))
        #expect(shown?.subtitle == "Opload cannot find the 1Password app in Applications.")
        #expect(shown?.subtitleDetail == "op not found")
    }

    @Test func aFailedOpKeepsItsMessage() {
        let shown = banner(
            .running(pid: 1), error: ActionError(code: .opFailed, message: "[ERROR] 500"), status: status([]))
        #expect(shown?.errorLine == "[ERROR] 500")
        #expect(shown?.errorDetail == nil)
        #expect(shown?.button == nil)
    }

    @Test func theWaitingBannerIsThePopovers() {
        var waiting = status([])
        waiting.fetching = Fetching(since: loaded, kind: "load", actor: "claude")
        let shown = banner(.waitingForApproval, status: waiting)
        #expect(shown?.title == "Approve if 1Password asks")
        #expect(shown?.subtitle == nil)
        #expect(shown?.footer == .asked(caller: "claude"))
        #expect(shown?.button == nil)
    }

    @Test func aFailedActionShowsAlsoWhenItWasForgotten() {
        let failed = banner(.running(pid: 1), error: ActionError(code: .opFailed, message: "op failed"))
        #expect(failed?.title == nil)
        #expect(failed?.errorLine == "op failed")
        // The monitor records none for the app's own clear.
        #expect(
            banner(.running(pid: 1), error: ActionError(code: .cleared, message: "cleared"))?.errorLine
                == "This was stopped because secrets were forgotten or removed meanwhile, so no value was given "
                + "out. Try again.")
    }
}

// The count is of every value the agent holds, listed in this profile or not.
@Test(arguments: [
    (0, false, true, ""),
    (2, false, false, " 2 values of other entries are in memory."),
    (1, false, false, " 1 value of other entries is in memory."),
    (2, true, false, ""),
    (nil, false, true, ""),
    (nil, true, false, ""),
] as [(Int?, Bool, Bool, String)])
func whatThereIsToForgetWithACount(count: Int?, profileHeld: Bool, nothing: Bool, added: String) {
    var counted = status([profileHeld ? entry("A") : entry("A", cachedAt: nil)])
    var plain = counted
    counted.cachedValues = count
    plain.cachedValues = nil

    #expect(TodayModel.holdsNothing(counted) == nothing)
    #expect(model(counted).sentence == model(plain).sentence + added)
}

// The agent counts a value until it drops it, some time after it expired.
@Test func anExpiredValueOfThisProfileIsNoOtherEntrys() {
    var expired = status([entry("A", fresh: false), entry("B", fresh: false)])
    expired.cachedValues = 2
    #expect(expired.otherValuesText == nil)
    expired.cachedValues = 3
    #expect(expired.otherValuesText == "1 value of other entries is in memory.")
}

// MARK: - The main button and the header

@Suite struct TodayModelLoadButtonTests {
    private static let cases: [(String, AgentStatus?, TodayModel.MainButton?)] = [
        ("all fresh", status([entry("A"), entry("B")]), nil),
        ("one expired", status([entry("A"), entry("B", fresh: false)]), .load),
        ("one failed", status([entry("A"), entry("B", cachedAt: nil, lastError: "gone")]), .load),
        ("one fresh with an error", status([entry("A", lastError: "could not reload")]), nil),
        ("nothing loaded", status([entry("A", cachedAt: nil)]), .load),
        ("no agent", nil, .load),
        ("no entries", emptyProfile, .addFromOnePassword),
    ]

    private static var emptyProfile: AgentStatus {
        var empty = status([])
        empty.profileError = "the profile has no entries"
        empty.profileErrorCode = .emptyProfile
        return empty
    }

    @Test(arguments: cases.indices)
    func loadIsOfferedOnlyWhereSomethingIsMissing(index: Int) {
        let (name, status, button) = Self.cases[index]
        #expect(model(status).mainButton == button, "\(name)")
        #expect(TodayModel.mainButton(for: status) == button, "\(name)")
    }

    @Test func noProfileAlsoOffersTheAddSheet() {
        var none = status([])
        none.profileErrorCode = .noProfile
        #expect(model(none).mainButton == .addFromOnePassword)
    }
}

@Suite struct TodayModelHeldSinceTests {
    /// 22:10 local yesterday.
    private let evening = "2026-12-29T20:10:00Z"

    @Test func valuesFromYesterdayAreSaid() {
        let held = status([entry("B", cachedAt: "2026-12-29T21:00:00Z"), entry("A", cachedAt: evening)])
        #expect(model(held).sentence == "Loaded yesterday at 22:10.")
        #expect(model(held, [load("A", evening)]).sentence == "Loaded yesterday at 22:10.")
    }

    @Test func anOlderDayIsNamed() {
        let held = status([entry("A", cachedAt: "2026-12-27T20:10:00Z")])
        #expect(model(held).sentence == "Loaded on 27 Dec at 22:10.")
    }

    @Test func aFailedAttemptOfTodayStaysSaid() {
        let held = status([entry("A", cachedAt: evening)])
        #expect(
            model(held, [failedLoad("B", "2026-12-30T07:30:00Z")]).sentence
                == "Loaded yesterday at 22:10. The last attempt failed at 09:30.")
    }

    @Test func onlyHeldValuesOfAnEarlierDayCount() {
        // Loaded today, and an expired one of yesterday.
        let expired = status([entry("A", cachedAt: evening, fresh: false), entry("B")])
        #expect(model(expired).sentence == "Nothing loaded yet today.")
        // A load of today is what the header says.
        let both = status([entry("A", cachedAt: evening), entry("B")])
        #expect(model(both, [load("B", loaded)]).sentence == "No reads answered from memory yet. Last loaded at 09:02.")
    }

    @Test func aFailedLaneShowsTheSentenceForItsCode() {
        var locked = entry("A", cachedAt: nil, lastError: "op said something else")
        locked.lastErrorCode = .locked
        var failed = entry("B", cachedAt: nil, lastError: "[ERROR] 500\nagain")
        failed.lastErrorCode = .opFailed
        let lanes = model(status([locked, failed])).lanes
        let sentence = "The Mac's screen is locked, so no secret was given out. Unlock it and try again."
        #expect(lanes[0].note == sentence)
        #expect(lanes[0].noteDetail == "op said something else")
        #expect(lanes[0].sentence == "A, failed: \(sentence)")
        #expect(lanes[1].note == "[ERROR] 500 again")
        #expect(lanes[1].noteDetail == nil)
    }
}
