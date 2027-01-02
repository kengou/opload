// The console window: the side menu, the banner and the selected screen. The
// system draws the sidebar, the toolbar and the title bar.
import OploadKit
import SwiftUI

/// Editing notices and a running Doctor check survive switching screens and
/// closing the window. Their owner is the same app instance as the monitor.
@MainActor
struct ConsoleModels {
    let edit: EntryEdit
    let doctor: DoctorModel

    init(monitor: AgentMonitor, router: ConsoleRouter) {
        edit = EntryEdit(monitor: monitor)
        doctor = DoctorModel(monitor: monitor, router: router)
    }
}

struct ConsoleView: View {
    let models: ConsoleModels
    @Environment(AgentMonitor.self) private var monitor
    @Environment(ConsoleRouter.self) private var router
    @Environment(\.colorScheme) private var scheme
    @Environment(\.colorSchemeContrast) private var contrast

    var body: some View {
        NavigationSplitView {
            sidebar
                .navigationSplitViewColumnWidth(min: 180, ideal: 210, max: 280)
        } detail: {
            VStack(spacing: 0) {
                banner
                screen
                    .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .topLeading)
            }
            // The split view is never less high than its columns' least height, taken
            // at next to no width: text that wraps is higher than the window there.
            .frame(minHeight: 0, maxHeight: .infinity, alignment: .top)
        }
        .frame(minWidth: 720, minHeight: 480)
        .onAppear { monitor.setVisible(.console, true) }
        .onDisappear { monitor.setVisible(.console, false) }
        .onChange(of: monitor.agentsSeen, initial: true) { router.dropOldChecks(agentsSeen: monitor.agentsSeen) }
    }

    private var sidebar: some View {
        List(selection: Binding(get: { router.screen }, set: { if let chosen = $0 { router.choose(chosen) } })) {
            ForEach(ConsoleScreen.allCases, id: \.self) { screen in
                SidebarRow(screen: screen, number: number(screen))
                    .tag(screen)
            }
            .listItemTint(Theme(scheme, contrast).accent)
        }
        .safeAreaInset(edge: .bottom, spacing: 0) {
            TimelineView(.periodic(from: .now, by: 10)) { timeline in
                SidebarFooter(
                    text: ConsoleRouter.footer(state: monitor.state, status: monitor.status, now: timeline.date))
            }
        }
    }

    private func number(_ screen: ConsoleScreen) -> Int? {
        switch screen {
        case .secrets: monitor.status?.entries.count
        case .doctor: router.doctorNumber
        case .today, .audit, .settings: nil
        }
    }

    // The banner shows no countdown or activity strip.
    @ViewBuilder private var banner: some View {
        let banner = ConsoleBanner(
            state: monitor.state,
            popover: PopoverModel(
                monitor: monitor, now: .now, inSettings: router.screen == .settings,
                inSecrets: router.screen == .secrets, includeActivity: false),
            lastActionError: monitor.lastActionError, status: monitor.status)
        if let banner {
            BannerView(banner: banner) { action in
                if action == .addFromOnePassword {
                    router.addFromOnePassword()
                } else if action == .openSettings {
                    router.choose(.settings)
                } else if action == .openSecrets {
                    router.choose(.secrets)
                } else {
                    Task { await monitor.perform(action) }
                }
            }
            .padding(.horizontal, 32)
            .padding(.top, 20)
        }
    }

    @ViewBuilder
    private var screen: some View {
        switch router.screen {
        // These count reads: without the log they would show none.
        case .today, .secrets, .audit:
            if !monitor.hasFullAuditHistory {
                Text("Reading audit log…").foregroundStyle(.secondary).padding(32)
            } else if router.screen == .today {
                TodayView()
            } else if router.screen == .secrets {
                SecretsView(edit: models.edit)
            } else {
                AuditView()
            }
        case .doctor: DoctorView(model: models.doctor)
        case .settings: SettingsView()
        }
    }
}

struct SidebarRow: View {
    let screen: ConsoleScreen
    /// Beside Secrets the entries, beside Doctor the checks that are not `ok`.
    let number: Int?

    @Environment(\.colorScheme) private var scheme
    @Environment(\.colorSchemeContrast) private var contrast
    @Environment(\.backgroundProminence) private var prominence

    var body: some View {
        HStack {
            Label(screen.title, systemImage: symbol)
            Spacer()
            if let number {
                Text(verbatim: "\(number)")
                    .font(.system(size: 12, design: .monospaced))
                    .foregroundStyle(numberColor)
            }
        }
        .accessibilityElement(children: .ignore)
        .accessibilityLabel(spoken)
    }

    private var symbol: String {
        switch screen {
        case .today: "clock"
        case .secrets: "key"
        case .audit: "list.bullet.rectangle"
        case .doctor: "stethoscope"
        case .settings: "gearshape"
        }
    }

