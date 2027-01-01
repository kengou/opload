// The system's notification centre: the one place that uses it. Outside an app
// bundle `UNUserNotificationCenter.current()` ends the process, so nothing here
// touches it there.
import AppKit
import OploadKit
import UserNotifications

@MainActor
final class SystemNotifications: NSObject, NotificationCenterItem, UNUserNotificationCenterDelegate {
    /// Under this key a notification carries its identifier, the reader's key.
    private nonisolated static let readerKey = "reader"

    private let onClick: @MainActor (String?) -> Void

    /// `onClick` gets what the clicked notification carries.
    init(onClick: @escaping @MainActor (String?) -> Void) {
        self.onClick = onClick
        super.init()
        if isInstalled {
            UNUserNotificationCenter.current().delegate = self
        }
    }

    /// Run by `swift run` the executable is in no bundle.
    var isInstalled: Bool { Bundle.main.bundleURL.pathExtension == "app" }

    func permission() async -> NotificationPermission {
        isInstalled ? await Self.readPermission() : .notAsked
    }

    /// Banners only: no sound, no badge.
    func requestPermission() async -> NotificationPermission {
        guard isInstalled else { return .notAsked }
        await Self.ask()
        return await Self.readPermission()
    }

    func post(identifier: String, title: String, body: String) {
        guard isInstalled else { return }
        let content = UNMutableNotificationContent()
        content.title = title
        content.body = body
        content.userInfo = [Self.readerKey: identifier]
        UNUserNotificationCenter.current().add(
            UNNotificationRequest(identifier: identifier, content: content, trigger: nil),
            withCompletionHandler: nil)
    }

    func openSystemSettings() {
        let id = Bundle.main.bundleIdentifier ?? ""
        let address = "x-apple.systempreferences:com.apple.Notifications-Settings.extension?id=\(id)"
        if let url = URL(string: address) {
            NSWorkspace.shared.open(url)
        }
    }

    // The system's objects stay off the main actor: only plain values leave these.

    private nonisolated static func ask() async {
        _ = try? await UNUserNotificationCenter.current().requestAuthorization(options: [.alert])
    }

    private nonisolated static func readPermission() async -> NotificationPermission {
        switch await UNUserNotificationCenter.current().notificationSettings().authorizationStatus {
        case .authorized, .provisional: .allowed
        case .notDetermined: .notAsked
        case .denied: .refused
        @unknown default: .refused
        }
    }

    // MARK: - UNUserNotificationCenterDelegate, called off the main actor

    /// Also while the app is in front.
    nonisolated func userNotificationCenter(
        _ center: UNUserNotificationCenter, willPresent notification: UNNotification,
        withCompletionHandler completionHandler: @escaping (UNNotificationPresentationOptions) -> Void
    ) {
        completionHandler([.banner, .list])
    }

    nonisolated func userNotificationCenter(
        _ center: UNUserNotificationCenter, didReceive response: UNNotificationResponse,
        withCompletionHandler completionHandler: @escaping () -> Void
    ) {
        if response.actionIdentifier == UNNotificationDefaultActionIdentifier {
            let identifier = response.notification.request.content.userInfo[Self.readerKey] as? String
            Task { @MainActor in onClick(identifier) }
        }
        completionHandler()
    }
}
