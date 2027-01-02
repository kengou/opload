// AuditStore against hand-written log files in a temp directory: no test here
// resolves the real audit directory.
import Foundation
import Testing

@testable import OploadKit

private let berlin = TimeZone(identifier: "Europe/Berlin")!

private func instant(_ text: String) -> Date { RFC3339.date(from: text)! }

private struct TempDirectory {
    let url: URL

    init() throws {
        url = FileManager.default.temporaryDirectory.appending(path: "opload-audit-\(UUID().uuidString)")
        try FileManager.default.createDirectory(at: url, withIntermediateDirectories: true)
    }

    func file(_ day: String) -> URL { url.appending(path: "access-\(day).log") }

    func append(_ text: String, to day: String) throws {
        try appendData(Data(text.utf8), to: file(day))
    }

    func appendData(_ data: Data, to file: URL) throws {
        if !FileManager.default.fileExists(atPath: file.path(percentEncoded: false)) {
            try data.write(to: file)
            return
        }
        let handle = try FileHandle(forWritingTo: file)
        defer { try? handle.close() }
        try handle.seekToEnd()
        try handle.write(contentsOf: data)
    }

    func remove() { try? FileManager.default.removeItem(at: url) }
}

/// One log line, without the newline.
private func line(
    _ ts: String, mode: String = "get", item: String? = "TOKEN", cached: Bool? = true,
    error: String? = nil, actor: String? = nil, trace: String? = nil, pname: String = "zsh"
) -> String {
    var fields: [String: Any] = [
        "v": 1, "ts": ts, "pid": 2, "ppid": 1, "pname": pname, "user": "u", "mode": mode,
    ]
    fields["item"] = item
    fields["cached"] = cached
    fields["error"] = error
    fields["actor"] = actor
    fields["trace"] = trace
    let data = try! JSONSerialization.data(withJSONObject: fields, options: [.sortedKeys])
    return String(decoding: data, as: UTF8.self)
}

private func store(_ directory: URL, now: String = "2026-12-30T12:00:00Z") -> AuditStore {
    let date = instant(now)
    return AuditStore(directory: directory, timeZone: berlin, now: { date })
}

private func items(_ snapshot: AuditSnapshot) -> [String] {
    snapshot.entries.compactMap(\.item)
}

@Suite struct AuditStoreTests {
    @Test func readsAllRetainedFilesInTimeOrder() async throws {
        let dir = try TempDirectory()
        defer { dir.remove() }
        try dir.append(line("2026-12-30T09:00:00Z", item: "C") + "\n", to: "2026-12-30")
        try dir.append(
            line("2026-12-29T10:00:00Z", item: "B") + "\n" + line("2026-12-29T09:00:00Z", item: "A") + "\n",
            to: "2026-12-29")
        try dir.append(line("2026-12-16T09:00:00Z", item: "OLDEST") + "\n", to: "2026-12-16")
        try dir.append(line("2026-12-15T09:00:00Z", item: "EXPIRED") + "\n", to: "2026-12-15")
        let snapshot = await store(dir.url).refresh()
        #expect(items(snapshot) == ["OLDEST", "A", "B", "C"])
        #expect(snapshot.undecodableLines == 0)
    }

    @Test func secondRefreshReadsOnlyAppendedBytes() async throws {
        let dir = try TempDirectory()
        defer { dir.remove() }
        let first = line("2026-12-30T09:00:00Z", item: "A") + "\n"
        try dir.append(first, to: "2026-12-30")
        let audit = store(dir.url)
        _ = await audit.refresh()
        #expect(await audit.bytesRead == first.utf8.count)
        _ = await audit.refresh()
        #expect(await audit.bytesRead == first.utf8.count)
        let second = line("2026-12-30T09:01:00Z", item: "B") + "\n"
        try dir.append(second, to: "2026-12-30")
        let snapshot = await audit.refresh()
        #expect(await audit.bytesRead == first.utf8.count + second.utf8.count)
        #expect(items(snapshot) == ["A", "B"])
    }

