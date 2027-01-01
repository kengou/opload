// ReadNotifier with a clock that only moves when told to, and a fake
// notification centre: nothing is posted to the system and nothing waits.
import Foundation
import Synchronization
import Testing

@testable import OploadKit

/// Unlike `ManualClock`, a sleeper whose deadline has passed wakes at once, so
/// that a test need not know whether a task got as far as sleeping.
private final class StepClock: Clock {
    typealias Instant = ManualClock.Instant

    private struct Sleeper {
        let deadline: Instant
        let continuation: CheckedContinuation<Void, Never>
    }

    private let values = Mutex((now: Instant(offset: .zero), sleepers: [Sleeper]()))

    var now: Instant { values.withLock { $0.now } }
    var minimumResolution: Duration { .zero }

    func sleep(until deadline: Instant, tolerance: Duration?) async throws {
        await withCheckedContinuation { continuation in
            let isDue = values.withLock { values in
                if deadline <= values.now { return true }
                values.sleepers.append(Sleeper(deadline: deadline, continuation: continuation))
                return false
            }
            if isDue { continuation.resume() }
        }
        try Task.checkCancellation()
    }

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

private struct Post: Equatable {
    let identifier: String
    let title: String
    let body: String
}

private final class FakeCenter: NotificationCenterItem {
    var posts: [Post] = []
    var isInstalled: Bool { true }
    func permission() async -> NotificationPermission { .allowed }
    func requestPermission() async -> NotificationPermission { .allowed }
    func post(identifier: String, title: String, body: String) {
        posts.append(Post(identifier: identifier, title: title, body: body))
    }
    func openSystemSettings() {}
}

private let started = RFC3339.date(from: "2026-12-30T09:00:00Z")!

private func record(
    _ item: String? = "GITLAB_TOKEN", actor: String? = "claude", via: String? = nil, trace: String? = "traced",
    mode: String = "get", error: String? = nil, ts: String = "2026-12-30T09:00:05Z", pname: String = "zsh",
    pid: Int = 2
) -> AuditRecord {
    var fields: [String: Any] = ["v": 1, "ts": ts, "pid": pid, "ppid": 1, "pname": pname, "user": "u", "mode": mode]
    fields["item"] = item
    fields["actor"] = actor
    fields["via"] = via
    fields["trace"] = trace
    fields["error"] = error
    fields["cached"] = true
    let data = try! JSONSerialization.data(withJSONObject: fields)
    let entry = try! JSONDecoder().decode(AuditEntry.self, from: data)
    return AuditRecord(entry: entry, date: RFC3339.date(from: ts)!)
}

@MainActor
private final class Fixture {
    let center = FakeCenter()
    let clock = StepClock()
    /// What the next "read now" returns, and how often it was asked.
    var unread: [AuditRecord] = []
    var reads = 0
    /// While true, a read waits after its start until `finishRead`.
    var isGated = false
    private(set) var returned = 0
    private var gate: CheckedContinuation<Void, Never>?
    private(set) var notifier: ReadNotifier!

    init(start moment: Date? = started) {
        notifier = ReadNotifier(center: center, clock: clock) { [unowned self] in
            reads += 1
            // What the read found is fixed when it starts.
            let found = unread
            unread = []
            if isGated {
                await withCheckedContinuation { self.gate = $0 }
            }
            returned += 1
            return found
        }
        if let moment { notifier.start(at: moment) }
    }

    var titles: [String] { center.posts.map(\.title) }

    /// Returns once `condition` holds; the limit only catches a hang. It sleeps,
    /// so that the main actor stays free for the other suites.
    func until(_ condition: () -> Bool) async {
        let limit = ContinuousClock.now + .seconds(30)
        while !condition() {
            if ContinuousClock.now > limit {
                Issue.record("what was waited for did not happen")
                return
            }
            try? await Task.sleep(for: .milliseconds(1))
        }
    }

    /// Hands `records` over and lets their window end. The read and the posts
    /// are one turn of the main actor, so the posts are there on return.
    func window(_ records: [AuditRecord]) async {
        let before = reads
        notifier.received(records)
        clock.advance(by: .seconds(2))
        await until { reads > before }
    }

