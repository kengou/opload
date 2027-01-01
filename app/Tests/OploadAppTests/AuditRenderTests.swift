// Off-screen pictures of the audit log and the caller detail, from fixed data.
import Foundation
import AppKit
import SwiftUI
import Testing

@testable import OploadApp
@testable import OploadKit

private func record(
    _ time: String, _ mode: String = "get", item: String? = nil, cached: Bool? = nil, error: String? = nil,
    source: String? = nil, cleared: Int? = nil, actor: String? = "claude", via: String? = nil,
    context: String? = "in iTerm2", trace: String? = "traced", pname: String = "zsh"
) -> AuditRecord {
    let entry = AuditEntry(
        v: 2, ts: time, pid: 1, ppid: 1, pname: pname, user: "u", mode: mode, vault: item.map { _ in "Work" },
        item: item, cached: cached, error: error, source: source, cleared: cleared, actor: actor, via: via,
        context: context, trace: trace)
    return AuditRecord(entry: entry, date: RFC3339.date(from: time)!)
}

/// Oldest first, as the store has them.
private let mixed = [
    record("2026-12-29T09:02:10Z", "warm", item: "JIRA_PAT", cached: false, actor: "you"),
    record("2026-12-30T09:02:10Z", "warm", item: "GITLAB_TOKEN", cached: false, actor: "you"),
    record(
        "2026-12-30T09:02:11Z", "warm", item: "DB_PASSWORD", cached: false,
        error: "not found in 1Password\nop said: …", actor: "you"),
    record("2026-12-30T11:20:00Z", "add", item: "SENTRY_AUTH_TOKEN", actor: "Opload", context: nil),
    record(
        "2026-12-30T16:05:33Z", item: "NPM_TOKEN", cached: true, actor: nil, context: nil,
        trace: "untraceable", pname: "node"),
    record(
        "2026-12-30T17:00:00Z", "clear", source: "screen_lock", cleared: 7, actor: nil, context: nil,
        trace: nil, pname: ""),
    record("2026-12-30T17:00:05Z", item: "GH_TOKEN", error: "locked", actor: "make", via: "deploy.py"),
    record(
        "2026-12-30T17:58:40Z", item: "AWS_SECRET_ACCESS_KEY", cached: true, actor: "you", via: "release.sh",
        trace: "partly"),
    record("2026-12-30T18:34:10Z", item: "GITLAB_TOKEN", cached: true),
]

private func model(_ records: [AuditRecord], secret: String? = nil, reader: ReaderKey? = nil) -> AuditModel {
    AuditModel(
        snapshot: AuditSnapshot(records: records, undecodableLines: 0, timeZone: TimeZone(identifier: "UTC")!),
        filter: .all, secret: secret, reader: reader, now: RFC3339.date(from: "2026-12-30T18:36:00Z")!)
}

/// The note on lines that were not read is drawn.
@MainActor
@Test func unreadableLinesAreOnTheScreen() throws {
    let pictures = try [0, 3].map { count in
        let log = AuditSnapshot(records: mixed, undecodableLines: count, timeZone: .gmt)
        let shown = AuditModel(snapshot: log, filter: .all, secret: nil, now: mixed[8].date)
        let content = AuditContent(model: shown, filter: .constant(.all), lazy: false)
            .frame(width: 1050, height: 620)
        return try snapshot(content, named: "audit-unreadable-\(count)", scrolls: true)
    }
    for scheme in [ColorScheme.light, .dark] {
        #expect(pictures[0][scheme]?.tiffRepresentation != pictures[1][scheme]?.tiffRepresentation, "\(scheme)")
    }
}

private let lists: [(String, AuditModel)] = [
    ("audit-mixed", model(mixed)),
    ("audit-secret", model(mixed, secret: "GITLAB_TOKEN")),
    ("audit-reader", model(mixed, reader: ReaderKey(entry: mixed[8].entry))),
    ("audit-empty", model([])),
]

/// The narrowest detail areas of the window, a middle one and the mockup's.
@MainActor
@Test(picturesOnly, arguments: [440, 540, 700, 1050], lists.map(\.0))
func auditListRenders(width: Int, name: String) throws {
    let model = try #require(lists.first { $0.0 == name }).1
    let content = AuditContent(model: model, filter: .constant(.all), lazy: false)
        .frame(width: CGFloat(width), height: 620)
    try snapshot(content, named: "\(name)-\(width)", scrolls: true)
}

@MainActor
@Test(picturesOnly, arguments: [("traced", 8), ("partly", 7), ("untraceable", 4), ("own-clear", 5), ("app", 3), ("load", 1)])
func callerDetailRenders(name: String, index: Int) throws {
    let content = CallerDetailContent(model: model(mixed), record: mixed[index]).frame(width: 560)
    try snapshot(content, named: "detail-\(name)")
}