    @Test func appendsRespectTimeThenFileOrderWhileReportingOnlyNewRecords() async throws {
        let dir = try TempDirectory()
        defer { dir.remove() }
        let today = "2026-12-30"
        let yesterday = "2026-12-29"
        let audit = store(dir.url)
        try dir.append(one("A"), to: yesterday)
        try dir.append(one("B") + line("2026-12-30T08:00:00Z", item: "EARLY") + "\n", to: today)
        let original = await audit.refresh()

        try dir.append(one("C") + "malformed\n", to: today)
        let latest = await audit.refreshReportingAppended()
        #expect(items(original) == ["EARLY", "A", "B"])
        #expect(items(latest.snapshot) == ["EARLY", "A", "B", "C"])
        #expect(latest.snapshot.undecodableLines == 1)
        #expect(latest.appended.compactMap(\.name) == ["C"])

        try dir.append(one("D"), to: yesterday)
        #expect(items(await audit.refresh()) == ["EARLY", "A", "D", "B", "C"])
        try dir.append(one("E") + line("2026-12-30T07:00:00Z", item: "FIRST") + "\n", to: today)
        let disordered = await audit.refreshReportingAppended()
        #expect(items(disordered.snapshot) == ["FIRST", "EARLY", "A", "D", "B", "C", "E"])
        #expect(disordered.appended.compactMap(\.name) == ["E", "FIRST"])

        try FileManager.default.removeItem(at: dir.file(yesterday))
        try dir.append(one("F"), to: today)
        #expect(items(await audit.refresh()) == ["FIRST", "EARLY", "B", "C", "E", "F"])
    }

    @Test func halfWrittenLastLineWaitsForTheRest() async throws {
        let dir = try TempDirectory()
        defer { dir.remove() }
        let whole = line("2026-12-30T09:00:00Z", item: "A") + "\n"
        try dir.append(String(whole.prefix(20)), to: "2026-12-30")
        let audit = store(dir.url)
        var snapshot = await audit.refresh()
        #expect(snapshot.entries.isEmpty)
        #expect(snapshot.undecodableLines == 0)
        try dir.append(String(whole.dropFirst(20)), to: "2026-12-30")
        snapshot = await audit.refresh()
        #expect(items(snapshot) == ["A"])
        #expect(snapshot.undecodableLines == 0)
        #expect(await audit.bytesRead == whole.utf8.count)
    }

    @Test func undecodableLinesAreCountedNotFatal() async throws {
        let dir = try TempDirectory()
        defer { dir.remove() }
        try dir.append("not json\n{\"v\":1}\n\n" + line("yesterday") + "\n", to: "2026-12-30")
        try dir.append(line("2026-12-30T09:00:00Z", item: "A") + "\n", to: "2026-12-30")
        let snapshot = await store(dir.url).refresh()
        #expect(items(snapshot) == ["A"])
        #expect(snapshot.undecodableLines == 3)
    }

    @Test func overlongLineIsSkippedOnceAcrossRefreshes() async throws {
        let dir = try TempDirectory()
        defer { dir.remove() }
        let long = line("2026-12-30T09:00:00Z", item: String(repeating: "x", count: 70_000))
        try dir.append(long + "\n" + String(repeating: "y", count: 200_000), to: "2026-12-30")
        let audit = store(dir.url)
        var snapshot = await audit.refresh()
        #expect(snapshot.undecodableLines == 2)
        try dir.append(String(repeating: "y", count: 100) + "\n" + line("2026-12-30T09:00:00Z", item: "A") + "\n",
            to: "2026-12-30")
        snapshot = await audit.refresh()
        #expect(snapshot.undecodableLines == 2)
        #expect(items(snapshot) == ["A"])
    }

    @Test func shrunkOrReplacedFileIsReadFromTheStart() async throws {
        let dir = try TempDirectory()
        defer { dir.remove() }
        let one = line("2026-12-30T09:00:00Z", item: "A") + "\n"
        try dir.append(one + one + "junk\n", to: "2026-12-30")
        let audit = store(dir.url)
        _ = await audit.refresh()

        // Shrunk in place: same inode.
        let handle = try FileHandle(forWritingTo: dir.file("2026-12-30"))
        try handle.truncate(atOffset: 0)
        try handle.write(contentsOf: Data((line("2026-12-30T09:00:00Z", item: "B") + "\n").utf8))
        try handle.close()
        var snapshot = await audit.refresh()
        #expect(items(snapshot) == ["B"])
        #expect(snapshot.undecodableLines == 0)

        // Replaced by a longer file: another inode.
        let other = dir.url.appending(path: "other")
        try Data((line("2026-12-30T09:00:00Z", item: "C") + "\n" + one).utf8).write(to: other)
        _ = try FileManager.default.replaceItemAt(dir.file("2026-12-30"), withItemAt: other)
        snapshot = await audit.refresh()
        #expect(items(snapshot) == ["C", "A"])
    }

