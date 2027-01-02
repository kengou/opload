// The agent's socket: one JSON request line, one JSON reply line, one connection
// per request. The app sends no request that would answer with a secret.
import Darwin
import Foundation

/// What asked the agent to forget its secrets.
public enum ClearSource: String, Sendable, CaseIterable {
    case manual
    case screenLock = "screen_lock"
    case session
    case sleep
}

/// What the app asks the agent. Which profile it is about is not the caller's to
/// say: `AgentClient` adds it.
public enum AgentRequest: Sendable, Equatable {
    case status
    case warm
    case refresh
    case clear(source: ClearSource)
    /// Ends what the agent loads or asks 1Password for, and forgets nothing.
    case cancel
    case vaults
    case items(vault: String)
    case fields(vault: String, item: String)
    case add(vault: String, item: String, field: String, name: String)
    case remove(name: String)
    case rename(name: String, newName: String)
    /// Makes the changed profile file the agent's list. The user is asked to
    /// confirm when that brings in a secret.
    case useProfile
    /// Writes the profile file as the agent knows it.
    case restoreProfile
    case doctor
    case stop

    /// 5 seconds for what the agent answers at once, 15 for an edit of the
    /// profile, which may wait for the file's lock, and 5 minutes for what may
    /// wait for a 1Password approval or for Touch ID.
    public var defaultTimeout: Duration {
        switch self {
        case .status, .clear, .cancel, .stop: .seconds(5)
        case .remove, .rename, .restoreProfile: .seconds(15)
        case .warm, .refresh, .vaults, .items, .fields, .add, .useProfile, .doctor: .seconds(300)
        }
    }
}

public enum AgentError: Error, Equatable, Sendable {
    /// No socket file, or nothing accepts on it.
    case notRunning
    /// No complete reply within the limit.
    case timeout
    /// The connection ended without a reply.
    case closed
    /// The reply is not what the protocol says.
    case badReply
    /// The agent speaks an older protocol: it is from another opload version.
    case incompatible
    /// The agent answered `ok` false. A version 1 agent sends an empty code.
    case agent(code: AgentErrorCode, message: String)
    /// The runtime directory is not a private directory of this user, or the
    /// socket is not in it. Nothing was sent.
    case insecureRuntimeDir
    /// Any other failure of the socket, such as a path too long for one.
    case unreachable(String)
}

public protocol AgentTransport: Sendable {
    func send(_ request: AgentRequest, timeout: Duration) async throws -> AgentReply
}

extension AgentTransport {
    /// Sends with the request's default limit.
    public func send(_ request: AgentRequest) async throws -> AgentReply {
        try await send(request, timeout: request.defaultTimeout)
    }
}

public struct AgentClient: AgentTransport {
    /// Socket calls block, so they never run on the caller's thread.
    private static let queue = DispatchQueue(label: "opload.agent-client", attributes: .concurrent)
    private static let protocolVersion = 2

    private let paths: Paths

    static let maxReplyBytes = 16 * 1024 * 1024

    private let maxReplyBytes: Int
    private let onExchange: (@Sendable () -> Void)?

    public init(paths: Paths) {
        self.init(paths: paths, maxReplyBytes: Self.maxReplyBytes)
    }

    /// For tests: a smaller cap, and a call where the blocking exchange starts.
    init(paths: Paths, maxReplyBytes: Int, onExchange: (@Sendable () -> Void)? = nil) {
        self.paths = paths
        self.maxReplyBytes = maxReplyBytes
        self.onExchange = onExchange
    }

    public func send(_ request: AgentRequest, timeout: Duration) async throws -> AgentReply {
        let info = try await paths.info()
        var line = try JSONEncoder().encode(WireRequest(request, profile: info.profile))
        line.append(0x0A)
        let reply = try await withCheckedThrowingContinuation { continuation in
            Self.queue.async { [line, maxReplyBytes, onExchange] in
                onExchange?()
                continuation.resume(
                    with: Result { try exchange(line, at: info, timeout: timeout, maxReplyBytes: maxReplyBytes) })
            }
        }
        return try decode(reply, to: request)
    }

