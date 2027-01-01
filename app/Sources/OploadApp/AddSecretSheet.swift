// "Add a secret from 1Password": vault, item and field as three lists, then the
// name. The system draws the sheet. No value is shown: there is none to show.
import OploadKit
import SwiftUI

struct AddSecretSheet: View {
    let model: AddSecretModel

    @Environment(AgentMonitor.self) private var monitor
    @Environment(\.dismiss) private var dismiss

    var body: some View {
        AddSecretContent(model: model, cancel: { dismiss() })
            .frame(minWidth: 620, idealWidth: 720, minHeight: 440, idealHeight: 600)
            .presentationSizing(.fitted)
            .task { await model.open() }
            .onChange(of: monitor.state) { Task { await model.agentChanged() } }
            .onChange(of: model.isAdded) {
                if model.isAdded { dismiss() }
            }
            .onDisappear { model.close() }
    }
}

/// The inside of the sheet.
struct AddSecretContent: View {
    @Bindable var model: AddSecretModel
    var cancel: () -> Void = {}

    @Environment(\.colorScheme) private var scheme
    @Environment(\.colorSchemeContrast) private var contrast

    private static let kept = "Opload remembers the item itself, so renaming it in 1Password changes nothing here."

    /// The name rule as a sentence of its own.
    private static let rule =
        AddSecretModel.nameRule.prefix(1).uppercased() + AddSecretModel.nameRule.dropFirst()

