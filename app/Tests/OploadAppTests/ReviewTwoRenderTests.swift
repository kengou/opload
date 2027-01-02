// The screens the second UI/UX review changed, off screen and from fixed data.
// Nothing is put on screen, no agent runs and Finder is not asked for anything.
import AppKit
import Foundation
import SwiftUI
import Testing

@testable import OploadApp
@testable import OploadKit

private let now = RFC3339.date(from: "2026-12-30T18:36:00Z")!
private let empty = AuditSnapshot(records: [], undecodableLines: 0, timeZone: TimeZone(identifier: "UTC")!)

private func status(
    _ entries: [EntryStatus] = [], profileError: String? = nil, profileErrorCode: AgentErrorCode? = nil
) -> AgentStatus {
    AgentStatus(
        pid: 1, startedAt: "2026-12-30T09:00:00Z", profile: "/nonexistent/profile.env", ttlSeconds: 86_400,
        entries: entries, auditDir: "",
        opAccount: "", clearOn: "off", lockWatch: "active", profileError: profileError,
        profileErrorCode: profileErrorCode)
}

private func expiring(_ name: String, _ at: String) -> EntryStatus {
    EntryStatus(name: name, fresh: true, vault: "Work", cachedAt: "2026-12-30T09:02:00Z", expiresAt: at)
}

private let firstRun = status(
    profileError: "no profile at /Users/x/.config/opload/profile.env; run opload init",
    profileErrorCode: .noProfile)
private let unreadable = status(
    profileError: "/Users/x/.config/opload/profile.env: line 3: not KEY=op://vault/item/field",
    profileErrorCode: .badProfile)
private let twoExpiries = status([
    expiring("GITLAB_TOKEN", "2026-12-30T18:41:00Z"), expiring("GH_TOKEN", "2026-12-31T08:36:00Z"),
])

private func popover(_ status: AgentStatus, route: Route = .load) -> PopoverModel {
    PopoverModel(state: .running(pid: 1), status: status, snapshot: empty, now: now, route: route)
}

/// What is read in the light picture of `view`, as one line.
@MainActor
private func drawn(_ view: some View, named name: String) throws -> String {
    let images = try snapshot(view, named: name)
    let image = try #require(images[.light]?.cgImage)
    return try recognizedText(image).joined(separator: " ")
}

@MainActor
@Test func theFirstRunPopoverNamesNoTerminalCommand() throws {
    let model = popover(firstRun, route: .addFromOnePassword)
    let text = try drawn(PopoverContent(model: model), named: "review2-first-run")
    #expect(text.contains("first secret"), "\(text)")
    #expect(!text.contains("init"), "\(text)")
}

@MainActor
@Test func anUpdateIsDrawn() throws {
    let content = PopoverContent(model: popover(twoExpiries), update: "1.1.0")
    let text = try drawn(content, named: "popover-update")
    #expect(text.contains("Opload 1.1.0 is available"), "\(text)")
    #expect(text.contains("Show"), "\(text)")
}

// The renderer draws no scroll view and no link, so the changelog comes on its own.
@MainActor
@Test func theAboutWindowIsDrawn() throws {
    let changelog = Changelog(
        "## 1.1.0\n\n- A **new** window\n- Updates with one click\n\n## 1.0.0\n\nThe first release.")
    let content = AboutContent(version: "1.1.0", changelog: changelog, canCheck: true, checksDaily: true)
    let window = try drawn(content, named: "about")
    for expected in ["Version 1.1.0", "Check for updates", "Check daily", "What's new"] {
        #expect(window.contains(expected), "\(expected) in \(window)")
    }

    let text = try drawn(ChangelogText(changelog: changelog).padding(14).frame(width: 400), named: "about-changelog")
    for expected in ["1.1.0", "A new window", "Updates with one click", "1.0.0", "The first release."] {
        #expect(text.contains(expected), "\(expected) in \(text)")
    }
}

@MainActor
@Test func theNextExpiryAndTheLastOneAreDrawn() throws {
    let text = try drawn(PopoverContent(model: popover(twoExpiries)), named: "review2-two-expiries")
    #expect(text.contains("Next one forgets in 5m"), "\(text)")
    #expect(text.contains("last expiry"), "\(text)")
}