/// The explanation is folded until it is asked for.
@MainActor
@Test func callerDetailFoldsTheExplanation() throws {
    let heights = [false, true].map { explains in
        let content = CallerDetailContent(model: model(mixed), record: mixed[1], explains: explains)
        return NSHostingView(rootView: content.frame(width: 560)).fittingSize.height
    }
    #expect(heights[0] < 380)
    #expect(heights[1] > heights[0] + 200)
    try snapshot(
        CallerDetailContent(model: model(mixed), record: mixed[1], explains: true).frame(width: 560),
        named: "detail-load-explained")
}

/// A name from the log has no limit: the header must not take the screen for it.
@MainActor
@Test func longScopeKeepsTheHeaderShort() throws {
    let name = String(repeating: "A_VERY_LONG_NAME_", count: 600)
    let narrow = model(mixed, secret: name)
    let content = AuditContent(model: narrow, filter: .constant(.all), lazy: false)
    // The table takes what is left, so this is the height of what is around it.
    let host = NSHostingView(rootView: content.frame(width: 440).fixedSize(horizontal: false, vertical: true))
    #expect(host.fittingSize.height < 300)
    try snapshot(content.frame(width: 440, height: 620), named: "audit-long-name-440", scrolls: true)
}

/// The only amber thing in this list is the caller, so it must be in the picture:
/// on screen at every width, and in that colour.
@MainActor
@Test(arguments: [440, 540, 700])
func untracedCallerIsAmberOnScreen(width: Int) throws {
    let untraced = record("2026-12-30T18:00:00Z", item: "A", cached: true, actor: "node", trace: "partly")
    let content = AuditContent(model: model([untraced]), filter: .constant(.all), lazy: false)
        .frame(width: CGFloat(width), height: 300)
    for (scheme, image) in try snapshot(content, named: "audit-untraced-\(width)", scrolls: true) {
        #expect(amberPixels(image, scheme) > 5, "\(scheme)")
    }
}

private func amberPixels(_ image: NSBitmapImageRep, _ scheme: ColorScheme) -> Int {
    let amber = Theme.palette(scheme, .standard).waiting
    var found = 0
    for x in stride(from: 0, to: image.pixelsWide, by: 2) {
        for y in stride(from: 0, to: image.pixelsHigh, by: 2) {
            guard let color = image.colorAt(x: x, y: y)?.usingColorSpace(.sRGB) else { continue }
            let channels = [color.redComponent, color.greenComponent, color.blueComponent]
            let near = zip(channels, [16, 8, 0]).allSatisfy { abs(Int($0 * 255) - (amber >> $1 & 0xFF)) < 24 }
            if near { found += 1 }
        }
    }
    return found
}

/// The mark is amber whatever the name is, so the name has to add to it.
@MainActor
@Test func untracedNameItselfIsAmber() throws {
    let pictures = try ["n", String(repeating: "n", count: 30)].map { actor in
        let untraced = record("2026-12-30T18:00:00Z", item: "A", cached: true, actor: actor, trace: "partly")
        let content = AuditContent(model: model([untraced]), filter: .constant(.all), lazy: false)
            .frame(width: 1050, height: 300)
        return try snapshot(content, named: "audit-untraced-name-\(actor.count)", scrolls: true)
    }
    for scheme in [ColorScheme.light, .dark] {
        let short = amberPixels(try #require(pictures[0][scheme]), scheme)
        let long = amberPixels(try #require(pictures[1][scheme]), scheme)
        #expect(long > short * 3 / 2, "\(scheme): \(short), \(long)")
    }
}

@Test func narrowHeaderNamesTheCaller() {
    #expect(AuditColumns(width: 492).answeredTitle == "Answered / asked by")
    #expect(AuditColumns(width: 652).answeredTitle == "Answered")
}

/// Amber is for what needs a look: a normal load has none of it.
@MainActor
@Test(arguments: [440, 700])
func aNormalLoadHasNoAmber(width: Int) throws {
    let load = record("2026-12-30T18:00:00Z", "warm", item: "A", cached: false, actor: "Opload", context: nil)
    let content = AuditContent(model: model([load]), filter: .constant(.all), lazy: false)
        .frame(width: CGFloat(width), height: 300)
    // The picker's accent is no amber either.
    for (scheme, image) in try snapshot(content, named: "audit-load-\(width)", scrolls: true) {
        #expect(amberPixels(image, scheme) == 0, "\(scheme)")
    }
}

/// The reader's filter has a heading and a button of its own on the screen.
@MainActor
@Test func theReaderFilterIsOnTheScreen() throws {
    let pictures = try [model(mixed), model(mixed, reader: ReaderKey(entry: mixed[8].entry))].enumerated().map {
        let content = AuditContent(model: $0.element, filter: .constant(.all), lazy: false)
            .frame(width: 700, height: 620)
        return try snapshot(content, named: "audit-reader-or-all-\($0.offset)", scrolls: true)
    }
    for scheme in [ColorScheme.light, .dark] {
        #expect(pictures[0][scheme]?.tiffRepresentation != pictures[1][scheme]?.tiffRepresentation, "\(scheme)")
    }
}