    @Test func newAndDeletedDayFilesArePickedUp() async throws {
        let dir = try TempDirectory()
        defer { dir.remove() }
        try dir.append(line("2026-12-29T09:00:00Z", item: "A") + "\n", to: "2026-12-29")
        let audit = store(dir.url)
        _ = await audit.refresh()
        try dir.append(line("2026-12-30T09:00:00Z", item: "B") + "\n", to: "2026-12-30")
        var snapshot = await audit.refresh()
        #expect(items(snapshot) == ["A", "B"])
        try FileManager.default.removeItem(at: dir.file("2026-12-29"))
        snapshot = await audit.refresh()
        #expect(items(snapshot) == ["B"])
        #expect(await audit.snapshot == snapshot)
    }

    private func appended(_ audit: AuditStore) async -> [String] {
        await audit.refreshReportingAppended().appended.compactMap(\.name)
    }

    private func one(_ item: String) -> String { line("2026-12-30T09:00:00Z", item: item) + "\n" }

    @Test func tailOnlyReadsAvoidHistoryAndReportEachAppendOnce() async throws {
        let dir = try TempDirectory()
        defer { dir.remove() }
        let day = "2026-12-30"
        let audit = store(dir.url)
        try dir.append(String(repeating: one("OLD"), count: 100), to: day)
        let initial = await audit.refresh(history: .none, reportAppends: true)
        #expect(initial.snapshot.records.isEmpty)
        #expect(initial.appended.isEmpty)
        #expect(await audit.bytesRead <= 1)

        try dir.append(one("HIDDEN"), to: day)
        let hidden = await audit.refresh(history: .none, reportAppends: true)
        #expect(hidden.snapshot.records.isEmpty)
        #expect(hidden.appended.compactMap(\.name) == ["HIDDEN"])
        try dir.append(one("OPENING"), to: day)
        let opened = await audit.refreshReportingAppended()
        #expect(opened.snapshot.records.count == 102)
        #expect(opened.appended.compactMap(\.name) == ["OPENING"])
        try dir.append(one("CLOSING"), to: day)
        let closed = await audit.refresh(history: .none, reportAppends: true)
        #expect(closed.snapshot.records.isEmpty)
        #expect(closed.appended.compactMap(\.name) == ["CLOSING"])
        #expect(await appended(audit).isEmpty)
        #expect(await audit.snapshot.records.count == 103)
    }

    @Test func partialLineAcrossNotificationAndHistoryChanges() async throws {
        let dir = try TempDirectory()
        defer { dir.remove() }
        let audit = store(dir.url)
        let day = "2026-12-30"
        try dir.append(one("OLD") + String(one("HALF").prefix(20)), to: day)
        _ = await audit.refresh(history: .none, reportAppends: false)
        try dir.append(String(one("HALF").dropFirst(20)) + "bad\n", to: day)
        let next = await audit.refresh(history: .none, reportAppends: true)
        #expect(next.appended.compactMap(\.name) == ["HALF"])
        let open = await audit.refreshReportingAppended()
        #expect(items(open.snapshot) == ["OLD", "HALF"])
        #expect(open.snapshot.undecodableLines == 1)
        #expect(open.appended.isEmpty)
    }

    @Test func theFirstRefreshReportsNothingAndAnAppendIsReportedOnce() async throws {
        let dir = try TempDirectory()
        defer { dir.remove() }
        try dir.append(one("OLD") + String(one("HALF").prefix(20)), to: "2026-12-30")
        let audit = store(dir.url)
        #expect(await appended(audit) == [])
        try dir.append(String(one("HALF").dropFirst(20)) + one("NEW"), to: "2026-12-30")
        let read = await audit.refreshReportingAppended()
        #expect(read.appended.compactMap(\.name) == ["HALF", "NEW"])
        #expect(items(read.snapshot) == ["OLD", "HALF", "NEW"])
        #expect(await appended(audit) == [])
    }

