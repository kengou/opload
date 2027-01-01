// The unix-socket client against a real socket in a short directory under /tmp.
// No test contacts an agent of the user's.
import Darwin
import Foundation
import Synchronization
import Testing

@testable import OploadKit

// MARK: - TestSocketServer (shared)

/// A stand-in agent: a unix socket in its own 0700 directory under /tmp that
/// keeps every line it received and answers as `handler` says. Used by
/// AgentClientTests and ContractTests, and by the monitor, add-secret and doctor
/// tests to run their subject over the real `AgentClient`.
///
/// Call `stop()` when done (`defer { server.stop() }`).
final class TestSocketServer: Sendable {
    enum Reply: Sendable {
        /// One reply line, then the connection closes.
        case line(String)
        /// The line split over several writes, a pause between them.
        case chunks([String])
        /// Close without a reply.
        case close
        /// Write this much (may be empty), never end the line, wait for the client to hang up.
        case stall(String)
        /// Write one space every 50 ms until the client hangs up.
        case drip
    }

    typealias Handler = @Sendable (_ op: String) -> Reply

    private final class State: Sendable {
        struct Values {
            var handler: Handler
            var lines: [String] = []
            var hangups = 0
            var stopped = false
        }

        let values: Mutex<Values>

        init(_ handler: @escaping Handler) {
            values = Mutex(Values(handler: handler))
        }

        var stopped: Bool { values.withLock { $0.stopped } }
    }

    /// The runtime directory, mode 0700.
    let directory: String
    let socketPath: String
    /// What `paths` and `client()` name as the profile. Nothing is read from it.
    let profile: String
    private let state: State

    /// With `readsRequests` false every connection is closed as soon as it is accepted.
    init(readsRequests: Bool = true, handler: @escaping Handler) throws {
        var template = Array("/tmp/opl-XXXXXX".utf8CString)
        guard let made = template.withUnsafeMutableBufferPointer({ mkdtemp($0.baseAddress!) }) else {
            throw POSIXError(.EIO)
        }
        directory = String(cString: made)
        socketPath = directory + "/agent.sock"
        profile = directory + "/profile.env"
        state = State(handler)

        let listener = socket(AF_UNIX, SOCK_STREAM, 0)
        var address = sockaddr_un()
        address.sun_family = sa_family_t(AF_UNIX)
        let path = Array(socketPath.utf8)
        withUnsafeMutableBytes(of: &address.sun_path) { $0.copyBytes(from: path) }
        let bound = withUnsafePointer(to: &address) {
            $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
                bind(listener, $0, socklen_t(MemoryLayout<sockaddr_un>.size))
            }
        }
        guard listener >= 0, bound == 0, listen(listener, 16) == 0 else { throw POSIXError(.EADDRINUSE) }

