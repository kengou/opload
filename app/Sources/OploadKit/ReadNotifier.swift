// Notifications about secrets that were read: who is named, what is said and
// when. The records come from the audit log, which is user-writable, so every
// text is built here from bounded and cleaned parts.
import Foundation

public enum NotificationPermission: Sendable, Equatable {
    case notAsked, allowed, refused
}

/// The system's notification centre. The real one is in the app target.
@MainActor
public protocol NotificationCenterItem: AnyObject {
    /// The app runs from a bundle, so it can post at all.
    var isInstalled: Bool { get }
    func permission() async -> NotificationPermission
    /// Asks the user, and says what the permission is afterwards.
    func requestPermission() async -> NotificationPermission
    /// A notification with the identifier of an earlier one replaces it.
    func post(identifier: String, title: String, body: String)
    func openSystemSettings()
}

/// Who a notification is about, and what a click on it carries. Only for
/// comparing: never a path, an address or a screen name.
public struct ReaderKey: Sendable, Hashable {
    private static let prefixes: [(traced: Traced, text: String)] = [
        (.fully, "reader.traced."), (.partly, "reader.partly."), (.not, "reader.untraced."),
    ]

    /// The caller as the audit log draws it.
    public let name: String
    public let traced: Traced

    public init(entry: AuditEntry) {
        name = AuditModel.drawnName(entry)
        traced = Traced(entry.trace)
    }

    /// The same key, from what the record holds already, for a filter over many
    /// lines. Only for a read is `record.caller` the caller the log draws.
    public init(record: AuditRecord) {
        guard record.entry.mode == "get" || record.entry.mode == "export" else {
            self.init(entry: record.entry)
            return
        }
        self.init(name: record.caller.name, traced: record.caller.traced)
    }

    private init(name: String, traced: Traced) {
        self.name = name
        self.traced = traced
    }

    /// The reader of a posted notification; nil for the summary.
    public init?(identifier: String) {
        let scalars = identifier.unicodeScalars
        guard let prefix = Self.prefixes.first(where: { scalars.starts(with: $0.text.unicodeScalars) })
        else { return nil }
        name = String(scalars.dropFirst(prefix.text.unicodeScalars.count))
        traced = prefix.traced
    }

    public var identifier: String {
        (Self.prefixes.first { $0.traced == traced }?.text ?? "") + name
    }
}

/// Collects the reads of two seconds and posts one notification per reader, or a
/// summary when there are too many. Says nothing until `start`.
@MainActor
public final class ReadNotifier {
    private static let window: Duration = .seconds(2)
    /// With this many notifications due within `floodSpan`, only summaries.
    private static let floodLimit = 10
    private static let floodSpan: Duration = .seconds(60)
    private static let summaryGap: Duration = .seconds(30)
    private static let mostReaders = 3
    private static let mostNames = 3
    private static let summaryIdentifier = "summary"

    private let center: any NotificationCenterItem
    private let readNow: @MainActor () async -> [AuditRecord]
    /// The time since the notifier was made.
    private let elapsed: () -> Duration
    private let sleep: @Sendable (_ untilElapsed: Duration) async throws -> Void

    /// Nothing older is announced; nil while off.
    private var since: Date?
    private var held: [AuditRecord] = []
    /// Waits for the end of the running window; nil when none runs.
    private var window: Task<Void, Never>?
    /// When each notification of the last minute was due, posted or not.
    private var due: [Duration] = []
    /// The reads the next summary of a flood has to tell of.
    private var waiting: [AuditRecord] = []
    private var summarisedAt: Duration?
    /// Posts `waiting` when the gap after the last summary is over.
    private var summaryTimer: Task<Void, Never>?
    /// Goes up with every `stop`: a window that was reading then posts nothing.
    private var generation = 0

    /// `readNow` reads the log and returns what was appended. It must not hand
    /// those records to `received` as well.
    public init(
        center: any NotificationCenterItem, clock: any Clock<Duration> = ContinuousClock(),
        readNow: @escaping @MainActor () async -> [AuditRecord]
    ) {
        self.center = center
        self.readNow = readNow
        (elapsed, sleep) = Self.timing(clock)
    }

    private static func timing<C: Clock<Duration>>(
        _ clock: C
    ) -> (() -> Duration, @Sendable (Duration) async throws -> Void) {
        let origin = clock.now
        return (
            { origin.duration(to: clock.now) },
            { try await clock.sleep(until: origin.advanced(by: $0), tolerance: nil) }
        )
    }

    /// `moment` is the later of "switched on" and "app started".
    public func start(at moment: Date) {
        // Log times have whole seconds.
        since = Date(timeIntervalSinceReferenceDate: moment.timeIntervalSinceReferenceDate.rounded(.down))
    }

    /// Switched off: what was collected is dropped.
    public func stop() {
        since = nil
        generation += 1
        window?.cancel()
        window = nil
        summaryTimer?.cancel()
        summaryTimer = nil
        held = []
        due = []
        waiting = []
        summarisedAt = nil
    }

    /// The log may have grown.
    public func hint() {
        guard since != nil, window == nil else { return }
        let end = elapsed() + Self.window
        let generation = generation
        window = Task { [weak self, sleep] in
            do { try await sleep(end) } catch { return }
            await self?.close(generation)
        }
    }

    /// Records appended to the log, found by somebody else's read.
    public func received(_ records: [AuditRecord]) {
        held += current(records)
        // A row with an error waits only beside the read it may take back.
        guard held.contains(where: \.isRead) else {
            held = []
            return
        }
        hint()
    }

