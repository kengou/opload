// "Connect your terminal", in four steps: the link, the line, the check, and the
// check for other programs. The system draws the sheet.
import AppKit
import OploadKit
import SwiftUI

struct ConnectSheet: View {
    let model: ConnectModel

    @Environment(\.dismiss) private var dismiss

    var body: some View {
        ConnectContent(
            screen: model.screen, link: model.makeLink, copy: Self.copy,
            check: { Task { await model.check() } }, done: { dismiss() }
        )
        .frame(minWidth: 480, idealWidth: 560)
        .presentationSizing(.fitted)
    }

    private static func copy(_ line: String) {
        NSPasteboard.general.clearContents()
        NSPasteboard.general.setString(line, forType: .string)
    }
}

/// The inside of the sheet. It is as high as its texts.
struct ConnectContent: View {
    let screen: ConnectModel.Screen
    var link: () -> Void = {}
    var copy: (String) -> Void = { _ in }
    var check: () -> Void = {}
    var done: () -> Void = {}

    @Environment(\.colorScheme) private var scheme
    @Environment(\.colorSchemeContrast) private var contrast

    private var theme: Theme { Theme(scheme, contrast) }

    private var isConnected: Bool { screen.result?.isConnected == true }

    /// Broken where a shell may break it too, not inside `$(…)`.
    private static let shownLine = ConnectModel.line.replacing("; ", with: ";\n")

    var body: some View {
        VStack(alignment: .leading, spacing: 18) {
            VStack(alignment: .leading, spacing: 2) {
                Text(verbatim: ConnectModel.title)
                    .font(.system(size: 20, weight: .semibold))
                    .accessibilityAddTraits(.isHeader)
                Text("Set this up once. Your shells then get your secrets by name, and your coding agents can read them.")
                    .foregroundStyle(theme.secondary)
            }
            step(1, "Make the opload command available", isDone: screen.link.isDone) {
                note(screen.link.text)
                if let error = screen.link.error {
                    failure(error)
                }
                if let button = screen.link.button {
                    Button(button, action: link)
                        .help("Your files stay as they are; only the link is made")
                }
            }
            step(2, screen.lineTitle, isDone: isConnected) {
                CopyLine(shown: Self.shownLine) { copy(ConnectModel.line) }
                note(screen.lineNote)
            }
            step(3, "Check the connection", isDone: isConnected) {
                note("Starts your login shell once in the background and looks for opload in it.")
                if let result = screen.result {
                    outcome(result)
                }
                HStack(spacing: 8) {
                    Button("Check", action: check)
                        .disabled(!screen.canCheck)
                        .help(screen.link.isDone ? "Start your shell and look for opload" : "Create the link first")
                    if screen.isChecking {
                        ProgressView().controlSize(.small).accessibilityLabel("Checking")
                    }
                }
            }
            step(4, "Check your other programs") {
                note(
                    "Have a program run this line, such as your coding agent. It says how the program gets your "
                        + "secrets. After you add a secret, close and reopen the program first.")
                CopyLine(shown: ConnectModel.programCheck) { copy(ConnectModel.programCheck) }
            }
            HStack {
                Spacer(minLength: 0)
                Button("Done", action: done)
                    .keyboardShortcut(.defaultAction)
                    .buttonStyle(.borderedProminent)
                    .tint(theme.accent)
                    .onAccent()
                    .controlSize(.large)
                    .help("Close this sheet")
            }
        }
        .font(.system(size: 13))
        .fixedSize(horizontal: false, vertical: true)
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(.horizontal, 24)
        .padding(.vertical, 20)
        // Escape closes it too; `Done` has Return.
        .onExitCommand(perform: done)
    }

    private func outcome(_ result: ConnectModel.Result) -> some View {
        VStack(alignment: .leading, spacing: 2) {
            if result.isConnected {
                Label(result.text, systemImage: "checkmark.circle")
                    .fontWeight(.semibold)
                    .foregroundStyle(theme.accent)
            } else {
                failure(result.text)
            }
            if let detail = result.detail {
                note(detail)
            }
        }
        .accessibilityElement(children: .combine)
    }

    private func step(
        _ number: Int, _ title: String, isDone: Bool = false, @ViewBuilder content: () -> some View
    ) -> some View {
        HStack(alignment: .firstTextBaseline, spacing: 10) {
            Image(systemName: isDone ? "checkmark.circle.fill" : "\(number).circle")
                .font(.system(size: 16))
                .foregroundStyle(isDone ? theme.accent : theme.secondary)
                .accessibilityLabel(isDone ? "Step \(number), done" : "Step \(number)")
            VStack(alignment: .leading, spacing: 8) {
                Text(verbatim: title)
                    .font(.system(size: 14, weight: .medium))
                    .accessibilityAddTraits(.isHeader)
                content()
            }
            .frame(maxWidth: .infinity, alignment: .leading)
        }
    }

    private func note(_ text: String) -> some View {
        Text(verbatim: text).foregroundStyle(theme.secondary)
    }

    private func failure(_ text: String) -> some View {
        Label(text, systemImage: "exclamationmark.circle").foregroundStyle(theme.failure)
    }
}

/// A line for a shell, and the button that copies it.
private struct CopyLine: View {
    let shown: String
    let copy: () -> Void

    @State private var isCopied = false

    var body: some View {
        HStack(alignment: .center, spacing: 10) {
            Text(verbatim: shown)
                .font(.system(size: 12, design: .monospaced))
                .textSelection(.enabled)
                .frame(maxWidth: .infinity, alignment: .leading)
            Button {
                copy()
                isCopied = true
            } label: {
                Label(isCopied ? "Copied" : "Copy", systemImage: isCopied ? "checkmark" : "doc.on.doc")
            }
            .fixedSize()
            .help("Copy the line")
            .accessibilityLabel(isCopied ? "Line copied" : "Copy the line")
        }
        .card(padding: 10)
        .task(id: isCopied) {
            guard isCopied, (try? await Task.sleep(for: .seconds(2))) != nil else { return }
            isCopied = false
        }
    }
}
