// The audit log the agent writes (audit.go): JSON lines in
// `access-YYYY-MM-DD.log`, UTC days. The files are user-writable, so every line
// is untrusted.
import Foundation

/// One decoded line of the log. Immutable, and a class so that the snapshot and
/// every filtered list share one copy of each of tens of thousands of lines.
public final class AuditRecord: Sendable, Equatable {
    public let entry: AuditEntry
    /// `entry.ts`.
    public let date: Date
    /// The profile entry as written: match on this, never show it. Nil for
    /// `clear` and the like.
    public var name: String? { entry.item }
    /// `name` safe to display, not cut.
    public var displayName: String? { name.map(CallerLabel.neutralize) }
    public let caller: CallerLabel

    public init(entry: AuditEntry, date: Date) {
        self.entry = entry
        self.date = date
        caller = CallerLabel(entry: entry)
    }

    public static func == (lhs: AuditRecord, rhs: AuditRecord) -> Bool {
        lhs === rhs || (lhs.entry == rhs.entry && lhs.date == rhs.date)
    }

    /// A secret was handed out.
    public var isRead: Bool {
        (entry.mode == "get" || entry.mode == "export") && (entry.error ?? "").isEmpty
    }

    /// 1Password was asked for a secret.
    public var isLoad: Bool {
        entry.cached == false && (entry.error ?? "").isEmpty
    }
}

/// The log at one refresh, and what the screens ask of it.
public struct AuditSnapshot: Sendable, Equatable {
    /// Every retained line, oldest first.
    public let records: [AuditRecord]
    public let undecodableLines: Int
    /// Decides what a local day is.
    public let timeZone: TimeZone

    public init(records: [AuditRecord], undecodableLines: Int, timeZone: TimeZone) {
        self.records = records
        self.undecodableLines = undecodableLines
        self.timeZone = timeZone
    }

    public var entries: [AuditEntry] { records.map(\.entry) }

    public func reads(since start: Date) -> [AuditRecord] {
        records.filter { $0.isRead && $0.date >= start }
    }

    public var lastRead: AuditRecord? {
        records.last(where: \.isRead)
    }

    /// Reads on the local calendar day of `day`: raw secret name, then caller key,
    /// then count.
    public func readsByActor(on day: Date) -> [String: [String: Int]] {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = timeZone
        guard let span = calendar.dateInterval(of: .day, for: day) else { return [:] }
        var counts: [String: [String: Int]] = [:]
        for record in records where record.isRead && record.date >= span.start && record.date < span.end {
            guard let name = record.name else { continue }
            counts[name, default: [:]][record.caller.key, default: 0] += 1
        }
        return counts
    }
}

