// The `opload` binary inside the app's bundle. The app runs it only for what the
// socket cannot do: to learn the paths, to start an agent and to read and write
// settings.
import Foundation

/// A setting of agent.env the app reads or writes.
public enum ConfigKey: String, Sendable, CaseIterable {
    case cacheTTL = "OPLOAD_CACHE_TTL"
    case clearOn = "OPLOAD_CLEAR_ON"
    case account = "OPLOAD_ACCOUNT"
}

public enum EmbeddedCLIError: Error, Equatable, Sendable, CustomStringConvertible {
    /// No executable file at `path`.
    case missingBinary(path: String)
    /// The command exited with `status`.
    case failed(status: Int32, stderr: String)
    /// The command succeeded and printed something else than expected.
    case badOutput(stderr: String)
    /// The command, named without its values, did not finish within its limit.
    case timedOut(command: String)

    public var description: String {
        switch self {
        case .missingBinary(let path):
            "no opload binary at \(path)"
        case .failed(let status, let stderr):
            stderr.isEmpty ? "opload exited with status \(status)" : stderr.trimmingCharacters(in: .newlines)
        case .timedOut(let command):
            "opload \(command) did not finish in time"
        case .badOutput:
            "opload printed an answer the app cannot read"
        }
    }
}

public struct EmbeddedCLI: Sendable {
    /// `Contents/Helpers/opload` in the bundle. `PATH` is never searched.
    public let executable: URL

    private let timeout: Duration
    private let startTimeout: Duration
    private let environment: [String: String]

    /// `timeout` limits `paths` and `config`, `startTimeout` limits `agent start`.
    /// `environment` is the app's: the helper gets only `helperEnvironment` of it.
    public init(
        bundle: Bundle = .main, timeout: Duration = .seconds(10), startTimeout: Duration = .seconds(60),
        environment: [String: String] = ProcessInfo.processInfo.environment
    ) {
        self.environment = Self.helperEnvironment(from: environment)
        self.timeout = timeout
        self.startTimeout = startTimeout
        executable = bundle.bundleURL.appending(path: "Contents/Helpers/opload", directoryHint: .notDirectory)
    }

    public func paths() async throws -> PathsInfo {
        let output = try await run(["paths", "--json"], named: "paths --json", within: timeout)
        try output.requireSuccess()
        return try output.decode(PathsInfo.self)
    }

    /// A start that failed still says why in its JSON, so that is a result, not an error.
    public func startAgent() async throws -> StartResult {
        let output = try await run(
            ["agent", "start", "--detached"], named: "agent start --detached", within: startTimeout)
        if let result = try? output.decode(StartResult.self) {
            return result
        }
        try output.requireSuccess()
        return try output.decode(StartResult.self)
    }

    /// How `config get` begins to say that a key is not set, after the key.
    /// Pinned by `TestConfigGet_UnsetMessage` in settings_test.go.
    private static let notSet = " is not set in "

    /// What agent.env holds for `key`, nil when it is not set. The command says
    /// both "not set" and an error with status 1, so the message tells them apart.
    public func getConfig(key: ConfigKey) async throws -> String? {
        let output = try await run(["config", "get", key.rawValue], named: "config get", within: timeout)
        if output.status == 1, output.stdout.isEmpty,
            output.stderr.isEmpty || output.stderr.hasPrefix(key.rawValue + Self.notSet)
        {
            return nil
        }
        try output.requireSuccess()
        var value = String(decoding: output.stdout, as: UTF8.self)
        if value.hasSuffix("\n") {
            value.removeLast()
        }
        return value
    }

    public func setConfig(key: ConfigKey, value: String) async throws {
        try await run(["config", "set", key.rawValue, value], named: "config set", within: timeout)
            .requireSuccess()
    }

    public func unsetConfig(key: ConfigKey) async throws {
        try await run(["config", "unset", key.rawValue], named: "config unset", within: timeout)
            .requireSuccess()
    }

    /// What the helper gets of the app's environment.
    private static let inherited = ["HOME", "USER", "LOGNAME", "TMPDIR"]

    /// The environment of every command, built from nothing. An app opened from
    /// a terminal has that shell's variables, and with its `OPLOAD_*`, `XDG_*`
    /// or `OP_*` ones the helper would use other files than the default ones.
    /// No longer `PATH` is needed: the helper runs nothing that must be found.
    static func helperEnvironment(from environment: [String: String]) -> [String: String] {
        var result = ["PATH": "/usr/bin:/bin:/usr/sbin:/sbin"]
        for name in inherited {
            result[name] = environment[name]
        }
        return result
    }

    /// Runs the binary off the caller's thread, with `helperEnvironment`.
    /// `command` is what an error may name: the arguments can hold a value.
    private func run(_ arguments: [String], named command: String, within limit: Duration) async throws -> CommandOutput {
        try await withCheckedThrowingContinuation { continuation in
            DispatchQueue.global().async {
                continuation.resume(with: Result { try runAndWait(arguments, named: command, within: limit) })
            }
        }
    }

    private func runAndWait(_ arguments: [String], named command: String, within limit: Duration) throws -> CommandOutput {
        let path = executable.path(percentEncoded: false)
        // `lstat`: a link would run a file from outside the bundle.
        var info = stat()
        guard lstat(path, &info) == 0, info.st_mode & S_IFMT == S_IFREG,
            FileManager.default.isExecutableFile(atPath: path)
        else { throw EmbeddedCLIError.missingBinary(path: path) }

        do {
            return try runCommand(executable, arguments, environment: environment, within: limit)
        } catch .timedOut {
            throw EmbeddedCLIError.timedOut(command: command)
        } catch .tooMuchOutput {
            throw EmbeddedCLIError.badOutput(stderr: "")
        } catch {
            throw EmbeddedCLIError.missingBinary(path: path)
        }
    }
}

extension CommandOutput {
    fileprivate func requireSuccess() throws {
        guard status == 0 else { throw EmbeddedCLIError.failed(status: status, stderr: stderr) }
    }

    fileprivate func decode<T: Decodable>(_ type: T.Type) throws -> T {
        do {
            return try JSONDecoder().decode(type, from: stdout)
        } catch {
            throw EmbeddedCLIError.badOutput(stderr: stderr)
        }
    }
}