    @Test func aReplacedOrShrunkFileIsANewBaseline() async throws {
        let dir = try TempDirectory()
        defer { dir.remove() }
        try dir.append(one("A") + one("B"), to: "2026-12-30")
        let audit = store(dir.url)
        _ = await audit.refresh()

        let handle = try FileHandle(forWritingTo: dir.file("2026-12-30"))
        try handle.truncate(atOffset: 0)
        try handle.write(contentsOf: Data(one("SHRUNK").utf8))
        try handle.close()
        #expect(await appended(audit) == [])

        let other = dir.url.appending(path: "other")
        try Data((one("C") + one("D") + one("E")).utf8).write(to: other)
        _ = try FileManager.default.replaceItemAt(dir.file("2026-12-30"), withItemAt: other)
        #expect(await appended(audit) == [])
        try dir.append(one("AFTER"), to: "2026-12-30")
        #expect(await appended(audit) == ["AFTER"])
    }

    @Test func aFileThatWasGoneAndComesBackIsANewBaseline() async throws {
        let dir = try TempDirectory()
        defer { dir.remove() }
        try dir.append(one("A"), to: "2026-12-30")
        let audit = store(dir.url)
        _ = await audit.refresh()
        let away = dir.url.appending(path: "away")
        try FileManager.default.moveItem(at: dir.file("2026-12-30"), to: away)
        #expect(await appended(audit) == [])
        try FileManager.default.moveItem(at: away, to: dir.file("2026-12-30"))
        #expect(await appended(audit) == [])
        try dir.append(one("B"), to: "2026-12-30")
        #expect(await appended(audit) == ["B"])
    }

    @Test func aDayFileNeverSeenCountsFromItsStart() async throws {
        let dir = try TempDirectory()
        dir.remove()
        defer { dir.remove() }
        let audit = store(dir.url)
        #expect(await appended(audit) == [])
        try FileManager.default.createDirectory(at: dir.url, withIntermediateDirectories: true)
        try dir.append(one("A") + one("B"), to: "2026-12-30")
        #expect(await appended(audit) == ["A", "B"])
    }

    @Test func onlyRegularFilesWithTheLogNameAreRead() async throws {
        let dir = try TempDirectory()
        let outside = try TempDirectory()
        defer {
            dir.remove()
            outside.remove()
        }
        let text = line("2026-12-30T09:00:00Z", item: "NO") + "\n"
        for name in ["access-2026-12-30.log.bak", "access-today.log", "agent.log", "access-2026-12-30x.log"] {
            try Data(text.utf8).write(to: dir.url.appending(path: name))
        }
        try outside.append(text, to: "2026-12-30")
        try FileManager.default.createSymbolicLink(
            at: dir.file("2026-12-30"), withDestinationURL: outside.file("2026-12-30"))
        try FileManager.default.createDirectory(at: dir.file("2026-12-29"), withIntermediateDirectories: true)
        #expect(mkfifo(dir.file("2026-12-28").path(percentEncoded: false), 0o600) == 0)
        let audit = store(dir.url)
        let snapshot = await audit.refresh()
        #expect(snapshot.entries.isEmpty)
        #expect(await audit.bytesRead == 0)
    }

    @Test func missingDirectoryIsAnEmptyStore() async throws {
        let dir = try TempDirectory()
        dir.remove()
        let snapshot = await store(dir.url).refresh()
        #expect(snapshot.entries.isEmpty)
        #expect(snapshot.lastRead == nil)
        #expect(snapshot.undecodableLines == 0)
    }

    @Test func readsAndLoads() async throws {
        let dir = try TempDirectory()
        defer { dir.remove() }
        let lines = [
            line("2026-12-30T08:00:00Z", mode: "warm", item: "A", cached: false),
            line("2026-12-30T09:00:00Z", mode: "get", item: "A", cached: false),
            line("2026-12-30T10:00:00Z", mode: "export", item: "B", cached: true),
            line("2026-12-30T10:30:00Z", mode: "get", item: "A", cached: false, error: "boom"),
            line("2026-12-30T10:40:00Z", mode: "get", item: "A", cached: nil, error: "skipped"),
            line("2026-12-30T11:00:00Z", mode: "reload", item: "B", cached: false),
            line("2026-12-30T11:30:00Z", mode: "clear", item: nil, cached: nil),
        ]
        try dir.append(lines.joined(separator: "\n") + "\n", to: "2026-12-30")
        let snapshot = await store(dir.url).refresh()
        let start = instant("2026-12-30T00:00:00Z")
        #expect(snapshot.reads(since: start).map(\.name) == ["A", "B"])
        #expect(snapshot.reads(since: instant("2026-12-30T10:00:00Z")).map(\.name) == ["B"])
        #expect(snapshot.lastRead?.name == "B")
        #expect(snapshot.records.filter(\.isLoad).map(\.entry.mode) == ["warm", "get", "reload"])
    }

