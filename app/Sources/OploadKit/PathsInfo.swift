/// The output of `opload paths --json`: where the agent and its files are.
public struct PathsInfo: Codable, Sendable, Equatable {
    public var runtimeDir: String
    public var socket: String
    public var agentLog: String
    public var profile: String
    public var settings: String
    public var auditDir: String

    enum CodingKeys: String, CodingKey {
        case socket, profile, settings
        case runtimeDir = "runtime_dir"
        case agentLog = "agent_log"
        case auditDir = "audit_dir"
    }
}
