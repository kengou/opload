// The audit log screen and the detail of one entry: what is listed and every
// text of it. The time is `now`, the time zone is the audit snapshot's.
// Filtering builds no text; a row's texts are made when the row is shown.
import Foundation

public struct AuditModel: Sendable {
    public enum Filter: String, CaseIterable, Sendable {
        case all, reads, loaded, failed

        public var label: String { rawValue.capitalized }
    }

    /// What became of a request, for its colour. The text says it too.
    public enum Tone: Sendable {
        case memory, failed, untraced, plain
    }

    public struct Answer: Sendable, Equatable {
        public let text: String
        public let tone: Tone
    }

    public struct Row: Sendable {
        public let time: String
        /// Neutralised; nil when the request named no secret.
        public let secret: String?
        public let answer: Answer
        public let caller: CallerLabel
        /// The caller as it is drawn: see `drawnActor`.
        public let callerName: String
        /// Amber and a mark in words for a caller that was not fully traced.
        public let callerTone: Tone
        public let callerMark: String?
        /// The whole row, for VoiceOver.
        public let sentence: String
    }

    /// The entries that pass the filters, newest first. A run of listings, which
    /// a visit to the add sheet leaves by the dozen, is here as its latest one.
    public let records: [AuditRecord]
    /// How many requests such a run had, by the record that stands for it.
    private let runs: [ObjectIdentifier: Int]
    /// Listings further apart than this are not one visit.
    private static let longestPause: TimeInterval = 300
    /// `for all secrets`, `for NAME` or `Reads by NAME`.
    public let scope: String
    public let isScoped: Bool
    public let isReaderScoped: Bool
    /// The line under the title.
    public var heading: String {
        isReaderScoped ? "\(scope). Kept for 14 days." : "Requests the agent handled, \(scope). Kept for 14 days."
    }
    /// Why nothing is listed; nil when something is.
    public let emptyText: String?
    /// Says how many lines of the log were not read; nil when all were.
    public let unreadableText: String?
    public static let unreadableHelp =
        "These lines are not valid log entries and are left out here. The log file itself is unchanged."

    /// One program that read a secret, for the detail of an entry.
    public struct Reader: Sendable, Equatable {
        public let name: String
        public let traced: Traced
        /// `3 reads, last 18:34:10`.
        public let text: String
    }

    private let calendar: Calendar
    private let today: DateInterval?
    /// Whatever the filters hide: the readers of a secret are all of them.
    private let snapshot: AuditSnapshot

    /// `secret` is the name as written, not for display. With `reader`, only
    /// the reads of that key are listed.
    public init(snapshot: AuditSnapshot, filter: Filter, secret: String?, reader: ReaderKey? = nil, now: Date) {
        let listed = snapshot.records.filter { !Self.forgotNothingByItself($0.entry) }
        let passing: [AuditRecord] = listed.reversed().filter { record in
            if let secret, record.name != secret, Self.renamedFrom(record.entry) != secret { return false }
            // The key the notification was built from; only reads raise one.
            if let reader, !record.isRead || ReaderKey(record: record) != reader { return false }
            return switch filter {
            case .all: true
            case .reads: record.isRead
            case .loaded: record.isLoad
            case .failed: !(record.entry.error ?? "").isEmpty
            }
        }
        (records, runs) = Self.folded(passing)
        if let reader {
            let mark = reader.traced.mark.map { " " + $0 } ?? ""
            scope = "Reads by \(CallerLabel.neutralize(reader.name))\(mark)"
        } else {
            scope = secret.map { "for \(CallerLabel.neutralize($0))" } ?? "for all secrets"
        }
        isScoped = secret != nil || reader != nil
        isReaderScoped = reader != nil
        emptyText =
            !records.isEmpty
            ? nil : listed.isEmpty ? "No requests yet." : "No requests match this filter."
        let unread = snapshot.undecodableLines
        unreadableText =
            unread == 0 ? nil : "\(unread) \(unread == 1 ? "line" : "lines") of the log could not be read."
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = snapshot.timeZone
        calendar.locale = Locale(identifier: "en_US_POSIX")
        self.calendar = calendar
        today = calendar.dateInterval(of: .day, for: now)
        self.snapshot = snapshot
    }

