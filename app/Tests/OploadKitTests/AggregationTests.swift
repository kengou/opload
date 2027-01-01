// CallerLabel, StripModel and LaneModel: pure values, no files.
import Foundation
import Testing

@testable import OploadKit

private func instant(_ text: String) -> Date { RFC3339.date(from: text)! }

private func decode<T: Decodable>(_ type: T.Type, _ fields: [String: Any]) -> T {
    try! JSONDecoder().decode(type, from: JSONSerialization.data(withJSONObject: fields))
}

private func status(_ entries: [[String: Any]]) -> AgentStatus {
    decode(AgentStatus.self, [
        "pid": 1, "started_at": "2026-12-30T08:00:00Z", "profile": "p", "ttl_seconds": 3600,
        "entries": entries,
        "audit_dir": "d", "op_account": "", "clear_on": "", "lock_watch": "inactive",
    ])
}

private func held(_ name: String, _ from: String, _ to: String) -> [String: Any] {
    ["name": name, "fresh": true, "vault": "v", "cached_at": from, "expires_at": to]
}

private func snapshot(_ reads: [(String, String)]) -> AuditSnapshot {
    let records = reads.map { name, ts in
        AuditRecord(
            entry: decode(AuditEntry.self, [
                "v": 1, "ts": ts, "pid": 2, "ppid": 1, "pname": "zsh", "user": "u",
                "mode": "get", "item": name, "cached": true,
            ]), date: instant(ts))
    }
    return AuditSnapshot(records: records, undecodableLines: 0, timeZone: .gmt)
}

@Suite struct CallerLabelTests {
    @Test func actorViaAndContext() {
        let label = CallerLabel(actor: "claude", via: nil, context: "in iTerm2", trace: "traced", pname: "node")
        #expect(label.name == "claude")
        #expect(label.detail == "in iTerm2")
        #expect(!label.isUntraced)
        #expect(!label.isPerson)
        let typed = CallerLabel(actor: "you", via: "release.sh", context: "", trace: "traced", pname: "bash")
        #expect(typed.name == "you via release.sh")
        #expect(typed.key == "you")
        #expect(typed.detail == nil)
        #expect(typed.isPerson)
        let job = CallerLabel(
            actor: "launchd job x", via: nil, context: "launchd job x", trace: "traced", pname: "sh")
        #expect(job.name == "launchd job x")
    }

    @Test func onlyTheExactActorIsThePerson() {
        for actor in ["you (program)", "You", "you ", "yo\u{202E}u", "you\u{00AD}", "you\u{FE0F}"] {
            let label = CallerLabel(actor: actor, via: nil, context: nil, trace: "traced", pname: "x")
            #expect(!label.isPerson)
            #expect(label.name != "you")
        }
        // The client's own claim is never the person either.
        let claimed = CallerLabel(actor: nil, via: nil, context: nil, trace: "untraceable", pname: "you")
        #expect(claimed.name == "you (program)")
        #expect(!claimed.isPerson)
    }

    @Test(arguments: [
        "You", " you", "you ", "you\u{A0}", "you" + String(repeating: " ", count: 70) + "x",
        "you via release.sh",
    ])
    func claimsThatReadAsThePersonAreMarked(claim: String) {
        let old = CallerLabel(actor: nil, via: nil, context: nil, trace: nil, pname: claim)
        let named = CallerLabel(actor: claim, via: nil, context: nil, trace: "traced", pname: "x")
        for label in [old, named] {
            #expect(label.key.hasSuffix(" (program)"))
            #expect(label.key.lowercased().hasPrefix("you"))
            #expect(label.key.unicodeScalars.count <= 64)
            #expect(!label.isPerson)
        }
    }

    @Test func onlyTheActorFieldGivesTheBareWords() {
        func key(_ actor: String?, _ pname: String, _ trace: String? = nil) -> String {
            CallerLabel(actor: actor, via: nil, context: nil, trace: trace, pname: pname).key
        }
        #expect(key("you", "x") == "you")
        #expect(key("unknown", "x") == "unknown")
        #expect(key("Unknown", "x") == "Unknown (program)")
        #expect(key(nil, "unknown") == "unknown (program)")
        #expect(key(nil, "you", "untraceable") == "you (program)")
        #expect(key("you (program)", "x") == "you (program)")
        #expect(key(nil, "  \u{A0}") == "unknown")
        #expect(key("  ", "make") == "make")
        let long = key("you " + String(repeating: "x", count: 80), "x")
        #expect(long.hasSuffix("x (program)"))
        #expect(long.unicodeScalars.count == 64)
        let via = CallerLabel(actor: "claude", via: "you", context: nil, trace: "traced", pname: "x")
        #expect(via.name == "claude via you (program)")
    }

