// The runner of the embedded command, against fake scripts in temp bundles, and
// Paths. No test runs a real `opload`.
import Foundation
import Synchronization
import Testing

@testable import OploadKit

// MARK: - Fake bundle

/// A bundle directory under /tmp whose `Contents/Helpers/opload` is a shell
/// script. The script appends its arguments, one a line, to `arguments`.
private struct FakeBundle {
    let root: URL
    let bundle: Bundle

    init(script: String?, at relativePath: String = "Contents/Helpers/opload") throws {
        root = URL(filePath: "/tmp/opl-\(UUID().uuidString.prefix(8)).app", directoryHint: .isDirectory)
        let file = root.appending(path: relativePath)
        try FileManager.default.createDirectory(
            at: file.deletingLastPathComponent(), withIntermediateDirectories: true,
            attributes: [.posixPermissions: 0o700])
        if let script {
            let record = "printf '%s\\n' \"$@\" >> '\(root.path(percentEncoded: false))arguments'\n"
            try Data(("#!/bin/sh\n" + record + script + "\n").utf8).write(to: file)
            try FileManager.default.setAttributes(
                [.posixPermissions: 0o700], ofItemAtPath: file.path(percentEncoded: false))
        }
        bundle = try #require(Bundle(url: root))
    }

    var cli: EmbeddedCLI { EmbeddedCLI(bundle: bundle, timeout: .seconds(60)) }

    var path: String { root.path(percentEncoded: false) }

    var helper: String { bundle.bundleURL.path(percentEncoded: false) + "Contents/Helpers/opload" }

    func limited(_ timeout: Duration) -> EmbeddedCLI {
        EmbeddedCLI(bundle: bundle, timeout: timeout, startTimeout: timeout)
    }

    var arguments: [String] {
        let text = (try? String(contentsOf: root.appending(path: "arguments"), encoding: .utf8)) ?? ""
        return text.split(separator: "\n", omittingEmptySubsequences: false).dropLast().map(String.init)
    }

    func remove() {
        try? FileManager.default.removeItem(at: root)
    }
}

private let pathsJSON =
    #"{"runtime_dir":"/r","socket":"/r/agent.sock","agent_log":"/r/agent.log","profile":"/p","settings":"/s","audit_dir":"/a"}"#

/// 200 KB of `character` on standard output (1) or error (2).
private func flood(_ character: String, to descriptor: Int) -> String {
    "head -c 200000 /dev/zero | tr '\\0' '\(character)' >&\(descriptor)"
}

private func failure(_ call: () async throws -> Void) async -> EmbeddedCLIError? {
    do {
        try await call()
        return nil
    } catch {
        return error as? EmbeddedCLIError
    }
}

// MARK: - Arguments and output

@Test func pathsRunsWithExactArgumentsAndDecodes() async throws {
    let fake = try FakeBundle(script: "echo '\(pathsJSON)'")
    defer { fake.remove() }

    let paths = try await fake.cli.paths()

    #expect(paths.socket == "/r/agent.sock")
    #expect(paths.profile == "/p")
    #expect(fake.arguments == ["paths", "--json"])
}