    /// `records`, newest first, with each run of listings by one caller folded
    /// into its latest one. One that failed stays on its own.
    private static func folded(_ records: [AuditRecord]) -> ([AuditRecord], [ObjectIdentifier: Int]) {
        var kept: [AuditRecord] = []
        var runs: [ObjectIdentifier: Int] = [:]
        var previous: AuditRecord?
        for record in records {
            defer { previous = record }
            if let previous, let head = kept.last, isListing(previous), isListing(record),
                previous.date.timeIntervalSince(record.date) <= longestPause,
                ReaderKey(record: previous) == ReaderKey(record: record)
            {
                runs[ObjectIdentifier(head), default: 1] += 1
            } else {
                kept.append(record)
            }
        }
        return (kept, runs)
    }

    /// The agent named vaults, items or fields, and no secret.
    private static func isListing(_ record: AuditRecord) -> Bool {
        ["vaults", "items", "fields"].contains(record.entry.mode) && (record.entry.error ?? "").isEmpty
    }

    /// Who read the secret `record` names in the days the log keeps, the latest
    /// first; nil when it names none.
    public func readers(of record: AuditRecord) -> [Reader]? {
        guard let name = record.name else { return nil }
        var order: [ReaderKey] = []
        var reads: [ReaderKey: (count: Int, last: AuditRecord)] = [:]
        for read in snapshot.records.reversed() where read.isRead && read.name == name {
            let key = ReaderKey(record: read)
            if let known = reads[key] {
                reads[key] = (known.count + 1, known.last)
            } else {
                order.append(key)
                reads[key] = (1, read)
            }
        }
        return order.compactMap { key in
            reads[key].map { count, last in
                Reader(
                    name: key.name, traced: key.traced,
                    text: "\(count) \(count == 1 ? "read" : "reads"), last \(time(last))")
            }
        }
    }

    /// Shown in place of the readers when there are none.
    public static func noReadersText(_ entry: AuditEntry) -> String {
        let none = "No program has read this secret in the last 14 days."
        guard entry.mode == "warm" || entry.mode == "reload", (entry.error ?? "").isEmpty else { return none }
        return none + " Loading only puts it in memory, ready for your programs."
    }

    /// A clear the app sends on each sleep or lock, which found nothing to
    /// forget. Not listed; `opload audit` still shows it.
    private static func forgotNothingByItself(_ entry: AuditEntry) -> Bool {
        entry.mode == "clear" && entry.source != "manual" && entry.cleared == 0
    }

    /// The name a `rename` row was asked to change, as written.
    private static func renamedFrom(_ entry: AuditEntry) -> String? {
        entry.mode == "rename" ? entry.oldName : nil
    }

    /// What a row names: the secret, and for a failed rename both names, as its
    /// answer does not say them.
    private static func subject(_ record: AuditRecord) -> String? {
        guard let old = renamedFrom(record.entry), !(record.entry.error ?? "").isEmpty,
            let new = record.displayName
        else { return record.displayName }
        return "\(CallerLabel.neutralize(old)) → \(new)"
    }

    /// `18:34:10`, with `29 Dec` in front when the entry is not from today.
    public func time(_ record: AuditRecord) -> String {
        let parts = calendar.dateComponents([.month, .day, .hour, .minute, .second], from: record.date)
        let two = { (value: Int?) in (value ?? 0) < 10 ? "0\(value ?? 0)" : "\(value ?? 0)" }
        let clock = "\(two(parts.hour)):\(two(parts.minute)):\(two(parts.second))"
        if let today, record.date >= today.start, record.date < today.end { return clock }
        let month = calendar.shortMonthSymbols[(parts.month ?? 1) - 1]
        return "\(parts.day ?? 0) \(month) \(clock)"
    }

    public func row(_ record: AuditRecord) -> Row {
        let time = time(record)
        let answer =
            runs[ObjectIdentifier(record)].map {
                Answer(text: "browsed 1Password (\($0) requests)", tone: .plain)
            } ?? Self.answered(record.entry)
        let caller = Self.caller(record)
        let secret = Self.subject(record)
        let name = Self.drawnName(record.entry)
        var said = [time]
        if let secret { said.append(secret) }
        said += [answer.text, "asked by \(name)"]
        if let context = caller.context { said.append(context) }
        if let words = caller.traced.words { said.append(words) }
        return Row(
            time: time, secret: secret, answer: answer, caller: caller, callerName: name,
            callerTone: caller.isUntraced ? .untraced : .plain,
            callerMark: caller.traced.mark,
            sentence: said.joined(separator: ", "))
    }

