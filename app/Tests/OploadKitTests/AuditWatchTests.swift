// AuditWatch against real file-system events in a temp directory. The limit of a
// wait only catches a hang.
import Foundation
import Testing

@testable import OploadKit

@MainActor
private final class Events {
    var count = 0
}

@MainActor
private struct Fixture {
    let url = FileManager.default.temporaryDirectory.appending(path: "opload-watch-\(UUID().uuidString)")
    let day = RFC3339.date(from: "2026-12-30T12:00:00Z")!
    let events = Events()
    let watch: AuditWatch

    init() throws {
        try FileManager.default.createDirectory(at: url, withIntermediateDirectories: true)
        watch = AuditWatch { [events] in events.count += 1 }
    }

    var file: URL { url.appending(path: "access-2026-12-30.log") }

    func start() -> Bool { watch.watch(directory: url, day: day) }

    func append(_ text: String = "x\n") throws {
        let handle = try FileHandle(forWritingTo: file)
        defer { try? handle.close() }
        try handle.seekToEnd()
        try handle.write(contentsOf: Data(text.utf8))
    }

    /// True once an event beyond the first `count` arrived.
    func event(after count: Int) async throws -> Bool {
        let limit = ContinuousClock.now + .seconds(60)
        while events.count <= count {
            if ContinuousClock.now > limit { return false }
            try await Task.sleep(for: .milliseconds(10))
        }
        return true
    }

    func remove() {
        watch.stop()
        try? FileManager.default.removeItem(at: url)
    }
}

@MainActor @Suite struct AuditWatchTests {
    @Test func anAppendIsReported() async throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        try Data().write(to: fixture.file)
        #expect(fixture.start())
        try fixture.append()
        #expect(try await fixture.event(after: 0))
        #expect(fixture.watch.isWatching)
    }

    @Test func aNewFileIsReportedAndThenWatched() async throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        #expect(!fixture.start())
        try Data().write(to: fixture.file)
        #expect(try await fixture.event(after: 0))
        #expect(fixture.start())
        let before = fixture.events.count
        try fixture.append()
        #expect(try await fixture.event(after: before))
    }

    @Test func aReplacedFileIsFollowedAfterBeingSetUpAgain() async throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        try Data().write(to: fixture.file)
        #expect(fixture.start())
        let other = fixture.url.appending(path: "other")
        try Data("y\n".utf8).write(to: other)
        #expect(rename(other.path(percentEncoded: false), fixture.file.path(percentEncoded: false)) == 0)
        #expect(try await fixture.event(after: 0))
        #expect(fixture.start())
        let before = fixture.events.count
        // An append changes no directory entry: only the file's source sees it.
        try fixture.append()
        #expect(try await fixture.event(after: before))
    }

    @Test func repeatedWatchChecksForReplacementBeforeEventsAreDelivered() async throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        try Data().write(to: fixture.file)
        #expect(fixture.start())
        #expect(fixture.start())
        // All on the main actor, before the queued rename can invalidate the watch.
        let old = fixture.url.appending(path: "old")
        try FileManager.default.moveItem(at: fixture.file, to: old)
        try FileManager.default.createSymbolicLink(at: fixture.file, withDestinationURL: old)
        #expect(!fixture.start())
        try FileManager.default.removeItem(at: fixture.file)
        try Data().write(to: fixture.file)
        #expect(fixture.start())
        try fixture.append()
        #expect(try await fixture.event(after: 0))
        let before = fixture.events.count
        try fixture.append()
        #expect(try await fixture.event(after: before))
        #expect(fixture.watch.isWatching)
    }

    @Test func aRemovedDirectoryIsReportedAsMissing() async throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        try Data().write(to: fixture.file)
        #expect(fixture.start())
        try FileManager.default.removeItem(at: fixture.url)
        #expect(try await fixture.event(after: 0))
        let limit = ContinuousClock.now + .seconds(60)
        while fixture.watch.isWatching, ContinuousClock.now < limit {
            try await Task.sleep(for: .milliseconds(10))
        }
        #expect(!fixture.watch.isWatching)
        #expect(!fixture.start())
    }

    // Half an hour on each side of UTC midnight: in any zone that is not UTC, the
    // local date differs from the UTC date at one of the two.
    @Test func theDayOfTheFileIsTheUTCDay() throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        let before = RFC3339.date(from: "2026-12-30T23:30:00Z")!
        let after = RFC3339.date(from: "2026-12-31T00:30:00Z")!
        let next = fixture.url.appending(path: "access-2026-12-31.log")
        try Data().write(to: fixture.file)
        #expect(fixture.watch.watch(directory: fixture.url, day: before))
        #expect(!fixture.watch.watch(directory: fixture.url, day: after))
        try FileManager.default.moveItem(at: fixture.file, to: next)
        #expect(!fixture.watch.watch(directory: fixture.url, day: before))
        #expect(fixture.watch.watch(directory: fixture.url, day: after))
    }

    @Test func aSymlinkOrAFifoIsNotWatched() throws {
        let fixture = try Fixture()
        defer { fixture.remove() }
        let target = fixture.url.appending(path: "target")
        try Data().write(to: target)
        try FileManager.default.createSymbolicLink(at: fixture.file, withDestinationURL: target)
        #expect(!fixture.start())
        try FileManager.default.removeItem(at: fixture.file)
        #expect(mkfifo(fixture.file.path(percentEncoded: false), 0o600) == 0)
        #expect(!fixture.start())
    }
}