    @Test func readsByActorFollowTheLocalDay() async throws {
        let dir = try TempDirectory()
        defer { dir.remove() }
        try dir.append(line("2026-12-29T22:59:59Z", item: "A", actor: "claude") + "\n", to: "2026-12-29")
        try dir.append(
            [
                line("2026-12-29T23:30:00Z", item: "A", actor: "claude"),
                line("2026-12-30T08:00:00Z", item: "A", actor: "claude", trace: "traced"),
                line("2026-12-30T08:00:01Z", item: "A", actor: "you", trace: "traced"),
                line("2026-12-30T08:00:02Z", item: "B", pname: "make"),
                line("2026-12-30T08:00:03Z", item: "B", trace: "untraceable", pname: "make"),
                line("2026-12-30T08:00:04Z", item: "B", trace: "partly", pname: "make"),
                line("2026-12-30T23:00:00Z", item: "B", actor: "claude"),
            ].joined(separator: "\n") + "\n", to: "2026-12-30")
        let snapshot = await store(dir.url).refresh()
        #expect(snapshot.readsByActor(on: instant("2026-12-30T12:00:00Z")) == [
            "A": ["claude": 2, "you": 1],
            "B": ["make": 2, "unknown": 1],
        ])
        #expect(snapshot.readsByActor(on: instant("2026-12-29T12:00:00Z")) == ["A": ["claude": 1]])
    }

    // Far from any likely system zone, on both sides of UTC: with the system zone
    // or UTC in place of the injected one, at least one of the two fails.
    @Test(arguments: [
        ("Pacific/Auckland", "2026-12-29T23:00:00Z", "2026-12-29T12:00:00Z",
            ["2026-12-29T05:00:00Z", "2026-12-30T12:00:00Z"]),
        ("America/Los_Angeles", "2026-12-30T20:00:00Z", "2026-12-31T05:00:00Z",
            ["2026-12-30T05:00:00Z", "2026-12-31T09:00:00Z"]),
    ])
    func localDayIsTheInjectedZones(zone: String, day: String, inside: String, outside: [String]) async throws {
        let dir = try TempDirectory()
        defer { dir.remove() }
        for (ts, name) in [(inside, "IN")] + outside.map({ ($0, "OUT") }) {
            try dir.append(line(ts, item: name, actor: "claude") + "\n", to: String(ts.prefix(10)))
        }
        let now = instant("2026-12-31T12:00:00Z")
        let audit = AuditStore(directory: dir.url, timeZone: TimeZone(identifier: zone)!, now: { now })
        let snapshot = await audit.refresh()
        #expect(snapshot.readsByActor(on: instant(day)) == ["IN": ["claude": 1]])
    }

    @Test func onlyRealDatesUpToTomorrowAreRead() async throws {
        let dir = try TempDirectory()
        defer { dir.remove() }
        for day in ["2027-02-28", "2027-02-30", "2026-13-45", "2027-03-06", "2027-03-07"] {
            try dir.append(line("2027-03-05T09:00:00Z", item: day) + "\n", to: day)
        }
        let snapshot = await store(dir.url, now: "2027-03-05T12:00:00Z").refresh()
        #expect(items(snapshot) == ["2027-02-28", "2027-03-06"])
    }

    @Test(.timeLimit(.minutes(1))) func fiftyThousandLines() async throws {
        let dir = try TempDirectory()
        defer { dir.remove() }
        for day in 17...26 {
            let text = (0..<5_000).map { n in
                line("2026-12-\(day)T09:\(10 + n / 100):\(10 + n % 50)Z", actor: "claude", trace: "traced") + "\n"
            }.joined()
            try dir.append(text, to: "2026-12-\(day)")
        }
        let audit = store(dir.url)
        let began = ContinuousClock.now
        var snapshot = await audit.refresh()
        let loaded = ContinuousClock.now - began
        #expect(snapshot.entries.count == 50_000)
        let before = await audit.bytesRead
        try dir.append(line("2026-12-26T10:00:00Z") + "\n", to: "2026-12-26")
        let appended = ContinuousClock.now
        snapshot = await audit.refresh()
        let refreshed = ContinuousClock.now - appended
        let read = await audit.bytesRead - before
        #expect(snapshot.entries.count == 50_001)
        #expect(read > 0 && read < 1_000)
        print("50,000 lines: load \(loaded), appended refresh \(refreshed) reading \(read) bytes")
    }
}
