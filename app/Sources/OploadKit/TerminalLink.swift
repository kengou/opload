// `~/.local/bin/opload`: the link that gives terminals the command inside this
// app, so that both are always the same version. Nothing the app did not make
// is ever replaced.
import Foundation

public struct TerminalLink: Sendable {
    public enum State: Equatable, Sendable {
        case missing
        case linked
        /// A link to the command of another copy of the app, or of one that is gone.
        case outdated
        /// Something the app did not make.
        case foreign
    }

    /// The folder of the link, below the home folder.
    static let folder = ".local/bin"
    /// The link as the user reads it.
    public static let shown = "~/\(folder)/opload"

    private static let inBundle = "/Opload.app/Contents/Helpers/opload"

    private let command: String
    private let directory: String
    private let applications: [String]

    private var path: String { directory + "/opload" }

    public init(command: URL, home: URL = .homeDirectory) {
        self.command = command.path(percentEncoded: false)
        directory = home.appending(path: Self.folder, directoryHint: .notDirectory).path(percentEncoded: false)
        applications = [
            "/Applications/", home.appending(path: "Applications", directoryHint: .isDirectory).path(percentEncoded: false),
        ]
    }

    /// The app is where it stays: a link to a copy in Downloads would break.
    public var isInstalled: Bool { applications.contains { command.hasPrefix($0) } }

    public var state: State {
        var info = stat()
        guard lstat(path, &info) == 0 else { return .missing }
        guard info.st_mode & S_IFMT == S_IFLNK,
            let target = try? FileManager.default.destinationOfSymbolicLink(atPath: path)
        else { return .foreign }
        if target == command { return .linked }
        return target.hasSuffix(Self.inBundle) ? .outdated : .foreign
    }

    /// Makes the link, or points one of Opload's own at this app.
    public func create() throws {
        let files = FileManager.default
        switch state {
        case .linked, .foreign:
            return
        case .missing:
            try files.createDirectory(atPath: directory, withIntermediateDirectories: true)
            // Fails when something got there meanwhile.
            try files.createSymbolicLink(atPath: path, withDestinationPath: command)
        case .outdated:
            // Never a moment without a link.
            let new = "\(directory)/.opload-\(UUID().uuidString)"
            try files.createSymbolicLink(atPath: new, withDestinationPath: command)
            guard rename(new, path) == 0 else {
                let code = POSIXErrorCode(rawValue: errno) ?? .EIO
                try? files.removeItem(atPath: new)
                throw POSIXError(code)
            }
        }
    }
}
