// The menu bar popover: load, and clear when loaded. The system draws the panel;
// this is its content. Only the two round buttons are glass.
import AppKit
import OploadKit
import SwiftUI

/// Selects the file in Finder; it is never opened.
@MainActor
func revealInFinder(_ path: String) {
    NSWorkspace.shared.activateFileViewerSelecting([URL(filePath: path, directoryHint: .notDirectory)])
}

extension AgentMonitor {
    /// What a button of the popover or of the console's banner asks for.
    func perform(_ action: PopoverModel.Action, reveal: @MainActor (String) -> Void = revealInFinder) async {
        switch action {
        case .load: await load()
        case .clear: await clear()
        case .cancel: await cancel()
        case .restartAgent: await restartAgent()
        case .tryAgain: await tryAgain()
        case .showProfile: await showProfile(reveal: reveal)
        // Matters of the console, not of the monitor.
        case .addFromOnePassword, .openSettings, .openSecrets: break
        }
    }
}

/// Every way to quit: AppKit refuses one while a sheet is up, such as the
/// console's add sheet, unless the sheet's window says otherwise. The sheets
/// stay as they are, so no view's state is changed behind its back.
@MainActor
enum Quit {
    /// Allows a quit whenever a window takes a sheet, whoever puts it up: for
    /// Cmd-Q and a logout, which do not pass through `now`. The sheet's window
    /// is one of the app's windows by then.
    static func allowWhileSheetsAreUp() -> any NSObjectProtocol {
        NotificationCenter.default.addObserver(
            forName: NSWindow.willBeginSheetNotification, object: nil, queue: nil
        ) { _ in
            MainActor.assumeIsolated { allow(NSApplication.shared.windows) }
        }
    }

    static func now() {
        allow(NSApp.windows)
        NSApp.terminate(nil)
    }

    /// The sheets are windows of the app too.
    static func allow(_ windows: [NSWindow]) {
        for window in windows {
            window.preventsApplicationTerminationWhenModal = false
        }
    }
}

/// The popover of the running app.
struct PopoverView: View {
    let monitor: AgentMonitor
    let router: ConsoleRouter
    let updates: Updates

    @Environment(\.openWindow) private var openWindow

    var body: some View {
        // The times move on while nothing else changes.
        TimelineView(.periodic(from: .now, by: 10)) { timeline in
            PopoverContent(
                model: PopoverModel(monitor: monitor, now: timeline.date), update: updates.found, showUpdate: updates.check,
                perform: perform,
                openConsole: openConsole, openLastRead: openLastRead, openSettings: { open(.settings) }, openAbout: openAbout,
                showSecrets: { open(.secrets) }, quit: Quit.now, forgetAndQuit: forgetAndQuit)
        }
        .onAppear { monitor.setVisible(.popover, true) }
        .onDisappear { monitor.setVisible(.popover, false) }
    }

    func openConsole() {
        openWindow(id: "console")
        NSApp.activate()
    }

    func openAbout() {
        openWindow(id: "about")
        NSApp.activate()
    }

    func open(_ screen: ConsoleScreen) {
        router.choose(screen)
        openConsole()
    }

    func forgetAndQuit() {
        Task { await monitor.quitAndForget(quit: Quit.now, tryAgain: Self.askToTryAgain) }
    }

    /// An alert: the popover closed with its menu.
    private static func askToTryAgain(_ reason: String) -> Bool {
        NSApp.activate()
        let alert = NSAlert()
        alert.messageText = "The secrets could not be forgotten. The agent is still running."
        alert.informativeText = reason
        alert.addButton(withTitle: "Try again")
        alert.addButton(withTitle: "Cancel")
        return alert.runModal() == .alertFirstButtonReturn
    }

    func openLastRead() {
        router.showLastRead(in: monitor.snapshot, status: monitor.status)
        openConsole()
    }

    func perform(_ action: PopoverModel.Action) {
        // The Secrets screen shows the add sheet, on `wantsAddSheet`.
        if action == .addFromOnePassword {
            router.addFromOnePassword()
            openConsole()
            return
        }
        if action == .openSettings {
            open(.settings)
            return
        }
        if action == .openSecrets {
            open(.secrets)
            return
        }
        Task { await monitor.perform(action) }
    }
}

