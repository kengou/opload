// Off-screen pictures of the Doctor and Settings screens, from fixed data: no
// monitor, no command and no login item.
import Foundation
import SwiftUI
import Testing

@testable import OploadApp
@testable import OploadKit

private func row(_ index: Int, _ id: String, _ mark: DoctorModel.Mark, _ detail: String) -> DoctorModel.Row {
    let word = mark == .ok ? "ok" : mark == .warning ? "warning" : "failed"
    return DoctorModel.Row(id: index, name: DoctorModel.name(of: id), word: word, mark: mark, detail: detail)
}

private let rows: [DoctorModel.Row] = [
    row(0, "app_library", .ok, "installed (/Applications/1Password.app/Contents/Frameworks/libop_sdk_ipc_client.dylib)"),
    row(1, "op_session", .failed, "1Password did not approve; close any 1Password prompt that is still open, then try again"),
    row(2, "entitlement", .warning, "not signed as `make install` signs it; a hardened binary like that could not load 1Password's library"),
    row(3, "profile", .ok, "/Users/example/.config/opload/profile.env (2 entries)"),
    row(4, "audit_write", .failed, "2 audit entries could not be written since the agent started; its log says why"),
    row(5, "code_signing", .ok, "stable identity (team EXAMPLE123)"),
]

/// As the model builds them: sorted, and the account's row with its button.
private let noAccountRows = DoctorModel.rows(of: [
    DoctorCheck(id: "app_library", status: "ok", detail: rows[0].detail),
    DoctorCheck(id: "account", status: "fail", detail: "no 1Password account is set"),
    DoctorCheck(id: "op_session", status: "fail", detail: "no 1Password account is set"),
    DoctorCheck(id: "entitlement", status: "ok", detail: "the binary may load 1Password's library"),
])

private let doctorStates: [(String, DoctorModel.Screen)] = [
    ("doctor-no-account", DoctorModel.Screen(rows: noAccountRows, lastRun: "18:36")),
    (
        "doctor-prompt-open",
        DoctorModel.Screen(
            rows: rows, lastRun: "18:36", approvalNote: "Close the remaining 1Password prompt to continue.",
            isBlocked: true)
    ),
    ("doctor-new", DoctorModel.Screen()),
    ("doctor-results", DoctorModel.Screen(rows: rows, lastRun: "18:36")),
    ("doctor-waiting", DoctorModel.Screen(rows: rows, lastRun: "18:36", progress: "Approve if 1Password asks")),
    (
        "doctor-locked",
        DoctorModel.Screen(
            problem: DoctorModel.Problem(
                title: nil, message: "The agent no longer notices the screen lock, so it refuses requests.",
                fix: .restartAgent))
    ),
]

private let paths = PathsInfo(
    runtimeDir: "/Users/example/run/opload", socket: "/Users/example/run/opload/agent.sock",
    agentLog: "/Users/example/run/opload/agent.log", profile: "/Users/example/.config/opload/profile.env",
    settings: "/Users/example/.config/opload/agent.env", auditDir: "/Users/example/.local/state/opload")

private func settings(_ change: (inout SettingsModel.Screen) -> Void) -> SettingsModel.Screen {
    var screen = SettingsModel.Screen()
    screen.account = "My Team"
    screen.duration = "24h"
    screen.settingsEnabled = true
    screen.login.enabled = true
    screen.notifications.enabled = true
    screen.canStop = true
    screen.auditFolder = paths.auditDir
    change(&screen)
    return screen
}

private let settingsStates: [(String, SettingsModel.Screen)] = [
    ("settings", settings { $0.sleep = true }),
    (
        "settings-no-account",
        settings {
            $0.account = ""
            $0.restartsOnSave = true
        }
    ),
    ("settings-notify-on", settings { $0.notifications.isOn = true }),
    ("settings-notify-refused", settings { $0.notifications.refused = true }),
    ("settings-notify-failed", settings { $0.notifications.failed = true }),
    (
        "settings-changed",
        settings {
            $0.durations.append("90m")
            $0.duration = "90m"
            $0.lock = true
            $0.restartHint =
                "The running agent keeps secrets for 24h and does not forget them on lock or sleep. "
                + "The change applies after the agent restarts."
            $0.login.needsApproval = true
            $0.login.note = "Allow Opload under Login Items in System Settings."
        }
    ),
    (
        "settings-stop-refused",
        settings {
            $0.stopError = "The Mac's screen is locked, so no secret was given out. Unlock it and try again."
            $0.stopErrorDetail = "the screen is locked"
        }
    ),
    (
        "settings-unreadable",
        settings {
            $0.duration = nil
            $0.settingsEnabled = false
            $0.readError =
                "bad agent settings: /Users/example/.config/opload/agent.env has mode 620, so other users could "
                + "change which program the agent runs; if you trust its contents, fix it with: chmod 600 "
                + "/Users/example/.config/opload/agent.env"
            $0.login.enabled = false
            $0.login.note = "Available when Opload is installed in Applications."
            $0.notifications.enabled = false
            $0.canStop = false
        }
    ),
]

/// Offered the width and no more: what needs more makes a wider picture.
@MainActor
private func renderedWidth(_ view: some View, at width: Int) throws -> Int {
    let renderer = ImageRenderer(content: view)
    renderer.proposedSize = ProposedViewSize(width: CGFloat(width), height: nil)
    renderer.scale = 1
    return try #require(renderer.cgImage).width
}

/// The narrowest detail areas of the window, a middle one and the mockup's.
@MainActor
@Test(arguments: [440, 540, 700, 1050], doctorStates.map(\.0))
func doctorRenders(width: Int, name: String) throws {
    let content = DoctorContent(screen: try #require(doctorStates.first { $0.0 == name }).1)
    #expect(try renderedWidth(content, at: width) <= width)
    try snapshot(content.frame(width: CGFloat(width)), named: "\(name)-\(width)", scrolls: true)
}

@MainActor
@Test(arguments: [440, 540, 700, 1050], settingsStates.map(\.0))
func settingsRenders(width: Int, name: String) throws {
    let content = SettingsContent(screen: try #require(settingsStates.first { $0.0 == name }).1, paths: paths)
    #expect(try renderedWidth(content, at: width) <= width)
    try snapshot(content.frame(width: CGFloat(width)), named: "\(name)-\(width)", scrolls: true)
}
