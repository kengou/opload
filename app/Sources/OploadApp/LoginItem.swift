// "Start at login": the one place that asks the system about it.
import Foundation
import OploadKit
import ServiceManagement

struct AppLoginItem: LoginItem {
    var status: LoginItemStatus {
        switch SMAppService.mainApp.status {
        case .enabled: .enabled
        case .requiresApproval: .requiresApproval
        case .notRegistered: .notRegistered
        case .notFound: .notFound
        @unknown default: .notFound
        }
    }

    /// Run by `swift run` the executable is in no bundle.
    var isInstalled: Bool { Bundle.main.bundleURL.pathExtension == "app" }

    func register() throws {
        try SMAppService.mainApp.register()
    }

    func unregister() throws {
        try SMAppService.mainApp.unregister()
    }

    func openSystemSettings() {
        SMAppService.openSystemSettingsLoginItems()
    }
}
