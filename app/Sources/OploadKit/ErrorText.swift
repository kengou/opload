// An error of the agent in the user's words. The code alone chooses the
// sentence; a message holds text of 1Password and is never matched.

/// What to show for an agent error.
public struct ErrorText: Equatable, Sendable {
    public let sentence: String
    /// The agent's own message, where `sentence` stands in its place.
    public let detail: String?

    /// For a reply's `error_code` and `error_codes`, an entry's
    /// `last_error_code` and the code of a failed start.
    public init(code: AgentErrorCode, message: String) {
        let message = Self.oneLine(message)
        let own: String? =
            switch code {
            case .appMissing: "Opload cannot find the 1Password app in Applications."
            case .appUnreachable: "Open 1Password and switch on Settings > Developer > Integrate with 1Password SDKs."
            case .noAccount: "Tell Opload which 1Password account to use."
            case .promptOpen: "Close the remaining 1Password prompt to continue."
            case .notSignedIn:
                "1Password did not approve. Close any 1Password prompt that is still open, then try again."
            case .locked: "The Mac's screen is locked, so no secret was given out. Unlock it and try again."
            case .lockWatchUnavailable:
                "Opload cannot watch the screen lock, so no secret was given out. Open Doctor."
            case .cleared:
                "This was stopped because secrets were forgotten or removed meanwhile, "
                    + "so no value was given out. Try again."
            case .cancelled: "This was stopped because the load was cancelled. Try again."
            case .notConfirmed: "Nothing was changed, because it was not confirmed with Touch ID or your password."
            case .profileChanged:
                "Your profile file was changed outside Opload. Put it back or use the changed file on the Secrets "
                    + "screen first."
            case .otherProfile: "The running agent uses another profile file. Restart it to use yours."
            default: nil
            }
        sentence = own ?? (message.isEmpty ? "The request failed." : message)
        detail = own == nil || message.isEmpty ? nil : message
    }

    /// The words for a request that got no answer of the agent's; nil for any
    /// other error, a refusal among them.
    public static func transport(_ error: any Error) -> String? {
        switch error {
        case AgentError.timeout: "The agent did not answer in time."
        case AgentError.notRunning: "The agent is not running."
        case AgentError.closed, AgentError.badReply: "The agent's answer cannot be read."
        case AgentError.incompatible: "The running agent is from another Opload version."
        case AgentError.insecureRuntimeDir: "The agent's runtime directory is not private."
        case AgentError.unreachable(let detail): "The agent cannot be reached (\(oneLine(detail)))."
        default: nil
        }
    }

    /// `text` on one line and safe to display.
    static func oneLine(_ text: String) -> String {
        text.split(whereSeparator: \.isNewline).map { CallerLabel.neutralize(String($0)) }.joined(separator: " ")
    }
}