    // MARK: - Texts of one entry

    public static func answered(_ entry: AuditEntry) -> Answer {
        let isSecretRequest = ["get", "warm", "export", "reload"].contains(entry.mode)
        if let error = entry.error, !error.isEmpty {
            let text =
                switch error {
                case AgentErrorCode.locked.rawValue: "refused: the screen was locked"
                case AgentErrorCode.cleared.rawValue: "stopped: secrets were forgotten or removed meanwhile"
                case AgentErrorCode.badRequest.rawValue: "refused: the request was not valid"
                case AgentErrorCode.cancelled.rawValue: "not sent: the load was cancelled"
                case AgentErrorCode.notConfirmed.rawValue: "not confirmed with Touch ID or password"
                case AgentErrorCode.profileChanged.rawValue: "refused: the profile was changed outside Opload"
                case AgentErrorCode.otherProfile.rawValue: "refused: the agent uses another profile"
                // The batch stopped before this entry was asked for.
                default: isSecretRequest && entry.cached == nil ? "skipped" : "failed: \(firstLine(error))"
                }
            return Answer(text: text, tone: .failed)
        }
        if isSecretRequest, let cached = entry.cached {
            return cached
                ? Answer(text: "from memory", tone: .memory)
                : Answer(text: "loaded from 1Password", tone: .plain)
        }
        let text =
            switch entry.mode {
            case "clear": forgot(entry)
            case "vaults": "listed vaults"
            case "items": "listed items"
            case "fields": "listed fields"
            case "add": added(entry)
            case "remove": removed(entry)
            case "rename": renamed(entry)
            case "use_profile": "used the changed profile" + (entry.item == nil ? "" : ", which adds \(named(entry.item))")
            case "restore_profile": "put the profile back"
            case "profile_changed": profileChanged(entry)
            case "doctor": "ran the checks"
            case "cancel": entry.cancelled == true ? "cancelled a load" : "found no load to cancel"
            default: CallerLabel.clean(entry.mode)
            }
        return Answer(text: text.isEmpty ? "unknown request" : text, tone: .plain)
    }

    private static func added(_ entry: AuditEntry) -> String {
        let name = named(entry.item)
        return entry.existing == true ? "already there as \(name)" : "added \(name)"
    }

    private static func removed(_ entry: AuditEntry) -> String {
        let name = named(entry.item)
        return entry.removed == true ? "removed \(name)" : "\(name) was not in the profile"
    }

    private static func renamed(_ entry: AuditEntry) -> String {
        let name = named(entry.item)
        return entry.renamed == true ? "renamed \(named(entry.oldName)) to \(name)" : "already named \(name)"
    }

    private static func profileChanged(_ entry: AuditEntry) -> String {
        let what = CallerLabel.neutralize(entry.change ?? "")
        return "the profile was changed outside Opload and is not used" + (what.isEmpty ? "" : ": \(what)")
    }

    private static func named(_ name: String?) -> String {
        name.map(CallerLabel.neutralize) ?? "a secret"
    }

    private static func firstLine(_ error: String) -> String {
        let line = error.split(whereSeparator: \.isNewline).first ?? ""
        return CallerLabel.neutralize(String(String.UnicodeScalarView(line.unicodeScalars.prefix(200))))
    }

    private static func forgot(_ entry: AuditEntry) -> String {
        let what =
            switch entry.cleared {
            case 0?: "forgot nothing"
            case 1?: "forgot 1 value"
            case let count?: "forgot \(count) values"
            case nil: "forgot values"
            }
        let why =
            switch entry.source {
            case "manual": "by hand"
            case "screen_lock": "screen locked"
            case "session": "session switched"
            case "sleep": "sleep"
            default: CallerLabel.clean(entry.source ?? "")
            }
        return why.isEmpty ? what : "\(what) (\(why))"
    }

    /// A clear that no program asked for, or a change of the profile file the agent
    /// found: it writes them without a caller.
    public static func isAgentsOwn(_ entry: AuditEntry) -> Bool {
        ["clear", "profile_changed"].contains(entry.mode) && entry.actor == nil && entry.trace == nil
    }

