// The contract between the agent's JSON (Go) and the app's models (Swift).
//
// Every golden in cli/testdata/wire is decoded into its model, encoded again and
// compared: the same keys, the same value types. So a field that is missing,
// renamed, retyped or unknown to the model fails here. Only this test is strict;
// the app ignores unknown fields.
//
// The other direction is here too: codes.json lists the codes Go sends, and
// each req_<op>.json is a request as Go reads it.
import Foundation
import Testing

import OploadKit

// MARK: - Goldens

private let goldenDirectory = URL(filePath: #filePath)
    .deletingLastPathComponent()
    .appending(path: "../../../cli/testdata/wire")
    .standardizedFileURL

private let goldenFiles: [String] =
    ((try? FileManager.default.contentsOfDirectory(atPath: goldenDirectory.path(percentEncoded: false))) ?? [])
    .filter { !$0.hasPrefix(".") }
    .sorted()

/// The goldens that hold something the app reads: not the code list, not the requests.
private let goldenNames = goldenFiles.filter { $0 != "codes.json" && !$0.hasPrefix("req_") }

/// The model a golden decodes into, by its file name; nil for a name that maps to none.
private func model(for file: String) -> (any Codable.Type)? {
    guard file.hasSuffix(".json") else { return nil }
    if file.hasPrefix("audit_") { return AuditEntry.self }
    if file.hasPrefix("paths") { return PathsInfo.self }
    if file.hasPrefix("start_") { return StartResult.self }
    return AgentReply.self
}

private func golden(_ file: String) throws -> JSON {
    try JSON(Data(contentsOf: goldenDirectory.appending(path: file)))
}

// MARK: - JSON trees

private enum JSON: Codable, Equatable {
    case object([String: JSON])
    case array([JSON])
    case string(String)
    case number(Double)
    case bool(Bool)
    case null

    init(_ data: Data) throws {
        self = try JSONDecoder().decode(JSON.self, from: data)
    }

    init(_ literal: String) throws {
        try self.init(Data(literal.utf8))
    }

    init(from decoder: any Decoder) throws {
        let container = try decoder.singleValueContainer()
        if container.decodeNil() {
            self = .null
        } else if let value = try? container.decode(Bool.self) {
            self = .bool(value)
        } else if let value = try? container.decode(Double.self) {
            self = .number(value)
        } else if let value = try? container.decode(String.self) {
            self = .string(value)
        } else if let value = try? container.decode([JSON].self) {
            self = .array(value)
        } else {
            self = .object(try container.decode([String: JSON].self))
        }
    }

    func encode(to encoder: any Encoder) throws {
        var container = encoder.singleValueContainer()
        switch self {
        case .object(let value): try container.encode(value)
        case .array(let value): try container.encode(value)
        case .string(let value): try container.encode(value)
        case .number(let value): try container.encode(value)
        case .bool(let value): try container.encode(value)
        case .null: try container.encodeNil()
        }
    }

    var data: Data {
        get throws { try JSONEncoder().encode(self) }
    }

    var typeName: String {
        switch self {
        case .object: "object"
        case .array: "array"
        case .string: "string"
        case .number: "number"
        case .bool: "bool"
        case .null: "null"
        }
    }

    /// Applies `change` to the object at `path`; a segment ending in `[]` means
    /// every element of that array. Does nothing where the path does not exist.
    func changing(_ path: some Collection<String>, _ change: (inout [String: JSON]) -> Void) -> JSON {
        guard case .object(var object) = self else { return self }
        guard let segment = path.first else {
            change(&object)
            return .object(object)
        }
        let rest = path.dropFirst()
        if segment.hasSuffix("[]") {
            let key = String(segment.dropLast(2))
            if case .array(let elements) = object[key] {
                object[key] = .array(elements.map { $0.changing(rest, change) })
            }
        } else if let child = object[segment] {
            object[segment] = child.changing(rest, change)
        }
        return .object(object)
    }
}

/// Differences in keys and value types between what Go sent and what the model wrote back.
private func differences(_ sent: JSON, _ written: JSON, at path: String = "") -> [String] {
    switch (sent, written) {
    case (.object(let sent), .object(let written)):
        return Set(sent.keys).union(written.keys).sorted().flatMap { key -> [String] in
            let child = path.isEmpty ? key : "\(path).\(key)"
            guard let was = sent[key] else { return ["\(child): missing from the JSON, written by the model"] }
            guard let now = written[key] else { return ["\(child): unexpected field, no property in the model"] }
            return differences(was, now, at: child)
        }
    case (.array(let sent), .array(let written)) where sent.count == written.count:
        return zip(sent, written).enumerated().flatMap { index, pair in
            differences(pair.0, pair.1, at: "\(path)[\(index)]")
        }
    default:
        if sent.typeName == written.typeName, sent.typeName != "array" { return [] }
        return ["\(path): \(sent.typeName) in the JSON, \(written.typeName) from the model"]
    }
}

private func describe(_ error: DecodingError) -> String {
    func path(_ keys: [any CodingKey]) -> String {
        keys.reduce(into: "") { path, key in
            if let index = key.intValue {
                path += "[\(index)]"
            } else {
                path += path.isEmpty ? key.stringValue : ".\(key.stringValue)"
            }
        }
    }
    switch error {
    case .keyNotFound(let key, let context):
        return "\(path(context.codingPath + [key])): missing field"
    case .typeMismatch(_, let context), .valueNotFound(_, let context), .dataCorrupted(let context):
        return "\(path(context.codingPath)): \(context.debugDescription)"
    @unknown default:
        return "\(error)"
    }
}

// MARK: - The check

private func roundTrip(_ json: JSON, _ type: any Codable.Type) throws -> JSON {
    let decoded = try JSONDecoder().decode(type, from: json.data)
    return try JSON(JSONEncoder().encode(decoded))
}

/// Every way `json`, read as `file`, breaks the contract; empty when it holds.
private func violations(_ file: String, _ json: JSON) throws -> [String] {
    guard let type = model(for: file) else { return ["\(file): no model for this file name"] }
    var json = json
    var found: [String] = []
    if type == AgentReply.self {
        // Secrets: the app never decodes them.
        json = json.changing([]) { $0["value"] = nil; $0["values"] = nil }
        if case .object(let reply) = json, reply["proto"] == nil {
            found.append("proto: missing field")
        }
    }
    do {
        found += differences(json, try roundTrip(json, type))
    } catch let error as DecodingError {
        found.append(describe(error))
    }
    return found.map { "\(file): \($0)" }
}

// MARK: - Goldens against the models

@Test func goldenDirectoryHasFiles() {
    #expect(!goldenNames.isEmpty, "no goldens in \(goldenDirectory.path(percentEncoded: false))")
}

@Test(arguments: goldenNames)
func goldenMatchesItsModel(file: String) throws {
    print("contract: \(file)")
    for violation in try violations(file, golden(file)) {
        Issue.record(Comment(rawValue: violation))
    }
}

@Test func fileNamesMapToModels() {
    #expect(model(for: "audit_get.json") == AuditEntry.self)
    #expect(model(for: "paths.json") == PathsInfo.self)
    #expect(model(for: "start_ok.json") == StartResult.self)
    #expect(model(for: "warm_ok.json") == AgentReply.self)
    #expect(model(for: "audit.jsonl") == nil)
}

// MARK: - The check notices drift

private let fullReply = "full_response.json"

@Test func renamedKeyFails() throws {
    let edited = try golden(fullReply).changing(["status"]) {
        $0["ttl_secs"] = $0.removeValue(forKey: "ttl_seconds")
    }
    #expect(try violations(fullReply, edited) == ["\(fullReply): status.ttl_seconds: missing field"])
}

@Test func renamedOptionalKeyFails() throws {
    let edited = try golden(fullReply).changing(["status", "entries[]"]) {
        $0["cached"] = $0.removeValue(forKey: "cached_at")
    }
    #expect(try violations(fullReply, edited)
        == ["\(fullReply): status.entries[0].cached: unexpected field, no property in the model"])
}

