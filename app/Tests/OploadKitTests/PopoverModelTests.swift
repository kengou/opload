// What the popover shows in each state, from fixed data and a fixed clock.
import Foundation
import Testing

@testable import OploadKit

private let utc = TimeZone(identifier: "UTC")!

private func instant(_ text: String) -> Date {
    RFC3339.date(from: text)!
}

/// 14 h 26 min before the entries below are forgotten.
private let now = instant("2026-12-30T18:36:00Z")

private func held(_ name: String, fresh: Bool = true) -> EntryStatus {
    EntryStatus(
        name: name, fresh: fresh, vault: "v", cachedAt: "2026-12-30T09:02:00Z",
        expiresAt: "2026-12-31T09:02:00Z")
}

private func failed(_ name: String) -> EntryStatus {
    EntryStatus(name: name, fresh: false, vault: "v", lastError: "no such item")
}

private func read(_ ts: String, _ name: String, actor: String = "claude", trace: String? = "traced") -> AuditRecord {
    let entry = AuditEntry(
        v: 2, ts: ts, pid: 1, ppid: 1, pname: "sh", user: "u", mode: "get", item: name, cached: true,
        actor: actor, trace: trace)
    return AuditRecord(entry: entry, date: instant(ts))
}

private func snapshot(_ records: [AuditRecord] = []) -> AuditSnapshot {
    AuditSnapshot(records: records, undecodableLines: 0, timeZone: utc)
}

private func status(
    entries: [EntryStatus] = [], fetching: Fetching? = nil, ttl: Int = 86_400, clearOn: String = "off",
    profileError: String? = nil, profileErrorCode: AgentErrorCode? = nil
) -> AgentStatus {
    var status = FakeTransport.status(
        entries: entries, fetching: fetching, clearOn: clearOn, profileError: profileError,
        profileErrorCode: profileErrorCode)
    status.ttlSeconds = ttl
    return status
}

private func fetching(actor: String?, via: String? = nil, kind: String = "load") -> Fetching {
    Fetching(since: "2026-12-30T18:35:00Z", kind: kind, actor: actor, via: via)
}

private func failure(_ code: String, _ message: String) -> MonitorState {
    .failed(code: AgentErrorCode(rawValue: code), message: message)
}

@Suite struct PopoverModelTests {
    @Test func nothingLoadedWithoutAnAgent() {
        let model = PopoverModel(state: .notRunning, status: nil, snapshot: snapshot(), now: now)
        #expect(model.title == "Load secrets")
        // Nothing about how long: the agent has not answered.
        #expect(model.subtitle == "Approve if 1Password asks")
        #expect(model.footer == nil)
        #expect(model.missing == nil)
        #expect(model.controls == [.load(enabled: true)])
        #expect(model.button == nil)
        #expect(model.strip == nil)
        #expect(!model.showsCancel)
        #expect(model.warning == nil)
        #expect(model.errorLine == nil)
    }

    @Test(arguments: [
        (86_400, "24 hours"), (129_600, "36 hours"), (3600, "1 hour"), (1800, "30 minutes"), (5400, "1h 30m"), (60, "1 minute"),
        (0, "24 hours"),
    ])
    func keptTimeComesFromTheAgent(ttl: Int, text: String) {
        let model = PopoverModel(state: .running(pid: 1), status: status(ttl: ttl), snapshot: snapshot(), now: now)
        #expect(model.subtitle == "Kept \(text). Approve if 1Password asks")
    }

    @Test func nothingPromisesAFingerprint() {
        let states: [(MonitorState, AgentStatus?, OfferedAction?)] = [
            (.notRunning, nil, nil), (.running(pid: 1), status(), nil),
            (.waitingForApproval, status(fetching: fetching(actor: "claude")), nil),
            (failure("app_missing", "x"), nil, .tryAgain),
        ]
        for (state, status, offered) in states {
            let model = PopoverModel(
                state: state, status: status, snapshot: snapshot(), now: now, offeredAction: offered)
            let label = PopoverModel.menuBarLabel(state: state, status: status)
            for text in [model.title, model.subtitle, model.waitingHelp, label].compactMap({ $0 }) {
                #expect(!text.lowercased().contains("fingerprint"), "\(text)")
                #expect(!text.contains("Touch ID"), "\(text)")
            }
        }
    }

    @Test func startingAndLoadingDisableTheButton() {
        let starting = PopoverModel(state: .starting, status: nil, snapshot: snapshot(), now: now)
        #expect(starting.title == "Starting")
        #expect(starting.subtitle == "The agent is starting")
        #expect(starting.controls == [.load(enabled: false)])

        let loading = PopoverModel(
            state: .running(pid: 1), status: status(), snapshot: snapshot(), now: now, isLoading: true)
        #expect(loading.controls == [.load(enabled: false)])
    }

    @Test func waitingForAnotherCaller() {
        let waiting = status(fetching: fetching(actor: "claude"))
        let model = PopoverModel(
            state: .waitingForApproval, status: waiting, snapshot: snapshot(), now: now, canCancel: true,
            isLoading: true)
        #expect(model.title == "Approve if 1Password asks")
        #expect(model.waitingHelp == "Approve if 1Password asks")
        #expect(model.titleTone == .waiting)
        #expect(model.subtitle == nil)
        #expect(model.footer == .asked(caller: "claude"))
        #expect(model.showsCancel)
        #expect(model.controls == [.waiting])
        #expect(model.strip == nil)
    }

