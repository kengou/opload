// What the strip and the lanes draw: the status says what is held, the audit log
// what was read. Positions are fractions of one shared window.
import Foundation

/// From the earliest load of an entry still held to the latest expiry.
struct LoadWindow {
    let start: Date
    let end: Date

    init?(_ status: AgentStatus?) {
        let held = (status?.entries ?? []).filter { $0.cachedAt != nil }
        guard let start = held.compactMap({ date($0.cachedAt) }).min(),
            let end = held.compactMap({ date($0.expiresAt) }).max()
        else { return nil }
        self.start = start
        self.end = end
    }

    func contains(_ instant: Date) -> Bool {
        instant >= start && instant <= end
    }

    /// 0 to 1, clamped. An empty window is over once it has started.
    func fraction(_ instant: Date) -> Double {
        let length = end.timeIntervalSince(start)
        guard length > 0 else { return instant < start ? 0 : 1 }
        return min(max(instant.timeIntervalSince(start) / length, 0), 1)
    }

    /// Where a read is drawn; in an empty window everything inside is at 0.
    func mark(_ instant: Date) -> Double {
        end > start ? fraction(instant) : 0
    }
}

private func date(_ text: String?) -> Date? {
    text.flatMap(RFC3339.date(from:))
}

public struct StripModel: Sendable, Equatable {
    public let start: Date
    public let end: Date
    /// Where the present is, 0 to 1.
    public let now: Double
    /// One per read inside the window, oldest first; the count of reads so far.
    public let marks: [Double]
    /// Also used for the footer, so out-of-window rows never contradict the count.
    let lastRead: AuditRecord?

    /// Nil when nothing is held.
    public init?(status: AgentStatus?, snapshot: AuditSnapshot, now: Date) {
        guard let window = LoadWindow(status) else { return nil }
        start = window.start
        end = window.end
        self.now = window.fraction(now)
        var positions: [Double] = []
        var last: AuditRecord?
        for record in snapshot.records where window.contains(record.date) && record.isRead {
            positions.append(window.mark(record.date))
            last = record
        }
        marks = positions
        lastRead = last
    }
}

/// One profile entry over the strip's window.
public struct LaneModel: Sendable, Equatable, Identifiable {
    /// The entry's name as the status has it; `displayName` is the one to show.
    public let name: String
    public let title: String?
    public let vault: String
    /// The reads of this entry since its last load, on the strip's scale.
    public let marks: [Double]
    /// The part of the window this entry is held for; nil when it is not held.
    public let held: ClosedRange<Double>?
    /// Seconds until it expires, never negative; nil when it is not held.
    public let timeLeft: TimeInterval?
    public let lastError: String?
    public let lastErrorCode: AgentErrorCode?
    public let lastErrorAt: Date?

    public var id: String { name }
    public var displayName: String { CallerLabel.neutralize(name) }
    public var reads: Int { marks.count }

    /// In profile order.
    public static func lanes(status: AgentStatus?, snapshot: AuditSnapshot, now: Date) -> [LaneModel] {
        guard let status else { return [] }
        let window = LoadWindow(status)
        var marks: [String: [Double]] = [:]
        if let window {
            // Of each secret since its own last load; none without one.
            let loads = Dictionary(
                status.entries.compactMap { entry in date(entry.cachedAt).map { (entry.name, $0) } },
                uniquingKeysWith: { first, _ in first })
            for record in snapshot.records where window.contains(record.date) && record.isRead {
                guard let name = record.name, let loaded = loads[name], record.date >= loaded else { continue }
                marks[name, default: []].append(window.mark(record.date))
            }
        }
        return status.entries.map { entry in
            let loaded = date(entry.cachedAt)
            let expires = date(entry.expiresAt)
            var held: ClosedRange<Double>?
            if let window, let loaded, let expires, loaded <= expires {
                held = window.mark(loaded)...window.mark(expires)
            }
            return LaneModel(
                name: entry.name, title: entry.title, vault: entry.vault,
                marks: marks[entry.name] ?? [], held: held,
                timeLeft: loaded == nil ? nil : expires.map { max($0.timeIntervalSince(now), 0) },
                lastError: entry.lastError, lastErrorCode: entry.lastErrorCode,
                lastErrorAt: date(entry.lastErrorAt))
        }
    }
}
