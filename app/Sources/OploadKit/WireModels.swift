// The agent's JSON, as agent.go, wire.go and audit.go write it. A property is
// optional only where the Go field has `omitempty`; ContractTests.swift holds
// these models against the goldens in testdata/wire. Secrets (`value`,
// `values`) have no property: the app never decodes one.
import Foundation

/// The `error_code` of a failure. Clients branch on it; a code this build does
/// not know still decodes.
public struct AgentErrorCode: RawRepresentable, Codable, Sendable, Hashable {
    public var rawValue: String

    public init(rawValue: String) {
        self.rawValue = rawValue
    }

    public static let notSignedIn = Self(rawValue: "not_signed_in")
    public static let timeout = Self(rawValue: "timeout")
    public static let noProfile = Self(rawValue: "no_profile")
    public static let badProfile = Self(rawValue: "bad_profile")
    public static let emptyProfile = Self(rawValue: "empty_profile")
    public static let unknownOp = Self(rawValue: "unknown_op")
    public static let unknownName = Self(rawValue: "unknown_name")
    public static let opFailed = Self(rawValue: "op_failed")
    public static let appMissing = Self(rawValue: "app_missing")
    public static let appUnreachable = Self(rawValue: "app_unreachable")
    public static let noAccount = Self(rawValue: "no_account")
    public static let promptOpen = Self(rawValue: "prompt_open")
    public static let badSettings = Self(rawValue: "bad_settings")
    public static let cleared = Self(rawValue: "cleared")
    public static let cancelled = Self(rawValue: "cancelled")
    public static let badRequest = Self(rawValue: "bad_request")
    public static let nameTaken = Self(rawValue: "name_taken")
    public static let `internal` = Self(rawValue: "internal")
    public static let locked = Self(rawValue: "locked")
    public static let lockWatchUnavailable = Self(rawValue: "lock_watch_unavailable")
    public static let startFailed = Self(rawValue: "start_failed")
    public static let profileChanged = Self(rawValue: "profile_changed")
    public static let otherProfile = Self(rawValue: "other_profile")
    public static let notConfirmed = Self(rawValue: "not_confirmed")
}

/// Reads the timestamps of the wire, which the models keep as strings.
public enum RFC3339 {
    /// The instant `text` names, or nil when it is no RFC 3339 timestamp.
    public static func date(from text: String) -> Date? {
        (try? Date.ISO8601FormatStyle().parse(text))
            ?? (try? Date.ISO8601FormatStyle(includingFractionalSeconds: true).parse(text))
    }
}

/// One reply of the agent.
public struct AgentReply: Codable, Sendable, Equatable {
    public var ok: Bool
    /// Nil from a version 1 agent.
    public var proto: Int?
    public var warmed: Int
    public var failed: Int
    public var error: String?
    public var errorCode: AgentErrorCode?
    public var errors: [String: String]?
    public var errorCodes: [String: AgentErrorCode]?
    public var status: AgentStatus?
    public var cleared: Int?
    public var ignored: String?
    /// Only for `cancel`: whether a request was there that it ended.
    public var cancelled: Bool?
    public var vaults: [VaultInfo]?
    public var items: [ItemInfo]?
    public var fields: [FieldInfo]?
    public var suggestedName: String?
    public var name: String?
    public var added: Bool?
    public var removed: Bool?
    public var renamed: Bool?
    public var checks: [DoctorCheck]?

    enum CodingKeys: String, CodingKey {
        case ok, proto, warmed, failed, error, errors, status, cleared, ignored, cancelled
        case vaults, items, fields, name, added, removed, renamed, checks
        case errorCode = "error_code"
        case errorCodes = "error_codes"
        case suggestedName = "suggested_name"
    }
}

public struct AgentStatus: Codable, Sendable, Equatable {
    public var pid: Int
    public var startedAt: String
    public var profile: String
    public var ttlSeconds: Int
    public var entries: [EntryStatus]
    public var auditDir: String
    public var opAccount: String
    public var clearOn: String
    public var lockWatch: String
    public var profileError: String?
    public var profileErrorCode: AgentErrorCode?
    public var fetching: Fetching?
    /// How many values the agent holds, of every profile. Nil from an older agent.
    public var cachedValues: Int?
    /// An abandoned call to 1Password is still out. Nil from an older agent.
    public var promptOpen: Bool?
    /// How the profile file differs from the list the agent keeps.
    public var profileChange: ProfileChange?