    @Test func cancelFollowsTheMonitorOnly() {
        let waiting = status(entries: [held("A")], fetching: fetching(actor: "claude"))
        let model = PopoverModel(
            state: .waitingForApproval, status: waiting, snapshot: snapshot(), now: now, canCancel: false)
        #expect(!model.showsCancel)
        // What is loaded can still be forgotten.
        #expect(model.controls == [.waiting, .clear])
    }

    // Cancel is not offered for another profile's values: forgetting them is.
    @Test func forgettingStaysInReachWhileOnlyOtherProfilesHoldValues() {
        var waiting = status(fetching: fetching(actor: "claude"))
        waiting.cachedValues = 2
        let model = PopoverModel(
            state: .waitingForApproval, status: waiting, snapshot: snapshot(), now: now, canCancel: false)
        #expect(!model.showsCancel)
        #expect(model.controls == [.waiting, .clear])

        waiting.cachedValues = 0
        let none = PopoverModel(
            state: .waitingForApproval, status: waiting, snapshot: snapshot(), now: now, canCancel: true)
        #expect(none.controls == [.waiting])
    }

    // A first add waits for 1Password while there is no profile yet.
    @Test(arguments: [AgentErrorCode.noProfile, .emptyProfile])
    func aMissingProfileIsNoErrorWhileWaiting(code: AgentErrorCode) {
        let waiting = status(fetching: fetching(actor: "Opload"), profileError: "no profile", profileErrorCode: code)
        let model = PopoverModel(state: .waitingForApproval, status: waiting, snapshot: snapshot(), now: now)
        #expect(model.errorLine == nil)

        let bad = status(
            fetching: fetching(actor: "Opload"), profileError: "line 3: bad", profileErrorCode: .badProfile)
        let shown = PopoverModel(state: .waitingForApproval, status: bad, snapshot: snapshot(), now: now)
        #expect(shown.errorLine == "line 3: bad")
    }