@Test func numberTurnedStringFails() throws {
    let edited = try golden(fullReply).changing(["status"]) { $0["ttl_seconds"] = .string("1") }
    let found = try violations(fullReply, edited)
    #expect(found.count == 1)
    #expect(found.first?.hasPrefix("\(fullReply): status.ttl_seconds: ") == true)
}

@Test func addedKeyFails() throws {
    let edited = try golden(fullReply).changing(["status"]) { $0["added_later"] = .bool(true) }
    #expect(try violations(fullReply, edited)
        == ["\(fullReply): status.added_later: unexpected field, no property in the model"])
}

@Test func addedKeyDecodesInTheApp() throws {
    let edited = try golden(fullReply).changing(["status"]) { $0["added_later"] = .bool(true) }
    let reply = try JSONDecoder().decode(AgentReply.self, from: edited.data)
    #expect(reply.status?.pid == 4242)
}

@Test func replyWithoutProtoFails() throws {
    let edited = try golden("warm_ok.json").changing([]) { $0["proto"] = nil }
    #expect(try violations("warm_ok.json", edited) == ["warm_ok.json: proto: missing field"])
}

@Test(arguments: ["ttl_seconds", "audit_dir", "op_account", "clear_on", "lock_watch"])
func missingStatusFieldFails(key: String) throws {
    let edited = try golden(fullReply).changing(["status"]) { $0[key] = nil }
    #expect(try violations(fullReply, edited) == ["\(fullReply): status.\(key): missing field"])
}