    private var theme: Theme { Theme(scheme, contrast) }

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            VStack(alignment: .leading, spacing: 2) {
                Text("Add a secret from 1Password")
                    .font(.system(size: 20, weight: .semibold))
                    .accessibilityAddTraits(.isHeader)
                Text("Pick the item and the field. The list is read live from 1Password; values stay hidden.")
                    .foregroundStyle(theme.secondary)
                    .fixedSize(horizontal: false, vertical: true)
            }
            middle.frame(maxWidth: .infinity, maxHeight: .infinity)
            if model.phase == .ready {
                if let failure = model.failure {
                    failureLine(failure)
                }
                if let line = model.promptNote {
                    Text(verbatim: line)
                        .foregroundStyle(theme.waiting)
                        .fixedSize(horizontal: false, vertical: true)
                }
                nameArea
            }
            bottom
        }
        .font(.system(size: 13))
        .padding(.horizontal, 24)
        .padding(.vertical, 20)
    }

    @ViewBuilder
    private var middle: some View {
        if let problem = model.startProblem {
            startProblem(problem)
        } else if model.phase == .needsAccount {
            accountStep
        } else if model.phase == .ready {
            columns
        } else {
            waiting("Starting the agent")
        }
    }

    private func startProblem(_ problem: AddSecretModel.StartProblem) -> some View {
        VStack(spacing: 10) {
            Image(systemName: "exclamationmark.circle")
                .font(.system(size: 28))
                .foregroundStyle(theme.failure)
                .accessibilityHidden(true)
            Text(verbatim: problem.title)
                .font(.system(size: 15, weight: .semibold))
                .accessibilityAddTraits(.isHeader)
            if let message = problem.message {
                Text(verbatim: message)
                    .foregroundStyle(theme.secondary)
                    .lineLimit(4)
                    .help(problem.messageHelp ?? message)
            }
            Button(problem.button.label) {
                Task { await model.perform(problem.button.action) }
            }
            .help(problem.buttonHelp)
            if let line = problem.errorLine {
                Text(verbatim: line)
                    .foregroundStyle(theme.failure)
                    .lineLimit(4)
                    .help(problem.errorHelp ?? line)
            }
        }
        .multilineTextAlignment(.center)
        .fixedSize(horizontal: false, vertical: true)
    }

    // MARK: - The account

    private var accountStep: some View {
        VStack(alignment: .leading, spacing: 12) {
            Text("Connect to 1Password")
                .font(.system(size: 15, weight: .semibold))
                .accessibilityAddTraits(.isHeader)
            step("1.", "In 1Password, switch on Settings > Developer > Integrate with 1Password SDKs.")
            step("2.", "Enter your account name, as it stands at the top of 1Password's sidebar.")
            TextField("1Password account", text: $model.account, prompt: Text("Account name"))
                .labelsHidden()
                .textFieldStyle(.roundedBorder)
                .font(.system(size: 14))
                .onSubmit { Task { await model.connect() } }
                .help(SettingsModel.accountHelp)
                .accessibilityLabel(SettingsModel.accountTitle)
                .padding(.leading, 24)
            step("3.", "Choose Connect, then approve in 1Password.")
            if let error = model.accountError {
                Label(error, systemImage: "exclamationmark.circle")
                    .foregroundStyle(theme.failure)
                    .lineLimit(4)
            }
        }
        .fixedSize(horizontal: false, vertical: true)
        .frame(maxWidth: 420)
    }

    private func step(_ number: String, _ text: String) -> some View {
        HStack(alignment: .firstTextBaseline, spacing: 8) {
            Text(verbatim: number).foregroundStyle(theme.secondary).frame(width: 16, alignment: .trailing)
            Text(verbatim: text)
        }
        .accessibilityElement(children: .combine)
    }

    // MARK: - The three lists

    private var columns: some View {
        HStack(spacing: 0) {
            column("Vault") { vaultList }.frame(width: 160)
            Divider()
            column("Item") { itemList }
            Divider()
            // Its texts are short: what it leaves goes to the items.
            column("Field") { fieldList }.frame(maxWidth: 220)
        }
        .clipShape(.rect(cornerRadius: 8))
        .overlay(RoundedRectangle(cornerRadius: 8).strokeBorder(Color.primary.opacity(0.12)))
    }

    private func column(_ title: String, @ViewBuilder content: () -> some View) -> some View {
        VStack(spacing: 0) {
            Text(verbatim: title)
                .font(.system(size: 11, weight: .medium))
                .textCase(.uppercase)
                .foregroundStyle(theme.secondary)
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(.horizontal, 12)
                .padding(.vertical, 9)
                .accessibilityAddTraits(.isHeader)
            Divider()
            content().frame(maxWidth: .infinity, maxHeight: .infinity)
        }
    }

    @ViewBuilder
    private var vaultList: some View {
        if model.pending == .vaults {
            waiting(model.waitingText)
        } else if let vaults = model.vaults, vaults.isEmpty {
            note("No vaults")
        } else {
            List(selection: selection(model.vaultID, model.selectVault)) {
                ForEach(model.vaults ?? []) { vault in
                    VaultRow(vault: vault).tag(vault.id)
                }
            }
            .accessibilityLabel("Vaults")
            .disabled(model.isAdding)
        }
    }

    private var itemList: some View {
        VStack(spacing: 0) {
            TextField("Search items", text: $model.search)
                .textFieldStyle(.roundedBorder)
                .padding(8)
                .help("Search the items by title or category")
                .accessibilityLabel("Search items")
                .disabled(model.isAdding)
            Divider()
            Group {
                if case .items = model.pending {
                    waiting(model.waitingText)
                } else if let items = model.items, items.isEmpty {
                    note("No items in this vault")
                } else if model.items != nil, model.visibleItems.isEmpty {
                    note("No item matches")
                } else {
                    List(selection: selection(model.itemID, model.selectItem)) {
                        ForEach(model.visibleItems) { item in
                            PickerRow(item, selected: item.id == model.itemID).tag(item.id)
                        }
                    }
                    .accessibilityLabel("Items")
                    .disabled(model.isAdding)
                }
            }
            .frame(maxWidth: .infinity, maxHeight: .infinity)
        }
    }

    @ViewBuilder
    private var fieldList: some View {
        if case .fields = model.pending {
            waiting(model.waitingText)
        } else if let fields = model.fields, fields.isEmpty {
            note("No fields in this item")
        } else {
            List(selection: fieldSelection) {
                ForEach(model.fields ?? []) { field in
                    PickerRow(field, selected: field.id == fieldSelection.wrappedValue)
                        .tag(field.id)
                        .selectionDisabled(!field.cacheable)
                }
            }
            .accessibilityLabel("Fields")
            .disabled(model.isAdding)
        }
    }

    private func selection(_ id: String?, _ select: @escaping (String) async -> Void) -> Binding<String?> {
        Binding(get: { id }, set: { chosen in
            if let chosen { Task { await select(chosen) } }
        })
    }

    private var fieldSelection: Binding<String?> {
        Binding(get: { model.fieldID }, set: { if let chosen = $0 { model.selectField(chosen) } })
    }

    private func note(_ text: String) -> some View {
        Text(verbatim: text)
            .foregroundStyle(theme.secondary)
            .multilineTextAlignment(.center)
            .padding(12)
    }

    private func waiting(_ text: String) -> some View {
        VStack(spacing: 8) {
            ProgressView()
                .controlSize(.small)
                .accessibilityLabel("Waiting")
            note(text)
        }
    }

    // MARK: - Below the lists

    private func failureLine(_ failure: AddSecretModel.Failure) -> some View {
        HStack(alignment: .firstTextBaseline) {
            Label(model.failureText ?? failure.text, systemImage: "exclamationmark.circle")
                .foregroundStyle(theme.failure)
                .lineLimit(4)
                .fixedSize(horizontal: false, vertical: true)
                .help(failure.help)
            Spacer()
            if model.canChangeAccount {
                Button("Change account") { model.changeAccount() }
                    .help("Use another 1Password account")
            }
            if failure.retry != nil {
                Button("Try again") { Task { await model.retry() } }
                    .disabled(!model.canRetry)
                    .help("Send the request that failed once more")
            }
        }
    }

    private var nameArea: some View {
        VStack(alignment: .leading, spacing: 5) {
            Text("Name in your shell")
                .font(.system(size: 11, weight: .medium))
                .textCase(.uppercase)
                .foregroundStyle(theme.secondary)
                .accessibilityHidden(true)
            TextField("Name in your shell", text: $model.name, prompt: Text("Letters, digits and underscore"))
                .labelsHidden()
                .textFieldStyle(.roundedBorder)
                .font(.system(size: 14, design: .monospaced))
                .disabled(model.fields == nil || model.isAdding)
                .help("The environment variable this secret gets")
                .accessibilityLabel("Name in your shell")
                .accessibilityHint(AddSecretModel.nameRule)
            if let error = model.nameError {
                Label(error, systemImage: "exclamationmark.circle")
                    .foregroundStyle(theme.failure)
                    .lineLimit(4)
                    .fixedSize(horizontal: false, vertical: true)
                    .help(error)
            }
            Group {
                if model.nameBreaksRule {
                    Label("Use \(AddSecretModel.nameRule)", systemImage: "exclamationmark.triangle")
                        .foregroundStyle(theme.waiting)
                } else {
                    Text(verbatim: Self.rule)
                        .foregroundStyle(theme.secondary)
                }
            }
            .font(.system(size: 11))
            .fixedSize(horizontal: false, vertical: true)
        }
    }

    private var bottom: some View {
        HStack(alignment: .center, spacing: 12) {
            VStack(alignment: .leading, spacing: 4) {
                if model.phase == .ready {
                    if let notice = model.notice {
                        Label(notice, systemImage: "checkmark.circle")
                            .fontWeight(.semibold)
                    }
                    if model.isAdding {
                        HStack(spacing: 6) {
                            ProgressView().controlSize(.small).accessibilityLabel("Waiting")
                            Text(verbatim: model.waitingText)
                        }
                    }
                    if let note = model.cancelNote {
                        Text(verbatim: note)
                            .foregroundStyle(theme.secondary)
                    }
                    Group {
                        if !model.summary.isEmpty {
                            Text(verbatim: model.summary)
                                .help(model.summary)
                        }
                        Text(verbatim: Self.kept)
                    }
                    .font(.system(size: 12))
                    .foregroundStyle(theme.secondary)
                }
            }
            .fixedSize(horizontal: false, vertical: true)
            .frame(maxWidth: .infinity, alignment: .leading)
            Button(model.cancelLabel, action: cancel)
                .keyboardShortcut(.cancelAction)
                .help(model.cancelHelp)
            if model.phase == .needsAccount {
                mainButton("Connect", enabled: model.canConnect, help: "Save the account and ask 1Password") {
                    await model.connect()
                }
            } else {
                mainButton("Add to Opload", enabled: model.canAdd, help: "Add this secret to the profile") {
                    await model.add()
                }
            }
        }
        .controlSize(.large)
    }

    private func mainButton(
        _ label: String, enabled: Bool, help: String, action: @escaping () async -> Void
    ) -> some View {
        Button(label) { Task { await action() } }
            .keyboardShortcut(.defaultAction)
            .buttonStyle(.borderedProminent)
            .tint(theme.accent)
            .onAccent(enabled: enabled)
            .disabled(!enabled)
            .help(help)
    }
}