    @Test(arguments: [
        (0, [held("A")], [PopoverModel.Control](), nil),
        (0, [], [.load(enabled: true)], "none"),
        (1, [], [.load(enabled: true), .clear], "1 value of other entries is in memory."),
        (2, [], [.load(enabled: true), .clear], "2 values of other entries are in memory."),
        (2, [failed("B")], [.load(enabled: true), .clear], "2 values of other entries are in memory. 1 failed."),
        (2, [held("A")], [.clear], nil),
        (nil, [], [.load(enabled: true)], "none"),
        (nil, [held("A")], [.clear], nil),
        (nil, [held("A", fresh: false)], [.load(enabled: true)], "none"),
    ] as [(Int?, [EntryStatus], [PopoverModel.Control], String?)])
    func clearFollowsTheCountOfAllValues(
        count: Int?, entries: [EntryStatus], controls: [PopoverModel.Control], note: String?
    ) {
        var running = status(entries: entries)
        running.cachedValues = count
        let model = PopoverModel(state: .running(pid: 1), status: running, snapshot: snapshot(), now: now)
        // With a count of 0 and a fresh entry there is nothing to forget.
        #expect(model.controls == (count == 0 && !entries.isEmpty ? [] : controls))
        if let note { #expect(model.footer == (note == "none" ? nil : .note(note))) }
    }

    // Such as a profile that was emptied after its values were loaded.
    @Test func forgettingStaysInReachWithoutAProfileEntry() {
        var empty = status(profileError: "no profile", profileErrorCode: .emptyProfile)
        empty.cachedValues = 2
        let model = PopoverModel(
            state: .running(pid: 1), status: empty, snapshot: snapshot(), now: now, route: .addFromOnePassword)
        #expect(model.button?.action == .addFromOnePassword)
        #expect(model.controls == [.clear])
        #expect(model.footer == .note("2 values of other entries are in memory."))
    }

    @Test(arguments: [
        ("Opload", nil, PopoverModel.Footer.note("You asked to load secrets")),
        ("Opload", "release.sh", .asked(caller: "Opload via release.sh")),
        ("you", "release.sh", .asked(caller: "you via release.sh")),
        ("Opload (program)", nil, .asked(caller: "Opload (program)")),
        (nil, nil, .asked(caller: "unknown")),
        ("claude", "Opload app", .asked(caller: "claude via Opload app (program)")),
        ("agent", "x.sh", .asked(caller: "agent (program) via x.sh")),
    ] as [(String?, String?, PopoverModel.Footer)])
    func whoAsked(actor: String?, via: String?, footer: PopoverModel.Footer) {
        let waiting = status(fetching: fetching(actor: actor, via: via))
        let model = PopoverModel(
            state: .waitingForApproval, status: waiting, snapshot: snapshot(), now: now, isLoading: true)
        #expect(model.footer == footer)
    }

    @Test(arguments: [
        // The same name, but this app has no request of that kind out.
        ("Opload", "load", false, [], PopoverModel.Footer.note("A program named Opload asked for a secret")),
        ("Opload", "load", false, ["vaults"], .note("A program named Opload asked for a secret")),
        ("Opload", "vaults", false, [], .note("A program named Opload asked for a secret")),
        ("Opload", "vaults", false, ["doctor"], .note("A program named Opload asked for a secret")),
        ("Opload", "items", true, [], .note("A program named Opload asked for a secret")),
        ("Opload", "fields", false, ["vaults", "items"], .note("A program named Opload asked for a secret")),
        ("Opload", "doctor", false, [], .note("A program named Opload asked for a secret")),
        ("Opload", "doctor", false, ["add"], .note("A program named Opload asked for a secret")),
        ("oPLOAD", "load", true, ["load"], .note("A program named Opload asked for a secret")),
        ("Opload app", "vaults", true, ["vaults"], .asked(caller: "Opload app (program)")),
        ("Opload app via helper", "load", true, [], .asked(caller: "Opload app via helper (program)")),
        ("agent 2", "load", false, [], .asked(caller: "agent 2 (program)")),
        ("Opload  agent", "load", false, [], .asked(caller: "Opload  agent (program)")),
        ("Opload  app", "vaults", false, ["vaults"], .asked(caller: "Opload  app (program)")),
        ("my agent", "load", false, [], .asked(caller: "my agent")),
        ("Oploadapp", "load", false, [], .asked(caller: "Oploadapp")),
        ("Opload", "load", true, [], .note("You asked to load secrets")),
        ("Opload", "vaults", false, ["vaults"], .note("You are choosing a secret from 1Password")),
        ("Opload", "items", false, ["items"], .note("You are choosing a secret from 1Password")),
        ("Opload", "fields", false, ["fields", "doctor"], .note("You are choosing a secret from 1Password")),
        ("Opload", "add", false, ["add"], .note("You are choosing a secret from 1Password")),
        ("Opload", "doctor", false, ["doctor"], .note("Opload is checking 1Password")),
        ("claude", "vaults", true, ["vaults"], .asked(caller: "claude")),
        ("claude", "load", true, [], .asked(caller: "claude")),
    ] as [(String, String, Bool, Set<String>, PopoverModel.Footer)])
    func whatIsWaiting(actor: String, kind: String, isLoading: Bool, out: Set<String>, footer: PopoverModel.Footer) {
        let waiting = status(fetching: fetching(actor: actor, kind: kind))
        let model = PopoverModel(
            state: .waitingForApproval, status: waiting, snapshot: snapshot(), now: now, isLoading: isLoading,
            ownRequests: out)
        #expect(model.footer == footer)
    }

    @Test(arguments: [
        ("2026-12-30T17:00:00Z", "1 h ago"),
        ("2026-12-29T19:00:00Z", "23 h ago"),
        ("2026-12-29T18:00:00Z", "1 day ago"),
        ("2026-12-27T12:00:00Z", "3 days ago"),
    ])
    func oldReads(at: String, ago: String) {
        var entry = held("A")
        entry.cachedAt = "2026-12-27T00:00:00Z"
        let model = PopoverModel(
            state: .running(pid: 1), status: status(entries: [entry]), snapshot: snapshot([read(at, "A")]),
            now: now)
        #expect(model.footer == .lastRead(caller: "claude", name: "A", ago: ago, untraced: false))
    }

    @Test func loaded() throws {
        var reads = (0..<85).map { read("2026-12-30T10:\(String(format: "%02d", $0 % 60)):00Z", "A") }
        reads.append(read("2026-12-30T18:34:00Z", "GITLAB_TOKEN"))
        // Before the load: neither counted nor the last one.
        reads.insert(read("2026-12-30T08:00:00Z", "OLD"), at: 0)
        let model = PopoverModel(
            state: .running(pid: 1), status: status(entries: [held("GITLAB_TOKEN"), held("A")]),
            snapshot: snapshot(reads), now: now)

        #expect(model.title == "Loaded")
        #expect(model.titleTone == .accent)
        #expect(model.subtitle == "Forgets in 14h 26m")
        #expect(model.controls == [.clear])
        let strip = try #require(model.strip)
        #expect(strip.loadedLabel == "loaded 09:02")
        #expect(strip.readsLabel == "86 reads so far")
        #expect(strip.forgottenLabel == "forgets 09:02 tomorrow")
        #expect(strip.marks.count == 86)
        #expect(abs(strip.now - 0.3986) < 0.001)
        #expect(strip.sentence == "Loaded at 09:02, read 86 times since, forgets at 09:02 tomorrow")
        #expect(
            model.footer
                == .lastRead(caller: "claude", name: "GITLAB_TOKEN", ago: "2 min ago", untraced: false))
    }

    @Test func oneReadAndNoRead() throws {
        let one = PopoverModel(
            state: .running(pid: 1), status: status(entries: [held("A")]),
            snapshot: snapshot([read("2026-12-30T18:35:30Z", "A", actor: "make", trace: "partly")]), now: now)
        #expect(one.strip?.readsLabel == "1 read so far")
        #expect(one.strip?.forgottenLabel == "forgets 09:02 tomorrow")
        #expect(one.strip?.sentence.contains("read 1 time since") == true)
        #expect(one.footer == .lastRead(caller: "make", name: "A", ago: "just now", untraced: true))

        let none = PopoverModel(
            state: .running(pid: 1), status: status(entries: [held("A")]), snapshot: snapshot(), now: now)
        #expect(none.strip?.readsLabel == "0 reads so far")
        #expect(none.footer == .note("No reads yet"))
    }

