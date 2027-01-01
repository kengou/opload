// Off-screen pictures of the views, from fixed data: no monitor, no clock, no
// window. With OPLOAD_SNAPSHOT_DIR set they are written there as PNG files.
import AppKit
import Foundation
import SwiftUI
import Testing
import Vision

@testable import OploadApp
@testable import OploadKit

/// For the tests that only draw a picture and check nothing about it.
let picturesOnly = ConditionTrait.enabled(
    if: ProcessInfo.processInfo.environment["OPLOAD_SNAPSHOT_DIR"] != nil, "set OPLOAD_SNAPSHOT_DIR for pictures")

/// An opaque stand-in for the system's panel, which cannot be rendered off
/// screen: 0xRRGGBB.
private func panel(_ scheme: ColorScheme) -> Int {
    scheme == .dark ? 0x212121 : 0xEDEDED
}

/// Renders `view` light and dark on `panel`,
/// and writes `<name>-light.png` and `<name>-dark.png`. Also for the render
/// tests of later screens.
///
/// `ImageRenderer` leaves a `ScrollView` blank: with `scrolls` the view is drawn
/// by a hosting view instead, still in no window.
@MainActor @discardableResult
func snapshot(_ view: some View, named name: String, scrolls: Bool = false) throws -> [ColorScheme: NSBitmapImageRep] {
    // Glass is drawn off screen only once a hosting view exists; this opens no window.
    _ = NSHostingView(rootView: EmptyView())
    var images: [ColorScheme: NSBitmapImageRep] = [:]
    for scheme in [ColorScheme.light, .dark] {
        let gray = Double(panel(scheme) & 0xFF) / 255
        let content = view.background(Color(.sRGB, white: gray)).environment(\.colorScheme, scheme)
        let image: CGImage
        if scrolls {
            let host = NSHostingView(rootView: content)
            host.appearance = NSAppearance(named: scheme == .dark ? .darkAqua : .aqua)
            host.frame = NSRect(origin: .zero, size: host.fittingSize)
            host.layoutSubtreeIfNeeded()
            let bitmap = try #require(host.bitmapImageRepForCachingDisplay(in: host.bounds))
            host.cacheDisplay(in: host.bounds, to: bitmap)
            image = try #require(bitmap.cgImage)
        } else {
            let renderer = ImageRenderer(content: content)
            renderer.scale = 2
            image = try #require(renderer.cgImage)
        }
        #expect(image.width > 0 && image.height > 0)
        images[scheme] = NSBitmapImageRep(cgImage: image)
        guard let directory = ProcessInfo.processInfo.environment["OPLOAD_SNAPSHOT_DIR"] else { continue }
        let png = try #require(NSBitmapImageRep(cgImage: image).representation(using: .png, properties: [:]))
        let folder = URL(filePath: directory, directoryHint: .isDirectory)
        try FileManager.default.createDirectory(at: folder, withIntermediateDirectories: true)
        try png.write(to: folder.appending(path: "\(name)-\(scheme == .dark ? "dark" : "light").png"))
    }
    return images
}

/// The lines Vision reads in `image`. The revision is fixed, so that a system
/// update does not change what the tests read.
func recognizedText(_ image: CGImage) throws -> [String] {
    let request = VNRecognizeTextRequest()
    request.revision = VNRecognizeTextRequestRevision3
    request.usesLanguageCorrection = false
    try VNImageRequestHandler(cgImage: image).perform([request])
    return (request.results ?? []).compactMap { $0.topCandidates(1).first?.string }
}

private func instant(_ text: String) -> Date {
    RFC3339.date(from: text)!
}

private let now = instant("2026-12-30T18:36:00Z")

private func entry(_ name: String, loaded: Bool = true, lastError: String? = nil) -> EntryStatus {
    EntryStatus(
        name: name, fresh: loaded, vault: "Work", cachedAt: loaded ? "2026-12-30T09:02:00Z" : nil,
        expiresAt: loaded ? "2026-12-31T09:02:00Z" : nil, lastError: lastError)
}