        Thread.detachNewThread { [state] in
            defer { close(listener) }
            while !state.stopped {
                guard Self.readable(listener) else { continue }
                let connection = accept(listener, nil, nil)
                guard connection >= 0 else { continue }
                guard readsRequests else {
                    close(connection)
                    continue
                }
                Thread.detachNewThread { Self.serve(connection, state) }
            }
        }
    }

    convenience init(replying line: String) throws {
        try self.init { _ in .line(line) }
    }

    /// Changes the answers of a running server.
    func answer(_ handler: @escaping Handler) {
        state.values.withLock { $0.handler = handler }
    }

    /// The request lines received so far, without the newline.
    var lines: [String] { state.values.withLock { $0.lines } }

    /// The received lines as JSON objects.
    var requests: [[String: Any]] {
        lines.map { (try? JSONSerialization.jsonObject(with: Data($0.utf8)) as? [String: Any]) ?? [:] }
    }

    /// How many clients closed a `stall` or `drip` connection.
    var hangups: Int { state.values.withLock { $0.hangups } }

    var paths: PathsInfo {
        PathsInfo(
            runtimeDir: directory, socket: socketPath, agentLog: directory + "/agent.log",
            profile: profile, settings: directory + "/agent.env", auditDir: directory + "/audit")
    }

    /// The real client, pointed at this server.
    func client() -> AgentClient {
        let paths = paths
        return AgentClient(paths: Paths { paths })
    }

    func stop() {
        state.values.withLock { $0.stopped = true }
        unlink(socketPath)
        rmdir(directory)
    }

    private static func readable(_ descriptor: Int32, milliseconds: Int32 = 20) -> Bool {
        var entry = pollfd(fd: descriptor, events: Int16(POLLIN), revents: 0)
        return poll(&entry, 1, milliseconds) > 0
    }

    private static func serve(_ connection: Int32, _ state: State) {
        defer { close(connection) }
        var on: Int32 = 1
        setsockopt(connection, SOL_SOCKET, SO_NOSIGPIPE, &on, socklen_t(MemoryLayout<Int32>.size))

        var received: [UInt8] = []
        var buffer = [UInt8](repeating: 0, count: 4096)
        while received.last != 0x0A {
            if state.stopped { return }
            guard readable(connection) else { continue }
            let count = read(connection, &buffer, buffer.count)
            guard count > 0 else { return }
            received += buffer[0..<count]
        }
        let line = String(decoding: received.dropLast(), as: UTF8.self)
        let object = try? JSONSerialization.jsonObject(with: Data(line.utf8)) as? [String: Any]
        let handler = state.values.withLock { values in
            values.lines.append(line)
            return values.handler
        }

        func send(_ text: String) -> Bool {
            let bytes = Array(text.utf8)
            var sent = 0
            while sent < bytes.count {
                let count = bytes.withUnsafeBytes { write(connection, $0.baseAddress! + sent, bytes.count - sent) }
                guard count > 0 else { return false }
                sent += count
            }
            return true
        }

        func awaitHangup(dripping: Bool) {
            while !state.stopped {
                if readable(connection, milliseconds: 50) {
                    if read(connection, &buffer, buffer.count) <= 0 { break }
                } else if dripping, !send(" ") {
                    break
                }
            }
            state.values.withLock { $0.hangups += 1 }
        }

        switch handler(object?["op"] as? String ?? "") {
        case .line(let text):
            _ = send(text + "\n")
        case .chunks(let parts):
            for part in parts {
                guard send(part) else { return }
                usleep(20_000)
            }
            _ = send("\n")
        case .close:
            break
        case .stall(let text):
            _ = send(text)
            awaitHangup(dripping: false)
        case .drip:
            awaitHangup(dripping: true)
        }
    }
}

// MARK: - Helpers

private let done = #"{"ok":true,"proto":2,"warmed":0,"failed":0}"#

private let limit = Duration.seconds(30)

private let requestsWithProfile: [AgentRequest] = [
    .status, .warm, .refresh, .items(vault: "v1"), .fields(vault: "v1", item: "i1"),
    .add(vault: "v1", item: "i1", field: "f1", name: "API_TOKEN"), .remove(name: "API_TOKEN"),
    .rename(name: "API_TOKEN", newName: "DEPLOY_TOKEN"), .doctor, .vaults, .useProfile, .restoreProfile,
]

private func failure(
    isolation: isolated (any Actor)? = #isolation, _ call: () async throws -> AgentReply
) async -> AgentError? {
    do {
        _ = try await call()
        return nil
    } catch {
        return error as? AgentError
    }
}

// MARK: - Requests

@Test func requestIsOneLineWithOpFieldsAndClientIdentity() async throws {
    let server = try TestSocketServer(replying: done)
    defer { server.stop() }

    _ = try await server.client().send(.add(vault: "v1", item: "i1", field: "f1", name: "API_TOKEN"), timeout: limit)

    #expect(server.lines.count == 1)
    let request = try #require(server.requests.first)
    #expect(Set(request.keys) == [
        "op", "vault", "item", "field", "name", "profile", "client_pid", "client_ppid", "client_pname",
    ])
    #expect(request["op"] as? String == "add")
    #expect(request["vault"] as? String == "v1")
    #expect(request["item"] as? String == "i1")
    #expect(request["field"] as? String == "f1")
    #expect(request["name"] as? String == "API_TOKEN")
    #expect(request["client_pid"] as? Int == Int(getpid()))
    #expect(request["client_ppid"] as? Int == Int(getppid()))
    #expect(request["client_pname"] as? String == "Opload")
}