/// What a `PopoverModel` looks like. It knows no monitor and no clock.
struct PopoverContent: View {
    let model: PopoverModel
    /// The version of an update that was found.
    var update: String?
    var showUpdate: () -> Void = {}
    var perform: (PopoverModel.Action) -> Void = { _ in }
    var openConsole: () -> Void = {}
    var openLastRead: () -> Void = {}
    var openSettings: () -> Void = {}
    var openAbout: () -> Void = {}
    var showSecrets: () -> Void = {}
    var quit: () -> Void = {}
    var forgetAndQuit: () -> Void = {}

    @Environment(\.colorScheme) private var scheme
    @Environment(\.colorSchemeContrast) private var contrast

    private var theme: Theme { Theme(scheme, contrast) }

    var body: some View {
        VStack(alignment: .leading, spacing: 16) {
            header
            HStack(spacing: 16) {
                heading
                Spacer(minLength: 0)
                ForEach(Array(model.controls.enumerated()), id: \.offset) { _, control in
                    round(control)
                }
            }
            if let line = model.blockedLine {
                Text(verbatim: line)
                    .font(.system(size: 13))
                    .foregroundStyle(theme.waiting)
                    .fixedSize(horizontal: false, vertical: true)
            }
            if let missing = model.missing {
                notLoaded(missing)
            }
            if let button = model.button {
                textButton(button)
            }
            if let strip = model.strip {
                StripView(strip: strip)
            }
            if let footer = model.footer {
                if case .lastRead = footer {
                    Button(action: openLastRead) { line(footer).contentShape(Rectangle()) }
                        .buttonStyle(.plain)
                        .help("Show in audit log")
                        .accessibilityHint("Shows the reads of this secret in the audit log")
                } else {
                    line(footer)
                }
            }
            if let warning = model.warning {
                HStack(alignment: .firstTextBaseline) {
                    Label(warning, systemImage: "exclamationmark.triangle")
                        .foregroundStyle(theme.waiting)
                        .fixedSize(horizontal: false, vertical: true)
                    Spacer()
                    if let button = model.warningButton {
                        Button(button.label) { perform(button.action) }
                            .help(button.help ?? button.label)
                    }
                }
                .font(.system(size: 13))
            }
            if let line = model.errorLine {
                Label(line, systemImage: "exclamationmark.circle")
                    .font(.system(size: 13))
                    .foregroundStyle(theme.failure)
                    .fixedSize(horizontal: false, vertical: true)
                    .help(model.errorDetail ?? line)
            }
            if let hint = model.errorHint {
                Text(verbatim: hint)
                    .font(.system(size: 13))
                    .foregroundStyle(theme.popoverSecondary)
                    .fixedSize(horizontal: false, vertical: true)
            }
            if let button = model.errorButton {
                textButton(button)
            }
            if let update {
                HStack(alignment: .firstTextBaseline) {
                    Text(verbatim: "Opload \(update) is available.")
                    Spacer()
                    Button("Show", action: showUpdate)
                        .help("See what is new and install it")
                }
                .font(.system(size: 13))
            }
        }
        .padding(18)
        .frame(width: 340, alignment: .leading)
    }

    private var header: some View {
        HStack(alignment: .firstTextBaseline, spacing: 10) {
            Text("Opload")
                .font(.system(size: 15, weight: .semibold, design: .monospaced))
                .accessibilityAddTraits(.isHeader)
            Spacer()
            Group {
                if model.showsCancel {
                    Button("Cancel") { perform(.cancel) }
                        .help("Stop loading the secrets")
                        .accessibilityLabel("Cancel loading the secrets")
                } else {
                    Button("Open console", action: openConsole)
                        .help("Secrets, audit log, doctor and settings")
                        .accessibilityLabel("Open console")
                }
                Menu {
                    Button(PopoverModel.QuitMenu.settingsTitle, action: openSettings)
                    Button(PopoverModel.QuitMenu.aboutTitle, action: openAbout)
                    Divider()
                    quitItem
                    if model.menu.offersForget {
                        // Two texts make a title and a second line.
                        Button(action: forgetAndQuit) {
                            Text(PopoverModel.QuitMenu.forgetTitle)
                            Text(PopoverModel.QuitMenu.forgetNote)
                        }
                        .help(PopoverModel.QuitMenu.forgetHelp)
                    }
                } label: {
                    Image(systemName: "ellipsis.circle")
                }
                .menuStyle(.button)
                .menuIndicator(.hidden)
                .fixedSize()
                .help("More")
                .accessibilityLabel("More")
            }
            .buttonStyle(.plain)
            .font(.system(size: 13))
            .foregroundStyle(theme.popoverSecondary)
        }
    }