@Test func missingVaultOfAnEntryFails() throws {
    let edited = try golden(fullReply).changing(["status", "entries[]"]) { $0["vault"] = nil }
    #expect(try violations(fullReply, edited) == ["\(fullReply): status.entries[0].vault: missing field"])
}

// A status reply with every field, and an entry with only the ones always sent.
@Test func completeStatusReplyPasses() throws {
    let reply = """
        {"ok": true, "proto": 2, "warmed": 0, "failed": 0, "status": {
          "pid": 1, "started_at": "2026-01-02T03:04:05Z", "profile": "/p", "ttl_seconds": 60,
          "audit_dir": "/a", "op_account": "acme", "clear_on": "lock", "lock_watch": "active",
          "profile_error": "bad line", "profile_error_code": "bad_profile",
          "fetching": {"since": "2026-01-02T03:04:05Z", "kind": "load", "actor": "you", "via": "zsh"},
          "entries": [
            {"name": "A", "fresh": true, "vault": "Work", "cached_at": "2026-01-02T03:04:05Z",
             "title": "Token", "expires_at": "2026-01-02T04:04:05Z", "last_error": "no such item",
             "last_error_code": "op_failed", "last_error_at": "2026-01-02T03:04:05Z"},
            {"name": "B", "fresh": false, "vault": ""}
          ]}}
        """
    #expect(try violations("status_complete.json", JSON(reply)) == [])
}

// MARK: - Every field of every model

/// Names of the stored properties of `model` that are nil.
private func unsetProperties(_ model: Any) -> [String] {
    Mirror(reflecting: model).children.compactMap { child in
        let value = Mirror(reflecting: child.value)
        return value.displayStyle == .optional && value.children.isEmpty ? child.label : nil
    }
}

/// Paths of the properties, nested models included, that are nil in `value`.
private func unsetPaths(_ value: Any, at path: String = "") -> [String] {
    let mirror = Mirror(reflecting: value)
    switch mirror.displayStyle {
    case .optional:
        return mirror.children.first.map { unsetPaths($0.value, at: path) } ?? [path]
    case .collection:
        return mirror.children.flatMap { unsetPaths($0.value, at: path + "[]") }
    case .struct:
        return mirror.children.flatMap { child in
            unsetPaths(child.value, at: path.isEmpty ? child.label ?? "" : "\(path).\(child.label ?? "")")
        }
    default:
        return []
    }
}

/// Go sets every field in this golden. One that it dropped, or that left with
/// `omitempty`, would otherwise go unnoticed: the model would read nil.
@Test func fullReplySetsEveryProperty() throws {
    let reply = try JSONDecoder().decode(AgentReply.self, from: golden(fullReply).data)
    #expect(unsetPaths(reply).isEmpty)

    let edited = try golden(fullReply).changing(["status", "entries[]"]) { $0["title"] = nil }
    #expect(try unsetPaths(JSONDecoder().decode(AgentReply.self, from: edited.data)).contains("status.entries[].title"))
}

