// The profile's entries, the way to the add sheet, and per entry its sheet, the
// audit log and the removal. Values are never shown.
import OploadKit
import SwiftUI

/// One for the app's lifetime, so that what a removal or rename ended with is
/// still said when the user comes back.
@MainActor
enum KeptEdit {
    /// By monitor: the app has one, tests that run side by side have their own.
    /// A model holds its monitor, so a key is never used again.
    private static var kept: [ObjectIdentifier: EntryEdit] = [:]

    static func model(monitor: AgentMonitor) -> EntryEdit {
        if let edit = kept[ObjectIdentifier(monitor)] { return edit }
        let edit = EntryEdit(monitor: monitor)
        kept[ObjectIdentifier(monitor)] = edit
        return edit
    }
}

struct SecretsView: View {
    @Environment(AgentMonitor.self) private var monitor
    @Environment(ConsoleRouter.self) private var router
    @Environment(\.embeddedCLI) private var cli
    /// Each sheet has a new model: it starts over.
    @State private var sheet = AddSheet()
    @State private var connect: ConnectModel?
    /// The way to `connect` is on this screen until the link is made.
    @State private var isLinked = true

    var body: some View {
        let edit = KeptEdit.model(monitor: monitor)
        // "Today" moves on while nothing else changes.
        TimelineView(.periodic(from: .now, by: 10)) { timeline in
            ScrollView {
                Self.content(
                    monitor: monitor, router: router, edit: edit, now: timeline.date,
                    connect: isLinked ? nil : { connect = cli.map { ConnectModel(cli: $0) } })
            }
        }
        // Else they would come back up with the screen.
        .onDisappear { edit.closeDialogs() }
        // Also when the popover or the banner asked before the screen was there.
        .onChange(of: router.wantsAddSheet, initial: true) {
            sheet.answer(
                router, monitor: monitor,
                saveAccount: cli.map { cli in { try await cli.setConfig(key: .account, value: $0) } })
        }
        .sheet(item: Bindable(sheet).model) { AddSecretSheet(model: $0) }
        .sheet(item: $connect) { ConnectSheet(model: $0) }
        // As it opens and as the sheet closes.
        .onChange(of: connect == nil, initial: true) {
            isLinked = cli.map { TerminalLink(command: $0.executable).state == .linked } ?? true
        }
        .modifier(EntryDialogs(edit: edit))
    }
}

/// The entry's sheet and the confirmation of its removal.
private struct EntryDialogs: ViewModifier {
    let edit: EntryEdit

    func body(content: Content) -> some View {
        content
            .sheet(item: Binding(get: { edit.sheet }, set: { edit.sheet = $0 })) { entry in
                EntrySheet(edit: edit, entry: entry)
            }
            .confirmationDialog(
                Text(verbatim: edit.removal?.title ?? ""),
                isPresented: Binding(get: { edit.isAsking }, set: { edit.isAsking = $0 }),
                titleVisibility: .visible, presenting: edit.removal
            ) { _ in
                Button("Remove", role: .destructive) {
                    Task { await edit.confirmRemoval() }
                }
                // Return must not remove.
                Button("Cancel", role: .cancel) { edit.cancelRemoval() }
                    .keyboardShortcut(.defaultAction)
            } message: { removal in
                Text(verbatim: removal.message)
            }
    }
}

extension SecretsView {
    /// The screen's content, wired to the monitor and the router.
    static func content(
        monitor: AgentMonitor, router: ConsoleRouter, edit: EntryEdit, now: Date, connect: (() -> Void)? = nil
    ) -> SecretsContent {
        SecretsContent(
            model: SecretsModel(
                status: monitor.status, state: monitor.state, snapshot: monitor.snapshot, now: now,
                route: monitor.route),
            notice: edit.notice, add: router.addFromOnePassword,
            load: { Task { await monitor.load() } }, open: edit.open,
            showAudit: { $0.showAudit(in: router) }, remove: edit.askToRemove,
            restart: { Task { await edit.restartAgent() } },
            showProfile: { Task { await monitor.perform(.showProfile) } }, connect: connect,
            putBack: { Task { await edit.putProfileBack() } },
            useChanged: { Task { await edit.useChangedProfile() } }, isBusy: edit.isRunning)
    }
}