    public static func caller(_ record: AuditRecord) -> CallerLabel {
        isAgentsOwn(record.entry) ? caller(record.entry) : record.caller
    }

    private static func caller(_ entry: AuditEntry) -> CallerLabel {
        isAgentsOwn(entry)
            ? CallerLabel(actor: "opload", via: nil, context: nil, trace: "traced", pname: "")
            : CallerLabel(entry: entry)
    }

    /// The modes of the requests this app sends: never `get` or `export`.
    private static let appModes: Set = [
        "warm", "clear", "cancel", "vaults", "items", "fields", "add", "remove", "rename", "use_profile",
        "restore_profile", "doctor",
    ]

    /// Who asked, without `via`, as it is drawn. Only the drawn text: keys,
    /// filters and comparisons keep the logged name.
    ///
    /// The app's own requests are told apart by everything the app's row has,
    /// and any other program that carries one of the drawn names is marked.
    public static func drawnActor(_ entry: AuditEntry) -> String {
        if isAgentsOwn(entry) { return "Opload agent" }
        let caller = CallerLabel(entry: entry)
        if entry.trace == "traced", entry.actor?.unicodeScalars.elementsEqual("Opload".unicodeScalars) == true,
            (entry.via ?? "").isEmpty, appModes.contains(entry.mode)
        {
            return "Opload app"
        }
        return caller.drawnKey
    }

    /// `drawnActor` with the program closest to the client.
    public static func drawnName(_ entry: AuditEntry) -> String {
        let actor = drawnActor(entry)
        return caller(entry).via.map { "\(actor) via \($0)" } ?? actor
    }

    /// How far the caller of `entry` was traced, in a sentence.
    public static func traceText(_ entry: AuditEntry) -> String {
        if isAgentsOwn(entry) {
            return entry.mode == "profile_changed"
                ? "Opload noticed this by itself. macOS does not tell which program changed the file."
                : "Opload did this by itself; no other program asked."
        }
        switch entry.trace {
        case "traced": return "macOS confirmed the whole chain."
        case "partly": return "A program in between had already exited, so the chain is incomplete."
        default: break
        }
        let actor = entry.actor ?? ""
        // No actor: the system did not say who is on the line, or an old entry.
        if actor.isEmpty, selfClaim(entry) != nil {
            return "The process could not be traced (the system gave no answer, or the entry is from an older "
                + "Opload). The name is what the client said about itself."
        }
        // `unknown` is Go's word for no program to name, also in a whole chain.
        if actor.isEmpty || actor == "unknown" {
            return "No program could be named: the chain broke off, or it held only shells and a session."
        }
        return "The chain could not be followed to its end (a parent had exited, or the system gave no answer). "
            + "The name shown is the furthest program macOS could still find, or a known coding agent among them."
    }

    /// The client's own name for itself, only for an entry without an actor.
    public static func selfClaim(_ entry: AuditEntry) -> String? {
        guard !isAgentsOwn(entry), entry.trace != "traced", entry.trace != "partly", (entry.actor ?? "").isEmpty
        else { return nil }
        let claimed = CallerLabel.clean(entry.pname)
        return claimed.isEmpty ? nil : claimed
    }

    public static let rule = [
        "Opload asks macOS which process is on the other end of the connection and walks up its parents.",
        "If a known coding agent is among them (claude, codex and a few others), the agent is shown as the "
            + "caller.",
        "Otherwise: \"you\" when the shell of your terminal still controls the command, else the program that "
            + "ran it by itself. Shells, the opload command and the login session are skipped; a script or "
            + "program in between is shown after \"via\".",
        "When a program in between has already exited, Opload goes on with the program or app that macOS "
            + "says the rest belongs to. Such a caller is marked \"partly traced\".",
    ]

    public static let limits = [
        "A script typed inside an attached screen session is shown under its own name.",
        "A program that merely calls itself \"you\" is shown as \"you (program)\".",
        "Names can be faked by any program of yours; for processes owned by root no script name is shown.",
        "The label never decides who may read a secret.",
        "A program that types into your terminal, or a tool that is not on the list and runs commands on it, is "
            + "shown as \"you\" or \"you via\" that program.",
        "Another program can carry the app's name; only requests the app can send are shown as Opload app.",
        "A program that finds the value already set in its shell does not ask Opload, so it is not listed.",
    ]
}