/// Decodes `literal`, which names every field of the model, and requires that
/// each field has a property, each property was set, and no secret was taken.
@discardableResult
private func decodesEveryField<Model: Codable>(_ type: Model.Type, _ literal: String) throws -> Model {
    let decoded = try JSONDecoder().decode(type, from: Data(literal.utf8))
    #expect(unsetProperties(decoded) == [])

    // `value` and `values` in the literal stand for secrets: nothing may keep them.
    let written = try JSON(JSONEncoder().encode(decoded))
    let sent = try JSON(literal).changing([]) { $0["value"] = nil; $0["values"] = nil }
    #expect(differences(sent, written) == [])
    return decoded
}

private let secrets = #""value": "SECRET", "values": {"A": "SECRET"}"#

@Test func agentReplyHasEveryField() throws {
    let reply = try decodesEveryField(AgentReply.self, """
        {"ok": false, "proto": 2, "warmed": 1, "failed": 2, "error": "e", "error_code": "locked",
         "errors": {"A": "e"}, "error_codes": {"A": "timeout"},
         "status": {"pid": 1, "started_at": "s", "profile": "p", "ttl_seconds": 1, "entries": [],
                    "audit_dir": "a",
                    "op_account": "c", "clear_on": "off", "lock_watch": "inactive", "prompt_open": true},
         "cleared": 3, "ignored": "i", "cancelled": true,
         "vaults": [{"id": "v", "name": "n"}], "items": [], "fields": [],
         "suggested_name": "S", "name": "N", "added": true, "removed": true, "renamed": false,
         "checks": [{"id": "c", "status": "ok", "detail": "d"}], \(secrets)}
        """)
    #expect(reply.errorCode == .locked)
    #expect(reply.errorCodes == ["A": .timeout])
}

@Test func agentStatusHasEveryField() throws {
    try decodesEveryField(AgentStatus.self, """
        {"pid": 1, "started_at": "s", "profile": "p", "ttl_seconds": 1,
         "entries": [{"name": "A", "fresh": true, "vault": "v"}],
         "audit_dir": "a", "op_account": "c", "clear_on": "off",
         "lock_watch": "inactive", "cached_values": 0, "prompt_open": false, "profile_error": "e", "profile_error_code": "no_profile",
         "fetching": {"since": "s", "kind": "load"}, "profile_change": {"usable": false}, \(secrets)}
        """)
}

@Test func profileChangeHasEveryField() throws {
    try decodesEveryField(ProfileChange.self, """
        {"added": ["A"], "removed": ["B"], "changed": ["C"], "usable": true}
        """)
}

@Test func entryStatusHasEveryField() throws {
    try decodesEveryField(EntryStatus.self, """
        {"name": "A", "fresh": true, "vault": "v", "cached_at": "c", "title": "t", "expires_at": "x",
         "last_error": "e", "last_error_code": "op_failed", "last_error_at": "a", \(secrets)}
        """)
}