    @Test func fallbacksWithoutActor() {
        #expect(CallerLabel(actor: nil, via: nil, context: nil, trace: nil, pname: "zsh").name == "zsh")
        #expect(CallerLabel(actor: "", via: nil, context: nil, trace: "untraceable", pname: "make").name == "make")
        #expect(CallerLabel(actor: nil, via: nil, context: nil, trace: "traced", pname: "zsh").name == "unknown")
        #expect(CallerLabel(actor: nil, via: nil, context: nil, trace: nil, pname: "").name == "unknown")
    }

    @Test func untracedUnlessTraced() {
        let expected: [(String, Traced)] = [
            ("traced", .fully), ("partly", .partly), ("untraceable", .not), ("new", .not),
        ]
        for (trace, traced) in expected {
            let label = CallerLabel(actor: "claude", via: nil, context: nil, trace: trace, pname: "x")
            #expect(label.traced == traced)
            #expect(label.isUntraced == (traced != .fully))
        }
        #expect(CallerLabel(actor: "claude", via: nil, context: nil, trace: nil, pname: "x").traced == .not)
    }

    @Test func hostileCharactersAreReplacedAndLabelsCut() {
        let label = CallerLabel(
            actor: "cl\u{202E}au\u{1B}de", via: "a\u{00AD}b\u{200B}c\n",
            context: String(repeating: "x", count: 100), trace: "traced", pname: "x")
        #expect(label.name == "cl?au?de via a?b?c?")
        #expect(label.detail == String(repeating: "x", count: 64))
    }
}

@Suite struct StripModelTests {
    @Test func oneHeldEntryAndAReadHalfway() throws {
        let strip = try #require(StripModel(
            status: status([held("A", "2026-12-30T08:00:00Z", "2026-12-30T10:00:00Z")]),
            snapshot: snapshot([
                ("A", "2026-12-30T07:59:59Z"), ("A", "2026-12-30T09:00:00Z"), ("A", "2026-12-30T10:00:01Z"),
            ]),
            now: instant("2026-12-30T08:30:00Z")))
        #expect(strip.start == instant("2026-12-30T08:00:00Z"))
        #expect(strip.end == instant("2026-12-30T10:00:00Z"))
        #expect(strip.marks == [0.5])
        #expect(strip.now == 0.25)
    }

    @Test func spansEarliestLoadToLatestExpiry() throws {
        let strip = try #require(StripModel(
            status: status([
                held("A", "2026-12-30T09:00:00Z", "2026-12-30T12:00:00Z"),
                held("B", "2026-12-30T08:00:00Z", "2026-12-30T10:00:00Z"),
                ["name": "C", "fresh": false, "vault": "v"],
            ]),
            snapshot: snapshot([]), now: instant("2026-12-30T13:00:00Z")))
        #expect(strip.start == instant("2026-12-30T08:00:00Z"))
        #expect(strip.end == instant("2026-12-30T12:00:00Z"))
        #expect(strip.now == 1)
    }

    @Test func emptyWindowDoesNotDivide() throws {
        let strip = try #require(StripModel(
            status: status([held("A", "2026-12-30T08:00:00Z", "2026-12-30T08:00:00Z")]),
            snapshot: snapshot([("A", "2026-12-30T08:00:00Z"), ("A", "2026-12-30T08:00:01Z")]),
            now: instant("2026-12-30T08:00:00Z")))
        #expect(strip.marks == [0])
        #expect(strip.now == 1)
    }

    @Test func entryThatIsNotHeldDoesNotShapeTheWindow() throws {
        let strip = try #require(StripModel(
            status: status([
                held("A", "2026-12-30T08:00:00Z", "2026-12-30T10:00:00Z"),
                ["name": "B", "fresh": false, "vault": "v", "expires_at": "2026-12-30T20:00:00Z"],
            ]),
            snapshot: snapshot([]), now: instant("2026-12-30T09:00:00Z")))
        #expect(strip.start == instant("2026-12-30T08:00:00Z"))
        #expect(strip.end == instant("2026-12-30T10:00:00Z"))
    }

    @Test func nothingHeldIsNoStrip() {
        let now = instant("2026-12-30T08:00:00Z")
        #expect(StripModel(status: nil, snapshot: snapshot([]), now: now) == nil)
        #expect(StripModel(status: status([]), snapshot: snapshot([]), now: now) == nil)
    }
}