@Test(arguments: [
    (AgentRequest.remove(name: "API_TOKEN"), "remove", String?.none),
    (.rename(name: "API_TOKEN", newName: "DEPLOY_TOKEN"), "rename", "DEPLOY_TOKEN"),
])
func anEditSendsTheNamesAndTheProfile(_ request: AgentRequest, op: String, newName: String?) async throws {
    let server = try TestSocketServer(replying: done)
    defer { server.stop() }

    _ = try await server.client().send(request, timeout: limit)

    #expect(server.lines.count == 1)
    let sent = try #require(server.requests.first)
    let common: Set = ["op", "name", "profile", "client_pid", "client_ppid", "client_pname"]
    #expect(Set(sent.keys) == (newName == nil ? common : common.union(["new_name"])))
    #expect(sent["op"] as? String == op)
    #expect(sent["name"] as? String == "API_TOKEN")
    #expect(sent["new_name"] as? String == newName)
    #expect(sent["profile"] as? String == server.profile)
}

@Test(arguments: requestsWithProfile)
func requestCarriesTheProfileOfPathsInfo(_ request: AgentRequest) async throws {
    let server = try TestSocketServer(replying: done)
    defer { server.stop() }

    _ = try await server.client().send(request, timeout: limit)

    #expect(server.requests.first?["profile"] as? String == server.profile)
}

@Test(arguments: [
    (AgentRequest.cancel, "cancel"), (.clear(source: .screenLock), "clear"), (.stop, "stop"),
])
func requestWithoutProfile(_ request: AgentRequest, op: String) async throws {
    let server = try TestSocketServer(replying: done)
    defer { server.stop() }

    _ = try await server.client().send(request, timeout: limit)

    let received = try #require(server.requests.first)
    #expect(received["op"] as? String == op)
    #expect(received["profile"] == nil)
    #expect(received["source"] as? String == (op == "clear" ? "screen_lock" : nil))
}

@Test func failingPathsThrowsAndSendsNothing() async throws {
    struct NoPaths: Error {}
    let server = try TestSocketServer(replying: done)
    defer { server.stop() }
    let client = AgentClient(paths: Paths { throw NoPaths() })

    for request in requestsWithProfile + [.stop] {
        await #expect(throws: NoPaths.self) { try await client.send(request, timeout: limit) }
    }
    #expect(server.lines.isEmpty)
}

@Test func theRequestsAndClearSourcesAreTheseOnly() {
    // No default: a new case stops this file from compiling.
    func op(_ request: AgentRequest) -> String {
        switch request {
        case .status: "status"
        case .warm: "warm"
        case .refresh: "refresh"
        case .clear: "clear"
        case .cancel: "cancel"
        case .vaults: "vaults"
        case .items: "items"
        case .fields: "fields"
        case .add: "add"
        case .remove: "remove"
        case .rename: "rename"
        case .useProfile: "use_profile"
        case .restoreProfile: "restore_profile"
        case .doctor: "doctor"
        case .stop: "stop"
        }
    }
    #expect(op(.stop) == "stop")
    #expect(ClearSource.allCases.map(\.rawValue) == ["manual", "screen_lock", "session", "sleep"])
}

@Test func defaultLimits() {
    let quick: [AgentRequest] = [.status, .clear(source: .manual), .cancel, .stop]
    let slow: [AgentRequest] = [
        .warm, .refresh, .vaults, .items(vault: "v"), .fields(vault: "v", item: "i"),
        .add(vault: "v", item: "i", field: "f", name: "N"), .useProfile, .doctor,
    ]
    #expect(quick.allSatisfy { $0.defaultTimeout == .seconds(5) })
    #expect(slow.allSatisfy { $0.defaultTimeout == .seconds(300) })
    // An edit of the profile: longer than the agent's wait for the file's lock.
    let edits: [AgentRequest] = [.remove(name: "N"), .rename(name: "N", newName: "M"), .restoreProfile]
    #expect(edits.allSatisfy { $0.defaultTimeout == .seconds(15) })
}

// MARK: - Replies