@Test func fetchingHasEveryField() throws {
    try decodesEveryField(Fetching.self, #"{"since": "s", "kind": "load", "actor": "a", "via": "v"}"#)
}

@Test func vaultInfoHasEveryField() throws {
    try decodesEveryField(VaultInfo.self, #"{"id": "i", "name": "n", \#(secrets)}"#)
}

@Test func itemInfoHasEveryField() throws {
    try decodesEveryField(ItemInfo.self, """
        {"id": "i", "title": "t", "category": "c", "in_profile": true, \(secrets)}
        """)
}

@Test func fieldInfoHasEveryField() throws {
    try decodesEveryField(FieldInfo.self, """
        {"id": "i", "label": "l", "section": "s", "section_id": "d", "type": "t", "suggested": true, "cacheable": false,
         \(secrets)}
        """)
}

@Test func doctorCheckHasEveryField() throws {
    try decodesEveryField(DoctorCheck.self, #"{"id": "i", "status": "warn", "detail": "d"}"#)
}

@Test func auditEntryHasEveryField() throws {
    try decodesEveryField(AuditEntry.self, """
        {"v": 1, "ts": "t", "pid": 2, "ppid": 3, "pname": "p", "user": "u", "mode": "get", "vault": "v",
         "item": "i", "item_id": "d", "cached": false, "error": "e", "source": "manual", "cleared": 4,
         "cancelled": false,
         "actor": "a", "via": "w", "context": "c", "trace": "r", "existing": true, "removed": true,
         "renamed": true, "old_name": "o", "change": "h", \(secrets)}
        """)
}

@Test func pathsInfoHasEveryField() throws {
    try decodesEveryField(PathsInfo.self, """
        {"runtime_dir": "r", "socket": "s", "agent_log": "l", "profile": "p", "settings": "c",
         "audit_dir": "a"}
        """)
}

@Test func startResultHasEveryField() throws {
    try decodesEveryField(StartResult.self, """
        {"ok": false, "pid": 1, "method": "m", "proto": 2, "error_code": "start_failed", "error": "e",
         "log": "l"}
        """)
}

// MARK: - Codes and timestamps

private struct WireCodes: Decodable {
    var errorCodes: [String]
    var startCodes: [String]

    enum CodingKeys: String, CodingKey {
        case errorCodes = "error_codes"
        case startCodes = "start_codes"
    }
}

/// The raw values of the constants of `AgentErrorCode`, read from the sources:
/// Swift cannot list the static properties of a type. So every constant has to
/// be a `public static let` line in the type itself, and this fails for an
/// extension of the type and for a code literal anywhere else.
private func declaredErrorCodes() throws -> Set<String> {
    let sources = URL(filePath: #filePath)
        .deletingLastPathComponent()
        .appending(path: "../../Sources")
        .standardizedFileURL
    let files = try #require(FileManager.default.enumerator(at: sources, includingPropertiesForKeys: nil))
    var text = try files.compactMap { $0 as? URL }
        .filter { $0.pathExtension == "swift" }
        .map { try String(contentsOf: $0, encoding: .utf8) }
        .joined(separator: "\n")
    let definition = try #require(text.firstRange(of: #/(?m)^public struct AgentErrorCode\b[\s\S]*?\n\}/#))
    let type = String(text[definition])
    text.removeSubrange(definition)
    // Booleans first: a failed #expect would print all of the sources.
    let extended = text.contains(#/\bextension\s+(?:\w+\.)?AgentErrorCode\b/#)
    let literal = text.contains(#/AgentErrorCode(?:\.init)?\(rawValue:\s*"[^"]+"/#)
    #expect(!extended, "an extension of AgentErrorCode")
    #expect(!literal, "a code literal outside the type")
    let constant = #/(?m)^ *public static let `?\w+`? = Self\(rawValue: "([^"]+)"\)/#
    // A constant written another way would be missed, so there must be none.
    #expect(type.matches(of: #/\bstatic\b/#).count == type.matches(of: constant).count)
    return Set(type.matches(of: constant).map { String($0.output.1) })
}

@Test func errorCodesMatchTheAgent() throws {
    let wire = try JSONDecoder().decode(WireCodes.self, from: golden("codes.json").data)
    let app = try declaredErrorCodes()
    #expect(Set(wire.errorCodes).subtracting(app) == [], "error codes of Go without a constant")
    #expect(Set(wire.startCodes).subtracting(app) == [], "start codes of Go without a constant")
    #expect(app.subtracting(wire.errorCodes + wire.startCodes) == [], "constants that Go does not list")
}

@Test func unknownErrorCodeDecodes() throws {
    let result = try JSONDecoder().decode(StartResult.self, from: Data(#"{"ok": false, "error_code": "x"}"#.utf8))
    #expect(result.errorCode == AgentErrorCode(rawValue: "x"))
}

@Test(arguments: [
    ("2026-01-02T03:04:05Z", 1_767_323_045.0),
    ("2026-01-02T04:04:05+01:00", 1_767_323_045.0),
    ("2026-01-02T03:04:05.5Z", 1_767_323_045.5),
])
func timestampParses(text: String, seconds: Double) throws {
    let date = try #require(RFC3339.date(from: text))
    #expect(abs(date.timeIntervalSince1970 - seconds) < 0.001)
}

@Test(arguments: ["x", "", "2026-01-02"])
func nonTimestampIsNil(text: String) {
    #expect(RFC3339.date(from: text) == nil)
}

// MARK: - Requests

/// The operations the app can send, one golden each. The switch is exhaustive,
/// so a new request does not compile until it has an operation and so an
/// example and a golden.
private enum Operation: String, CaseIterable {
    case status, warm, refresh, clear, cancel, vaults, items, fields, add, remove, rename, doctor, stop
    case useProfile = "use_profile"
    case restoreProfile = "restore_profile"

    init(_ request: AgentRequest) {
        switch request {
        case .status: self = .status
        case .warm: self = .warm
        case .refresh: self = .refresh
        case .clear: self = .clear
        case .cancel: self = .cancel
        case .vaults: self = .vaults
        case .items: self = .items
        case .fields: self = .fields
        case .add: self = .add
        case .remove: self = .remove
        case .rename: self = .rename
        case .useProfile: self = .useProfile
        case .restoreProfile: self = .restoreProfile
        case .doctor: self = .doctor
        case .stop: self = .stop
        }
    }

    /// With the values of TestWire_RequestGoldens.
    var example: AgentRequest {
        switch self {
        case .status: .status
        case .warm: .warm
        case .refresh: .refresh
        case .clear: .clear(source: .manual)
        case .cancel: .cancel
        case .vaults: .vaults
        case .items: .items(vault: "vlt1")
        case .fields: .fields(vault: "vlt1", item: "itm1")
        case .add: .add(vault: "vlt1", item: "itm1", field: "fld1", name: "GITLAB_TOKEN")
        case .remove: .remove(name: "GITLAB_TOKEN")
        case .rename: .rename(name: "GITLAB_TOKEN", newName: "DEPLOY_TOKEN")
        case .useProfile: .useProfile
        case .restoreProfile: .restoreProfile
        case .doctor: .doctor
        case .stop: .stop
        }
    }
}

/// The line `AgentClient` puts on the socket for `request`.
private func sentLine(_ request: AgentRequest) async throws -> JSON {
    let server = try TestSocketServer(replying: #"{"ok":true,"proto":2,"warmed":0,"failed":0}"#)
    defer { server.stop() }
    var paths = server.paths
    paths.profile = "/Users/example/.config/opload/profile.env"
    _ = try await AgentClient(paths: Paths { [paths] in paths }).send(request)
    return try JSON(#require(server.lines.first))
}

@Test(arguments: Operation.allCases)
private func requestMatchesItsGolden(operation: Operation) async throws {
    #expect(Operation(operation.example) == operation)
    var sent = try await sentLine(operation.example)
    // The process ids are this run's; the golden has fixed ones.
    sent = sent.changing([]) {
        #expect($0["client_pid"] == .number(Double(getpid())))
        #expect($0["client_ppid"] == .number(Double(getppid())))
        $0["client_pid"] = .number(4343)
        $0["client_ppid"] = .number(4300)
    }
    let expected = try golden("req_\(operation.rawValue).json")
    #expect(sent == expected)
}

@Test func everyRequestGoldenHasARequest() {
    let requests = goldenFiles.filter { $0.hasPrefix("req_") }
    #expect(requests == Operation.allCases.map { "req_\($0.rawValue).json" }.sorted())
}

/// What goes over the socket, so that no request can turn into one that the
/// agent answers with a secret (`get`, `export`).
@Test func theAppSendsOnlyTheseOperations() async throws {
    var sent: [String] = []
    for operation in Operation.allCases {
        guard case .object(let line) = try await sentLine(operation.example), case .string(let op) = line["op"]
        else {
            Issue.record("\(operation): no op")
            continue
        }
        sent.append(op)
    }
    #expect(
        sent == [
            "status", "warm", "refresh", "clear", "cancel", "vaults", "items", "fields", "add", "remove", "rename", "doctor",
            "stop", "use_profile", "restore_profile",
        ])
}
