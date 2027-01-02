import OploadKit
import SwiftUI

/// Where the agent's files are, for the screens: asked once, kept by `Paths`.
@MainActor @Observable
final class LoadedPaths {
    /// Nil until `load` succeeded.
    private(set) var info: PathsInfo?
    /// Why the last `load` did not succeed.
    private(set) var error: String?

    @ObservationIgnored private let paths: Paths

    init(paths: Paths) {
        self.paths = paths
    }

    func load() async {
        do {
            info = try await paths.info()
            error = nil
        } catch {
            self.error = "\(error)"
        }
    }
}

extension EnvironmentValues {
    /// For the console's screens that read or write settings.
    @Entry var embeddedCLI: EmbeddedCLI?
}

/// The one monitor and the one observer of system events, for the app's lifetime.
@MainActor
private final class AppServices {
    static let shared = AppServices()

    let cli = EmbeddedCLI()
    let paths: LoadedPaths
    let router = ConsoleRouter()
    let monitor: AgentMonitor
    let console: ConsoleModels
    let notifications: ReadNotifications
    /// Reads the settings file for the monitor, also while no Settings screen is up.
    let settings: SettingsModel
    let updates = Updates()
    private let events: SystemEvents
    private let sheets = Quit.allowWhileSheetsAreUp()
    private let activation: any NSObjectProtocol

    private init() {
        let paths = Paths(cli: cli)
        let transport = AgentClient(paths: paths)
        self.paths = LoadedPaths(paths: paths)
        monitor = AgentMonitor(transport: transport, starter: cli, paths: paths)
        console = ConsoleModels(monitor: monitor, router: router)
        events = SystemEvents(monitor: monitor)
        // Here, before the launch ends: a click that starts the app is delivered.
        let router = router
        let center = SystemNotifications { router.openFromNotification($0) }
        let notifications = ReadNotifications(center: center, monitor: monitor, defaults: .standard)
        self.notifications = notifications
        settings = SettingsModel(monitor: monitor, cli: cli, loginItem: AppLoginItem())
        // Here and not on a screen: the permission may be given back in System
        // Settings while no window of the app is open.
        activation = NotificationCenter.default.addObserver(
            forName: NSApplication.didBecomeActiveNotification, object: nil, queue: .main
        ) { _ in
            Task { @MainActor in await notifications.refreshPermission() }
        }
        monitor.start()
        updates.start()
        let monitor = monitor
        Task { await monitor.stopAgentOfOtherVersion(than: AboutInfo.version, defaults: .standard) }
    }
}

@main
struct OploadApp: App {
    private let services = AppServices.shared
    private var monitor: AgentMonitor { services.monitor }

    var body: some Scene {
        // First, so that it is the scene the app starts with.
        MenuBarExtra {
            PopoverView(monitor: monitor, router: services.router, updates: services.updates)
        } label: {
            MenuBarIcon(monitor: monitor, router: services.router, settings: services.settings)
        }
        .menuBarExtraStyle(.window)

        Window("Opload", id: "console") {
            ConsoleView(models: services.console)
                .environment(monitor)
                .environment(services.router)
                .environment(services.paths)
                .environment(services.notifications)
                .environment(\.embeddedCLI, services.cli)
                .task { await services.paths.load() }
        }
        .defaultSize(width: 1100, height: 800)
        .defaultLaunchBehavior(.suppressed)
        .restorationBehavior(.disabled)

        Window(PopoverModel.QuitMenu.aboutTitle, id: "about") {
            AboutView(updates: services.updates)
        }
        .windowResizability(.contentSize)
        .defaultLaunchBehavior(.suppressed)
        .restorationBehavior(.disabled)
    }
}

/// The one view that exists for the app's lifetime, so also the one that opens
/// the console when something outside the views asks for it.
private struct MenuBarIcon: View {
    let monitor: AgentMonitor
    let router: ConsoleRouter
    let settings: SettingsModel

    @Environment(\.openWindow) private var openWindow

    var body: some View {
        Image(systemName: PopoverModel.menuBarSymbol(state: monitor.state, status: monitor.status))
            .accessibilityLabel(PopoverModel.menuBarLabel(state: monitor.state, status: monitor.status))
            // `initial`: a click that started the app asked before this existed.
            .onChange(of: router.wantsConsole, initial: true) {
                guard router.wantsConsole else { return }
                router.wantsConsole = false
                openWindow(id: "console")
                NSApp.activate()
            }
            // A new agent may have been started for a change made in a terminal.
            .onChange(of: monitor.agentsSeen, initial: true) { Task { await settings.read() } }
    }
}