    @Test(arguments: [
        ("2026-12-31T09:01:30Z", "Forgets in under a minute"),
        ("2026-12-31T08:30:00Z", "Forgets in 32m"),
        ("2026-12-30T09:02:00Z", "Forgets in 24h 0m"),
        ("2026-12-30T07:00:00Z", "Forgets in 1d 2h"),
        ("2026-12-28T09:02:00Z", "Forgets in 3d 0h"),
        // `fresh` decides what is loaded, also after `expires_at`.
        ("2026-12-31T10:00:00Z", "Forgets in under a minute"),
    ])
    func timeLeft(at: String, subtitle: String) {
        let model = PopoverModel(
            state: .running(pid: 1), status: status(entries: [held("A")]), snapshot: snapshot(), now: instant(at))
        #expect(model.title == "Loaded")
        #expect(model.subtitle == subtitle)
    }

    private static func expiring(_ name: String, _ expiresAt: String, fresh: Bool = true) -> EntryStatus {
        EntryStatus(name: name, fresh: fresh, vault: "v", cachedAt: "2026-12-30T09:02:00Z", expiresAt: expiresAt)
    }

    // 5 minutes and 14 hours from `now`.
    private static let soon = "2026-12-30T18:41:00Z"
    private static let late = "2026-12-31T08:36:00Z"

    @Test func theNextExpiryIsNamed() throws {
        var brokenRefresh = Self.expiring("A", Self.soon)
        brokenRefresh.lastError = "no such item"
        let model = PopoverModel(
            state: .running(pid: 1), status: status(entries: [Self.expiring("B", Self.late), brokenRefresh]),
            snapshot: snapshot(), now: now)
        #expect(model.subtitle == "Next one forgets in 5m")
        let strip = try #require(model.strip)
        #expect(strip.forgottenLabel == "last expiry 08:36 tomorrow")
        #expect(strip.sentence == "Loaded at 09:02, read 0 times since, last expiry at 08:36 tomorrow")
    }

    // Within a minute of each other they are one time.
    @Test(arguments: [("2026-12-30T18:41:00Z", false), ("2026-12-30T18:42:00Z", false), ("2026-12-30T18:42:01Z", true)])
    func expiriesWithinAMinuteAreOne(second: String, differ: Bool) throws {
        let model = PopoverModel(
            state: .running(pid: 1),
            status: status(entries: [Self.expiring("A", Self.soon), Self.expiring("B", second)]),
            snapshot: snapshot(), now: now)
        #expect(model.subtitle == (differ ? "Next one forgets in 5m" : "Forgets in 5m"))
        #expect(try #require(model.strip).forgottenLabel.hasPrefix(differ ? "last expiry " : "forgets "))
    }

    // Expired and failed entries are not loaded: they have no countdown.
    @Test func onlyWhatIsLoadedCounts() throws {
        let gone = Self.expiring("A", "2026-12-30T10:00:00Z", fresh: false)
        let model = PopoverModel(
            state: .running(pid: 1),
            status: status(entries: [gone, failed("B"), Self.expiring("C", Self.late)]), snapshot: snapshot(), now: now)
        #expect(model.subtitle == "Forgets in 14h 0m")
        #expect(try #require(model.strip).forgottenLabel == "forgets 08:36 tomorrow")

        let none = PopoverModel(
            state: .running(pid: 1), status: status(entries: [gone, failed("B")]), snapshot: snapshot(), now: now)
        #expect(none.subtitle?.contains("orgets in") != true)
        #expect(none.strip == nil)
    }

    @Test func aLoadedEntryWithoutAnExpiryHasNoCountdown() {
        let entry = EntryStatus(name: "A", fresh: true, vault: "v")
        let model = PopoverModel(
            state: .running(pid: 1), status: status(entries: [entry]), snapshot: snapshot(), now: now)
        #expect(model.subtitle == nil)
    }

    @Test func staleValuesAreNotLoaded() {
        let model = PopoverModel(
            state: .running(pid: 1), status: status(entries: [held("A", fresh: false)]), snapshot: snapshot(),
            now: now)
        #expect(model.title == "Load secrets")
        #expect(model.strip == nil)
    }

    @Test func someFailed() {
        let entries = [held("A"), failed("B"), held("C")]
        let model = PopoverModel(
            state: .running(pid: 1), status: status(entries: entries), snapshot: snapshot(), now: now)
        #expect(model.title == "Loaded")
        #expect(model.titleTone == .accent)
        #expect(model.controls == [.clear])
        #expect(
            model.missing
                == .init(text: "B could not be loaded", tone: .waiting, showsShow: true, canLoad: true))