    /// Decode the usual successful reply in one pass. Older agents, failures
    /// and stop acknowledgements can send just the envelope.
    private func decode(_ data: Data, to request: AgentRequest) throws -> AgentReply {
        let decoder = JSONDecoder()
        if request != .stop, let reply = try? decoder.decode(AgentReply.self, from: data),
            reply.ok, reply.proto ?? 0 >= Self.protocolVersion
        {
            return reply
        }
        guard let envelope = try? decoder.decode(Envelope.self, from: data) else {
            throw AgentError.badReply
        }
        let ok = envelope.ok ?? false
        // Any agent may be stopped, an old one too: it has to be, to be replaced.
        if request != .stop, envelope.proto ?? 0 < Self.protocolVersion {
            throw AgentError.incompatible
        }
        guard ok else {
            throw AgentError.agent(
                code: envelope.errorCode ?? AgentErrorCode(rawValue: ""), message: envelope.error ?? "")
        }
        guard request == .stop else { throw AgentError.badReply }
        return AgentReply(ok: true, proto: envelope.proto, warmed: 0, failed: 0)
    }
}

private struct Envelope: Decodable {
    var ok: Bool?
    var proto: Int?
    var error: String?
    var errorCode: AgentErrorCode?

    enum CodingKeys: String, CodingKey {
        case ok, proto, error
        case errorCode = "error_code"
    }
}

/// The request as agent.go reads it. A nil property is not sent.
private struct WireRequest: Encodable {
    var op: String
    var source: String?
    var vault: String?
    var item: String?
    var field: String?
    var name: String?
    var newName: String?
    var profile: String?
    var clientPID = getpid()
    var clientPPID = getppid()
    var clientPName = "Opload"

    enum CodingKeys: String, CodingKey {
        case op, source, vault, item, field, name, profile
        case newName = "new_name"
        case clientPID = "client_pid"
        case clientPPID = "client_ppid"
        case clientPName = "client_pname"
    }

    /// Without `profile` the agent would use its own, which a terminal may have
    /// given it: the app would show one file and write another.
    init(_ request: AgentRequest, profile path: String) {
        switch request {
        case .status:
            op = "status"
            profile = path
        case .warm:
            op = "warm"
            profile = path
        case .refresh:
            op = "refresh"
            profile = path
        case .clear(let from):
            op = "clear"
            source = from.rawValue
        case .cancel:
            op = "cancel"
        case .vaults:
            op = "vaults"
            profile = path
        case .items(let vaultID):
            op = "items"
            vault = vaultID
            profile = path
        case .fields(let vaultID, let itemID):
            op = "fields"
            vault = vaultID
            item = itemID
            profile = path
        case .add(let vaultID, let itemID, let fieldID, let entry):
            op = "add"
            vault = vaultID
            item = itemID
            field = fieldID
            name = entry
            profile = path
        case .remove(let entry):
            op = "remove"
            name = entry
            profile = path
        case .rename(let entry, let wanted):
            op = "rename"
            name = entry
            newName = wanted
            profile = path
        case .useProfile:
            op = "use_profile"
            profile = path
        case .restoreProfile:
            op = "restore_profile"
            profile = path
        case .doctor:
            op = "doctor"
            profile = path
        case .stop:
            op = "stop"
        }
    }
}

/// Sends `line` and returns the reply line, at most `maxReplyBytes` long. The limit covers connect, send and
/// the whole receive: every wait is a `poll` with what is left of it, so the
/// thread is free again when the limit has passed.
private func exchange(_ line: Data, at paths: PathsInfo, timeout: Duration, maxReplyBytes: Int) throws -> Data {
    try checkRuntimeDirectory(of: paths)
    try checkSocket(paths.socket)
    let deadline = ContinuousClock.now + timeout

    let descriptor = socket(AF_UNIX, SOCK_STREAM, 0)
    guard descriptor >= 0 else { throw systemError("socket", errno) }
    defer { close(descriptor) }
    var on: Int32 = 1
    setsockopt(descriptor, SOL_SOCKET, SO_NOSIGPIPE, &on, socklen_t(MemoryLayout<Int32>.size))
    guard fcntl(descriptor, F_SETFL, O_NONBLOCK) == 0 else { throw systemError("fcntl", errno) }

    try connectSocket(descriptor, to: paths.socket)

    var sent = 0
    while sent < line.count {
        try wait(for: POLLOUT, on: descriptor, until: deadline)
        let count = line.withUnsafeBytes { write(descriptor, $0.baseAddress! + sent, line.count - sent) }
        if count >= 0 {
            sent += count
        } else if isDisconnected(errno) {
            // The agent may have answered before it closed.
            break
        } else if errno != EAGAIN && errno != EINTR {
            throw systemError("write", errno)
        }
    }

    var reply = Data()
    var buffer = [UInt8](repeating: 0, count: 65536)
    while true {
        try wait(for: POLLIN, on: descriptor, until: deadline)
        let count = read(descriptor, &buffer, buffer.count)
        if count > 0 {
            let end = buffer[..<count].firstIndex(of: 0x0A)
            guard reply.count + (end ?? count) <= maxReplyBytes else { throw AgentError.badReply }
            reply.append(contentsOf: buffer[..<(end ?? count)])
            if end != nil {
                return reply
            }
        } else if count == 0 || isDisconnected(errno) {
            // A reply that only lacks its newline still counts.
            guard !reply.isEmpty else { throw AgentError.closed }
            return reply
        } else if errno != EAGAIN && errno != EINTR {
            throw systemError("read", errno)
        }
    }
}

