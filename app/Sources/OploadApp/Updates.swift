// Updates of the app, by Sparkle. Info.plist says how: nothing is installed without
// a click, and the list of versions, its texts and the download must all carry our own
// signature.
import AppKit
import Observation
import Sparkle

@MainActor @Observable
final class Updates: NSObject, @MainActor SPUStandardUserDriverDelegate {
    /// The version the daily check found, until the user has looked at it.
    private(set) var found: String?
    private(set) var canCheck = false
    private(set) var checksDaily = false

    /// Nil where the program runs outside its bundle.
    @ObservationIgnored private var controller: SPUStandardUpdaterController?
    @ObservationIgnored private var observations: [NSKeyValueObservation] = []

    func start() {
        guard controller == nil, Bundle.main.bundleURL.pathExtension == "app" else { return }
        let controller = SPUStandardUpdaterController(
            startingUpdater: true, updaterDelegate: nil, userDriverDelegate: self)
        self.controller = controller
        // Sparkle changes both itself, such as after it asked whether to check daily.
        observations = [
            controller.updater.observe(\.canCheckForUpdates, options: .initial) { [weak self] updater, _ in
                MainActor.assumeIsolated { self?.canCheck = updater.canCheckForUpdates }
            },
            controller.updater.observe(\.automaticallyChecksForUpdates, options: .initial) { [weak self] updater, _ in
                MainActor.assumeIsolated { self?.checksDaily = updater.automaticallyChecksForUpdates }
            },
        ]
    }

    /// Also brings up an update that was found already.
    func check() {
        controller?.updater.checkForUpdates()
    }

    func setChecksDaily(_ value: Bool) {
        controller?.updater.automaticallyChecksForUpdates = value
    }

    // MARK: - What the daily check found

    var supportsGentleScheduledUpdateReminders: Bool { true }

    /// Sparkle's window comes up by itself only where it does not disturb. Otherwise it
    /// would open behind the others, so the menu bar window tells of the update.
    func standardUserDriverShouldHandleShowingScheduledUpdate(
        _ update: SUAppcastItem, andInImmediateFocus immediateFocus: Bool
    ) -> Bool {
        immediateFocus
    }

    func standardUserDriverWillHandleShowingUpdate(
        _ handleShowingUpdate: Bool, forUpdate update: SUAppcastItem, state: SPUUserUpdateState
    ) {
        if !handleShowingUpdate { found = update.displayVersionString }
    }

    func standardUserDriverDidReceiveUserAttention(forUpdate update: SUAppcastItem) {
        found = nil
    }

    func standardUserDriverWillFinishUpdateSession() {
        found = nil
    }
}
