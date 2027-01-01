// The sentence for an agent error: chosen by the code, never by the message.
import Foundation
import Testing

@testable import OploadKit

private let sentences = [
    "app_missing": "Opload cannot find the 1Password app in Applications.",
    "app_unreachable": "Open 1Password and switch on Settings > Developer > Integrate with 1Password SDKs.",
    "no_account": "Tell Opload which 1Password account to use.",
    "prompt_open": "Close the remaining 1Password prompt to continue.",
    "not_signed_in": "1Password did not approve. Close any 1Password prompt that is still open, then try again.",
    "locked": "The Mac's screen is locked, so no secret was given out. Unlock it and try again.",
    "lock_watch_unavailable": "Opload cannot watch the screen lock, so no secret was given out. Open Doctor.",
    "cleared": "This was stopped because secrets were forgotten or removed meanwhile, so no value was given out. "
        + "Try again.",
    "cancelled": "This was stopped because the load was cancelled. Try again.",
    "not_confirmed": "Nothing was changed, because it was not confirmed with Touch ID or your password.",
    "profile_changed": "Your profile file was changed outside Opload. Put it back or use the changed file on the "
        + "Secrets screen first.",
    "other_profile": "The running agent uses another profile file. Restart it to use yours.",
]

/// Every code the Go side writes, from the golden file, and one it does not know.
private func codes() throws -> [String] {
    var root = URL(filePath: #filePath)
    for _ in 0..<4 { root.deleteLastPathComponent() }
    let data = try Data(contentsOf: root.appending(path: "cli/testdata/wire/codes.json"))
    let file = try JSONDecoder().decode([String: [String]].self, from: data)
    return Set(file.values.joined()).sorted() + ["something_new", ""]
}

@Suite struct ErrorTextTests {
    // Each message names another error than its code does.
    @Test func everyCodeIsChosenByTheCodeAlone() throws {
        let misleading = "op was not found; not signed in; the screen is locked; cleared"
        let all = try codes()
        #expect(Set(sentences.keys).isSubset(of: Set(all)))
        for code in all {
            let text = ErrorText(code: AgentErrorCode(rawValue: code), message: misleading)
            #expect(text.sentence == sentences[code] ?? misleading, "\(code)")
            #expect(text.detail == (sentences[code] == nil ? nil : misleading), "\(code)")
        }
    }

    @Test(arguments: ["app_missing", "op_failed", "something_new"])
    func theMessageIsNeutralisedAndWhole(code: String) {
        let long = String(repeating: "x", count: 500)
        let text = ErrorText(code: AgentErrorCode(rawValue: code), message: "a\u{202E}b\n\(long)")
        #expect((text.detail ?? text.sentence) == "a?b \(long)")
    }

    // The one place that turns a request without an answer into words.
    @Test func everyTransportErrorHasItsWords() {
        let words: [(AgentError, String)] = [
            (.timeout, "The agent did not answer in time."),
            (.notRunning, "The agent is not running."),
            (.closed, "The agent's answer cannot be read."),
            (.badReply, "The agent's answer cannot be read."),
            (.incompatible, "The running agent is from another Opload version."),
            (.insecureRuntimeDir, "The agent's runtime directory is not private."),
            (.unreachable("connect:\nno\u{202E}"), "The agent cannot be reached (connect: no?)."),
        ]
        for (error, sentence) in words {
            #expect(ErrorText.transport(error) == sentence, "\(error)")
        }
        #expect(ErrorText.transport(AgentError.agent(code: .internal, message: "no")) == nil)
        #expect(ErrorText.transport(CancellationError()) == nil)
    }

    @Test func anEmptyMessageLeavesNoEmptyText() {
        let none = AgentErrorCode(rawValue: "")
        #expect(ErrorText(code: none, message: "").sentence == "The request failed.")
        #expect(ErrorText(code: .appMissing, message: "").detail == nil)
    }
}