/// The agent has closed the connection. macOS 26 says `ENOTCONN` when that
/// happens in the middle of a write.
private func isDisconnected(_ code: Int32) -> Bool {
    [EPIPE, ECONNRESET, ENOTCONN].contains(code)
}

/// The checks of the Go client: an absolute path to a real directory (not a
/// link to one), owned by this user, closed to everyone else, with the socket
/// directly in it.
private func checkRuntimeDirectory(of paths: PathsInfo) throws {
    // With a trailing slash `lstat` would follow a symlink.
    var directory = paths.runtimeDir
    while directory.count > 1 && directory.hasSuffix("/") {
        directory.removeLast()
    }
    let prefix = directory + "/"
    let name = paths.socket.dropFirst(prefix.count)
    guard directory.hasPrefix("/"), paths.socket.hasPrefix(prefix),
        !name.contains("/"), !["", ".", ".."].contains(name)
    else { throw AgentError.insecureRuntimeDir }

    var info = stat()
    guard lstat(directory, &info) == 0 else {
        throw errno == ENOENT ? AgentError.notRunning : systemError("lstat", errno)
    }
    guard info.st_mode & S_IFMT == S_IFDIR, info.st_uid == getuid(), info.st_mode & 0o077 == 0 else {
        throw AgentError.insecureRuntimeDir
    }
}

/// The socket itself, not what a link there points to, has to be this user's.
private func checkSocket(_ path: String) throws {
    // A path too long for a socket is reported as that, not as a missing file.
    let length = path.utf8.count
    // One byte stays for the terminating zero.
    guard length < MemoryLayout.size(ofValue: sockaddr_un().sun_path) else {
        throw AgentError.unreachable("socket path too long (\(length) bytes)")
    }
    var info = stat()
    guard lstat(path, &info) == 0 else {
        throw errno == ENOENT ? AgentError.notRunning : systemError("lstat", errno)
    }
    guard info.st_mode & S_IFMT == S_IFSOCK, info.st_uid == getuid() else {
        throw AgentError.insecureRuntimeDir
    }
}

/// A unix socket connects at once or not at all, also when it does not block.
private func connectSocket(_ descriptor: Int32, to path: String) throws {
    var address = sockaddr_un()
    address.sun_family = sa_family_t(AF_UNIX)
    let bytes = Array(path.utf8)
    withUnsafeMutableBytes(of: &address.sun_path) { $0.copyBytes(from: bytes) }
    let result = withUnsafePointer(to: &address) {
        $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
            connect(descriptor, $0, socklen_t(MemoryLayout<sockaddr_un>.size))
        }
    }
    guard result == 0 else {
        let code = errno
        throw code == ENOENT || code == ECONNREFUSED ? AgentError.notRunning : systemError("connect", code)
    }
}

private func wait(for events: Int32, on descriptor: Int32, until deadline: ContinuousClock.Instant) throws {
    while true {
        let left = (deadline - .now) / .milliseconds(1)
        guard left > 0 else { throw AgentError.timeout }
        var entry = pollfd(fd: descriptor, events: Int16(events), revents: 0)
        let ready = poll(&entry, 1, Int32(min(left.rounded(.up), Double(Int32.max))))
        if ready > 0 { return }
        if ready < 0 && errno != EINTR { throw systemError("poll", errno) }
    }
}

private func systemError(_ call: String, _ code: Int32) -> AgentError {
    .unreachable("\(call): \(String(cString: strerror(code)))")
}