/// What a `SecretsModel` looks like. It knows no monitor and no clock.
struct SecretsContent: View {
    let model: SecretsModel
    /// Why the last removal or rename did not do what was asked.
    var notice: EntryEdit.Notice?
    var add: () -> Void = {}
    var load: () -> Void = {}
    /// A click on a row, and `Rename…`.
    var open: (SecretsModel.Row) -> Void = { _ in }
    var showAudit: (SecretsModel.Row) -> Void = { _ in }
    var remove: (SecretsModel.Row) -> Void = { _ in }
    var restart: () -> Void = {}
    var showProfile: () -> Void = {}
    /// Nil once the terminal is connected.
    var connect: (() -> Void)?
    /// The two ways on from `model.change`.
    var putBack: () -> Void = {}
    var useChanged: () -> Void = {}
    /// A request of this screen is out.
    var isBusy = false

    @Environment(\.colorScheme) private var scheme
    @Environment(\.colorSchemeContrast) private var contrast

    /// The name column is as wide as its longest name, within these and where the
    /// others keep their least widths.
    private static let nameWidths: ClosedRange<CGFloat> = 172...300
    /// The vault column is as wide as its longest name, within these.
    private static let vaultWidths: ClosedRange<CGFloat> = 56...100
    private static let readsWidth: CGFloat = 80
    private static let spacing: CGFloat = 8
    /// The title has at least this, the state no more: its words are short.
    private static let textWidth: CGFloat = 106
    private static let rowPadding: CGFloat = 12
    /// The `…` button, at the end of each row.
    private static let actionsWidth: CGFloat = 28

    private var theme: Theme { Theme(scheme, contrast) }

    private var nameWidth: CGFloat {
        Self.width(model.rows.map(\.name), .monospacedSystemFont(ofSize: 13, weight: .medium), within: Self.nameWidths)
    }

    private var vaultWidth: CGFloat {
        Self.width(model.rows.map(\.vault), .systemFont(ofSize: 13), within: Self.vaultWidths)
    }

    private static func width(_ texts: [String], _ font: NSFont, within widths: ClosedRange<CGFloat>) -> CGFloat {
        let widest = texts.map { ($0 as NSString).size(withAttributes: [.font: font]).width }.max() ?? 0
        return min(max(widest.rounded(.up) + 1, widths.lowerBound), widths.upperBound)
    }

    /// Narrower than this each row takes two lines instead of the columns: 592
    /// to 636 pt, with the vault column.
    private var tableWidth: CGFloat {
        Self.rowPadding + Self.actionsWidth + Self.nameWidths.lowerBound + vaultWidth + Self.readsWidth + 4 * Self.spacing
            + 2 * Self.textWidth
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 24) {
            header
            if let notice {
                noticeLine(notice)
            }
            if let change = model.change {
                changeCard(change)
            }
            if let empty = model.empty {
                VStack(spacing: 8) {
                    Text(verbatim: empty.title)
                        .font(.system(size: 15, weight: .semibold))
                        .accessibilityAddTraits(.isHeader)
                    if let detail = empty.detail {
                        Text(verbatim: detail)
                            .foregroundStyle(theme.secondary)
                    }
                    if empty.offersShowProfile {
                        Button("Show profile in Finder", action: showProfile)
                            .controlSize(.large)
                            .help("Select your profile file in Finder")
                    } else if empty.offersLoad {
                        loadButton
                        secondAddButton
                    } else {
                        addButton
                    }
                }
                .multilineTextAlignment(.center)
                .fixedSize(horizontal: false, vertical: true)
                .frame(maxWidth: .infinity)
                .padding(20)
                .card()
            } else {
                if let connect {
                    connectLine(connect)
                }
                ViewThatFits(in: .horizontal) {
                    table(wide: true)
                        .frame(minWidth: tableWidth, idealWidth: tableWidth, maxWidth: .infinity)
                    table(wide: false)
                }
                .card()
            }
        }
        .font(.system(size: 14))
        .padding(.horizontal, 32)
        .padding(.vertical, 26)
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    private var header: some View {
        ViewThatFits(in: .horizontal) {
            HStack(spacing: 14) {
                titles
                Spacer(minLength: 0)
                headerButton
            }
            VStack(alignment: .leading, spacing: 12) {
                titles.fixedSize(horizontal: false, vertical: true)
                headerButton
            }
        }
    }

    /// An empty screen has the button in its middle.
    @ViewBuilder
    private var headerButton: some View {
        if model.empty == nil {
            addButton
        }
    }

    private var titles: some View {
        VStack(alignment: .leading, spacing: 2) {
            ScreenTitle("Secrets")
            Text("What Opload loads, and the name each one gets in your shell. Values are never shown.")
                .foregroundStyle(theme.secondary)
        }
    }