@MainActor
@Test func theWaitingPopoverPromisesNoFingerprint() throws {
    let model = PopoverModel(
        state: .waitingForApproval, status: status(), snapshot: empty, now: now, canCancel: true)
    let text = try drawn(PopoverContent(model: model), named: "review2-waiting")
    #expect(text.contains("Password asks"), "\(text)")
    #expect(text.contains("Cancel"), "\(text)")
}

@MainActor
@Test func theUnreadableProfilePopoverOffersToShowIt() throws {
    let text = try drawn(PopoverContent(model: popover(unreadable)), named: "review2-unreadable-popover")
    #expect(text.contains("Show profile in Finder"), "\(text)")
    #expect(!text.contains("Load secrets"), "\(text)")
}

@MainActor
@Test func theUnreadableSecretsScreenOffersToShowTheFileAndNothingElse() throws {
    let model = SecretsModel(status: unreadable, state: .running(pid: 1), snapshot: empty, now: now)
    let text = try drawn(SecretsContent(model: model).frame(width: 700), named: "review2-unreadable-secrets")
    #expect(text.contains("Show profile in Finder"), "\(text)")
    #expect(!text.contains("Add from"), "\(text)")
    #expect(!text.contains("Load secrets"), "\(text)")
}

@MainActor
@Test func theBannerOfALoadOffersCancel() throws {
    let model = PopoverModel(
        state: .running(pid: 1), status: status(), snapshot: empty, now: now, canCancel: true, isLoading: true)
    let banner = try #require(
        ConsoleBanner(state: .running(pid: 1), popover: model, lastActionError: nil, status: status()))
    let text = try drawn(BannerView(banner: banner).padding(20).frame(width: 700), named: "review2-loading-banner")
    #expect(text.contains("Loading secrets"), "\(text)")
    #expect(text.contains("Cancel"), "\(text)")
}

private struct NoAgent: AgentTransport {
    func send(_ request: AgentRequest, timeout: Duration) async throws -> AgentReply {
        throw AgentError.notRunning
    }
}

private struct NoStarter: AgentStarter {
    func startAgent() async throws -> StartResult { throw AgentError.notRunning }
}

/// What the popover's and the Secrets screen's button do, with Finder left out.
@MainActor
@Test func theButtonRevealsTheProfileOfTheAppsOwnCommand() async {
    let paths = PathsInfo(
        runtimeDir: "/nonexistent", socket: "/nonexistent/agent.sock", agentLog: "/nonexistent/agent.log",
        profile: "/nonexistent/own/profile.env", settings: "/nonexistent/agent.env", auditDir: "/nonexistent/audit")
    let monitor = AgentMonitor(transport: NoAgent(), starter: NoStarter(), paths: Paths { paths })
    var revealed: [String] = []

    await monitor.perform(.showProfile) { revealed.append($0) }

    #expect(revealed == ["/nonexistent/own/profile.env"])
}

/// The strip as wide as it is in the popover.
@MainActor
private func strip(reads: String, forgotten: String) -> some View {
    StripView(
        strip: PopoverModel.Strip(
            now: 0.4, marks: [0.2], loadedLabel: "loaded 09:02", readsLabel: reads, forgottenLabel: forgotten,
            sentence: "")
    )
    .frame(width: 304)
}

// A label that wraps or is cut is not read whole.
@MainActor
@Test(arguments: [
    ("128 reads so far", "last expiry 08:36 tomorrow"), ("12345 reads so far", "last expiry 08:36 in 30 days"),
])
func theLongestStripLabelsAreWhole(reads: String, forgotten: String) throws {
    let images = try snapshot(strip(reads: reads, forgotten: forgotten), named: "review2-strip-\(reads.prefix(3))")
    let lines = try recognizedText(try #require(images[.light]?.cgImage))
    for label in ["loaded 09:02", reads, forgotten] {
        #expect(lines.contains { $0.contains(label) }, "\(label) in \(lines)")
    }
}