@Test func startAgentRunsDetached() async throws {
    let fake = try FakeBundle(script: #"echo '{"ok":true,"pid":7,"method":"direct","proto":2}'"#)
    defer { fake.remove() }

    let result = try await fake.cli.startAgent()

    #expect(result.ok)
    #expect(result.pid == 7)
    #expect(fake.arguments == ["agent", "start", "--detached"])
}

@Test(arguments: [
    (ConfigKey.cacheTTL, "OPLOAD_CACHE_TTL"), (.clearOn, "OPLOAD_CLEAR_ON"), (.account, "OPLOAD_ACCOUNT"),
])
func configPassesTheValueAsOneArgument(_ key: ConfigKey, name: String) async throws {
    let fake = try FakeBundle(script: "exit 0")
    defer { fake.remove() }

    try await fake.cli.setConfig(key: key, value: "a b; $(false) 'c' *")
    #expect(fake.arguments == ["config", "set", name, "a b; $(false) 'c' *"])
}

@Test func unsetNamesTheKey() async throws {
    let fake = try FakeBundle(script: "exit 0")
    defer { fake.remove() }

    try await fake.cli.unsetConfig(key: .account)
    #expect(fake.arguments == ["config", "unset", "OPLOAD_ACCOUNT"])
}

@Test func theConfigKeysAreTheseOnly() {
    #expect(ConfigKey.allCases.count == 3)
}

@Test func largeOutputOnBothPipesDoesNotDeadlock() async throws {
    let fake = try FakeBundle(
        script: [flood(" ", to: 2), flood(" ", to: 1), flood(" ", to: 2), "echo '\(pathsJSON)'", flood(" ", to: 1)]
            .joined(separator: "\n"))
    defer { fake.remove() }

    let paths = try await fake.cli.paths()

    #expect(paths.auditDir == "/a")
}

@Test(arguments: [1, 2])
func excessiveOutputOnEitherPipeIsRejected(_ descriptor: Int) async throws {
    let fake = try FakeBundle(script: "exec head -c 1048577 /dev/zero >&\(descriptor)")
    defer { fake.remove() }

    #expect(await failure { try await fake.cli.unsetConfig(key: .account) } == .badOutput(stderr: ""))
}

@Test func bothPipesCanCloseBeforeTheCommandExits() async throws {
    let fake = try FakeBundle(script: "exec 1>&- 2>&-; sleep 0.1; exit 7")
    defer { fake.remove() }

    #expect(await failure { _ = try await fake.cli.paths() } == .failed(status: 7, stderr: ""))
}

// MARK: - Failures

@Test func failedStartWithJSONIsTheResult() async throws {
    let fake = try FakeBundle(
        script: #"echo '{"ok":false,"error_code":"app_missing","error":"no op","log":"/l"}'; exit 1"#)
    defer { fake.remove() }

    let result = try await fake.cli.startAgent()

    #expect(!result.ok)
    #expect(result.errorCode == .appMissing)
    #expect(result.log == "/l")
}

@Test func failedStartWithoutJSONIsAnErrorWithStderr() async throws {
    let fake = try FakeBundle(script: "echo boom >&2; exit 1")
    defer { fake.remove() }

    let error = await failure { _ = try await fake.cli.startAgent() }

    #expect(error == .failed(status: 1, stderr: "boom\n"))
}

@Test func failedPathsAndConfigCarryStderr() async throws {
    let fake = try FakeBundle(script: "echo '\(pathsJSON)'; echo no >&2; exit 2")
    defer { fake.remove() }
    let expected = EmbeddedCLIError.failed(status: 2, stderr: "no\n")

    #expect(await failure { _ = try await fake.cli.paths() } == expected)
    #expect(await failure { try await fake.cli.setConfig(key: .clearOn, value: "off") } == expected)
}

@Test func unreadableOutputOfASuccessIsBadOutput() async throws {
    let fake = try FakeBundle(script: "echo nonsense; echo why >&2")
    defer { fake.remove() }

    #expect(await failure { _ = try await fake.cli.paths() } == .badOutput(stderr: "why\n"))
    #expect(await failure { _ = try await fake.cli.startAgent() } == .badOutput(stderr: "why\n"))
}

// Only Contents/Helpers counts: not a binary elsewhere in the bundle. PATH has
// no decoy test. By inspection, `executable` is built from the bundle's URL alone and is what
// `Process` gets, and `Process` does not search PATH.
@Test(arguments: ["Contents/MacOS/opload", "opload"])
func missingBinaryNamesTheExpectedPath(_ elsewhere: String) async throws {
    let fake = try FakeBundle(script: "echo '\(pathsJSON)'", at: elsewhere)
    defer { fake.remove() }
    let expected = fake.bundle.bundleURL.path(percentEncoded: false) + "Contents/Helpers/opload"

    let error = await failure { _ = try await fake.cli.paths() }

    #expect(error == .missingBinary(path: expected))
    #expect(error?.description.contains(expected) == true)
    #expect(fake.arguments.isEmpty)
}

// MARK: - The helper's environment

// Only names ever leave the helper.
@Test func theHelperSeesNoneOfTheAppsOploadVariables() async throws {
    let fake = try FakeBundle(script: "/usr/bin/awk 'BEGIN { for (name in ENVIRON) print name }'")
    defer { fake.remove() }
    let cli = EmbeddedCLI(
        bundle: fake.bundle,
        environment: [
            "HOME": "/nonexistent", "OPLOAD_PROFILE": "/x", "OPLOAD_OP_BIN": "/x", "XDG_CONFIG_HOME": "/x",
            "OP_ACCOUNT": "a",
        ])

    let output = try #require(try await cli.getConfig(key: .cacheTTL))
    let names = Set(output.split(separator: "\n").map(String.init))

    // The last three are the shell's own.
    let allowed: Set = ["HOME", "PATH", "PWD", "SHLVL", "_"]
    #expect(names.subtracting(allowed).sorted() == [])
    #expect(names.isSuperset(of: ["HOME", "PATH"]))
}

@Test func theHelperEnvironmentIsBuiltFromNothing() {
    let shell = [
        "HOME": "/h", "USER": "u", "LOGNAME": "l", "TMPDIR": "/t", "SHELL": "/bin/zsh", "LANG": "C",
        "LC_ALL": "C", "LC_CTYPE": "C", "PATH": "/opt/foreign/bin", "OPLOAD_OP_BIN": "/x",
        "OPLOAD_RUNTIME_DIR": "/x", "OPLOAD_PROFILE": "/x", "OPLOAD_AUDIT_LOG": "/x", "XDG_CONFIG_HOME": "/x",
        "OP_ACCOUNT": "a", "HTTPS_PROXY": "p", "DYLD_INSERT_LIBRARIES": "/x", "SSH_AUTH_SOCK": "/x",
    ]

    #expect(
        EmbeddedCLI.helperEnvironment(from: shell) == [
            "HOME": "/h", "USER": "u", "LOGNAME": "l", "TMPDIR": "/t", "PATH": "/usr/bin:/bin:/usr/sbin:/sbin",
        ])
    #expect(EmbeddedCLI.helperEnvironment(from: [:]) == ["PATH": "/usr/bin:/bin:/usr/sbin:/sbin"])
}

// MARK: - config get

@Test func getConfigPrintsTheValue() async throws {
    let fake = try FakeBundle(script: "echo '  90m '")
    defer { fake.remove() }

    #expect(try await fake.cli.getConfig(key: .cacheTTL) == "  90m ")
    #expect(fake.arguments == ["config", "get", "OPLOAD_CACHE_TTL"])
}

// The real command says "not set" on standard error too.
@Test(arguments: ["exit 1", "echo 'OPLOAD_CLEAR_ON is not set in /s/agent.env' >&2; exit 1"])
func getConfigOfAnUnsetKeyIsNil(script: String) async throws {
    let fake = try FakeBundle(script: script)
    defer { fake.remove() }

    #expect(try await fake.cli.getConfig(key: .clearOn) == nil)
}

@Test(arguments: [
    (1, "bad agent settings: /s/agent.env: line 1: OPLOAD_CLEAR_ON must be off\n"),
    (1, "OPLOAD_CACHE_TTL is not set in /s/agent.env\n"), (2, ""),
])
func getConfigThrowsTheCommandsMessage(status: Int32, message: String) async throws {
    let fake = try FakeBundle(script: "printf '%s' '\(message)' >&2; exit \(status)")
    defer { fake.remove() }

    let error = await failure { _ = try await fake.cli.getConfig(key: .clearOn) }

    #expect(error == .failed(status: status, stderr: message))
}

// MARK: - Paths

@Test func pathsIsLoadedOnce() async throws {
    let fake = try FakeBundle(script: "echo '\(pathsJSON)'")
    defer { fake.remove() }
    let paths = Paths(cli: fake.cli)

    async let first = paths.info()
    async let second = paths.info()
    let both = try await [first, second]
    let third = try await paths.info()

    #expect(both == [third, third])
    #expect(fake.arguments == ["paths", "--json"])
}

@Test func failedLoadOfPathsIsTriedAgain() async throws {
    struct Once: Error {}
    let calls = Mutex(0)
    let info = PathsInfo(runtimeDir: "/r", socket: "/r/s", agentLog: "", profile: "/p", settings: "", auditDir: "")
    let paths = Paths {
        let call = calls.withLock { count in
            count += 1
            return count
        }
        if call == 1 { throw Once() }
        return info
    }

    await #expect(throws: Once.self) { try await paths.info() }
    #expect(try await paths.info() == info)
    #expect(try await paths.info() == info)
    #expect(calls.withLock { $0 } == 2)
}

// MARK: - Time limit

// What must be cut short would take a minute, and half of that is allowed: on a
// busy machine the answer can come seconds late.

/// The pid the script wrote belongs to no process any more.
private func expectGone(_ fake: FakeBundle) throws {
    let text = try String(contentsOf: fake.root.appending(path: "pid"), encoding: .utf8)
    let pid = try #require(pid_t(text.trimmingCharacters(in: .newlines)))
    let found = kill(pid, 0)
    let code = errno
    #expect(found == -1 && code == ESRCH)
}

// The second script ignores SIGTERM, so only SIGKILL ends it.
@Test(arguments: ["", "trap '' TERM; "])
func commandOverItsLimitIsKilled(_ trap: String) async throws {
    let fake = try FakeBundle(script: "\(trap)echo $$ > \"$(dirname \"$0\")/../../pid\"; exec sleep 60")
    defer { fake.remove() }
    let clock = ContinuousClock()
    let start = clock.now

    let error = await failure { _ = try await fake.limited(.seconds(5)).paths() }

    #expect(error == .timedOut(command: "paths --json"))
    #expect(clock.now - start < .seconds(30))
    try expectGone(fake)
}

@Test func everyCommandHasALimitAndNamesNoValue() async throws {
    let fake = try FakeBundle(script: "exec sleep 60")
    defer { fake.remove() }
    let cli = fake.limited(.milliseconds(200))

    #expect(await failure { _ = try await cli.startAgent() } == .timedOut(command: "agent start --detached"))
    #expect(await failure { try await cli.setConfig(key: .clearOn, value: "off") } == .timedOut(command: "config set"))
}

@Test func startHasItsOwnLimit() async throws {
    let fake = try FakeBundle(script: #"sleep 0.6; echo '{"ok":true}'"#)
    defer { fake.remove() }
    let cli = EmbeddedCLI(bundle: fake.bundle, timeout: .milliseconds(100), startTimeout: .seconds(30))

    #expect(try await cli.startAgent().ok)
}

// A grandchild keeps both pipes open after the command has exited.
@Test func pipesHeldOpenEndAtTheLimit() async throws {
    let fake = try FakeBundle(script: "sleep 60 & exit 0")
    defer { fake.remove() }
    let clock = ContinuousClock()
    let start = clock.now

    let error = await failure { try await fake.limited(.milliseconds(300)).setConfig(key: .clearOn, value: "off") }

    #expect(error == .timedOut(command: "config set"))
    #expect(clock.now - start < .seconds(30))
}

@Test func pathsThatTimedOutIsNotKept() async throws {
    let fake = try FakeBundle(script: """
        here="$(dirname "$0")/../.."
        if [ ! -e "$here/once" ]; then : > "$here/once"; exec sleep 60; fi
        echo '\(pathsJSON)'
        """)
    defer { fake.remove() }
    let paths = Paths(cli: fake.limited(.seconds(5)))

    await #expect(throws: EmbeddedCLIError.timedOut(command: "paths --json")) { try await paths.info() }
    #expect(try await paths.info().profile == "/p")
}

// MARK: - The helper file

@Test func directoryInPlaceOfTheHelperIsMissingBinary() async throws {
    let fake = try FakeBundle(script: nil)
    defer { fake.remove() }
    try FileManager.default.createDirectory(atPath: fake.helper, withIntermediateDirectories: true)

    #expect(await failure { _ = try await fake.cli.paths() } == .missingBinary(path: fake.helper))
}

@Test func symlinkedHelperDoesNotRun() async throws {
    let outside = try FakeBundle(script: "echo '\(pathsJSON)'")
    defer { outside.remove() }
    let fake = try FakeBundle(script: nil)
    defer { fake.remove() }
    try FileManager.default.createSymbolicLink(atPath: fake.helper, withDestinationPath: outside.helper)

    #expect(await failure { _ = try await fake.cli.paths() } == .missingBinary(path: fake.helper))
    // The script records its arguments whenever it runs.
    #expect(outside.arguments.isEmpty)
}

@Test func helperThatCannotBeLaunchedIsMissingBinary() async throws {
    let fake = try FakeBundle(script: "exit 0")
    defer { fake.remove() }
    try Data("no interpreter line".utf8).write(to: URL(filePath: fake.helper))

    #expect(await failure { _ = try await fake.cli.paths() } == .missingBinary(path: fake.helper))
}