        let none = PopoverModel(
            state: .running(pid: 1), status: status(entries: [failed("B"), failed("C")]), snapshot: snapshot(),
            now: now)
        #expect(none.title == "Load secrets")
        #expect(none.footer == .note("2 failed"))
        #expect(none.missing == nil)
    }

    @Test(arguments: [AgentErrorCode.noProfile, .emptyProfile])
    func noSecretsYet(code: AgentErrorCode) {
        let empty = status(profileError: "no profile at /x", profileErrorCode: code)
        let model = PopoverModel(
            state: .running(pid: 1), status: empty, snapshot: snapshot(), now: now, route: .addFromOnePassword)
        #expect(model.title == "No secrets yet")
        #expect(model.subtitle == "Add your first secret from 1Password")
        #expect(model.subtitleDetail == "no profile at /x")
        #expect(model.errorLine == nil)
        #expect(model.button == .init(label: "Add from 1Password", action: .addFromOnePassword))
        #expect(model.controls.isEmpty)
        #expect(model.footer == nil)
    }

    // Such as a load that found no profile: that is where a new setup stands.
    @Test(arguments: [AgentErrorCode.noProfile, .emptyProfile])
    func aLoadWithoutAProfileShowsNoErrorLine(code: AgentErrorCode) {
        let empty = status(profileError: "no profile at /x; run opload init", profileErrorCode: code)
        let model = PopoverModel(
            state: .running(pid: 1), status: empty, snapshot: snapshot(), now: now, route: .addFromOnePassword,
            lastActionError: ActionError(code: code, message: "no profile at /x; run opload init"))
        #expect(model.subtitle == "Add your first secret from 1Password")
        #expect(model.errorLine == nil)
        #expect(
            ConsoleBanner(
                state: .running(pid: 1), popover: model,
                lastActionError: ActionError(code: code, message: "x"), status: empty) == nil)
    }

    @Test func otherProfileErrorsAreShownAsText() {
        let bad = status(profileError: "line 3:\nbad reference", profileErrorCode: .badProfile)
        let model = PopoverModel(state: .running(pid: 1), status: bad, snapshot: snapshot(), now: now)
        #expect(model.title == "The profile cannot be read")
        #expect(model.errorLine == "line 3: bad reference")
        // In place of `Load secrets`.
        #expect(model.button == .init(label: "Show profile in Finder", action: .showProfile))
        #expect(model.controls.isEmpty)
        #expect(model.subtitle == nil)
    }

    @Test func anUnreadableProfileStillOffersToForget() {
        var bad = status(profileError: "line 3: bad", profileErrorCode: .badProfile)
        bad.cachedValues = 2
        let model = PopoverModel(state: .running(pid: 1), status: bad, snapshot: snapshot(), now: now)
        #expect(model.controls == [.clear])
        #expect(model.button?.action == .showProfile)
    }

    @Test func incompatibleAgent() {
        let model = PopoverModel(
            state: .incompatible, status: nil, snapshot: snapshot(), now: now, offeredAction: .restartAgent)
        #expect(model.title == "Restart the agent")
        #expect(model.titleTone == .failure)
        #expect(model.subtitle == "It is from another Opload version")
        #expect(model.button == .init(label: "Restart agent", action: .restartAgent))
        #expect(model.controls.isEmpty)
    }

    @Test func otherStartFailures() {
        let model = PopoverModel(
            state: failure("app_missing", "op not found"), status: nil, snapshot: snapshot(), now: now,
            offeredAction: .tryAgain)
        #expect(model.title == "The agent did not start")
        #expect(model.titleTone == .failure)
        #expect(model.subtitle == "Opload cannot find the 1Password app in Applications.")
        #expect(model.subtitleDetail == "op not found")
        #expect(model.button == .init(label: "Try again", action: .tryAgain))

        let other = PopoverModel(
            state: failure("bad_settings", "agent.env: line 2"), status: nil, snapshot: snapshot(), now: now,
            offeredAction: .tryAgain)
        #expect(other.subtitle == "agent.env: line 2")
        #expect(other.subtitleDetail == nil)
    }

    private static let signedOut =
        "1Password did not approve. Close any 1Password prompt that is still open, then try again."

    @Test func notSignedIn() {
        let model = PopoverModel(
            state: .running(pid: 1), status: status(), snapshot: snapshot(), now: now,
            lastActionError: ActionError(code: .notSignedIn, message: "not signed in\nrun `op signin`"))
        #expect(model.errorLine == Self.signedOut)
        #expect(model.errorDetail == "not signed in run `op signin`")
        #expect(model.errorHint == nil)
        #expect(model.errorButton == nil)
    }

    private static let openPrompt = "Close the remaining 1Password prompt to continue."

    @Test(arguments: [(true, "Loading cancelled"), (false, "1Password is still asking")])
    func anOpenPromptOffersNoLoad(cancelled: Bool, title: String) {
        var running = status(entries: [held("A", fresh: false)])
        running.promptOpen = true
        let model = PopoverModel(
            state: .running(pid: 1), status: running, snapshot: snapshot(), now: now, canCancel: true,
            loadWasCancelled: cancelled)
        #expect(model.title == title)
        #expect(model.titleTone == .waiting)
        #expect(model.subtitle == Self.openPrompt)
        #expect(model.controls.isEmpty)
        #expect(model.button == nil)
        #expect(!model.showsCancel)
        #expect(model.blockedLine == nil)
    }

    @Test func anOpenPromptKeepsWhatIsLoadedAndForget() {
        var running = status(entries: [held("A"), failed("B")])
        running.promptOpen = true
        let model = PopoverModel(state: .running(pid: 1), status: running, snapshot: snapshot(), now: now)
        #expect(model.title == "Loaded")
        #expect(model.blockedLine == Self.openPrompt)
        #expect(model.controls == [.clear])
        #expect(model.missing?.offersLoad == false)
    }

    @Test func anOpenPromptOffersNoAddEither() {
        var running = status(profileErrorCode: .emptyProfile)
        running.promptOpen = true
        let model = PopoverModel(
            state: .running(pid: 1), status: running, snapshot: snapshot(), now: now, route: .addFromOnePassword)
        #expect(model.button == nil)
        #expect(model.controls.isEmpty)
    }

    @Test(arguments: [
        ([failed("DB_PASSWORD"), held("A")], "DB_PASSWORD could not be loaded", PopoverModel.Tone.waiting, true),
        (
            [failed("B"), held("A"), failed("C"), failed("D"), held("E", fresh: false)],
            "3 secrets could not be loaded", .waiting, true
        ),
        ([held("A"), held("B", fresh: false)], "1 secret is not loaded", .plain, false),
        ([held("A"), held("B", fresh: false), held("C", fresh: false)], "2 secrets are not loaded", .plain, false),
        ([failed("a\u{202E}b"), held("A")], "a?b could not be loaded", .waiting, true),
        (
            [failed(String(repeating: "x", count: 200)), held("A")],
            String(repeating: "x", count: 64) + " could not be loaded", .waiting, true
        ),
    ] as [([EntryStatus], String, PopoverModel.Tone, Bool)])
    func whatIsNotLoaded(entries: [EntryStatus], text: String, tone: PopoverModel.Tone, show: Bool) {
        let model = PopoverModel(
            state: .running(pid: 1), status: status(entries: entries), snapshot: snapshot(), now: now)
        #expect(model.title == "Loaded")
        #expect(model.missing == .init(text: text, tone: tone, showsShow: show, canLoad: true))

        let loading = PopoverModel(
            state: .running(pid: 1), status: status(entries: entries), snapshot: snapshot(), now: now, isLoading: true)
        #expect(loading.missing?.canLoad == false)
    }

    @Test func everythingFreshNeedsNoLine() {
        // A refresh that failed leaves the value fresh.
        var stale = held("B")
        stale.lastError = "no such item"
        let model = PopoverModel(
            state: .running(pid: 1), status: status(entries: [held("A"), stale]), snapshot: snapshot(), now: now)
        #expect(model.missing == nil)
    }

    @Test func lockWatchWarning() {
        let model = PopoverModel(
            state: .running(pid: 1), status: status(entries: [held("A")]), snapshot: snapshot(), now: now,
            needsRestart: true)
        #expect(model.warning == "Screen lock is not being watched")
        #expect(model.title == "Loaded")
    }

    @Test func theLastActionErrorIsOneLine() {
        let error = ActionError(code: .opFailed, message: "op failed\nop said: no")
        let model = PopoverModel(
            state: .running(pid: 1), status: status(), snapshot: snapshot(), now: now, lastActionError: error)
        #expect(model.errorLine == "op failed op said: no")
        #expect(model.errorDetail == nil)
        #expect(model.errorButton == nil)

        // The monitor records none for the app's own clear.
        let cleared = PopoverModel(
            state: .running(pid: 1), status: status(), snapshot: snapshot(), now: now,
            lastActionError: ActionError(code: .cleared, message: "cleared while loading"))
        #expect(
            cleared.errorLine
                == "This was stopped because secrets were forgotten or removed meanwhile, so no value was given "
                + "out. Try again.")
    }

    @Test(arguments: [
        ("Opload app via helper", nil, "Opload app via helper (program)"),
        ("agent 2", nil, "agent 2 (program)"),
        ("Opload  agent", nil, "Opload  agent (program)"),
        ("you", "Opload app", "you via Opload app (program)"),
        ("my agent", "Oploadapp", "my agent via Oploadapp"),
    ] as [(String, String?, String)])
    func theLastReadNamesALookAlikeAsOne(actor: String, via: String?, caller: String) {
        let entry = AuditEntry(
            v: 2, ts: "", pid: 1, ppid: 1, pname: "sh", user: "u", mode: "get", item: "A",
            actor: actor, via: via, trace: "traced")
        let read = AuditRecord(entry: entry, date: now.addingTimeInterval(-60))
        let model = PopoverModel(
            state: .running(pid: 1), status: status(entries: [held("A")]),
            snapshot: AuditSnapshot(records: [read], undecodableLines: 0, timeZone: .gmt), now: now)
        #expect(model.footer == .lastRead(caller: caller, name: "A", ago: "1 min ago", untraced: false))
    }

    @Test func theReasonIsNotShownTwice() {
        let message = "the agent's runtime directory is not private"
        let model = PopoverModel(
            state: failure("internal", message), status: nil, snapshot: snapshot(), now: now,
            offeredAction: .tryAgain, lastActionError: ActionError(code: .internal, message: message))
        #expect(model.subtitle == message)
        #expect(model.errorLine == nil)
    }

    @Test(arguments: [
        (MonitorState.notRunning, nil, nil, false),
        (.starting, nil, "Secrets may stay loaded", true),
        (.incompatible, nil, "Secrets may stay loaded", true),
        (.failed(code: .internal, message: "x"), nil, "Secrets may stay loaded", true),
        (.running(pid: 1), status(), "The agent keeps running", true),
        (.running(pid: 1), status(entries: [held("A", fresh: false)]), "The agent keeps running", true),
        (.running(pid: 1), status(entries: [held("A")]), "Secrets stay loaded for your shells", true),
        (.waitingForApproval, status(entries: [held("A")]), "Secrets stay loaded for your shells", true),
    ] as [(MonitorState, AgentStatus?, String?, Bool)])
    func theQuitMenu(state: MonitorState, status: AgentStatus?, note: String?, forget: Bool) {
        let menu = PopoverModel(state: state, status: status, snapshot: snapshot(), now: now).menu
        #expect(menu.quitNote == note)
        #expect(menu.offersForget == forget)
    }

    @Test func otherProfilesValuesCountForTheQuitNote() {
        var other = status()
        other.cachedValues = 2
        let model = PopoverModel(state: .running(pid: 1), status: other, snapshot: snapshot(), now: now)
        #expect(model.menu.quitNote == "Secrets stay loaded for your shells")
    }

    private static let afterWaking = "Without the app, secrets are forgotten after waking instead of before sleep."
    private static let userSwitch =
        "Without the app, a user switch that does not lock the screen does not forget the secrets."

    @Test(arguments: [
        ("off", nil), ("lock", userSwitch), ("sleep", afterWaking), ("lock,sleep", "\(afterWaking) \(userSwitch)"),
    ] as [(String, String?)])
    func theHelpOfTheTwoQuitItems(clearOn: String, help: String?) {
        let model = PopoverModel(
            state: .running(pid: 1), status: status(clearOn: clearOn), snapshot: snapshot(), now: now)
        #expect(model.menu.quitHelp == help)
        #expect(
            PopoverModel.QuitMenu.forgetHelp
                == "Forgets the secrets now. A shell that asks for one starts the agent again and loads them "
                + "through 1Password.")
        // With the status unknown there is nothing to say.
        let unknown = PopoverModel(state: .incompatible, status: nil, snapshot: snapshot(), now: now)
        #expect(unknown.menu.quitHelp == nil)
    }

    @Test func theItemsOfTheQuitMenu() {
        #expect(PopoverModel.QuitMenu.settingsTitle == "Settings…")
        #expect(PopoverModel.QuitMenu.quitTitle == "Quit Opload")
        #expect(PopoverModel.QuitMenu.forgetTitle == "Quit and forget secrets")
        #expect(PopoverModel.QuitMenu.forgetNote == "Also stops the agent")
    }

    // What the app writes for the popover; agent messages are not among it. The
    // capital is asked of the full sentences listed at the end, not of state
    // words and short labels such as `forgets 09:02`.
    @Test func theAppsOwnSentences() {
        var others = status(entries: [failed("B")])
        others.cachedValues = 2
        let loaded = status(entries: [held("A"), held("B", fresh: false)], clearOn: "lock,sleep")
        let states: [(MonitorState, AgentStatus?, OfferedAction?, ActionError?)] = [
            (.notRunning, nil, nil, nil),
            (.notRunning, nil, nil, ActionError(code: .appMissing, message: "x")),
            (.starting, nil, nil, nil),
            (.running(pid: 1), status(), nil, ActionError(code: .notSignedIn, message: "x")),
            (.running(pid: 1), status(), nil, ActionError(code: .locked, message: "x")),
            (.running(pid: 1), status(), nil, ActionError(code: .lockWatchUnavailable, message: "x")),
            (.running(pid: 1), others, nil, nil),
            (.running(pid: 1), status(entries: [failed("B")]), nil, nil),
            (.running(pid: 1), loaded, nil, nil),
            (.running(pid: 1), status(entries: [held("A"), failed("B")]), nil, nil),
            (.running(pid: 1), status(entries: [held("A"), failed("B"), failed("C")]), nil, nil),
            (.waitingForApproval, status(fetching: fetching(actor: "Opload")), nil, nil),
            (.waitingForApproval, status(fetching: fetching(actor: "Opload", kind: "vaults")), nil, nil),
            (.waitingForApproval, status(fetching: fetching(actor: "Opload", kind: "doctor")), nil, nil),
            (.incompatible, nil, .restartAgent, nil),
            (failure("app_missing", "x"), nil, .tryAgain, nil),
        ]
        var texts = [
            PopoverModel.QuitMenu.settingsTitle, PopoverModel.QuitMenu.quitTitle, PopoverModel.QuitMenu.forgetTitle,
            PopoverModel.QuitMenu.forgetNote, PopoverModel.QuitMenu.forgetHelp,
        ]
        for (state, status, offered, error) in states {
            for out: Set<String> in [[], ["vaults", "doctor"]] {
                let model = PopoverModel(
                    state: state, status: status, snapshot: snapshot(), now: now, offeredAction: offered,
                    needsRestart: true, lastActionError: error, ownRequests: out)
                var note: String?
                if case .note(let text) = model.footer { note = text }
                texts += [
                    model.title, model.subtitle, note, model.warning, model.errorLine, model.errorHint,
                    model.button?.label, model.errorButton?.label, model.missing?.text, model.menu.quitNote,
                    model.menu.quitHelp,
                ].compactMap { $0 }
            }
        }
        for text in texts {
            #expect(!text.contains("opload"), "\(text)")
        }
        let sentences = [
            "The agent is starting",
            "It is from another Opload version",
            "Opload cannot find the 1Password app in Applications.",
            Self.signedOut,
            "The Mac's screen is locked, so no secret was given out. Unlock it and try again.",
            "Opload cannot watch the screen lock, so no secret was given out. Open Doctor.",
            "Screen lock is not being watched",
            "2 values of other entries are in memory. 1 failed.",
            "B could not be loaded",
            "2 secrets could not be loaded",
            "1 secret is not loaded",
            "You are choosing a secret from 1Password",
            "Opload is checking 1Password",
            "A program named Opload asked for a secret",
            "Secrets stay loaded for your shells",
            "The agent keeps running",
            "Secrets may stay loaded",
            "Also stops the agent",
            PopoverModel.QuitMenu.forgetHelp,
            "\(Self.afterWaking) \(Self.userSwitch)",
        ]
        for sentence in sentences {
            // Each is one the model really shows.
            #expect(texts.contains(sentence), "\(sentence)")
            #expect(sentence.first?.isLowercase == false, "\(sentence)")
        }
    }

    @Test func menuBarSymbols() {
        #expect(PopoverModel.menuBarSymbol(state: .notRunning, status: nil) == "key")
        #expect(PopoverModel.menuBarSymbol(state: .running(pid: 1), status: status()) == "key")
        #expect(PopoverModel.menuBarSymbol(state: .running(pid: 1), status: status(entries: [held("A")])) == "key.fill")
        #expect(PopoverModel.menuBarSymbol(state: .waitingForApproval, status: status()) == "touchid")
    }

    // One rule with the popover: whatever the agent holds, of whatever profile.
    @Test(arguments: [
        (MonitorState.notRunning, nil, "key", "Opload, nothing loaded"),
        (.running(pid: 1), status(), "key", "Opload, nothing loaded"),
        (.running(pid: 1), holding(2, status()), "key.fill", "Opload, secrets loaded"),
        (.running(pid: 1), holding(2, status(entries: [held("A", fresh: false)])), "key.fill", "Opload, secrets loaded"),
        (.running(pid: 1), holding(0, status(entries: [held("A")])), "key", "Opload, nothing loaded"),
        (.running(pid: 1), status(entries: [held("A")]), "key.fill", "Opload, secrets loaded"),
        (.starting, nil, "key", "Opload, state unknown"),
        (.incompatible, nil, "key", "Opload, state unknown"),
        (.failed(code: .internal, message: "x"), nil, "key", "Opload, state unknown"),
        (.running(pid: 1), nil, "key", "Opload, state unknown"),
        (.waitingForApproval, status(), "touchid", "Opload, approve if 1Password asks"),
    ] as [(MonitorState, AgentStatus?, String, String)])
    func theMenuBarIcon(state: MonitorState, status: AgentStatus?, symbol: String, label: String) {
        #expect(PopoverModel.menuBarSymbol(state: state, status: status) == symbol)
        #expect(PopoverModel.menuBarLabel(state: state, status: status) == label)
    }

    private static func holding(_ count: Int, _ status: AgentStatus) -> AgentStatus {
        var status = status
        status.cachedValues = count
        return status
    }
}