    enum CodingKeys: String, CodingKey {
        case pid, profile, entries, fetching
        case startedAt = "started_at"
        case ttlSeconds = "ttl_seconds"
        case auditDir = "audit_dir"
        case opAccount = "op_account"
        case clearOn = "clear_on"
        case lockWatch = "lock_watch"
        case profileError = "profile_error"
        case profileErrorCode = "profile_error_code"
        case cachedValues = "cached_values"
        case promptOpen = "prompt_open"
        case profileChange = "profile_change"
    }
}

/// What somebody else changed in the profile file, by the names of the entries.
/// The agent does not use it.
public struct ProfileChange: Codable, Sendable, Equatable {
    public var added: [String]?
    public var removed: [String]?
    /// Another secret under the same name.
    public var changed: [String]?
    /// `use_profile` can take the file over.
    public var usable: Bool

    enum CodingKeys: String, CodingKey {
        case added, removed, changed, usable
    }
}

/// One profile entry in the status.
public struct EntryStatus: Codable, Sendable, Equatable {
    public var name: String
    public var fresh: Bool
    public var vault: String
    public var cachedAt: String?
    public var title: String?
    public var expiresAt: String?
    public var lastError: String?
    public var lastErrorCode: AgentErrorCode?
    public var lastErrorAt: String?

    enum CodingKeys: String, CodingKey {
        case name, fresh, vault, title
        case cachedAt = "cached_at"
        case expiresAt = "expires_at"
        case lastError = "last_error"
        case lastErrorCode = "last_error_code"
        case lastErrorAt = "last_error_at"
    }
}

/// The batch for which the agent is waiting for 1Password, or the question to the
/// user it is waiting for.
public struct Fetching: Codable, Sendable, Equatable {
    /// macOS asks for Touch ID or the password; 1Password has no part in it.
    public var isConfirmation: Bool { kind == "confirm" }

    public var since: String
    public var kind: String
    public var actor: String?
    public var via: String?

    enum CodingKeys: String, CodingKey {
        case since, kind, actor, via
    }
}

public struct VaultInfo: Codable, Sendable, Equatable {
    public var id: String
    public var name: String

    enum CodingKeys: String, CodingKey {
        case id, name
    }
}

public struct ItemInfo: Codable, Sendable, Equatable {
    public var id: String
    public var title: String
    public var category: String
    public var inProfile: Bool

    enum CodingKeys: String, CodingKey {
        case id, title, category
        case inProfile = "in_profile"
    }
}

public struct FieldInfo: Codable, Sendable, Equatable {
    public var id: String
    public var label: String
    public var section: String
    public var sectionID: String?
    public var type: String
    public var suggested: Bool
    public var cacheable: Bool

    enum CodingKeys: String, CodingKey {
        case id, label, section, type, suggested, cacheable
        case sectionID = "section_id"
    }
}

public struct DoctorCheck: Codable, Sendable, Equatable {
    public var id: String
    public var status: String
    public var detail: String

    enum CodingKeys: String, CodingKey {
        case id, status, detail
    }
}

/// One line of the audit log.
public struct AuditEntry: Codable, Sendable, Equatable {
    public var v: Int
    public var ts: String
    public var pid: Int
    public var ppid: Int
    public var pname: String
    public var user: String
    public var mode: String
    public var vault: String?
    public var item: String?
    public var itemID: String?
    public var cached: Bool?
    public var error: String?
    public var source: String?
    public var cleared: Int?
    /// Whether a `cancel` found a request to end.
    public var cancelled: Bool?
    public var actor: String?
    public var via: String?
    public var context: String?
    public var trace: String?
    /// An `add` that found the entry there and wrote nothing.
    public var existing: Bool?
    /// A `remove` that deleted the entry.
    public var removed: Bool?
    /// A `rename` that changed the name.
    public var renamed: Bool?
    /// The name a `rename` was asked to change.
    public var oldName: String?
    /// What was changed in the profile file outside opload.
    public var change: String?

    enum CodingKeys: String, CodingKey {
        case v, ts, pid, ppid, pname, user, mode, vault, item, cached, error, source, cleared, cancelled
        case actor, via, context, trace, existing, removed, renamed, change
        case itemID = "item_id"
        case oldName = "old_name"
    }
}