    @ViewBuilder
    private var quitItem: some View {
        let item = Button(action: quit) {
            Text(PopoverModel.QuitMenu.quitTitle)
            if let note = model.menu.quitNote {
                Text(note)
            }
        }
        if let help = model.menu.quitHelp {
            item.help(help)
        } else {
            item
        }
    }

    private func textButton(_ button: PopoverModel.TextButton) -> some View {
        Button(button.label) { perform(button.action) }
            .help(button.help ?? button.label)
    }

    private func notLoaded(_ missing: PopoverModel.Missing) -> some View {
        HStack(alignment: .firstTextBaseline) {
            Text(verbatim: missing.text)
                .foregroundStyle(missing.tone == .waiting ? theme.waiting : .primary)
                .fixedSize(horizontal: false, vertical: true)
            Spacer()
            if missing.offersLoad {
                Button("Load") { perform(.load) }
                    .disabled(!missing.canLoad)
                    .help("Load the secrets that are not in memory")
            }
            if missing.showsShow {
                Button("Show", action: showSecrets)
                    .help("Show the error on the Secrets screen")
            }
        }
        .font(.system(size: 13))
    }

    private var heading: some View {
        VStack(alignment: .leading, spacing: 2) {
            Text(model.title)
                .font(.system(size: 22, weight: .semibold))
                .foregroundStyle(titleColor)
                .accessibilityAddTraits(.isHeader)
            if let subtitle = model.subtitle {
                Text(subtitle)
                    .font(.system(size: 13))
                    .foregroundStyle(theme.popoverSecondary)
                    .help(model.subtitleDetail ?? subtitle)
            }
        }
        .fixedSize(horizontal: false, vertical: true)
    }

    private var titleColor: Color {
        switch model.titleTone {
        case .plain: .primary
        case .accent: theme.accent
        case .waiting: theme.waiting
        case .failure: theme.failure
        }
    }

    @ViewBuilder
    private func round(_ control: PopoverModel.Control) -> some View {
        switch control {
        case .load(let enabled):
            Button {
                perform(.load)
            } label: {
                symbol("touchid", size: 28).onAccent(enabled: enabled)
            }
            .buttonStyle(.glassProminent)
            .buttonBorderShape(.circle)
            .tint(theme.accent)
            .disabled(!enabled)
            .help("Load secrets")
            .accessibilityLabel("Load secrets")
        case .waiting:
            // A sign, not a button: the prompt is 1Password's.
            Image(systemName: "touchid")
                .font(.system(size: 28))
                .foregroundStyle(theme.waiting)
                .frame(width: 56, height: 56)
                .overlay(Circle().strokeBorder(theme.waiting, lineWidth: 2))
                .help(model.waitingHelp ?? "")
                .accessibilityLabel(model.waitingHelp ?? "")
        case .clear:
            Button {
                perform(.clear)
            } label: {
                symbol("trash", size: 20)
            }
            .buttonStyle(.glass)
            .buttonBorderShape(.circle)
            .help("Forget secrets")
            .accessibilityLabel("Forget secrets")
        }
    }

    /// Sized so that the round button around it is 56 pt.
    private func symbol(_ name: String, size: CGFloat) -> some View {
        Image(systemName: name)
            .font(.system(size: size))
            .frame(width: 48, height: 48)
    }

    private func line(_ footer: PopoverModel.Footer) -> some View {
        footerText(footer)
            .font(.system(size: 13))
            .foregroundStyle(theme.popoverSecondary)
            .fixedSize(horizontal: false, vertical: true)
    }

    private func footerText(_ footer: PopoverModel.Footer) -> Text {
        switch footer {
        case .note(let text):
            return Text(verbatim: text)
        case .asked(let caller):
            return Text("\(strong(caller)) asked for a secret")
        case .lastRead(let caller, let name, let ago, let traced):
            // Amber is not the only sign of a caller that was not fully traced.
            let who =
                traced.mark.map {
                    Text("\(strong(caller, theme.waiting)) \($0)").foregroundStyle(theme.waiting)
                } ?? strong(caller)
            let secret = Text(verbatim: name).font(.system(size: 13, design: .monospaced)).foregroundStyle(Color.primary)
            return Text("Last: \(who) read \(secret), \(ago)")
        }
    }

    private func strong(_ text: String, _ color: Color = .primary) -> Text {
        Text(verbatim: text).fontWeight(.semibold).foregroundStyle(color)
    }
}