    /// The `get` and `export` rows since the start, with or without an error.
    private func current(_ records: [AuditRecord]) -> [AuditRecord] {
        guard let since else { return [] }
        return records.filter { ($0.entry.mode == "get" || $0.entry.mode == "export") && $0.date >= since }
    }

    /// The reads to tell of. The agent logs a read as served before it sends the
    /// reply; when it then withholds the values, a row with the error follows.
    /// For `get` it names the item, for `export` it names none: that one takes
    /// back every read of the request. Only within one window: a row that comes
    /// after it finds the read announced already.
    private func announced(_ records: [AuditRecord]) -> [AuditRecord] {
        struct Request: Hashable {
            let pid: Int
            let mode: String
            let item: String?
        }
        var takenBack: Set<Request> = []
        var reads: [AuditRecord] = []
        // From the end: an error takes back only what stands before it.
        for record in current(records).reversed() {
            let entry = record.entry
            let request = Request(pid: entry.pid, mode: entry.mode, item: entry.mode == "get" ? entry.item : nil)
            if record.isRead {
                if !takenBack.contains(request) { reads.append(record) }
            } else if entry.mode == "get" || entry.item == nil {
                // An `export` error with an item is about that entry alone.
                takenBack.insert(request)
            }
        }
        return reads.reversed()
    }

    private func close(_ started: Int) async {
        guard started == generation else { return }
        // A hint from here on may be about a line this read does not see.
        window = nil
        let more = await readNow()
        guard started == generation else { return }
        // Again for what is held: the start may have moved since it arrived.
        let reads = announced(held + more)
        held = []
        post(reads)
    }

    private func post(_ reads: [AuditRecord]) {
        guard !reads.isEmpty else { return }
        var readers: [ReaderKey] = []
        var byReader: [ReaderKey: [AuditRecord]] = [:]
        for read in reads {
            let key = ReaderKey(record: read)
            if byReader[key] == nil { readers.append(key) }
            byReader[key, default: []].append(read)
        }
        let now = elapsed()
        due.removeAll { $0 <= now - Self.floodSpan }
        let isFlood = due.count >= Self.floodLimit
        due += Array(repeating: now, count: readers.count > Self.mostReaders ? 1 : readers.count)
        if isFlood {
            waiting += reads
            summariseWhenDue()
        } else if readers.count > Self.mostReaders {
            center.post(identifier: Self.summaryIdentifier, title: Self.programs(readers.count), body: "")
        } else {
            for reader in readers {
                post(reader, byReader[reader] ?? [])
            }
        }
    }

    private func post(_ reader: ReaderKey, _ reads: [AuditRecord]) {
        var seen: Set<String?> = []
        let names = reads.map(\.name).filter { seen.insert($0).inserted }
        let title: String
        var lines = Self.traceLines(reader)
        if names.count == 1 {
            title = "\(Self.shown(reader)) read \(Self.shown(names[0]) ?? "a secret")"
        } else {
            title = "\(Self.shown(reader)) read \(names.count) secrets"
            let listed = names.compactMap(Self.shown).prefix(Self.mostNames)
            if !listed.isEmpty {
                let others = names.count - listed.count
                lines.append(listed.joined(separator: ", ") + (others > 0 ? " and \(others) more" : ""))
            }
        }
        center.post(identifier: reader.identifier, title: title, body: lines.joined(separator: "\n"))
    }

    private func summariseWhenDue() {
        let end = summarisedAt.map { $0 + Self.summaryGap }
        guard let end, elapsed() < end else { return summarise() }
        guard summaryTimer == nil else { return }
        let generation = generation
        summaryTimer = Task { [weak self, sleep] in
            do { try await sleep(end) } catch { return }
            guard let self, generation == self.generation else { return }
            self.summarise()
        }
    }

    private func summarise() {
        summaryTimer?.cancel()
        summaryTimer = nil
        // The start may have moved while they waited.
        let reads = announced(waiting)
        waiting = []
        let readers = Set(reads.map { ReaderKey(record: $0) })
        guard let first = readers.first else { return }
        let count = reads.count == 1 ? "1 read" : "\(reads.count) reads"
        var lines = ["\(count) since the last notification."]
        let title: String
        if readers.count == 1 {
            title = "\(Self.shown(first)) keeps reading secrets"
            lines = Self.traceLines(first) + lines
        } else {
            title = Self.programs(readers.count)
        }
        center.post(identifier: Self.summaryIdentifier, title: title, body: lines.joined(separator: "\n"))
        summarisedAt = elapsed()
    }

    /// What is missing in the chain of `reader`.
    private static func traceLines(_ reader: ReaderKey) -> [String] {
        switch reader.traced {
        case .fully: []
        case .partly: ["A program in between had already exited."]
        case .not: ["The reader could not be traced."]
        }
    }

    private static func programs(_ count: Int) -> String {
        "\(count) programs read secrets"
    }

    /// The names are cut and marked already; only the whitespace is collapsed
    /// here, so that padding cannot push a mark out of sight.
    private static func shown(_ reader: ReaderKey) -> String {
        reader.name.unicodeScalars.split(whereSeparator: \.properties.isWhitespace)
            .map(String.init).joined(separator: " ")
    }

    /// Only what could be the name of a variable is repeated.
    private static func shown(_ name: String?) -> String? {
        guard let name, AddSecretModel.isName(name) else { return nil }
        return String(name.prefix(40))
    }
}