// MARK: - A changed profile file, and what the user confirms

private func changedStatus(fetching: Fetching? = nil) -> AgentStatus {
    var status = status(entries: [held("A")], fetching: fetching)
    status.profileChange = ProfileChange(added: ["X"], usable: true)
    return status
}

@Test func aChangedProfileLeadsToSecrets() {
    func model(needsRestart: Bool = false, settingsWait: Bool = false, says: Bool = true) -> PopoverModel {
        PopoverModel(
            state: .running(pid: 1), status: changedStatus(), snapshot: snapshot(), now: now,
            needsRestart: needsRestart, settingsWait: settingsWait, saysProfileChange: says)
    }
    #expect(model().warning == "Your profile file was changed outside Opload")
    #expect(model().warningButton?.action == .openSecrets)
    #expect(model().title == "Loaded")
    // The lock comes before it, the settings after it.
    #expect(model(needsRestart: true).warningButton?.action == .restartAgent)
    #expect(model(settingsWait: true).warningButton?.action == .openSecrets)
    // The Secrets screen says it itself.
    #expect(model(says: false).warning == nil)
    #expect(model(settingsWait: true, says: false).warningButton?.action == .restartAgent)
    let banner = ConsoleBanner(state: .running(pid: 1), popover: model(), lastActionError: nil, status: changedStatus())
    #expect(banner?.warning == model().warning)
    #expect(banner?.warningButton == model().warningButton)
}