private func status(
    _ entries: [EntryStatus], fetchingFor actor: String? = nil, kind: String = "load", profileError: String? = nil,
    profileErrorCode: AgentErrorCode? = nil, promptOpen: Bool = false
) -> AgentStatus {
    AgentStatus(
        pid: 1, startedAt: "2026-12-30T09:00:00Z", profile: "/nonexistent/profile.env", ttlSeconds: 86_400,
        entries: entries, auditDir: "",
        opAccount: "", clearOn: "lock", lockWatch: "active", profileError: profileError,
        profileErrorCode: profileErrorCode,
        fetching: actor.map { Fetching(since: "2026-12-30T18:35:00Z", kind: kind, actor: $0) }, promptOpen: promptOpen)
}

private func changedProfile(_ status: AgentStatus) -> AgentStatus {
    var status = status
    status.profileChange = ProfileChange(added: ["X"], usable: true)
    return status
}

/// 86 reads between the load and now, the last one of `GITLAB_TOKEN`.
private let reads: [AuditRecord] = (0..<86).map { index in
    // Uneven gaps, the same every time.
    let seconds = index == 85 ? 34_320 : (index * 7919 + index * index * 131) % 33_000
    let date = instant("2026-12-30T09:02:00Z").addingTimeInterval(Double(seconds))
    let entry = AuditEntry(
        v: 2, ts: "", pid: 1, ppid: 1, pname: "sh", user: "u", mode: "get",
        item: index == 85 ? "GITLAB_TOKEN" : "OTHER", cached: true, actor: "claude", trace: "traced")
    return AuditRecord(entry: entry, date: date)
}.sorted { $0.date < $1.date }

private func model(
    _ state: MonitorState, _ status: AgentStatus?, records: [AuditRecord] = [], canCancel: Bool = false,
    offeredAction: OfferedAction? = nil, needsRestart: Bool = false, route: Route = .load,
    lastActionError: ActionError? = nil, isLoading: Bool = false, loadWasCancelled: Bool = false,
    needsAccount: Bool = false
) -> PopoverModel {
    PopoverModel(
        state: state, status: status,
        snapshot: AuditSnapshot(records: records, undecodableLines: 0, timeZone: TimeZone(identifier: "UTC")!),
        now: now, canCancel: canCancel, offeredAction: offeredAction, needsRestart: needsRestart, route: route,
        lastActionError: lastActionError, isLoading: isLoading, loadWasCancelled: loadWasCancelled,
        needsAccount: needsAccount)
}

private let untracedRead = AuditRecord(
    entry: AuditEntry(
        v: 2, ts: "", pid: 1, ppid: 1, pname: "sh", user: "u", mode: "get", item: "GITLAB_TOKEN", cached: true,
        actor: "release-helper", trace: "partly"),
    date: instant("2026-12-30T18:34:00Z"))

/// The pixels of a rectangle given in points, as luminance and 0xRRGGBB.
private func pixels(_ image: NSBitmapImageRep, x: Range<Int>, y: Range<Int>) -> [(x: Int, hex: Int)] {
    var found: [(x: Int, hex: Int)] = []
    for column in stride(from: x.lowerBound * 2, to: x.upperBound * 2, by: 1) {
        for row in stride(from: y.lowerBound * 2, to: min(y.upperBound * 2, image.pixelsHigh), by: 1) {
            guard let color = image.colorAt(x: column, y: row)?.usingColorSpace(.sRGB) else { continue }
            let channel = { (value: CGFloat) in Int((value * 255).rounded()) }
            let hex = channel(color.redComponent) << 16 | channel(color.greenComponent) << 8
                | channel(color.blueComponent)
            found.append((column / 2, hex))
        }
    }
    return found
}

/// Where the round button sits in a popover of width 340.
private let buttonColumn = 266..<322
private let buttonRows = 52..<108

@MainActor
@Test(arguments: ["empty", "loaded"])
func roundButtonIsDrawn(name: String) throws {
    let model = try #require(states.first { $0.0 == name }).1
    for (scheme, image) in try snapshot(PopoverContent(model: model), named: name) {
        let drawn = pixels(image, x: buttonColumn, y: buttonRows).count { ratio($0.hex, panel(scheme)) > 1.05 }
        #expect(drawn > 200, "\(scheme)")
    }
}

