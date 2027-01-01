// Off-screen pictures of "Connect your terminal" and of the ways to it, from
// fixed data: no shell, no link and no window.
import AppKit
import Foundation
import SwiftUI
import Testing

@testable import OploadApp
@testable import OploadKit

private typealias Screen = ConnectModel.Screen

private let linked = ConnectModel.Link(text: "\(TerminalLink.shown) leads to the command inside this app.", isDone: true)

private func screen(_ link: ConnectModel.Link = linked, _ change: (inout Screen) -> Void = { _ in }) -> Screen {
    var screen = Screen(
        link: link, lineTitle: "Add this line at the end of ~/.zshrc",
        lineNote: "If an older line for Opload is there, replace it.", canCheck: link.isDone)
    change(&screen)
    return screen
}

private let states: [(String, Screen)] = [
    (
        "new",
        screen(ConnectModel.Link(text: "Creates the link \(TerminalLink.shown) to the command inside this app.", button: "Create link"))
    ),
    (
        "foreign",
        screen(
            ConnectModel.Link(
                text: "\(TerminalLink.shown) is there already and is not Opload's link. Opload does not replace it: move it away first.",
                button: "Try again", error: "The link could not be created. No permission."))
    ),
    ("checking", screen { $0.isChecking = true; $0.canCheck = false }),
    (
        "connected",
        screen {
            $0.result = ConnectModel.Result(
                isConnected: true, text: "Connected. New terminals know 3 secrets by name.",
                detail: "In a terminal that is open now, run the line once or open a new window.")
        }
    ),
    (
        "other",
        screen {
            $0.result = ConnectModel.Result(
                isConnected: false, text: "Your shell finds another opload first: /Users/example/dotfiles/bin/opload.",
                detail: "Put the line at the end of ~/.zshrc, then check again.")
        }
    ),
]

@MainActor
@Test(arguments: [480, 560], states.map(\.0))
func connectRendersInItsWidth(width: Int, name: String) throws {
    let content = ConnectContent(screen: try #require(states.first { $0.0 == name }).1)
    let renderer = ImageRenderer(content: content)
    renderer.proposedSize = ProposedViewSize(width: CGFloat(width), height: nil)
    renderer.scale = 1
    #expect(try #require(renderer.cgImage).width <= width)
    try snapshot(content.frame(width: CGFloat(width)), named: "connect-\(name)-\(width)", scrolls: true)
}

/// The whole lines are there to read, also in the narrowest sheet.
@MainActor
@Test func theLinesAreNotCut() throws {
    let images = try snapshot(ConnectContent(screen: screen()).frame(width: 480), named: "connect-line")
    let text = try recognizedText(try #require(images[.light]?.cgImage))
    // Each half on a line of its own.
    #expect(text.contains { $0.contains("export PATH") && $0.contains(".local/bin") }, "\(text)")
    #expect(text.contains { $0.contains("eval") && $0.contains("opload env") }, "\(text)")
    #expect(text.contains { $0.contains("opload check") && $0.contains("opload-list") }, "\(text)")
}