@Test(arguments: [
    ("confirm", "Confirm it's you", "confirm with Touch ID or password", "Asked by claude"),
    ("load", "Approve if 1Password asks", "approve if 1Password asks", nil),
] as [(String, String, String, String?)])
func theTitleSaysWhoAsks(kind: String, title: String, help: String, note: String?) {
    let status = status(fetching: fetching(actor: "claude", kind: kind))
    let model = PopoverModel(state: .waitingForApproval, status: status, snapshot: snapshot(), now: now)
    #expect(model.title == title)
    #expect(model.subtitle == (note == nil ? nil : "With Touch ID or your password"))
    #expect(model.waitingHelp?.lowercased() == help.lowercased())
    #expect(PopoverModel.menuBarLabel(state: .waitingForApproval, status: status) == "Opload, \(help)")
    #expect(model.footer == note.map { .note($0) } ?? .asked(caller: "claude"))
}

@Test func anotherProfileCanBeLeftByARestart() {
    let model = PopoverModel(
        state: .running(pid: 1), status: status(), snapshot: snapshot(), now: now,
        lastActionError: ActionError(code: .otherProfile, message: "another profile"))
    #expect(model.errorLine == "The running agent uses another profile file. Restart it to use yours.")
    #expect(model.errorButton?.action == .restartAgent)
}