@MainActor
@Test func disabledSymbolShows() throws {
    let model = try #require(states.first { $0.0 == "starting" }).1
    for (scheme, image) in try snapshot(PopoverContent(model: model), named: "starting") {
        // The middle of the button: the symbol and the glass around it.
        let inner = pixels(image, x: 279..<309, y: 65..<95).map { luminance($0.hex) }
        let (low, high) = (try #require(inner.min()), try #require(inner.max()))
        #expect((high + 0.05) / (low + 0.05) >= 2.5, "\(scheme)")
    }
}

@MainActor
@Test func untracedNameIsAmber() throws {
    let model = try #require(states.first { $0.0 == "untraced" }).1
    for (scheme, image) in try snapshot(PopoverContent(model: model), named: "untraced") {
        let amber = Theme.palette(scheme, .standard).waiting
        let near = { (hex: Int) in
            [16, 8, 0].allSatisfy { abs((hex >> $0 & 0xFF) - (amber >> $0 & 0xFF)) < 24 }
        }
        let height = image.pixelsHigh / 2
        let first = pixels(image, x: 0..<340, y: (height - 40)..<height).filter { near($0.hex) }.map(\.x).min()
        // Right after "Last: ", not only at "(not traced)" behind the name.
        #expect((first ?? 340) < 70, "\(scheme)")
    }
}

/// The longest title and the longest warning are whole.
@MainActor
@Test(arguments: [
    ("confirm", ["Confirm", "it's you", "With Touch ID or", "your password", "Asked by claude"]),
    ("profile-changed", ["Your profile file was", "outside Opload", "Show"]),
])
func theProfileTextsAreWhole(name: String, expected: [String]) throws {
    let model = try #require(states.first { $0.0 == name }).1
    let images = try snapshot(PopoverContent(model: model), named: name)
    let drawn = try recognizedText(try #require(images[.light]?.cgImage))
    for text in expected {
        #expect(drawn.contains { $0.contains(text) }, "\(text) in \(drawn)")
    }
}

private let states: [(String, PopoverModel)] = [
    ("empty", model(.notRunning, nil)),
    ("starting", model(.starting, nil)),
    (
        "untraced",
        model(.running(pid: 1), status([entry("GITLAB_TOKEN")]), records: [untracedRead])
    ),
    ("waiting", model(.waitingForApproval, status([entry("A", loaded: false)], fetchingFor: "claude"), canCancel: true)),
    ("waiting-app", model(.waitingForApproval, status([], fetchingFor: "Opload"), canCancel: true, isLoading: true)),
    ("waiting-loaded", model(.waitingForApproval, status([entry("A")], fetchingFor: "claude"))),
    ("loaded", model(.running(pid: 1), status([entry("GITLAB_TOKEN")]), records: reads)),
    (
        "loaded-failed",
        model(
            .running(pid: 1), status([entry("GITLAB_TOKEN"), entry("B", loaded: false, lastError: "no such item")]),
            records: reads)
    ),
    (
        "no-secrets",
        model(
            .running(pid: 1),
            status([], profileError: "the profile has no entries", profileErrorCode: .emptyProfile),
            route: .addFromOnePassword)
    ),
    ("incompatible", model(.incompatible, nil, offeredAction: .restartAgent)),
    (
        "prompt-open",
        model(.running(pid: 1), status([entry("A", loaded: false)], promptOpen: true), loadWasCancelled: true)
    ),
    (
        "prompt-open-loaded",
        model(.running(pid: 1), status([entry("GITLAB_TOKEN")], promptOpen: true), records: reads)
    ),
    ("no-account", model(.running(pid: 1), status([entry("A", loaded: false)]), needsAccount: true)),
    (
        "start-failed",
        model(.failed(code: .appMissing, message: "opload cannot find the 1Password app in Applications"), nil, offeredAction: .tryAgain)
    ),
    (
        "lock-watch",
        model(.running(pid: 1), status([entry("GITLAB_TOKEN")]), records: reads, needsRestart: true)
    ),
    (
        "loaded-failed-three",
        model(
            .running(pid: 1),
            status(
                [entry("GITLAB_TOKEN")]
                    + ["B", "C", "D"].map { entry($0, loaded: false, lastError: "no such item") }),
            records: reads)
    ),
    (
        "loaded-expired",
        model(.running(pid: 1), status([entry("GITLAB_TOKEN"), entry("B", loaded: false)]), records: reads)
    ),
    ("profile-changed", model(.running(pid: 1), changedProfile(status([entry("GITLAB_TOKEN")])), records: reads)),
    ("confirm", model(.waitingForApproval, status([entry("A")], fetchingFor: "claude", kind: "confirm"))),
    ("waiting-program", model(.waitingForApproval, status([], fetchingFor: "Opload"), canCancel: true)),
    (
        "locked",
        model(
            .running(pid: 1), status([]),
            lastActionError: ActionError(code: .locked, message: "the screen is locked"))
    ),
    (
        "action-error",
        model(
            .running(pid: 1), status([entry("A", loaded: false, lastError: "not signed in")]),
            lastActionError: ActionError(
                code: .notSignedIn,
                message: "not signed in to 1Password — run `op signin` (or unlock the 1Password app), then retry"))
    ),
]

@MainActor
@Test(picturesOnly, arguments: states.map(\.0))
func popoverRenders(name: String) throws {
    let model = try #require(states.first { $0.0 == name }).1
    try snapshot(PopoverContent(model: model), named: name)
}

/// WCAG relative luminance of 0xRRGGBB.
private func luminance(_ hex: Int) -> Double {
    let channels = [16, 8, 0].map { shift -> Double in
        let value = Double(hex >> shift & 0xFF) / 255
        return value <= 0.03928 ? value / 12.92 : pow((value + 0.055) / 1.055, 2.4)
    }
    return 0.2126 * channels[0] + 0.7152 * channels[1] + 0.0722 * channels[2]
}

private func ratio(_ first: Int, _ second: Int) -> Double {
    let (a, b) = (luminance(first), luminance(second))
    return (max(a, b) + 0.05) / (min(a, b) + 0.05)
}

@MainActor
@Test(arguments: [ColorScheme.light, .dark])
func paletteHasContrast(scheme: ColorScheme) {
    // What the pictures are drawn on; the real material cannot be measured off
    // screen.
    let background = panel(scheme)
    let normal = Theme.palette(scheme, .standard)
    let increased = Theme.palette(scheme, .increased)
    for color in [\Theme.Palette.accent, \.waiting, \.failure, \.secondary] {
        #expect(ratio(normal[keyPath: color], background) >= 4.5)
        #expect(ratio(increased[keyPath: color], background) > ratio(normal[keyPath: color], background))
    }
    #expect(ratio(normal.onAccent, normal.accent) >= 4.5)
    #expect(ratio(increased.onAccent, increased.accent) >= 4.5)
}

// The popover's ground is the system's glass, which a bright desktop lightens:
// this is the lightest it is taken to be.
@Test func theDarkPopoversSecondaryTextIsReadable() {
    let glass = 0x4A4F4C
    let standard = ratio(Theme.palette(.dark, .standard).popoverSecondary, glass)
    #expect(standard >= 4.5)
    // "Increase contrast" never lowers it.
    #expect(ratio(Theme.palette(.dark, .increased).popoverSecondary, glass) >= standard)
}

// MARK: - The console

/// Secrets, how often each was read and by whom, as in the mockup.
private let consoleReads: [(name: String, count: Int, actor: String)] = [
    ("GITLAB_TOKEN", 23, "claude"), ("JIRA_PAT", 18, "claude"), ("GH_TOKEN", 16, "you"),
    ("AWS_SECRET_ACCESS_KEY", 14, "make"), ("DATADOG_API_KEY", 9, "deploy.py"), ("NPM_TOKEN", 5, "you"),
    ("SENTRY_AUTH_TOKEN", 1, "you"),
]

private func today(
    _ status: AgentStatus?, untraced: Bool = false, state: MonitorState? = nil,
    consoleReads: [(name: String, count: Int, actor: String)] = consoleReads
) -> TodayModel {
    var records: [AuditRecord] = []
    for (index, secret) in consoleReads.enumerated() where status != nil {
        let load = AuditEntry(
            v: 2, ts: "", pid: 1, ppid: 1, pname: "sh", user: "u", mode: "warm", item: secret.name, cached: false,
            actor: "you", trace: "traced")
        records.append(AuditRecord(entry: load, date: instant("2026-12-30T09:02:00Z")))
        for read in 0..<secret.count {
            let seconds = (read * 7919 + index * 4111 + read * read * 131) % 34_000
            let entry = AuditEntry(
                v: 2, ts: "", pid: 1, ppid: 1, pname: "sh", user: "u", mode: "get", item: secret.name, cached: true,
                actor: secret.actor, trace: untraced && secret.actor == "make" ? "partly" : "traced")
            records.append(
                AuditRecord(entry: entry, date: instant("2026-12-30T09:03:00Z").addingTimeInterval(Double(seconds))))
        }
    }
    return TodayModel(
        state: state ?? (status == nil ? .notRunning : .running(pid: 1)), status: status,
        snapshot: AuditSnapshot(
            records: records.sorted { $0.date < $1.date }, undecodableLines: 0,
            timeZone: TimeZone(identifier: "UTC")!),
        now: now)
}

private let allLoaded = consoleReads.map { entry($0.name) }

private let todayStates: [(String, TodayModel)] = [
    ("today-loaded", today(status(allLoaded))),
    (
        "today-failed",
        today(
            status(allLoaded + [entry("DB_PASSWORD", loaded: false, lastError: "not found in 1Password")]),
            untraced: true)
    ),
    ("today-empty", today(nil)),
    ("today-starting", today(nil, state: .starting)),
    ("today-incompatible", today(nil, state: .incompatible)),
    ("today-failed-start", today(nil, state: .failed(code: .internal, message: "boom"))),
    ("today-others", today(status(allLoaded), consoleReads: manyCallers)),
    // Loaded the evening before, with one entry that failed since.
    (
        "today-yesterday",
        today(
            status([
                EntryStatus(
                    name: "GITLAB_TOKEN", fresh: true, vault: "Work", cachedAt: "2026-12-29T22:10:00Z",
                    expiresAt: "2026-12-30T22:10:00Z"),
                EntryStatus(
                    name: "DB_PASSWORD", fresh: false, vault: "Work", lastError: "the screen is locked",
                    lastErrorCode: .locked),
            ]), consoleReads: [])
    ),
]

/// Seven callers, one of them named `others`, and long names.
private let manyCallers: [(name: String, count: Int, actor: String)] = [
    ("GITLAB_TOKEN", 23, "others"), ("JIRA_PAT", 18, "claude"), ("GH_TOKEN", 16, "you"),
    ("AWS_SECRET_ACCESS_KEY", 14, "a-very-long-release-helper-script.sh"), ("DATADOG_API_KEY", 9, "deploy.py"),
    ("NPM_TOKEN", 5, "make"), ("SENTRY_AUTH_TOKEN", 1, "terraform"),
]

/// The person, two programs that call themselves so, and an untraced caller.
private let markedCallers: [(name: String, count: Int, actor: String)] = [
    ("GITLAB_TOKEN", 23, "you (program)"),
    ("JIRA_PAT", 18, "you " + String(repeating: "release-", count: 7)),
    ("GH_TOKEN", 16, "you"), ("AWS_SECRET_ACCESS_KEY", 14, "make"),
]

@MainActor
@Test(picturesOnly) func callerMarksRender() throws {
    let model = today(status(allLoaded), untraced: true, consoleReads: markedCallers)
    try snapshot(TodayContent(model: model).frame(width: 1050), named: "today-marks")
    try snapshot(TodayContent(model: model).frame(width: 540), named: "today-marks-540", scrolls: true)
}

/// The narrowest detail area of the window and a middle one.
@MainActor
@Test(arguments: [540, 700])
func narrowTodayIsNotCut(width: Int) throws {
    for (name, model) in [("loaded", todayStates[0].1), ("others", todayStates[6].1), ("yesterday", todayStates[7].1)] {
        let content = TodayContent(model: model)
        // Offered the width and no more: what needs more makes a wider picture.
        let renderer = ImageRenderer(content: content)
        renderer.proposedSize = ProposedViewSize(width: CGFloat(width), height: nil)
        renderer.scale = 1
        let image = try #require(renderer.cgImage)
        #expect(image.width <= width, "\(name)")
        try snapshot(content.frame(width: CGFloat(width)), named: "today-\(name)-\(width)", scrolls: true)
    }
}

/// The reads and the time left of all seven lanes are drawn, not left to a
/// sideways scroll, which this renderer leaves blank.
@MainActor
@Test func narrowTodayShowsTheReadsAndTheTimeLeft() throws {
    let renderer = ImageRenderer(
        content: TodayContent(model: todayStates[0].1).frame(width: 540).background(Color.white)
            .environment(\.colorScheme, .light))
    renderer.scale = 2
    let drawn = try recognizedText(try #require(renderer.cgImage))
    // Only the end of "14h 26m": the recognition sometimes reads it as two texts.
    #expect(drawn.count { $0.contains("26m") } == 7, "\(drawn)")
    for reads in ["23", "18", "16", "14"] {
        #expect(drawn.contains { $0.hasPrefix(reads) }, "\(reads) in \(drawn)")
    }
}

@MainActor
private func scrollsSideways(_ view: NSView) -> Bool {
    view is NSScrollView || view.subviews.contains { scrollsSideways($0) }
}

/// A window 720 pt wide, the smallest, leaves 540, 510 or 440 pt beside a side
/// menu of 180, 210 or 280. `TodayContent` has no scroll view but the table's.
/// Drawn by a hosting view in no window.
@MainActor
@Test(arguments: [440, 510, 540], [1, 3, 6])
func whoReadWhatFitsTheSmallestWindow(width: Int, callers: Int) throws {
    let actors = ["you", "claude", "a-very-long-release-helper-script.sh", "make", "deploy.py", "terraform"]
    // The longest name takes its turn with each caller.
    let reads = (0..<6).map { index in
        (name: index == 0 ? "AWS_SECRET_ACCESS_KEY_OF_THE_PRODUCTION_ACCOUNT" : "TOKEN_\(index)", count: 6 - index,
         actor: actors[index % callers])
    }
    let model = today(status(reads.map { entry($0.name) }), consoleReads: reads)
    #expect(model.columns.count == callers)
    let content = TodayContent(model: model).frame(width: CGFloat(width))
    let host = NSHostingView(rootView: content)
    host.frame = NSRect(origin: .zero, size: host.fittingSize)
    host.layoutSubtreeIfNeeded()
    #expect(scrollsSideways(host) == (callers == 6))
    try snapshot(content, named: "today-callers-\(callers)-\(width)", scrolls: true)
}

/// The width beside the side menu in a window of the mockup's size.
@MainActor
@Test(picturesOnly, arguments: todayStates.map(\.0))
func todayRenders(name: String) throws {
    let model = try #require(todayStates.first { $0.0 == name }).1
    try snapshot(TodayContent(model: model).frame(width: 1050), named: name)
}

/// The list itself cannot be drawn off screen; its rows can.
@MainActor
@Test(picturesOnly) func sidebarRenders() throws {
    let numbers: [ConsoleScreen: Int] = [.secrets: 8, .doctor: 2]
    try snapshot(
        VStack(alignment: .leading, spacing: 12) {
            ForEach(ConsoleScreen.allCases, id: \.self) { SidebarRow(screen: $0, number: numbers[$0]) }
            SidebarFooter(text: "agent up 9h 34m")
        }
        .padding(12)
        .frame(width: 210),
        named: "sidebar")
}

private let bannerStates = [
    "waiting", "incompatible", "prompt-open", "no-account", "start-failed", "action-error", "not-signed-in", "op-failed", "bad-profile",
    "lock-watch",
]

@MainActor
@Test(picturesOnly, arguments: bannerStates)
func bannerRenders(name: String) throws {
    let popover = states.first { $0.0 == name }?.1
    let state: MonitorState =
        switch name {
        case "waiting": .waitingForApproval
        case "incompatible": .incompatible
        case "action-error", "not-signed-in", "op-failed", "bad-profile", "lock-watch", "prompt-open", "no-account":
            .running(pid: 1)
        default: .failed(code: .internal, message: "")
        }
    // Three have no popover of their own.
    var failure = name == "action-error" ? ActionError(code: .notSignedIn, message: "") : nil
    var broken: AgentStatus?
    var running: AgentStatus?
    if name == "not-signed-in" || name == "op-failed" {
        failure = ActionError(
            code: name == "op-failed" ? .opFailed : .notSignedIn, message: "[ERROR] not signed in, run `op signin`")
        running = status([])
    }
    if name == "bad-profile" {
        broken = status(
            [], profileError: "/Users/x/.config/opload/profile.env: line 3: not KEY=op://vault/item/field",
            profileErrorCode: .badProfile)
    }
    let current = broken ?? running
    let shown = try #require(current.map { model(state, $0, lastActionError: failure) } ?? popover)
    let banner = try #require(
        ConsoleBanner(state: state, popover: shown, lastActionError: failure, status: current))
    try snapshot(BannerView(banner: banner).padding(20).frame(width: 760), named: "banner-\(name)")
    if let broken {
        try snapshot(
            VStack(spacing: 0) {
                BannerView(banner: banner).padding([.horizontal, .top], 20)
                TodayContent(model: today(broken, consoleReads: []))
            }.frame(width: 760),
            named: "today-bad-profile")
    }
}

/// Cmd-Q goes past `Quit.now`: a sheet allows the quit from the moment a window
/// takes it. No sheet is put up: what AppKit posts then is posted by hand.
@MainActor
@Test func aSheetAllowsTheQuitAsItGoesUp() {
    let windows = (0..<2).map { _ in
        NSWindow(
            contentRect: NSRect(x: 0, y: 0, width: 100, height: 100), styleMask: [.titled], backing: .buffered,
            defer: true)
    }
    let observer = Quit.allowWhileSheetsAreUp()
    defer { NotificationCenter.default.removeObserver(observer) }
    #expect(windows.map(\.preventsApplicationTerminationWhenModal) == [true, true])

    // `windows[1]` stands for the sheet.
    NotificationCenter.default.post(name: NSWindow.willBeginSheetNotification, object: windows[0])

    #expect(windows.map(\.preventsApplicationTerminationWhenModal) == [false, false])
    #expect(windows.map(\.isVisible) == [false, false])
}

/// A window with a sheet refuses a quit unless it says otherwise. The windows
/// here are never shown, and nothing quits.
@MainActor
@Test func noWindowKeepsTheAppFromQuitting() {
    let windows = (0..<2).map { _ in
        NSWindow(
            contentRect: NSRect(x: 0, y: 0, width: 100, height: 100), styleMask: [.titled], backing: .buffered,
            defer: true)
    }
    #expect(windows.map(\.preventsApplicationTerminationWhenModal) == [true, true])

    Quit.allow(windows)

    #expect(windows.map(\.preventsApplicationTerminationWhenModal) == [false, false])
    #expect(windows.map(\.isVisible) == [false, false])
}

@MainActor
@Test(arguments: ["prompt-open", "prompt-open-loaded", "no-account"])
func thePopoverSaysWhatHoldsItBack(name: String) throws {
    let model = try #require(states.first { $0.0 == name }).1
    let sentence = name == "no-account" ? "which 1Password account" : "remaining 1Password prompt"
    for (scheme, image) in try snapshot(PopoverContent(model: model), named: name) {
        let lines = try recognizedText(try #require(image.cgImage)).joined(separator: " ")
        #expect(lines.contains(sentence), "\(scheme): \(lines)")
    }
}
