// The settings: how long and until what the agent keeps secrets, start at login,
// and where the files are. The window follows the system's appearance, so there
// is no theme to choose.
import AppKit
import OploadKit
import SwiftUI

struct SettingsView: View {
    @Environment(AgentMonitor.self) private var monitor
    @Environment(\.embeddedCLI) private var cli
    @Environment(LoadedPaths.self) private var paths
    /// Absent where only the console is built, as in the layout tests.
    @Environment(ReadNotifications.self) private var notifications: ReadNotifications?

    @State private var model: SettingsModel?
    /// Each sheet has a new model: it looks again at what is there.
    @State private var connect: ConnectModel?

    var body: some View {
        ScrollView {
            SettingsContent(
                screen: model?.screen(paths: paths.info) ?? SettingsModel.Screen(), paths: paths.info,
                actions: actions)
        }
        .task {
            let model =
                model
                ?? SettingsModel(monitor: monitor, cli: cli, loginItem: AppLoginItem(), notifications: notifications)
            self.model = model
            await model.appear()
        }
        .sheet(item: $connect) { ConnectSheet(model: $0) }
        // Such as after a visit to System Settings.
        .onReceive(NotificationCenter.default.publisher(for: NSApplication.didBecomeActiveNotification)) { _ in
            model?.refreshLogin()
        }
    }

    private var actions: SettingsActions {
        guard let model else { return SettingsActions() }
        return SettingsActions(
            saveAccount: { value in Task { await model.saveAccount(value) } },
            setDuration: { value in Task { await model.setDuration(value) } },
            setLock: { value in Task { await model.setLock(value) } },
            setSleep: { value in Task { await model.setSleep(value) } },
            retry: { Task { await model.read() } },
            restart: { Task { await model.restart() } },
            setStartAtLogin: model.setStartAtLogin,
            openLoginSettings: model.openLoginSettings,
            connect: { connect = cli.map { ConnectModel(cli: $0) } },
            setNotifications: { value in Task { await model.setNotifications(value) } },
            openNotificationSettings: model.openNotificationSettings,
            stopAgent: { Task { await model.stopAgent() } },
            showInFinder: { path in
                NSWorkspace.shared.activateFileViewerSelecting([URL(filePath: path, directoryHint: .isDirectory)])
            })
    }
}

/// What the controls of the screen ask for.
struct SettingsActions {
    var saveAccount: @MainActor (String) -> Void = { _ in }
    var setDuration: @MainActor (String) -> Void = { _ in }
    var setLock: @MainActor (Bool) -> Void = { _ in }
    var setSleep: @MainActor (Bool) -> Void = { _ in }
    var retry: @MainActor () -> Void = {}
    var restart: @MainActor () -> Void = {}
    var setStartAtLogin: @MainActor (Bool) -> Void = { _ in }
    var openLoginSettings: @MainActor () -> Void = {}
    var connect: @MainActor () -> Void = {}
    var setNotifications: @MainActor (Bool) -> Void = { _ in }
    var openNotificationSettings: @MainActor () -> Void = {}
    var stopAgent: @MainActor () -> Void = {}
    var showInFinder: @MainActor (String) -> Void = { _ in }
}

/// What a `SettingsModel.Screen` looks like.
struct SettingsContent: View {
    let screen: SettingsModel.Screen
    var paths: PathsInfo?
    var actions = SettingsActions()

    @Environment(\.colorScheme) private var scheme
    @Environment(\.colorSchemeContrast) private var contrast

    /// Narrower than this beside its control, a row's text goes above it.
    private static let textWidth: CGFloat = 230

    private var theme: Theme { Theme(scheme, contrast) }