    private static let addHelp = "Pick a secret in 1Password and add it to Opload"

    private var loadButton: some View {
        Button(action: load) {
            Label("Load secrets", systemImage: "touchid")
        }
        .buttonStyle(.borderedProminent)
        .controlSize(.large)
        .tint(theme.accent)
        .onAccent()
        .help("Load the secrets of your profile")
        .accessibilityLabel("Load secrets")
    }

    private var secondAddButton: some View {
        Button(action: add) {
            Label("Add from 1Password", systemImage: "plus")
        }
        .controlSize(.large)
        .help(Self.addHelp)
        .accessibilityLabel("Add from 1Password")
    }

    private var addButton: some View {
        Button(action: add) {
            Label("Add from 1Password", systemImage: "plus")
        }
        .buttonStyle(.borderedProminent)
        .controlSize(.large)
        .tint(theme.accent)
        .onAccent()
        .help(Self.addHelp)
        .accessibilityLabel("Add from 1Password")
    }

    private func connectLine(_ connect: @escaping () -> Void) -> some View {
        let text = Text("To use these in a terminal or a coding agent, connect your shell once.")
            .foregroundStyle(theme.secondary)
            .fixedSize(horizontal: false, vertical: true)
        let button = Button("\(ConnectModel.title)…", action: connect)
            .help("Create the link, copy the line for your shell and check the connection")
        return ViewThatFits(in: .horizontal) {
            HStack(spacing: 14) {
                text.frame(minWidth: 260, idealWidth: 260, maxWidth: .infinity, alignment: .leading)
                button
            }
            VStack(alignment: .leading, spacing: 8) {
                text
                button
            }
            .frame(maxWidth: .infinity, alignment: .leading)
        }
        .font(.system(size: 13))
        .card(padding: 14)
    }

    private func changeCard(_ change: SecretsModel.Change) -> some View {
        VStack(alignment: .leading, spacing: 10) {
            Label(SecretsModel.Change.title, systemImage: "exclamationmark.triangle")
                .foregroundStyle(theme.waiting)
                .accessibilityAddTraits(.isHeader)
            VStack(alignment: .leading, spacing: 4) {
                ForEach(change.lines, id: \.self) { Text(verbatim: $0) }
                Text(SecretsModel.Change.note)
                    .foregroundStyle(theme.secondary)
            }
            .font(.system(size: 13))
            HStack(spacing: 10) {
                Button(SecretsModel.Change.putBack, action: putBack)
                    .help(SecretsModel.Change.putBackHelp)
                if change.canUse {
                    Button(SecretsModel.Change.use, action: useChanged)
                        .help(SecretsModel.Change.useHelp)
                }
            }
            .disabled(isBusy)
        }
        .fixedSize(horizontal: false, vertical: true)
        .frame(maxWidth: .infinity, alignment: .leading)
        .card(padding: 14)
    }

