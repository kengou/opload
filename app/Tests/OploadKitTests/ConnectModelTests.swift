// The link in a temporary home folder, the check against real zsh and bash that
// read that home's files, and the texts. Nothing here reads or writes the user's
// own files, and the shells start without `-i`: such a one would want the
// terminal the tests run in.
import Foundation
import Testing

@testable import OploadKit

/// A home folder with an installed app whose command is a script.
private struct Home {
    let url: URL
    let cli: EmbeddedCLI

    /// `names` are what the command's `env` sets up; none makes it fail.
    init(names: [String] = ["GITLAB_TOKEN"], app: String = "Applications/Opload.app") throws {
        url = URL(filePath: "/tmp/opl-\(UUID().uuidString.prefix(8))", directoryHint: .isDirectory)
        let bundle = url.appending(path: app, directoryHint: .isDirectory)
        try Self.command(names: names, at: bundle.appending(path: "Contents/Helpers/opload"))
        cli = EmbeddedCLI(
            bundle: try #require(Bundle(url: bundle)), timeout: .seconds(60), environment: ["HOME": url.path])
    }

    /// Like the real one: `paths --json` follows `OPLOAD_PROFILE`, and `env`
    /// defines a function that lists the names.
    static func command(names: [String], at file: URL) throws {
        let list = names.isEmpty ? "exit 1" : "echo 'opload-list() { printf \"%s\\n\" \(names.joined(separator: " ")); }'"
        try write(
            """
            #!/bin/sh
            case "$1" in
            paths) echo "{\\"runtime_dir\\":\\"/r\\",\\"socket\\":\\"/r/agent.sock\\",\\"agent_log\\":\\"/r/l\\",\\"profile\\":\\"${OPLOAD_PROFILE:-/p}\\",\\"settings\\":\\"/s\\",\\"audit_dir\\":\\"/a\\"}" ;;
            env) \(list) ;;
            esac
            """, to: file)
        try FileManager.default.setAttributes([.posixPermissions: 0o700], ofItemAtPath: file.path)
    }

    static func write(_ text: String, to file: URL) throws {
        try FileManager.default.createDirectory(at: file.deletingLastPathComponent(), withIntermediateDirectories: true)
        try Data((text + "\n").utf8).write(to: file)
    }

    var linkFile: URL { url.appending(path: ".local/bin/opload") }
    var link: TerminalLink { TerminalLink(command: cli.executable, home: url) }

    /// What `linkFile` leads to, nil when it is no link.
    var target: String? { try? FileManager.default.destinationOfSymbolicLink(atPath: linkFile.path) }

    func linkTo(_ target: String) throws {
        try FileManager.default.createDirectory(
            at: linkFile.deletingLastPathComponent(), withIntermediateDirectories: true)
        try FileManager.default.createSymbolicLink(atPath: linkFile.path, withDestinationPath: target)
    }

    /// The two shells read these files also without `-i`.
    func shell(_ path: String, startup: String, limit: Duration = .seconds(60)) throws -> LoginShell {
        for file in [".zprofile", ".bash_profile"] {
            try Self.write(startup, to: url.appending(path: file))
        }
        return LoginShell(path: path, home: url, options: ["-l"], limit: limit, environment: ["HOME": url.path])
    }

    @MainActor func model(_ shell: LoginShell? = nil) -> ConnectModel {
        ConnectModel(cli: cli, link: link, shell: shell ?? LoginShell(path: "/bin/zsh", home: url))
    }

    func remove() { try? FileManager.default.removeItem(at: url) }
}

private let shells = ["/bin/zsh", "/bin/bash"]

// MARK: - The link

@Test func aNewLinkLeadsToTheAppsCommand() throws {
    let home = try Home()
    defer { home.remove() }
    #expect(home.link.state == .missing)

    try home.link.create()

    #expect(home.link.state == .linked)
    #expect(home.target == home.cli.executable.path)
    try home.link.create()  // again changes nothing
    #expect(home.link.state == .linked)
}

@Test func aLinkOfAnotherCopyIsReplaced() throws {
    let home = try Home()
    defer { home.remove() }
    try home.linkTo("/Volumes/Gone/Opload.app/Contents/Helpers/opload")
    #expect(home.link.state == .outdated)

    try home.link.create()

    #expect(home.target == home.cli.executable.path)
    let left = try FileManager.default.contentsOfDirectory(atPath: home.linkFile.deletingLastPathComponent().path)
    #expect(left == ["opload"])
}

@Test func whatIsNotOploadsIsNeverReplaced() throws {
    let file = try Home()
    defer { file.remove() }
    try Home.write("mine", to: file.linkFile)
    #expect(file.link.state == .foreign)
    try file.link.create()
    #expect(try String(contentsOf: file.linkFile, encoding: .utf8) == "mine\n")

    let link = try Home()
    defer { link.remove() }
    try link.linkTo("/usr/bin/true")
    #expect(link.link.state == .foreign)
    try link.link.create()
    #expect(link.target == "/usr/bin/true")
}

@Test func onlyAnInstalledAppIsLinked() async throws {
    let home = try Home(app: "Downloads/Opload.app")
    defer { home.remove() }
    let model = await home.model()

    #expect(await model.screen.link.button == nil)
    #expect(await model.screen.link.text.contains("Applications folder"))
    await model.makeLink()

    #expect(home.link.state == .missing)
}

@Test func aFailedLinkSaysSo() async throws {
    let home = try Home()
    defer { home.remove() }
    try Home.write("a file", to: home.url.appending(path: ".local"))
    let model = await home.model()

    await model.makeLink()

    #expect(await model.screen.link.error?.hasPrefix("The link could not be created.") == true)
    #expect(await model.screen.link.button == "Create link")
    #expect(await !model.screen.canCheck)
}

// MARK: - The startup file

@Test func bashNamesTheFileItReads() throws {
    let home = try Home()
    defer { home.remove() }
    let bash = LoginShell(path: "/opt/homebrew/bin/bash", home: home.url)
    #expect(bash.startupFile == "~/.bash_profile")
    try Home.write("", to: home.url.appending(path: ".profile"))
    #expect(bash.startupFile == "~/.profile")
    try Home.write("", to: home.url.appending(path: ".bash_profile"))
    #expect(bash.startupFile == "~/.bash_profile")
    #expect(LoginShell(path: "/bin/zsh", home: home.url).startupFile == "~/.zshrc")
}

@Test func aShellTheLineIsNotForIsSaid() async throws {
    let home = try Home()
    defer { home.remove() }
    let model = await home.model(LoginShell(path: "/opt/homebrew/bin/fish", home: home.url))
    await model.makeLink()

    #expect(await model.screen.lineNote.contains("fish"))
    #expect(await !model.screen.canCheck)
}

// MARK: - The check, in real shells

@Test(arguments: shells)
func theLineConnects(shell: String) async throws {
    let home = try Home(names: ["GITLAB_TOKEN", "JIRA_PAT"])
    defer { home.remove() }
    // Startup files print, and leave programs behind that hold the output open.
    let model = await home.model(
        try home.shell(shell, startup: "echo opload-check; sleep 60 &\n\(ConnectModel.line)\necho done"))
    await model.makeLink()
    let start = ContinuousClock.now

    await model.check()

    #expect(await model.screen.result?.isConnected == true)
    #expect(await model.screen.result?.text == "Connected. New terminals know 2 secrets by name.")
    #expect(ContinuousClock.now - start < .seconds(30))
}

@Test(arguments: shells)
func whatIsMissingIsFound(shell: String) async throws {
    let home = try Home()
    defer { home.remove() }
    try home.link.create()
    let other = home.url.appending(path: "other/opload")
    try Home.command(names: ["X"], at: other)
    let app = try await home.cli.paths()
    let path = "export PATH=\"$HOME/.local/bin:$PATH\""

    for (startup, expected) in [
        ("", LoginShell.Finding.notFound), (path, .noNames),
        ("\(ConnectModel.line)\nexport PATH=\"$HOME/other:$PATH\"", .otherCommand(other.path)),
        ("export OPLOAD_PROFILE=/elsewhere\n\(ConnectModel.line)", .otherFiles), ("exit 0", .ended),
    ] {
        let found = try await home.shell(shell, startup: startup).find(command: home.cli.executable, app: app)
        #expect(found == expected, "\(startup)")
    }
}

@Test(arguments: shells)
func withoutSecretsThereIsNothingToOffer(shell: String) async throws {
    let home = try Home(names: [])
    defer { home.remove() }
    try home.link.create()

    let found = try await home.shell(shell, startup: ConnectModel.line)
        .find(command: home.cli.executable, app: try await home.cli.paths())

    #expect(found == .noSecrets)
}

@Test func aShellThatHangsOrIsNotThereEnds() async throws {
    let home = try Home()
    defer { home.remove() }
    let app = try await home.cli.paths()

    let slow = try home.shell("/bin/zsh", startup: "sleep 20", limit: .milliseconds(500))
    #expect(await slow.find(command: home.cli.executable, app: app) == .timedOut)
    let gone = try home.shell("/nonexistent/zsh", startup: "")
    #expect(await gone.find(command: home.cli.executable, app: app) == .notStarted)
}

/// An agent that a startup file starts is given every `OPLOAD_` variable, and
/// one more than launchd's list would change how it is started.
@Test func theShellGetsNoVariableOfOpload() async throws {
    let home = try Home()
    defer { home.remove() }
    let names = home.url.appending(path: "names")
    let shell = try home.shell(
        "/bin/zsh", startup: "/usr/bin/awk 'BEGIN { for (name in ENVIRON) print name }' > '\(names.path)'")

    _ = await shell.find(command: home.cli.executable, app: try await home.cli.paths())

    let seen = try String(contentsOf: names, encoding: .utf8).split(separator: "\n")
    #expect(seen.contains("HOME") && !seen.contains { $0.hasPrefix("OPLOAD") })
}

@Test func theCheckNeedsTheLink() async throws {
    let home = try Home()
    defer { home.remove() }
    let model = await home.model(try home.shell("/bin/zsh", startup: ConnectModel.line))

    await model.check()

    #expect(await model.screen.result == nil)
}