    var body: some View {
        VStack(alignment: .leading, spacing: 18) {
            VStack(alignment: .leading, spacing: 2) {
                ScreenTitle("Settings")
                note("The agent reads these when it starts.")
            }
            if let error = screen.readError {
                VStack(alignment: .leading, spacing: 8) {
                    failure(error)
                    Button("Try again", action: actions.retry)
                        .help("Read the settings file again")
                }
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(14)
                .card()
            }
            memory
            app
            files
        }
        .font(.system(size: 14))
        .frame(maxWidth: 720, alignment: .leading)
        .padding(.horizontal, 32)
        .padding(.vertical, 26)
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    // MARK: - The agent's settings

    private var memory: some View {
        section {
            row(
                SettingsModel.accountTitle,
                SettingsModel.accountHelp
            ) {
                AccountField(
                    saved: screen.account, enabled: screen.settingsEnabled, restarts: screen.restartsOnSave,
                    save: actions.saveAccount)
            }
            Divider()
            row("Keep secrets in memory for", screen.expiryNote, waits: screen.waiting.contains(.duration)) {
                Picker(
                    "Keep secrets in memory for",
                    selection: Binding(get: { screen.duration ?? "" }, set: { actions.setDuration($0) })
                ) {
                    ForEach(screen.durations, id: \.self) { Text(verbatim: $0).tag($0) }
                }
                .pickerStyle(.segmented)
                .tint(theme.accent)
                .labelsHidden()
                .fixedSize()
                .disabled(!screen.settingsEnabled)
                .help("How long the agent keeps a secret")
            }
            Divider()
            toggle(
                "Forget secrets when the screen locks", "Until you unlock, requests are refused.",
                waits: screen.waiting.contains(.lock), isOn: screen.lock, enabled: screen.settingsEnabled, set: actions.setLock)
            Divider()
            toggle(
                "Forget secrets when the Mac sleeps",
                "The app forgets them before sleep; without the app, the agent does right after waking.",
                waits: screen.waiting.contains(.sleep), isOn: screen.sleep, enabled: screen.settingsEnabled, set: actions.setSleep)
            Divider()
            VStack(alignment: .leading, spacing: 8) {
                note("Shells keep the values they already exported.")
                if let value = screen.unknownClearOn {
                    note("The file says OPLOAD_CLEAR_ON=\(value). A switch replaces it.")
                }
                if let error = screen.writeError {
                    failure(error)
                }
                if let hint = screen.restartHint {
                    VStack(alignment: .leading, spacing: 8) {
                        Label(hint, systemImage: "arrow.clockwise")
                            .foregroundStyle(theme.waiting)
                            .fixedSize(horizontal: false, vertical: true)
                        Button("Restart agent", action: actions.restart)
                            .help("Stop the agent and start one that reads the file; loaded secrets are forgotten")
                    }
                }
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .padding(.vertical, 12)
        }
    }

    // MARK: - The app and the running agent

    private var app: some View {
        section {
            row(ConnectModel.title, "Gives your shells and coding agents the opload command.") {
                Button("Connect…", action: actions.connect)
                    .help("Create the link, copy the line for your shell and check the connection")
            }
            Divider()
            toggle(
                "Start at login", "Shows the menu bar icon. Secrets still load on first use.",
                isOn: screen.login.isOn, enabled: screen.login.enabled, set: actions.setStartAtLogin)
            if screen.login.note != nil || screen.login.error != nil {
                VStack(alignment: .leading, spacing: 8) {
                    if let text = screen.login.note {
                        note(text)
                    }
                    if screen.login.needsApproval {
                        Button("Open System Settings", action: actions.openLoginSettings)
                            .help("Open the Login Items in System Settings")
                    }
                    if let error = screen.login.error {
                        failure(error)
                    }
                }
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(.bottom, 12)
            }
            Divider()
            toggle(
                ReadNotifications.title, ReadNotifications.help, isOn: screen.notifications.isOn,
                enabled: screen.notifications.enabled, set: actions.setNotifications)
            if screen.notifications.refused {
                VStack(alignment: .leading, spacing: 8) {
                    failure(ReadNotifications.refusedText)
                    Button("Open System Settings", action: actions.openNotificationSettings)
                        .help("Open the notification settings of Opload")
                }
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(.bottom, 12)
            }
            if screen.notifications.failed {
                failure(ReadNotifications.failedText)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .padding(.bottom, 12)
            }
            Divider()
            row(
                "Stop the agent",
                "Loaded secrets are forgotten. The next request starts the agent again."
            ) {
                Button("Stop agent", action: actions.stopAgent)
                    .foregroundStyle(screen.canStop ? theme.failure : theme.secondary)
                    .disabled(!screen.canStop)
                    .help(screen.canStop ? "Stop the agent now" : "No agent is running")
            }
            if let error = screen.stopError {
                failure(error, help: screen.stopErrorDetail)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .padding(.bottom, 12)
            }
        }
    }

    // MARK: - Files

    private var files: some View {
        section {
            VStack(alignment: .leading, spacing: 8) {
                path("Audit log folder", screen.auditFolder)
                if let folder = screen.auditFolder {
                    Button("Show in Finder") { actions.showInFinder(folder) }
                        .help("Show the audit log folder in Finder")
                }
            }
            .frame(maxWidth: .infinity, alignment: .leading)
            .padding(.vertical, 12)
            Divider()
            path("Profile file", paths?.profile).padding(.vertical, 12)
            Divider()
            path("Settings file", paths?.settings).padding(.vertical, 12)
        }
    }

    private func path(_ title: String, _ value: String?) -> some View {
        let shown = value.map(CallerLabel.neutralize) ?? "–"
        return VStack(alignment: .leading, spacing: 2) {
            Text(verbatim: title).fontWeight(.medium)
            Text(verbatim: shown)
                .font(.system(size: 13, design: .monospaced))
                .foregroundStyle(theme.secondary)
                .textSelection(.enabled)
                .fixedSize(horizontal: false, vertical: true)
                .help(shown)
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .accessibilityElement(children: .combine)
    }

    // MARK: - Pieces

    private func section(@ViewBuilder content: () -> some View) -> some View {
        VStack(spacing: 0, content: content)
            .padding(.horizontal, 18)
            .card()
    }

    /// The control beside the texts, or under them where the pane is narrow.
    private func row(
        _ title: String, _ detail: String, waits: Bool = false, @ViewBuilder control: () -> some View
    ) -> some View {
        let texts = VStack(alignment: .leading, spacing: 2) {
            Text(verbatim: title).fontWeight(.medium)
            note(waits ? SettingsModel.waitingNote : detail, waits: waits)
        }
        .fixedSize(horizontal: false, vertical: true)
        let control = control()
        return ViewThatFits(in: .horizontal) {
            HStack(spacing: 16) {
                texts.frame(
                    minWidth: Self.textWidth, idealWidth: Self.textWidth, maxWidth: .infinity, alignment: .leading)
                control
            }
            VStack(alignment: .leading, spacing: 10) {
                texts.frame(maxWidth: .infinity, alignment: .leading)
                control
            }
        }
        .padding(.vertical, 14)
    }

    private func toggle(
        _ title: String, _ detail: String, waits: Bool = false, isOn: Bool, enabled: Bool,
        set: @escaping @MainActor (Bool) -> Void
    ) -> some View {
        HStack(spacing: 16) {
            VStack(alignment: .leading, spacing: 2) {
                Text(verbatim: title).fontWeight(.medium)
                note(waits ? SettingsModel.waitingNote : detail, waits: waits)
            }
            .fixedSize(horizontal: false, vertical: true)
            .frame(maxWidth: .infinity, alignment: .leading)
            .accessibilityHidden(true)
            // Not `set: set`: the compiler of Xcode 26.6 crashes on it.
            Toggle(title, isOn: Binding(get: { isOn }, set: { set($0) }))
                .toggleStyle(.switch)
                .labelsHidden()
                .tint(theme.accent)
                .disabled(!enabled)
                .help("\(title). \(detail)")
                .accessibilityLabel(title)
                .accessibilityHint(waits ? "\(detail) \(SettingsModel.waitingNote)" : detail)
        }
        .padding(.vertical, 14)
    }

    private func note(_ text: String, waits: Bool = false) -> some View {
        Text(verbatim: text)
            .font(.system(size: 13))
            .foregroundStyle(waits ? theme.waiting : theme.secondary)
            .fixedSize(horizontal: false, vertical: true)
    }

    private func failure(_ text: String, help: String? = nil) -> some View {
        Label {
            Text(verbatim: text).lineLimit(8).textSelection(.enabled).help(help ?? text)
        } icon: {
            Image(systemName: "exclamationmark.circle")
        }
        .font(.system(size: 13))
        .foregroundStyle(theme.failure)
        .fixedSize(horizontal: false, vertical: true)
    }
}

/// The account's text field: what is typed is saved on Return or `Save`.
private struct AccountField: View {
    let saved: String?
    let enabled: Bool
    /// Saving also restarts the agent.
    let restarts: Bool
    let save: @MainActor (String) -> Void

    /// Nil until the user types.
    @State private var typed: String?

    var body: some View {
        HStack(spacing: 8) {
            TextField(SettingsModel.accountTitle, text: Binding(get: { typed ?? saved ?? "" }, set: { typed = $0 }))
                .textFieldStyle(.roundedBorder)
                .labelsHidden()
                .frame(width: 200)
                .onSubmit(submit)
                .help(SettingsModel.accountHelp)
                .accessibilityLabel(SettingsModel.accountTitle)
            Button(restarts ? "Save and restart agent" : "Save", action: submit)
                .help(restarts ? "Save the account and restart the agent, which reads it" : "Save the account")
        }
        .disabled(!enabled)
        // What was written shows as written.
        .onChange(of: saved) { typed = nil }
    }

    private func submit() {
        save(typed ?? saved ?? "")
    }
}
