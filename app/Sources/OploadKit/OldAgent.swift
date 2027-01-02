import Foundation

extension AgentMonitor {
    static let versionKey = "lastVersion"

    /// After the app was replaced by another version, stops the agent, which still runs
    /// the old command. The next request starts the new one. When it cannot be stopped,
    /// the app's next start tries again.
    public func stopAgentOfOtherVersion(than version: String?, defaults: UserDefaults) async {
        guard let version, defaults.string(forKey: Self.versionKey) != version else { return }
        guard await stopAgent() == nil else { return }
        defaults.set(version, forKey: Self.versionKey)
    }
}
