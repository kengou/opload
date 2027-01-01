// "Connect your terminal": the link to the app's command, the line for the
// shell's startup file, and whether a new shell then finds both. The line is
// shown, not written: the startup files are the user's.
import Foundation
import Observation

@MainActor @Observable
public final class ConnectModel: Identifiable {
    public struct Link: Equatable, Sendable {
        public var text: String
        public var isDone = false
        /// Nil when there is nothing to do, or nothing the app can do.
        public var button: String?
        public var error: String?
    }

    public struct Result: Equatable, Sendable {
        public var isConnected: Bool
        public var text: String
        public var detail: String?
    }

    public struct Screen: Equatable, Sendable {
        public var link: Link
        public var lineTitle: String
        public var lineNote: String
        public var canCheck = false
        public var isChecking = false
        public var result: Result?
    }

    public nonisolated static let title = "Connect your terminal"
    /// For zsh and bash. The folder comes first, so that no other `opload` wins.
    public nonisolated static let line = "export PATH=\"$HOME/\(TerminalLink.folder):$PATH\"; eval \"$(opload env)\""
    /// For the shell of another program, which alone knows its functions.
    public nonisolated static let programCheck = "opload check $(opload-list)"

    private var linkState: TerminalLink.State
    private var linkError: String?
    private var isChecking = false
    private var result: Result?

    @ObservationIgnored private let cli: EmbeddedCLI
    @ObservationIgnored private let link: TerminalLink
    @ObservationIgnored private let shell: LoginShell

    public init(cli: EmbeddedCLI, link: TerminalLink? = nil, shell: LoginShell = LoginShell()) {
        self.cli = cli
        let link = link ?? TerminalLink(command: cli.executable)
        self.link = link
        self.shell = shell
        linkState = link.state
    }

    public var screen: Screen {
        Screen(
            link: linkStep, lineTitle: "Add this line at the end of \(shell.startupFile)", lineNote: lineNote,
            canCheck: linkState == .linked && shell.kind != .other && !isChecking, isChecking: isChecking,
            result: result)
    }

    private var linkStep: Link {
        let shown = TerminalLink.shown
        switch linkState {
        case .linked:
            return Link(text: "\(shown) leads to the command inside this app.", isDone: true)
        case .foreign:
            return Link(
                text: "\(shown) is there already and is not Opload's link. Opload does not replace it: move it away first.",
                button: "Try again")
        case .missing, .outdated:
            guard link.isInstalled else {
                return Link(text: "Move Opload to the Applications folder first: a link to this copy would break.")
            }
            return linkState == .missing
                ? Link(
                    text: "Creates the link \(shown) to the command inside this app.", button: "Create link",
                    error: linkError)
                : Link(text: "\(shown) leads to another copy of Opload.", button: "Link to this app", error: linkError)
        }
    }

    private var lineNote: String {
        guard shell.kind != .other else {
            return "Your login shell is \(CallerLabel.clean(shell.name)). The line works in zsh and bash only."
        }
        return "If an older line for Opload is there, replace it."
    }

    /// Creates the link, or looks again at what is in its place.
    public func makeLink() {
        linkError = nil
        result = nil
        if link.isInstalled {
            do {
                try link.create()
            } catch {
                linkError = "The link could not be created. \(CallerLabel.neutralize(error.localizedDescription))"
            }
        }
        linkState = link.state
    }

    /// Starts the user's shell once, so only when the user asks for it.
    public func check() async {
        guard screen.canCheck else { return }
        isChecking = true
        result = nil
        defer { isChecking = false }
        guard let app = try? await cli.paths() else {
            result = Result(isConnected: false, text: "Opload's own command did not answer. Install the app again.")
            return
        }
        result = shown(await shell.find(command: cli.executable, app: app))
    }

    private func shown(_ finding: LoginShell.Finding) -> Result {
        let file = shell.startupFile
        func failed(_ text: String, _ detail: String? = nil) -> Result {
            Result(isConnected: false, text: text, detail: detail)
        }
        switch finding {
        case .connected(let names):
            return Result(
                isConnected: true, text: "Connected. New terminals know \(names) \(names == 1 ? "secret" : "secrets") by name.",
                detail: "In a terminal that is open now, run the line once or open a new window.")
        case .notFound:
            return failed("Your shell does not find opload.", "Add the line to \(file), save the file, then check again.")
        case .otherCommand(let path):
            let other = path.hasPrefix("/") ? CallerLabel.neutralize(path) : "an alias or a function"
            return failed(
                "Your shell finds another opload first: \(other).",
                "Put the line at the end of \(file), then check again.")
        case .otherFiles:
            return failed(
                "Your shell's opload uses other files than the app.",
                "Look in your shell files for a variable such as OPLOAD_PROFILE, OPLOAD_RUNTIME_DIR or XDG_CONFIG_HOME.")
        case .noNames:
            return failed(
                "Your shell finds opload, but not the names of your secrets.",
                "Add the whole line to \(file), then check again.")
        case .noSecrets:
            return failed(
                "Your shell finds opload, but there are no secrets to offer.",
                "Add one from 1Password. If you already have, Doctor says what is wrong.")
        case .notStarted:
            return failed("Your login shell could not be started.", CallerLabel.neutralize(shell.path))
        case .timedOut:
            return failed("Your shell took too long to start.", "Something in its startup files may wait for an answer.")
        case .ended:
            return failed("Your shell ended before the check was done.", "Something in its startup files may end it.")
        }
    }
}