    private func noticeLine(_ notice: EntryEdit.Notice) -> some View {
        VStack(alignment: .leading, spacing: 8) {
            Label {
                Text(verbatim: notice.text)
            } icon: {
                Image(systemName: "exclamationmark.circle")
            }
            .foregroundStyle(theme.failure)
            .fixedSize(horizontal: false, vertical: true)
            .help(notice.detail ?? notice.text)
            if notice.offersRestart {
                Button("Restart agent", action: restart)
                    .help("Stop the agent and start the one of this app")
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .card(padding: 14)
    }

    /// Wide: columns under their heads. Narrow: two lines a row, no heads.
    private func table(wide: Bool) -> some View {
        VStack(spacing: 0) {
            if wide {
                columns(
                    Text("Name in your shell"), Text("1Password item"), Text("Vault"), Text("State"),
                    Text("Reads today")
                )
                .padding(.trailing, Self.actionsWidth)
                .font(.system(size: 11, weight: .medium))
                .textCase(.uppercase)
                .foregroundStyle(theme.secondary)
                .accessibilityHidden(true)
            }
            ForEach(model.rows) { row in
                if wide || row.id != model.rows.first?.id {
                    Divider()
                }
                self.row(row, wide: wide)
            }
        }
    }

    /// The click area and the `…` button side by side, so that the keyboard
    /// reaches both.
    private func row(_ row: SecretsModel.Row, wide: Bool) -> some View {
        HStack(spacing: 0) {
            clickArea(row, wide: wide)
            actions(row)
        }
        .contextMenu { menu(row) }
    }

    private func actions(_ row: SecretsModel.Row) -> some View {
        Menu {
            menu(row)
        } label: {
            Image(systemName: "ellipsis")
        }
        .menuStyle(.borderlessButton)
        .menuIndicator(.hidden)
        .frame(width: Self.actionsWidth)
        .help("Rename, show in the audit log, or remove \(row.name)")
        .accessibilityLabel("Actions for \(row.name)")
    }

    @ViewBuilder
    private func menu(_ row: SecretsModel.Row) -> some View {
        Button("Rename…") { open(row) }
        Button("Show in audit log") { showAudit(row) }
        Divider()
        // No trash symbol: here it means "forget from memory".
        Button("Remove…", role: .destructive) { remove(row) }
    }

    private func clickArea(_ row: SecretsModel.Row, wide: Bool) -> some View {
        Button {
            open(row)
        } label: {
            Group {
                if wide {
                    VStack(alignment: .leading, spacing: 0) {
                        columns(
                            name(row), Text(verbatim: row.title).lineLimit(2), vault(row),
                            state(row), Text(verbatim: "\(row.reads)").monospacedDigit())
                        if row.state == .failed && !row.repeatsReason {
                            failure(row)
                                .padding(.leading, Self.rowPadding)
                                .padding(.bottom, 9)
                        }
                    }
                } else {
                    VStack(alignment: .leading, spacing: 3) {
                        HStack(alignment: .firstTextBaseline, spacing: Self.spacing) {
                            name(row)
                            Spacer(minLength: 0)
                            state(row)
                        }
                        if row.state == .failed && !row.repeatsReason {
                            failure(row)
                        }
                        Text(verbatim: "\(row.title) · \(row.vault) · \(row.readsText)")
                            .foregroundStyle(theme.secondary)
                            .lineLimit(2)
                    }
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .padding(.leading, Self.rowPadding)
                    .padding(.vertical, 9)
                }
            }
            .font(.system(size: 13))
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .help(row.help)
        .accessibilityLabel(row.spoken)
        .accessibilityHint("Opens this secret, where it can be renamed")
    }

    private func vault(_ row: SecretsModel.Row) -> some View {
        Text(verbatim: row.vault)
            .lineLimit(1)
            .truncationMode(.tail)
            .help(row.vault)
    }

    /// Never cut: it wraps, after an underscore where it can.
    private func name(_ row: SecretsModel.Row) -> some View {
        Text(verbatim: row.name.breakable)
            .font(.system(size: 13, weight: .medium, design: .monospaced))
            .foregroundStyle(row.state == .failed ? theme.failure : .primary)
            .fixedSize(horizontal: false, vertical: true)
    }

    /// A word or a sign says the state, not the colour alone.
    @ViewBuilder
    private func state(_ row: SecretsModel.Row) -> some View {
        switch row.state {
        case .failed:
            // Why is on a line of its own, `failure`.
            Text("Failed").foregroundStyle(theme.failure)
        case .expired:
            Label(row.stateText, systemImage: "clock")
                .foregroundStyle(theme.waiting)
        case .notLoaded:
            Text(verbatim: row.stateText).foregroundStyle(theme.secondary)
        case .inMemory:
            Text(verbatim: row.stateText)
        }
    }

    /// Why a failed row failed, across the table.
    private func failure(_ row: SecretsModel.Row) -> some View {
        Label(row.stateText, systemImage: "exclamationmark.circle")
            .foregroundStyle(theme.failure)
            // A sentence is whole; a message of any length is cut.
            .lineLimit(row.stateDetail == nil ? 2 : nil)
            .fixedSize(horizontal: false, vertical: true)
            .frame(maxWidth: .infinity, alignment: .leading)
    }

    private func columns(
        _ name: some View, _ title: some View, _ vault: some View, _ state: some View, _ reads: some View
    ) -> some View {
        HStack(spacing: Self.spacing) {
            // Takes what the others leave above their least widths.
            name.frame(minWidth: Self.nameWidths.lowerBound, maxWidth: nameWidth, alignment: .leading)
                .layoutPriority(1)
            title.frame(minWidth: Self.textWidth, maxWidth: .infinity, alignment: .leading)
            vault.frame(width: vaultWidth, alignment: .leading)
            state.frame(width: Self.textWidth, alignment: .leading)
            reads.frame(width: Self.readsWidth, alignment: .trailing)
        }
        .multilineTextAlignment(.leading)
        .padding(.leading, Self.rowPadding)
        .padding(.vertical, 9)
    }
}
