/// The output of `opload agent start --detached`.
public struct StartResult: Codable, Sendable, Equatable {
    public var ok: Bool
    public var pid: Int?
    public var method: String?
    public var proto: Int?
    public var errorCode: AgentErrorCode?
    public var error: String?
    public var log: String?

    enum CodingKeys: String, CodingKey {
        case ok, pid, method, proto, error, log
        case errorCode = "error_code"
    }
}