@Test func replySplitOverSeveralWritesDecodes() async throws {
    let server = try TestSocketServer { _ in
        .chunks([#"{"ok":true,"pro"#, #"to":2,"warmed":3,"#, #""failed":1}"#])
    }
    defer { server.stop() }

    let reply = try await server.client().send(.warm, timeout: limit)

    #expect(reply.warmed == 3)
    #expect(reply.failed == 1)
}

@Test func replyOf300KBDecodes() async throws {
    let title = String(repeating: "t", count: 300_000)
    let server = try TestSocketServer(
        replying: #"{"ok":true,"proto":2,"warmed":0,"failed":0,"items":[{"id":"i","title":""#
            + title + #"","category":"LOGIN","in_profile":false}]}"#)
    defer { server.stop() }

    let reply = try await server.client().send(.items(vault: "v1"), timeout: limit)

    #expect(reply.items?.first?.title.count == 300_000)
}

@Test func higherProtocolVersionIsAccepted() async throws {
    let server = try TestSocketServer(replying: #"{"ok":true,"proto":3,"warmed":0,"failed":0,"new_key":1}"#)
    defer { server.stop() }

    let reply = try await server.client().send(.status, timeout: limit)

    #expect(reply.proto == 3)
}

// The shapes a version 1 agent sends.
@Test(arguments: [
    #"{"ok":true}"#,
    #"{"ok":true,"warmed":2}"#,
    #"{"error":"unknown op \"clear\""}"#,
    #"{"ok":false,"error":"unknown op \"clear\""}"#,
    #"{"ok":true,"status":{"pid":1,"started_at":"2026-01-01T00:00:00Z","profile":"/p","ttl_seconds":60,"entries":null,"op_bin":"/op","service_account":false,"biometric_unlock":""}}"#,
    #"{"ok":true,"proto":1,"warmed":0,"failed":0}"#,
])
func versionOneReplyIsIncompatible(_ line: String) async throws {
    let server = try TestSocketServer(replying: line)
    defer { server.stop() }
    let client = server.client()

    #expect(await failure { try await client.send(.status, timeout: limit) } == .incompatible)
    #expect(await failure { try await client.send(.clear(source: .manual), timeout: limit) } == .incompatible)
}

@Test func stopAcceptsAReplyWithoutProto() async throws {
    let server = try TestSocketServer(replying: #"{"ok":true}"#)
    defer { server.stop() }

    let reply = try await server.client().send(.stop, timeout: limit)

    #expect(reply.ok)
    #expect(reply.proto == nil)
}

@Test func refusedStopKeepsTheMessage() async throws {
    let server = try TestSocketServer(replying: #"{"ok":false,"error":"no"}"#)
    defer { server.stop() }
    let client = server.client()

    let error = await failure { try await client.send(.stop, timeout: limit) }

    #expect(error == .agent(code: AgentErrorCode(rawValue: ""), message: "no"))
}

@Test(arguments: [
    #"{"ok":false,"proto":2,"error":"sign in","error_code":"not_signed_in","warmed":0,"failed":1}"#,
    #"{"ok":false,"proto":2,"error":"sign in","error_code":"not_signed_in"}"#,
])
func notOkIsTheAgentsCodeAndMessage(_ line: String) async throws {
    let server = try TestSocketServer(replying: line)
    defer { server.stop() }
    let client = server.client()

    let error = await failure { try await client.send(.warm, timeout: limit) }

    #expect(error == .agent(code: .notSignedIn, message: "sign in"))
}

@Test(arguments: ["not json", "[1]", #"{"ok":true,"proto":2}"#, #"{"ok":true,"proto":2,"warm"#])
func undecodableReplyIsBadReply(_ line: String) async throws {
    let server = try TestSocketServer(replying: line)
    defer { server.stop() }
    let client = server.client()

    #expect(await failure { try await client.send(.warm, timeout: limit) } == .badReply)
}

@Test func closeWithoutReplyIsClosed() async throws {
    let server = try TestSocketServer { _ in .close }
    defer { server.stop() }
    let client = server.client()

    #expect(await failure { try await client.send(.status, timeout: limit) } == .closed)
}

// MARK: - Not running

@Test func noSocketFileIsNotRunning() async throws {
    let server = try TestSocketServer(replying: done)
    defer { server.stop() }
    unlink(server.socketPath)
    let client = server.client()

    #expect(await failure { try await client.send(.status, timeout: limit) } == .notRunning)
}

@Test func noRuntimeDirectoryIsNotRunning() async throws {
    let server = try TestSocketServer(replying: done)
    server.stop()
    let client = server.client()

    #expect(await failure { try await client.send(.status, timeout: limit) } == .notRunning)
}

@Test func refusedConnectionIsNotRunning() async throws {
    let server = try TestSocketServer(replying: done)
    defer { server.stop() }
    // A socket file nothing listens on.
    unlink(server.socketPath)
    let descriptor = socket(AF_UNIX, SOCK_STREAM, 0)
    var address = sockaddr_un()
    address.sun_family = sa_family_t(AF_UNIX)
    let path = Array(server.socketPath.utf8)
    withUnsafeMutableBytes(of: &address.sun_path) { $0.copyBytes(from: path) }
    let bound = withUnsafePointer(to: &address) {
        $0.withMemoryRebound(to: sockaddr.self, capacity: 1) {
            bind(descriptor, $0, socklen_t(MemoryLayout<sockaddr_un>.size))
        }
    }
    close(descriptor)
    #expect(bound == 0)
    let client = server.client()

    #expect(await failure { try await client.send(.status, timeout: limit) } == .notRunning)
}

// MARK: - Runtime directory

@Test(arguments: [mode_t(0o750), 0o705, 0o701, 0o720])
func openRuntimeDirectoryIsRefusedBeforeConnecting(_ mode: mode_t) async throws {
    let server = try TestSocketServer(replying: done)
    defer { server.stop() }
    #expect(chmod(server.directory, mode) == 0)
    let client = server.client()

    #expect(await failure { try await client.send(.status, timeout: limit) } == .insecureRuntimeDir)
    #expect(server.lines.isEmpty)
}

@Test(arguments: ["", "/"])
func symlinkedRuntimeDirectoryIsRefused(_ suffix: String) async throws {
    let server = try TestSocketServer(replying: done)
    defer { server.stop() }
    let link = server.directory + ".link"
    #expect(symlink(server.directory, link) == 0)
    defer { unlink(link) }
    var paths = server.paths
    paths.runtimeDir = link + suffix
    paths.socket = link + "/agent.sock"
    let client = AgentClient(paths: Paths { [paths] in paths })

    #expect(await failure { try await client.send(.status, timeout: limit) } == .insecureRuntimeDir)
    #expect(server.lines.isEmpty)
}

@Test func runtimeDirectoryOfAnotherUserIsRefused() async throws {
    // Root's, mode 0700 on every Mac: only its owner keeps it from passing.
    var paths = PathsInfo(
        runtimeDir: "/private/var/audit", socket: "/private/var/audit/agent.sock",
        agentLog: "", profile: "", settings: "", auditDir: "")
    var info = stat()
    #expect(lstat(paths.runtimeDir, &info) == 0)
    #expect(info.st_uid != getuid() && info.st_mode & 0o077 == 0)
    paths.profile = "/nonexistent"
    let client = AgentClient(paths: Paths { [paths] in paths })

    #expect(await failure { try await client.send(.status, timeout: limit) } == .insecureRuntimeDir)
}

@Test(arguments: ["/elsewhere/agent.sock", "/sub/../agent.sock", "/.."])
func socketOutsideTheRuntimeDirectoryIsRefused(_ suffix: String) async throws {
    let server = try TestSocketServer(replying: done)
    defer { server.stop() }
    var paths = server.paths
    paths.socket = server.directory + suffix
    let client = AgentClient(paths: Paths { [paths] in paths })

    #expect(await failure { try await client.send(.status, timeout: limit) } == .insecureRuntimeDir)
    #expect(server.lines.isEmpty)
}

@Test func tooLongSocketPathIsUnreachable() async throws {
    let server = try TestSocketServer(replying: done)
    defer { server.stop() }
    var paths = server.paths
    paths.socket = server.directory + "/" + String(repeating: "s", count: 120)
    let client = AgentClient(paths: Paths { [paths] in paths })

    let error = await failure { try await client.send(.status, timeout: limit) }

    guard case .unreachable = error else {
        Issue.record("expected unreachable, got \(String(describing: error))")
        return
    }
}

// MARK: - Time limit

/// Waits for the server to see the client's side close: the worker has returned.
private func expectHangup(_ server: TestSocketServer) async throws {
    for _ in 0..<3000 where server.hangups == 0 {
        try await Task.sleep(for: .milliseconds(10))
    }
    #expect(server.hangups == 1)
}

@Test @MainActor func silentServerTimesOutWithoutBlockingTheMainActor() async throws {
    let server = try TestSocketServer { _ in .stall("") }
    defer { server.stop() }
    let client = server.client()
    var order: [String] = []
    let clock = ContinuousClock()
    let start = clock.now

    // Both are queued on the main actor, the call first. Without its own limit, a load may take five minutes.
    let call = Task { @MainActor in
        let error = await failure { try await client.send(.warm, timeout: .milliseconds(400)) }
        order.append("call")
        return error
    }
    let other = Task { @MainActor in order.append("other") }
    await other.value
    let error = await call.value

    #expect(order == ["other", "call"])
    #expect(error == .timeout)
    #expect(clock.now - start >= .milliseconds(400))
    #expect(clock.now - start < .seconds(30))
    try await expectHangup(server)
}

@Test(arguments: [TestSocketServer.Reply.stall(#"{"ok":true,"#), .drip])
func unfinishedReplyTimesOut(_ reply: TestSocketServer.Reply) async throws {
    let server = try TestSocketServer { _ in reply }
    defer { server.stop() }
    let client = server.client()
    let clock = ContinuousClock()
    let start = clock.now

    #expect(await failure { try await client.send(.warm, timeout: .milliseconds(300)) } == .timeout)

    #expect(clock.now - start < .seconds(30))
    try await expectHangup(server)
}

// MARK: - Hardening

@Test func replyLongerThanTheCapIsBadReplyAndHangsUp() async throws {
    let endless = String(repeating: "x", count: 200_000)
    let server = try TestSocketServer { _ in .stall(endless) }
    defer { server.stop() }
    let paths = server.paths
    let client = AgentClient(paths: Paths { paths }, maxReplyBytes: 64 * 1024)

    #expect(await failure { try await client.send(.status, timeout: .seconds(30)) } == .badReply)
    try await expectHangup(server)
}

@Test func theReplyCapIs16MB() {
    #expect(AgentClient.maxReplyBytes == 16 * 1024 * 1024)
}

/// A request far larger than the socket's buffer is still being written when the
/// server closes, so the write meets a closed peer. Without SO_NOSIGPIPE the
/// SIGPIPE would end the test process.
@Test func writeToAClosedConnectionIsATypedError() async throws {
    let server = try TestSocketServer(readsRequests: false) { _ in .close }
    defer { server.stop() }
    let client = server.client()
    let name = String(repeating: "N", count: 4_000_000)

    let error = await failure {
        try await client.send(.add(vault: "v", item: "i", field: "f", name: name), timeout: limit)
    }

    #expect(error == .closed)
}

@Test @MainActor func theBlockingExchangeRunsOnTheClientsQueue() async throws {
    let server = try TestSocketServer(replying: done)
    defer { server.stop() }
    let paths = server.paths
    let seen = Mutex<[String]>([])
    let client = AgentClient(paths: Paths { paths }, maxReplyBytes: AgentClient.maxReplyBytes) {
        let label = String(cString: __dispatch_queue_get_label(nil))
        let main = Thread.isMainThread
        seen.withLock { $0.append(main ? "main thread" : label) }
    }

    _ = try await client.send(.status, timeout: limit)

    #expect(seen.withLock { $0 } == ["opload.agent-client"])
}

/// A runtime directory of its own whose `agent.sock` `make` puts there.
@Test(arguments: ["symlink", "file"])
func socketThatIsNoSocketIsRefused(_ kind: String) async throws {
    let server = try TestSocketServer(replying: done)
    defer { server.stop() }
    let target = try TestSocketServer(replying: done)
    defer { target.stop() }
    unlink(server.socketPath)
    if kind == "symlink" {
        #expect(symlink(target.socketPath, server.socketPath) == 0)
    } else {
        #expect(FileManager.default.createFile(atPath: server.socketPath, contents: nil))
    }
    let client = server.client()

    #expect(await failure { try await client.send(.status, timeout: limit) } == .insecureRuntimeDir)
    #expect(target.lines.isEmpty)
}