/// One row of the vault list.
struct VaultRow: View {
    let vault: AddSecretModel.Vault

    var body: some View {
        VStack(alignment: .leading, spacing: 1) {
            Text(verbatim: vault.name)
                .lineLimit(1)
            // On its own line: the name may be cut.
            if let id {
                Text(verbatim: id)
                    .font(.system(size: 11))
                    .foregroundStyle(.secondary)
            }
        }
        .padding(.vertical, 4)
        .help([vault.name, id].compactMap { $0 }.joined(separator: ", "))
        .accessibilityElement(children: .ignore)
        .accessibilityLabel(spoken)
    }

    var spoken: String { ["Vault \(vault.name)", id].compactMap { $0 }.joined(separator: ", ") }

    private var id: String? { vault.shortID.map { "id \($0)" } }
}

/// One row of the item or the field list.
struct PickerRow: View {
    let title: String
    let detail: String
    /// `added`, `suggested` or `cannot be kept`.
    var tag: String?
    var warns = false
    var dimmed = false
    var selected = false

    @Environment(\.colorScheme) private var scheme
    @Environment(\.colorSchemeContrast) private var contrast

    var body: some View {
        HStack(spacing: 8) {
            VStack(alignment: .leading, spacing: 1) {
                Text(verbatim: title)
                    .lineLimit(1)
                    .foregroundStyle(dimmed ? .secondary : .primary)
                Text(verbatim: detail)
                    .lineLimit(1)
                    .font(.system(size: 11))
                    .foregroundStyle(.secondary)
            }
            Spacer(minLength: 0)
            if let tag {
                Text(verbatim: tag)
                    .font(.system(size: 11))
                    .foregroundStyle(tagColor)
            }
        }
        .padding(.vertical, 3)
        .help(whole)
        .accessibilityElement(children: .ignore)
        .accessibilityLabel(whole)
    }

    /// The row's texts in full: the lines may cut them.
    var whole: String {
        [title, detail, tag ?? ""].filter { !$0.isEmpty }.joined(separator: ", ")
    }

    private var tagColor: Color {
        // On the selection's own colour the system's primary is the readable one.
        if selected { return .primary }
        let theme = Theme(scheme, contrast)
        return warns ? theme.waiting : theme.accent
    }
}

extension PickerRow {
    init(_ item: AddSecretModel.Item, selected: Bool = false) {
        self.init(
            title: item.title, detail: item.detail, tag: item.inProfile ? "added" : nil, selected: selected)
    }

    init(_ field: AddSecretModel.Field, selected: Bool = false) {
        self.init(
            title: field.label, detail: field.detail,
            tag: field.cacheable ? (field.suggested ? "suggested" : nil) : "cannot be kept",
            warns: !field.cacheable, dimmed: !field.cacheable, selected: selected)
    }
}