/// Tails the log files of one directory. All file work runs on this actor.
public actor AuditStore {
    /// As `auditRetentionDays` in audit.go.
    private static let retentionDays = 14
    /// A longer line is counted as undecodable and never held whole.
    private static let maxLineBytes = 64 * 1024

    private struct LogFile {
        var device: dev_t
        var inode: ino_t
        var offset: off_t = 0
        /// The start of a line whose newline is not written yet.
        var partial = Data()
        /// Inside an overlong line that was already counted.
        var skipping = false
        var records: [AuditRecord] = []
        var undecodable = 0
    }

    private let directory: URL
    private let timeZone: TimeZone
    private let now: @Sendable () -> Date
    private let decoder = JSONDecoder()
    private var files: [String: LogFile] = [:]
    /// Every day file ever listed: one that was gone and comes back is not new.
    private var seen: Set<String> = []
    /// The first refresh is over: what was there then is nothing new.
    private var hasBaseline = false

    /// What the last `refresh` saw.
    public private(set) var snapshot: AuditSnapshot
    /// Bytes read from log files since the store was made.
    public private(set) var bytesRead = 0

    public init(directory: URL, timeZone: TimeZone, now: @escaping @Sendable () -> Date) {
        self.directory = directory
        self.timeZone = timeZone
        self.now = now
        snapshot = AuditSnapshot(records: [], undecodableLines: 0, timeZone: timeZone)
    }

    /// Reads what was appended since the last call. A missing directory is an
    /// empty log.
    @discardableResult
    public func refresh() -> AuditSnapshot {
        refreshReportingAppended().snapshot
    }

    /// `refresh`, with the records appended since the previous one, in file
    /// order. The first refresh, a replaced or shrunk file and one that was gone
    /// and came back only set a new baseline: nothing of theirs counts.
    public func refreshReportingAppended() -> (snapshot: AuditSnapshot, appended: [AuditRecord]) {
        var appended: [AuditRecord] = []
        let names = retainedNames()
        var changed = false
        for gone in Set(files.keys).subtracting(names) {
            files[gone] = nil
            changed = true
        }
        for name in names where update(name, appended: &appended) {
            changed = true
        }
        seen.formUnion(names)
        hasBaseline = true
        if changed {
            snapshot = assemble()
        }
        return (snapshot, appended)
    }

    private func retainedNames() -> [String] {
        let path = directory.path(percentEncoded: false)
        let all = (try? FileManager.default.contentsOfDirectory(atPath: path)) ?? []
        // UTC days, as the file names are.
        let oldest = now().addingTimeInterval(-Double(Self.retentionDays) * 86_400)
            .formatted(.iso8601.year().month().day())
        let newest = now().addingTimeInterval(86_400).formatted(.iso8601.year().month().day())
        return all.filter { name in
            guard let match = name.wholeMatch(of: /access-([0-9]{4}-[0-9]{2}-[0-9]{2})\.log/) else {
                return false
            }
            let day = String(match.1)
            return day >= oldest && day <= newest && Self.isCalendarDate(day)
        }.sorted()
    }

    /// False for `2027-02-30`, which a lenient parser rolls over.
    private static func isCalendarDate(_ day: String) -> Bool {
        let style = Date.ISO8601FormatStyle().year().month().day()
        return (try? style.parse(day))?.formatted(style) == day
    }

    /// Brings one file up to date; true when its records or counts changed.
    private func update(_ name: String, appended: inout [AuditRecord]) -> Bool {
        let path = directory.appending(path: name).path(percentEncoded: false)
        // No symlink is followed, and a FIFO must not block the open.
        let descriptor = open(path, O_RDONLY | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC)
        guard descriptor >= 0 else { return files.removeValue(forKey: name) != nil }
        defer { close(descriptor) }
        var info = stat()
        guard fstat(descriptor, &info) == 0, info.st_mode & S_IFMT == S_IFREG else {
            return files.removeValue(forKey: name) != nil
        }

        var changed = false
        var file: LogFile
        let isAppend: Bool
        if let known = files[name], known.device == info.st_dev, known.inode == info.st_ino,
            info.st_size >= known.offset
        {
            file = known
            isAppend = true
        } else {
            changed = files[name] != nil
            isAppend = hasBaseline && !seen.contains(name)
            file = LogFile(device: info.st_dev, inode: info.st_ino)
        }
        // Let go of the stored copy so that appending does not copy the records.
        files[name] = nil

        let before = file.records.count
        var buffer = [UInt8](repeating: 0, count: Self.maxLineBytes)
        while file.offset < info.st_size {
            let wanted = Int(min(off_t(buffer.count), info.st_size - file.offset))
            let count = pread(descriptor, &buffer, wanted, file.offset)
            guard count > 0 else { break }
            file.offset += off_t(count)
            bytesRead += count
            if consume(buffer[..<count], into: &file) {
                changed = true
            }
        }
        if isAppend {
            appended += file.records[before...]
        }
        files[name] = file
        return changed
    }

    private func consume(_ chunk: ArraySlice<UInt8>, into file: inout LogFile) -> Bool {
        var changed = false
        var rest = chunk
        while !rest.isEmpty {
            let newline = rest.firstIndex(of: UInt8(ascii: "\n"))
            let piece = rest[..<(newline ?? rest.endIndex)]
            rest = rest[(newline.map { $0 + 1 } ?? rest.endIndex)...]
            if !file.skipping {
                if file.partial.count + piece.count > Self.maxLineBytes {
                    file.partial = Data()
                    file.skipping = true
                    file.undecodable += 1
                    changed = true
                } else {
                    file.partial.append(contentsOf: piece)
                }
            }
            guard newline != nil else { break }
            if !file.skipping, !file.partial.isEmpty {
                if let record = record(from: file.partial) {
                    file.records.append(record)
                } else {
                    file.undecodable += 1
                }
                changed = true
            }
            file.partial = Data()
            file.skipping = false
        }
        return changed
    }

    private func record(from line: Data) -> AuditRecord? {
        guard let entry = try? decoder.decode(AuditEntry.self, from: line),
            let date = RFC3339.date(from: entry.ts)
        else { return nil }
        return AuditRecord(entry: entry, date: date)
    }

    private func assemble() -> AuditSnapshot {
        let ordered = files.sorted { $0.key < $1.key }.map(\.value)
        var records = ordered.flatMap(\.records)
        // Concurrent writers can leave lines slightly out of order. The position
        // breaks ties: timestamps have whole seconds.
        if zip(records, records.dropFirst()).contains(where: { $0.date > $1.date }) {
            records = records.enumerated()
                .sorted { ($0.element.date, $0.offset) < ($1.element.date, $1.offset) }
                .map(\.element)
        }
        return AuditSnapshot(
            records: records, undecodableLines: ordered.reduce(0) { $0 + $1.undecodable },
            timeZone: timeZone)
    }
}