    private var numberColor: AnyShapeStyle {
        // On the selection's own colour the system's primary is the readable one.
        if prominence == .increased { return AnyShapeStyle(.primary) }
        let theme = Theme(scheme, contrast)
        return AnyShapeStyle(screen == .doctor ? theme.waiting : theme.secondary)
    }

    private var spoken: String {
        guard let number else { return screen.title }
        if screen == .doctor {
            return "\(screen.title), \(number) \(number == 1 ? "check needs" : "checks need") attention"
        }
        return "\(screen.title), \(number) \(number == 1 ? "entry" : "entries")"
    }
}

struct SidebarFooter: View {
    let text: String

    @Environment(\.colorScheme) private var scheme
    @Environment(\.colorSchemeContrast) private var contrast

    var body: some View {
        Text(verbatim: text)
            .font(.system(size: 12, design: .monospaced))
            .foregroundStyle(Theme(scheme, contrast).secondary)
            .frame(maxWidth: .infinity, alignment: .leading)
            .padding(14)
    }
}

/// The popover's texts and buttons, above a screen.
struct BannerView: View {
    let banner: ConsoleBanner
    var perform: (PopoverModel.Action) -> Void = { _ in }

    @Environment(\.colorScheme) private var scheme
    @Environment(\.colorSchemeContrast) private var contrast

    private var theme: Theme { Theme(scheme, contrast) }

    var body: some View {
        VStack(alignment: .leading, spacing: 10) {
            if banner.title != nil || banner.errorLine != nil || banner.showsCancel {
                message
            }
            if let warning = banner.warning {
                HStack(alignment: .firstTextBaseline) {
                    Label(warning, systemImage: "exclamationmark.triangle")
                        .foregroundStyle(theme.waiting)
                        .fixedSize(horizontal: false, vertical: true)
                    Spacer()
                    if let button = banner.warningButton {
                        Button(button.label) { perform(button.action) }
                            .help(button.help ?? button.label)
                    }
                }
                .font(.system(size: 13))
            }
        }
        .card(padding: 14)
    }

    private var message: some View {
        HStack(alignment: .center, spacing: 12) {
            Image(systemName: symbol)
                .font(.system(size: 20))
                .foregroundStyle(color)
                .accessibilityHidden(true)
            VStack(alignment: .leading, spacing: 2) {
                if let title = banner.title {
                    Text(verbatim: title)
                        .font(.system(size: 15, weight: .semibold))
                        .foregroundStyle(color)
                        .accessibilityAddTraits(.isHeader)
                }
                if let subtitle = banner.subtitle {
                    Text(verbatim: subtitle)
                        .help(banner.subtitleDetail ?? subtitle)
                }
                if let footer {
                    Text(verbatim: footer)
                        .foregroundStyle(theme.secondary)
                }
                if let line = banner.errorLine {
                    Text(verbatim: line)
                        .foregroundStyle(theme.failure)
                        .help(banner.errorDetail ?? line)
                }
                if let hint = banner.hint {
                    Text(verbatim: hint)
                        .foregroundStyle(theme.secondary)
                }
            }
            .font(.system(size: 13))
            .fixedSize(horizontal: false, vertical: true)
            Spacer(minLength: 0)
            if banner.showsCancel {
                Button("Cancel") { perform(.cancel) }
                    .help("Stop loading the secrets")
                    .accessibilityLabel("Cancel loading the secrets")
            }
            if let button = banner.button {
                Button(button.label) { perform(button.action) }
                    .help(button.help ?? button.label)
            }
        }
    }

    private var footer: String? {
        switch banner.footer {
        case .note(let text): text
        case .asked(let caller): "\(caller) asked for a secret"
        case .lastRead, nil: nil
        }
    }

    private var symbol: String {
        switch banner.tone {
        case .waiting: "touchid"
        case .failure: "exclamationmark.circle"
        case .plain, .accent: "info.circle"
        }
    }

    private var color: Color {
        switch banner.tone {
        case .plain: .primary
        case .accent: theme.accent
        case .waiting: theme.waiting
        case .failure: theme.failure
        }
    }
}

/// A plain fill and a thin border, in the system's colours.
private struct Card: ViewModifier {
    let padding: CGFloat

    func body(content: Content) -> some View {
        content
            .padding(padding)
            .background(Color(nsColor: .controlBackgroundColor), in: .rect(cornerRadius: 14))
            .overlay(RoundedRectangle(cornerRadius: 14).strokeBorder(Color.primary.opacity(0.12)))
    }
}

extension View {
    func card(padding: CGFloat = 0) -> some View {
        modifier(Card(padding: padding))
    }
}

/// The head of a screen.
struct ScreenTitle: View {
    let text: String

    init(_ text: String) {
        self.text = text
    }

    var body: some View {
        Text(verbatim: text)
            .font(.system(size: 22, weight: .semibold))
            .accessibilityAddTraits(.isHeader)
    }
}
