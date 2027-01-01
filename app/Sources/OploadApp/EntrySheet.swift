// The sheet of one entry: its name, which can be changed here, and what the
// agent says about it. The system draws the sheet. No value is shown.
import OploadKit
import SwiftUI

struct EntrySheet: View {
    let edit: EntryEdit
    let entry: EntryEdit.Entry

    @Environment(\.dismiss) private var dismiss

    var body: some View {
        EntrySheetContent(edit: edit, entry: entry, cancel: { dismiss() })
            .frame(minWidth: 440, idealWidth: 520)
            .presentationSizing(.fitted)
    }
}

/// The inside of the sheet. It is as high as its texts.
struct EntrySheetContent: View {
    @Bindable var edit: EntryEdit
    let entry: EntryEdit.Entry
    var cancel: () -> Void = {}

    @Environment(\.colorScheme) private var scheme
    @Environment(\.colorSchemeContrast) private var contrast

    private var theme: Theme { Theme(scheme, contrast) }

    /// `EntryEdit.shellsNote` with its command set as one.
    static let note: AttributedString = {
        var note = AttributedString(EntryEdit.shellsNote)
        if let command = note.range(of: "eval \"$(opload env)\"") {
            note[command].font = .system(size: 13, design: .monospaced)
        }
        return note
    }()

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            Text(verbatim: entry.name)
                .font(.system(size: 17, weight: .semibold, design: .monospaced))
                .accessibilityAddTraits(.isHeader)
            nameArea
            Text(Self.note)
                .foregroundStyle(theme.secondary)
            Divider()
            facts
            buttons
        }
        .font(.system(size: 13))
        .fixedSize(horizontal: false, vertical: true)
        .frame(maxWidth: .infinity, alignment: .leading)
        .padding(.horizontal, 24)
        .padding(.vertical, 20)
    }

    private var nameArea: some View {
        VStack(alignment: .leading, spacing: 5) {
            label("Name in your shell")
            TextField("Name in your shell", text: $edit.newName, prompt: Text("Letters, digits and underscore"))
                .labelsHidden()
                .textFieldStyle(.roundedBorder)
                .font(.system(size: 14, design: .monospaced))
                .disabled(edit.isRunning)
                .help("The environment variable this secret gets")
                .accessibilityLabel("Name in your shell")
                .accessibilityHint(EntryEdit.nameRule)
            if let error = edit.nameError {
                Label(error, systemImage: "exclamationmark.circle")
                    .foregroundStyle(theme.failure)
            }
            if edit.nameBreaksRule {
                Label("Use \(EntryEdit.nameRule)", systemImage: "exclamationmark.triangle")
                    .foregroundStyle(theme.waiting)
                    .font(.system(size: 11))
            }
        }
    }

    private var facts: some View {
        Grid(alignment: .leadingFirstTextBaseline, horizontalSpacing: 14, verticalSpacing: 6) {
            fact("1Password item", entry.title)
            fact("Vault", entry.vault)
            fact("State", entry.state)
            if let error = entry.error {
                fact("Last error", error)
            }
        }
    }

    private func fact(_ name: String, _ value: String) -> some View {
        GridRow {
            label(name)
            Text(verbatim: value)
                .textSelection(.enabled)
                .frame(maxWidth: .infinity, alignment: .leading)
        }
        .accessibilityElement(children: .combine)
    }

    private func label(_ text: String) -> some View {
        Text(verbatim: text)
            .font(.system(size: 11, weight: .medium))
            .textCase(.uppercase)
            .foregroundStyle(theme.secondary)
    }

    private var buttons: some View {
        HStack(spacing: 12) {
            if edit.isRunning {
                ProgressView().controlSize(.small).accessibilityLabel("Waiting")
            }
            Spacer(minLength: 0)
            // A rename that is out may still happen: closing cancels nothing.
            Button(edit.isRunning ? "Close" : "Cancel", action: cancel)
                .keyboardShortcut(.cancelAction)
                .help(edit.isRunning ? "The name may still change" : "Close without renaming")
            Button("Rename") { Task { await edit.rename() } }
                .keyboardShortcut(.defaultAction)
                .buttonStyle(.borderedProminent)
                .tint(theme.accent)
                .onAccent(enabled: edit.canRename)
                .disabled(!edit.canRename)
                .help("Change the name in your profile file")
        }
        .controlSize(.large)
    }
}