    /// Hands `records` over, ends their window and returns with its read out.
    func startGatedRead(_ records: [AuditRecord]) async {
        isGated = true
        notifier.received(records)
        clock.advance(by: .seconds(2))
        await until { gate != nil }
    }

    /// Lets the waiting read return; its posts are there on return.
    func finishRead() async {
        let before = returned
        isGated = false
        gate?.resume()
        gate = nil
        await until { returned > before }
    }

    /// Ten notifications within the last minute: what follows is a flood.
    func flood() async {
        for n in 0..<10 {
            await window([record(actor: "p\(n)")])
        }
        center.posts = []
    }

    /// Lets whatever is due run.
    func settle() async {
        for _ in 0..<200 { await Task.yield() }
    }
}

@MainActor @Suite(.timeLimit(.minutes(1))) struct ReadNotifierTests {
    @Test func oneReadIsNamedAfterTwoSeconds() async {
        let fixture = Fixture()
        fixture.notifier.received([record()])
        fixture.clock.advance(by: .milliseconds(1_999))
        await fixture.settle()
        #expect(fixture.reads == 0)
        fixture.clock.advance(by: .milliseconds(1))
        await fixture.until { fixture.reads == 1 }
        #expect(fixture.center.posts == [
            Post(identifier: "reader.traced.claude", title: "claude read GITLAB_TOKEN", body: "")
        ])
    }

    @Test func aHintAndAPollShareOneWindow() async {
        let fixture = Fixture()
        fixture.notifier.hint()
        fixture.clock.advance(by: .seconds(1))
        fixture.notifier.received([record("A")])
        fixture.notifier.hint()
        fixture.unread = [record("B")]
        fixture.clock.advance(by: .seconds(1))
        await fixture.until { fixture.reads == 1 }
        #expect(fixture.center.posts == [
            Post(identifier: "reader.traced.claude", title: "claude read 2 secrets", body: "A, B")
        ])
        fixture.clock.advance(by: .seconds(5))
        await fixture.settle()
        #expect(fixture.reads == 1)
        #expect(fixture.center.posts.count == 1)
    }

    @Test func severalSecretsAreCountedAndThreeAreNamed() async {
        let fixture = Fixture()
        let names = ["A", "B", "A", "C", "D", "E"]
        await fixture.window(names.map { record($0, actor: "release.sh") })
        #expect(fixture.center.posts == [
            Post(identifier: "reader.traced.release.sh", title: "release.sh read 5 secrets", body: "A, B, C and 2 more")
        ])
    }

    @Test func nothingOlderThanTheStartSecondIsAnnounced() async {
        let fixture = Fixture(start: started.addingTimeInterval(5.7))
        fixture.notifier.received([record(ts: "2026-12-30T09:00:04Z")])
        fixture.clock.advance(by: .seconds(5))
        await fixture.settle()
        #expect(fixture.reads == 0)
        await fixture.window([record("OLD", ts: "2026-12-30T09:00:04Z"), record("NOW", ts: "2026-12-30T09:00:05Z")])
        #expect(fixture.titles == ["claude read NOW"])
    }

    @Test func nothingIsSaidBeforeTheStartOrAfterTheStop() async {
        let fixture = Fixture(start: nil)
        fixture.notifier.received([record()])
        fixture.notifier.hint()
        fixture.clock.advance(by: .seconds(5))
        await fixture.settle()
        fixture.notifier.start(at: started)
        fixture.notifier.received([record()])
        fixture.notifier.stop()
        fixture.clock.advance(by: .seconds(5))
        await fixture.settle()
        #expect(fixture.reads == 0)
        #expect(fixture.center.posts == [])
    }

    @Test func aStartMovedWhileAWindowRunsDropsWhatIsNowTooOld() async {
        let fixture = Fixture()
        fixture.notifier.received([record("HELD", ts: "2026-12-30T09:00:05Z")])
        fixture.unread = [record("FOUND", ts: "2026-12-30T09:00:09Z"), record("NEW", ts: "2026-12-30T09:00:10Z")]
        fixture.notifier.start(at: started.addingTimeInterval(10))
        fixture.clock.advance(by: .seconds(2))
        await fixture.until { fixture.reads == 1 }
        #expect(fixture.titles == ["claude read NEW"])
    }

    @Test func aStartMovedDropsWhatWaitsForTheSummaryAndIsNowTooOld() async {
        let fixture = Fixture()
        await fixture.flood()
        await fixture.window([record()])
        await fixture.window([record()])
        fixture.center.posts = []
        fixture.notifier.start(at: started.addingTimeInterval(10))
        fixture.clock.advance(by: .seconds(60))
        await fixture.settle()
        #expect(fixture.center.posts == [])
    }

    @Test func aReadThatOutlivesAStopPostsNothing() async {
        let off = Fixture()
        off.unread = [record("B")]
        await off.startGatedRead([record("A")])
        off.notifier.stop()
        await off.finishRead()
        #expect(off.center.posts == [])
        // Off and on again during the read: it still belongs to the time before.
        let again = Fixture()
        again.unread = [record("B")]
        await again.startGatedRead([record("A")])
        again.notifier.stop()
        again.notifier.start(at: started)
        await again.finishRead()
        #expect(again.center.posts == [])
    }

    @Test func aHintDuringAReadOpensASecondWindowForWhatThatReadMissed() async {
        let fixture = Fixture()
        await fixture.startGatedRead([record("A")])
        fixture.unread = [record("LATE")]
        fixture.notifier.hint()
        await fixture.finishRead()
        #expect(fixture.titles == ["claude read A"])
        fixture.clock.advance(by: .seconds(2))
        await fixture.until { fixture.returned == 2 }
        #expect(fixture.titles == ["claude read A", "claude read LATE"])
    }

    @Test func recordsHandedOverDuringAReadGoOutWithThatWindowAndNotAgain() async {
        let fixture = Fixture()
        fixture.unread = [record("FOUND")]
        await fixture.startGatedRead([record("A")])
        fixture.notifier.received([record("B")])
        await fixture.finishRead()
        #expect(fixture.center.posts.map(\.body) == ["A, B, FOUND"])
        // The window that the hand-over started finds nothing left.
        fixture.clock.advance(by: .seconds(2))
        await fixture.until { fixture.returned == 2 }
        #expect(fixture.center.posts.count == 1)
    }

    @Test(arguments: [
        (["A", "no good", "1ST"], "A and 2 more"),
        (["no good", "A", "B", "1ST", "C", "D"], "A, B, C and 3 more"),
        (["A", "B", "C", "no good", "1ST"], "A, B, C and 2 more"),
        (["no good", "1ST"], ""),
    ])
    func onlyNamesThatMayBeShownAreListed(names: [String], list: String) async {
        let traced = Fixture()
        await traced.window(names.map { record($0) })
        #expect(traced.center.posts.map(\.title) == ["claude read \(names.count) secrets"])
        #expect(traced.center.posts.map(\.body) == [list])
        let untraced = Fixture()
        await untraced.window(names.map { record($0, trace: nil) })
        let line = "The reader could not be traced."
        #expect(untraced.center.posts.map(\.body) == [list.isEmpty ? line : line + "\n" + list])
    }

    @Test func onlyRowsWithAValueAreAnnouncedWhoeverAsked() async {
        let fixture = Fixture()
        await fixture.window(
            ["warm", "clear", "add", "reload", "doctor", "items"].map { record("NO", mode: $0) }
                + [record("NO", error: "locked"), record("NO", mode: "export", error: "boom")]
                + [record("YES", actor: "Opload"), record("ALSO", actor: "you", mode: "export")])
        #expect(fixture.titles == ["Opload read YES", "you read ALSO"])
        fixture.center.posts = []
        await fixture.window([record("YES", actor: "Opload app")])
        #expect(fixture.titles == ["Opload app (program) read YES"])
    }

    @Test func aReadThatWasWithheldAfterAllIsNotAnnounced() async {
        // `get`: the served row, then the same request's row with the error.
        let get = Fixture()
        await get.window([
            record("A"), record("A", error: "locked"), record("B", pid: 3), record("C", pid: 4),
            record("D", error: "cleared", pid: 4),
        ])
        #expect(get.center.posts.map(\.body) == ["B, C"])
        // The correction is what the window's own read finds.
        get.center.posts = []
        get.unread = [record("A", error: "cancelled")]
        await get.window([record("A")])
        #expect(get.center.posts == [])
        // `export`: a row per value, then one without an item for the request.
        let export = Fixture()
        await export.window([
            record("A", mode: "export"), record("B", mode: "export"),
            record(nil, mode: "export", error: "locked"), record("C", mode: "export", pid: 3),
        ])
        #expect(export.titles == ["claude read C"])
        // An entry that failed leaves the others of its request served.
        export.center.posts = []
        await export.window([record("X", mode: "export", error: "boom"), record("Y", mode: "export")])
        #expect(export.titles == ["claude read Y"])
    }

    @Test func anExportErrorThatNamesAnItemTakesNothingBack() async {
        // It stands after the served row, where the request's own error would.
        let fixture = Fixture()
        await fixture.window([record("Y", mode: "export"), record("X", mode: "export", error: "boom")])
        #expect(fixture.titles == ["claude read Y"])
    }

    @Test(arguments: ["get", "export"])
    func aServedRowAloneIsAnnouncedAndALaterErrorRowChangesNothing(mode: String) async {
        let fixture = Fixture()
        await fixture.window([record("A", mode: mode)])
        #expect(fixture.titles == ["claude read A"])
        // Its window is over: the read was announced.
        fixture.notifier.received([record(mode == "get" ? "A" : nil, mode: mode, error: "locked")])
        fixture.clock.advance(by: .seconds(5))
        await fixture.settle()
        #expect(fixture.reads == 1)
        #expect(fixture.titles == ["claude read A"])
        // Nor is it kept for the reads that come after it.
        await fixture.window([record("A", mode: mode)])
        #expect(fixture.titles == ["claude read A", "claude read A"])
    }

    @Test func tracedAndUntracedReadersStayApart() async {
        let fixture = Fixture()
        await fixture.window([record(), record(trace: "partly"), record(trace: "untraceable")])
        #expect(fixture.center.posts == [
            Post(identifier: "reader.traced.claude", title: "claude read GITLAB_TOKEN", body: ""),
            Post(
                identifier: "reader.partly.claude", title: "claude read GITLAB_TOKEN",
                body: "A program in between had already exited."),
            Post(
                identifier: "reader.untraced.claude", title: "claude read GITLAB_TOKEN",
                body: "The reader could not be traced."),
        ])
        fixture.center.posts = []
        await fixture.window([record("A", trace: nil), record("B", trace: nil)])
        #expect(fixture.center.posts.map(\.body) == ["The reader could not be traced.\nA, B"])
    }

    @Test func paddingPushesNoMarkOut() async {
        let fixture = Fixture()
        let padded = "you" + String(repeating: " ", count: 40) + String(repeating: "x", count: 100)
        let entry = record(actor: padded, via: "agent" + String(repeating: " ", count: 80) + "x", trace: nil)
        await fixture.window([entry])
        let post = fixture.center.posts.first
        #expect(post?.title.hasPrefix("you xxx") == true)
        #expect(post?.title.hasSuffix(" (program) via agent (program) read GITLAB_TOKEN") == true)
        #expect(post?.body.hasPrefix("The reader could not be traced.") == true)
        // The click's key is the one the Audit log's rows give.
        let key = post.flatMap { ReaderKey(identifier: $0.identifier) }
        #expect(key == ReaderKey(entry: entry.entry))
        #expect(key?.name == AuditModel.drawnName(entry.entry))
    }

    @Test func theSummaryCarriesNoReader() {
        #expect(ReaderKey(identifier: "summary") == nil)
        // A program called like an identifier stays a reader.
        #expect(ReaderKey(identifier: "reader.traced.summary")?.name == "summary")
        #expect(ReaderKey(identifier: "reader.traced.claude (not traced)")?.traced == .fully)
        for trace in ["traced", "partly", "untraceable"] {
            let key = ReaderKey(entry: record(trace: trace).entry)
            #expect(ReaderKey(identifier: key.identifier) == key)
        }
    }

    @Test(arguments: ["has space", "1ST", "A-B", "", "Ä", String(repeating: "a", count: 129)])
    func aNameThatIsNoVariableNameIsNotRepeated(name: String) async {
        let fixture = Fixture()
        await fixture.window([record(name)])
        #expect(fixture.titles == ["claude read a secret"])
    }

    @Test func aLongNameIsCut() async {
        let fixture = Fixture()
        await fixture.window([record(String(repeating: "a", count: 128))])
        #expect(fixture.titles == ["claude read " + String(repeating: "a", count: 40)])
    }

    @Test func craftedLinesStayWithinTheBounds() async {
        let long = "agent " + String(repeating: "z", count: 64 * 1024)
        let names = (0..<8).map { "N\($0)" + String(repeating: "a", count: 120) }
        let many = names.map { record($0, actor: long, via: long, trace: nil) }
        let fixture = Fixture()
        await fixture.window(many)
        await fixture.window([record(names[0], actor: long, via: long, trace: nil)])
        await fixture.window([record(long, actor: nil, trace: nil, pname: long)])
        let flooded = Fixture()
        await flooded.flood()
        await flooded.window(many)
        let posts = fixture.center.posts + flooded.center.posts
        #expect(posts.count == 4)
        for post in posts {
            #expect(post.title.unicodeScalars.count <= 200)
            #expect(post.body.unicodeScalars.count <= 250)
            #expect(post.identifier.unicodeScalars.count <= 200)
        }
        #expect(posts.first?.body.hasSuffix(" and 5 more") == true)
        #expect(posts.last?.title.hasSuffix(" keeps reading secrets") == true)
    }

    @Test func moreThanThreeReadersMakeOneSummary() async {
        let fixture = Fixture()
        await fixture.window(["a", "b", "c"].map { record(actor: $0) })
        #expect(fixture.titles == ["a read GITLAB_TOKEN", "b read GITLAB_TOKEN", "c read GITLAB_TOKEN"])
        fixture.center.posts = []
        await fixture.window(["a", "b", "c", "d", "e"].map { record(actor: $0) })
        #expect(fixture.center.posts == [Post(identifier: "summary", title: "5 programs read secrets", body: "")])
    }

    @Test func afterTenNotificationsInAMinuteOnlySummariesEveryThirtySeconds() async {
        let fixture = Fixture()
        await fixture.flood()
        await fixture.window([record()])
        #expect(fixture.center.posts == [
            Post(identifier: "summary", title: "claude keeps reading secrets", body: "1 read since the last notification.")
        ])
        fixture.center.posts = []
        await fixture.window([record(), record()])
        await fixture.window([record(actor: "make")])
        #expect(fixture.center.posts == [])
        // 4 s of the 30 are over.
        fixture.clock.advance(by: .milliseconds(25_999))
        await fixture.settle()
        #expect(fixture.center.posts == [])
        // No further record: what waits is posted all the same.
        fixture.clock.advance(by: .milliseconds(1))
        await fixture.until { !fixture.center.posts.isEmpty }
        #expect(fixture.center.posts == [
            Post(identifier: "summary", title: "2 programs read secrets", body: "3 reads since the last notification.")
        ])
    }

    @Test func aQuietMinuteEndsTheSummaries() async {
        let fixture = Fixture()
        await fixture.flood()
        fixture.clock.advance(by: .seconds(60))
        await fixture.window([record()])
        #expect(fixture.titles == ["claude read GITLAB_TOKEN"])
    }

    @Test func theSummariesEndWhenFewerThanTenAreLeftInTheMinute() async {
        // The ten were due at 2, 4 … 20 s; this window ends at 61 s: all count.
        let held = Fixture()
        await held.flood()
        held.clock.advance(by: .seconds(39))
        await held.window([record()])
        #expect(held.titles == ["claude keeps reading secrets"])
        // One second later the first is a minute old, though the rest are not.
        let ended = Fixture()
        await ended.flood()
        ended.clock.advance(by: .seconds(40))
        await ended.window([record()])
        #expect(ended.titles == ["claude read GITLAB_TOKEN"])
    }

    @Test func aStopDropsWhatWaitsForTheSummary() async {
        let fixture = Fixture()
        await fixture.flood()
        await fixture.window([record()])
        await fixture.window([record()])
        fixture.center.posts = []
        fixture.notifier.stop()
        fixture.clock.advance(by: .seconds(60))
        await fixture.settle()
        #expect(fixture.center.posts == [])
    }
}
