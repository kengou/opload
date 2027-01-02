// The user's login shell: which file it reads, and what it knows of `opload`
// once it has started the way a terminal starts it.
import Foundation

public struct LoginShell: Sendable {
    /// What a new shell knows of `opload`.
    public enum Finding: Equatable, Sendable {
        /// The app's command, with this many of its names set up.
        case connected(names: Int)
        case notFound
        /// Another command, or the name of an alias or function.
        case otherCommand(String)
        /// The app's command, but with other files than the app's.
        case otherFiles
        /// The app's command, without the names of the secrets.
        case noNames
        /// As before, because the command itself has none to offer.
        case noSecrets
        case notStarted
        case timedOut
        /// The startup files ended the shell.
        case ended
    }

    public enum Kind: Equatable, Sendable {
        case zsh, bash, other
    }

    public let path: String
    private let home: URL
    private let options: [String]
    private let limit: Duration
    private let environment: [String: String]

    public var name: String { URL(filePath: path).lastPathComponent }

    public var kind: Kind {
        switch name {
        case "zsh": .zsh
        case "bash": .bash
        default: .other
        }
    }

    /// `options` start the shell as a terminal does.
    public init(
        path: String = LoginShell.ofUser, home: URL = .homeDirectory, options: [String] = ["-l", "-i"],
        limit: Duration = .seconds(15), environment: [String: String] = ProcessInfo.processInfo.environment
    ) {
        self.path = path
        self.home = home
        self.options = options
        self.limit = limit
        self.environment = EmbeddedCLI.helperEnvironment(from: environment)
    }

    /// Not `SHELL`: an app opened from a terminal has that shell's.
    public static var ofUser: String {
        guard let entry = getpwuid(getuid()), let shell = entry.pointee.pw_shell, shell.pointee != 0 else {
            return "/bin/zsh"
        }
        return String(cString: shell)
    }

    /// The file the line goes into, as the user reads it. A bash login shell reads
    /// only the first of its three that is there: a new one would switch off the
    /// one in use.
    public var startupFile: String {
        guard kind == .bash else { return "~/.zshrc" }
        let names = [".bash_profile", ".bash_login", ".profile"]
        let used = names.first {
            FileManager.default.fileExists(atPath: home.appending(path: $0).path(percentEncoded: false))
        }
        return "~/\(used ?? names[0])"
    }

    /// Starts the shell once and asks it. `app` is what the app's own command
    /// says of its files.
    public func find(command: URL, app: PathsInfo) async -> Finding {
        await withCheckedContinuation { continuation in
            DispatchQueue.global().async {
                continuation.resume(returning: findNow(command: command, app: app))
            }
        }
    }

    private static let mark = "opload-check "
    /// Not `OPLOAD_…`: an agent that a startup file starts would be given it.
    private static let commandVariable = "__CHECK_APP_COMMAND"

    /// For zsh and bash. Startup files can print anything, so each line it reads
    /// begins with `mark`. It asks the agent nothing, and leaves out why `env`
    /// failed: that text can quote the profile.
    private static let script = """
        __check_at="$(command -v opload 2>/dev/null | head -n 1)"
        printf '\\n\(mark)path %s\\n' "$__check_at"
        if [ "$__check_at" -ef "$\(commandVariable)" ]; then
          printf '\(mark)files %s\\n' "$("$__check_at" paths --json 2>/dev/null)"
          printf '\(mark)names %s\\n' "$(opload-list 2>/dev/null | wc -l)"
          "$__check_at" env >/dev/null 2>&1 || printf '\(mark)empty\\n'
        fi
        printf '\(mark)end\\n'
        """

    private func findNow(command: URL, app: PathsInfo) -> Finding {
        var variables = environment
        variables["SHELL"] = path
        variables["TERM"] = "dumb"
        variables[Self.commandVariable] = command.path(percentEncoded: false)
        let output: CommandOutput
        do {
            output = try runCommand(
                URL(filePath: path), options + ["-c", Self.script], environment: variables, within: limit,
                endsWithExit: true)
        } catch {
            switch error {
            case .timedOut: return .timedOut
            case .tooMuchOutput: return .ended
            case .notStarted: return .notStarted
            }
        }
        return Self.finding(in: String(decoding: output.stdout, as: UTF8.self), app: app)
    }

    static func finding(in output: String, app: PathsInfo) -> Finding {
        var answers: [Substring: String] = [:]
        for line in output.split(whereSeparator: \.isNewline) where line.hasPrefix(mark) {
            let parts = line.dropFirst(mark.count).split(separator: " ", maxSplits: 1)
            guard let key = parts.first else { continue }
            answers[key] = parts.count > 1 ? parts[1].trimmingCharacters(in: .whitespaces) : ""
        }
        guard answers["end"] != nil, let found = answers["path"] else { return .ended }
        guard !found.isEmpty else { return .notFound }
        guard let files = answers["files"] else { return .otherCommand(found) }
        guard let shell = try? JSONDecoder().decode(PathsInfo.self, from: Data(files.utf8)), same(shell, app) else {
            return .otherFiles
        }
        let names = answers["names"].flatMap(Int.init) ?? 0
        guard names == 0 else { return .connected(names: names) }
        return answers["empty"] == nil ? .noNames : .noSecrets
    }

    /// Another spelling is the same place: /var is a link.
    private static func same(_ one: PathsInfo, _ other: PathsInfo) -> Bool {
        [\PathsInfo.socket, \.profile, \.settings, \.auditDir].allSatisfy {
            URL(filePath: one[keyPath: $0]).resolvingSymlinksInPath() == URL(filePath: other[keyPath: $0]).resolvingSymlinksInPath()
        }
    }
}