@Suite struct LaneModelTests {
    @Test func onePerEntryWithReadsTimeLeftAndError() {
        var failed: [String: Any] = ["name": "B", "fresh": false, "vault": "v"]
        failed["last_error"] = "boom"
        failed["last_error_code"] = "timeout"
        failed["last_error_at"] = "2026-12-30T08:10:00Z"
        let lanes = LaneModel.lanes(
            status: status([held("A", "2026-12-30T08:00:00Z", "2026-12-30T10:00:00Z"), failed]),
            snapshot: snapshot([
                ("A", "2026-12-30T07:00:00Z"), ("A", "2026-12-30T09:00:00Z"), ("B", "2026-12-30T08:30:00Z"),
            ]),
            now: instant("2026-12-30T09:30:00Z"))
        #expect(lanes.map(\.name) == ["A", "B"])
        #expect(lanes[0].marks == [0.5])
        #expect(lanes[0].reads == 1)
        #expect(lanes[0].timeLeft == 1800)
        #expect(lanes[0].held == 0...1)
        #expect(lanes[0].lastError == nil)
        // Read, but not loaded now: there is no load to count from.
        #expect(lanes[1].marks == [])
        #expect(lanes[1].timeLeft == nil)
        #expect(lanes[1].held == nil)
        #expect(lanes[1].lastError == "boom")
        #expect(lanes[1].lastErrorCode == .timeout)
        #expect(lanes[1].lastErrorAt == instant("2026-12-30T08:10:00Z"))
    }

    @Test func emptyWindowPutsHoldAndMarksAtTheStart() {
        let lanes = LaneModel.lanes(
            status: status([held("A", "2026-12-30T08:00:00Z", "2026-12-30T08:00:00Z")]),
            snapshot: snapshot([("A", "2026-12-30T08:00:00Z")]), now: instant("2026-12-30T09:00:00Z"))
        #expect(lanes[0].marks == [0])
        #expect(lanes[0].held == 0...0)
    }

    // Loaded again at 17:00: what was read before is not of this value.
    @Test func readsCountFromTheSecretsOwnLastLoad() {
        let lanes = LaneModel.lanes(
            status: status([
                held("A", "2026-12-30T17:00:00Z", "2026-12-30T21:00:00Z"),
                held("B", "2026-12-30T08:00:00Z", "2026-12-30T21:00:00Z"),
                ["name": "C", "fresh": false, "vault": "v"],
            ]),
            snapshot: snapshot([
                ("A", "2026-12-30T09:00:00Z"), ("A", "2026-12-30T16:59:59Z"), ("A", "2026-12-30T18:00:00Z"),
                ("B", "2026-12-30T09:00:00Z"), ("C", "2026-12-30T09:00:00Z"),
            ]),
            now: instant("2026-12-30T19:00:00Z"))
        #expect(lanes.map(\.reads) == [1, 1, 0])
    }

    @Test func longNamesAreMatchedWhole() {
        let prefix = String(repeating: "N", count: 64)
        let one = prefix + String(repeating: "A", count: 16)
        let two = prefix + String(repeating: "B", count: 16)
        let log = snapshot([(one, "2026-12-30T09:00:00Z"), (two, "2026-12-30T09:00:00Z"), (two, "2026-12-30T09:30:00Z")])
        let lanes = LaneModel.lanes(
            status: status([
                held(one, "2026-12-30T08:00:00Z", "2026-12-30T10:00:00Z"),
                held(two, "2026-12-30T08:00:00Z", "2026-12-30T10:00:00Z"),
            ]),
            snapshot: log, now: instant("2026-12-30T09:45:00Z"))
        #expect(lanes.map(\.reads) == [1, 2])
        #expect(lanes.map(\.displayName) == [one, two])
        #expect(log.readsByActor(on: instant("2026-12-30T09:00:00Z"))[two] == ["zsh": 2])
    }

    @Test func hostileNameIsNeutralisedForDisplayAndMatchedRaw() {
        let name = "A\u{202E}B"
        let log = snapshot([(name, "2026-12-30T09:00:00Z")])
        let lanes = LaneModel.lanes(
            status: status([held(name, "2026-12-30T08:00:00Z", "2026-12-30T10:00:00Z")]),
            snapshot: log, now: instant("2026-12-30T09:45:00Z"))
        #expect(lanes[0].name == name)
        #expect(lanes[0].displayName == "A?B")
        #expect(lanes[0].reads == 1)
        #expect(log.lastRead?.name == name)
        #expect(log.lastRead?.displayName == "A?B")
    }

    @Test func expiredEntryHasNoTimeLeftBelowZeroAndNoWindowMeansNoReads() {
        let now = instant("2026-12-30T11:00:00Z")
        let expired = LaneModel.lanes(
            status: status([held("A", "2026-12-30T08:00:00Z", "2026-12-30T10:00:00Z")]),
            snapshot: snapshot([]), now: now)
        #expect(expired[0].timeLeft == 0)
        let empty = LaneModel.lanes(
            status: status([["name": "A", "fresh": false, "vault": "v"]]),
            snapshot: snapshot([("A", "2026-12-30T08:00:00Z")]), now: now)
        #expect(empty[0].reads == 0)
        #expect(LaneModel.lanes(status: nil, snapshot: snapshot([]), now: now).isEmpty)
    }
}
