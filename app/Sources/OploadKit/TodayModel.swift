// The console: what the Today screen shows, which screen is selected, and the
// banner above it. The time is `now`, the time zone is the audit snapshot's. It
// holds names of secrets, never a value.
import Foundation
import Observation

public enum ConsoleScreen: CaseIterable, Sendable {
    case today, secrets, audit, doctor, settings

    public var title: String {
        switch self {
        case .today: "Today"
        case .secrets: "Secrets"
        case .audit: "Audit log"
        case .doctor: "Doctor"
        case .settings: "Settings"
        }
    }
}

/// Where the console is, shared by its screens and the popover.
@MainActor @Observable
public final class ConsoleRouter {
    public var screen = ConsoleScreen.today
    /// The secret the audit log is narrowed to, as written: never show it as is.
    public var auditFilter: String? {
        didSet { if auditFilter != nil { auditReader = nil } }
    }
    /// Or the reader whose reads it lists: never both.
    public var auditReader: ReaderKey? {
        didSet { if auditReader != nil { auditFilter = nil } }
    }
    /// Which requests the audit log lists: all of them whenever it is opened.
    public var auditShows = AuditModel.Filter.all
    /// The Secrets screen is to open the add sheet; it sets this back to false.
    public var wantsAddSheet = false
    /// Something outside the views wants the console open: the menu bar item
    /// opens it and sets this back to false.
    public var wantsConsole = false
    /// The results of the last doctor run; empty until the Doctor screen ran one.
    public var lastChecks: [DoctorCheck] = []
    /// `AgentMonitor.agentsSeen` at that run: results of an agent that is gone
    /// are not shown.
    public var checkedAgent: Int?

    public func dropOldChecks(agentsSeen: Int) {
        guard let checkedAgent, checkedAgent != agentsSeen else { return }
        lastChecks = []
        self.checkedAgent = nil
    }

    public init() {}

    /// The number beside Doctor in the side menu.
    public var doctorNumber: Int? {
        let count = lastChecks.count { $0.status != "ok" }
        return count > 0 ? count : nil
    }

    /// A choice in the side menu: it starts over, without a filter.
    public func choose(_ chosen: ConsoleScreen) {
        guard chosen != screen else { return }
        screen = chosen
        auditFilter = nil
        auditReader = nil
        auditShows = .all
        wantsAddSheet = false
    }

    public func showAudit(of name: String) {
        screen = .audit
        auditFilter = name
        auditShows = .all
    }

    /// The audit log of the secret that was read last.
    public func showLastRead(in snapshot: AuditSnapshot, status: AgentStatus? = nil) {
        let window = LoadWindow(status)
        let last = snapshot.records.last { (window?.contains($0.date) ?? true) && $0.isRead }
        guard let name = last?.name else { return }
        showAudit(of: name)
    }

    /// A click on a notification, with the identifier it was posted under: the
    /// reads of its reader, or the whole log for the summary. It opens nothing
    /// else, whatever the text says.
    public func openFromNotification(_ identifier: String?) {
        screen = .audit
        auditFilter = nil
        auditReader = identifier.flatMap(ReaderKey.init(identifier:))
        auditShows = .all
        wantsAddSheet = false
        wantsConsole = true
    }

    public func addFromOnePassword() {
        screen = .secrets
        wantsAddSheet = true
    }

    /// The line under the side menu.
    public nonisolated static func footer(state: MonitorState, status: AgentStatus?, now: Date) -> String {
        switch state {
        case .notRunning: return "agent not running"
        case .starting: return "agent starting"
        case .incompatible, .failed: return "agent needs attention"
        case .running, .waitingForApproval:
            guard let started = status.flatMap({ RFC3339.date(from: $0.startedAt) }) else {
                return "agent running"
            }
            return "agent up \(span(now.timeIntervalSince(started)))"
        }
    }

    /// `14h 26m`, and in days from two days on.
    nonisolated static func span(_ seconds: TimeInterval) -> String {
        let minutes = Int(seconds) / 60
        if minutes < 1 { return "under 1m" }
        if minutes < 60 { return "\(minutes)m" }
        if minutes < 48 * 60 { return "\(minutes / 60)h \(minutes % 60)m" }
        return "\(minutes / (24 * 60))d \(minutes / 60 % 24)h"
    }
}

/// What stands above every screen when the agent needs something from the user,
/// the last action failed, the profile cannot be read or the screen lock is not
/// watched. Texts and actions are the popover's.
public struct ConsoleBanner: Equatable, Sendable {
    /// Nil outside the states that need the user.
    public let title: String?
    public let tone: PopoverModel.Tone
    public let subtitle: String?
    /// The agent's own message behind the sentence in `subtitle` or `errorLine`.
    public let subtitleDetail: String?
    public let errorDetail: String?
    /// What stands below `errorLine`.
    public let hint: String?
    public let footer: PopoverModel.Footer?
    public let button: PopoverModel.TextButton?
    public let showsCancel: Bool
    public let errorLine: String?
    /// The popover's, with its button.
    public let warning: String?
    public let warningButton: PopoverModel.TextButton?

    public init?(
        state: MonitorState, popover: PopoverModel, lastActionError: ActionError?, status: AgentStatus? = nil
    ) {
        warning = popover.warning
        warningButton = popover.warningButton
        // Also where the agent is fine: the screens below offer nothing then.
        if let blocked = popover.blocked {
            title = blocked.title
            tone = .waiting
            subtitle = blocked.sentence
            subtitleDetail = nil
            footer = nil
            button = blocked.button
            showsCancel = false
            errorLine = lastActionError != nil && popover.errorLine != blocked.sentence ? popover.errorLine : nil
            errorDetail = errorLine == nil ? nil : popover.errorDetail
            hint = nil
            return
        }
        switch state {
        case .waitingForApproval, .incompatible, .failed:
            title = popover.title
            tone = popover.titleTone
            subtitle = popover.subtitle
            subtitleDetail = popover.subtitleDetail
            footer = popover.footer
            button = popover.button ?? popover.errorButton
            showsCancel = popover.showsCancel
            errorLine = popover.errorLine
            errorDetail = popover.errorDetail
            hint = popover.errorHint
        case .notRunning, .starting, .running:
            // The popover's line is the action's, or else the profile's.
            errorLine = lastActionError != nil || status?.profileCannotBeRead == true ? popover.errorLine : nil
            showsCancel = popover.showsCancel
            guard errorLine != nil || warning != nil || showsCancel else { return nil }
            title = showsCancel && errorLine == nil ? "Loading secrets" : nil
            tone = title == nil ? .failure : .plain
            subtitle = nil
            subtitleDetail = nil
            footer = nil
            button = errorLine == nil ? nil : popover.errorButton
            errorDetail = errorLine == nil ? nil : popover.errorDetail
            hint = errorLine == nil ? nil : popover.errorHint
        }
    }
}

extension AgentStatus {
    /// There is a profile and it does not load, which is not the same as none or
    /// an empty one.
    var profileCannotBeRead: Bool {
        profileError != nil && profileErrorCode != .noProfile && profileErrorCode != .emptyProfile
    }

    /// Said where none of this profile's entries is loaded and the agent still
    /// holds values of others; nil when it holds none, or sends no count. It drops
    /// an expired value within a minute: until then that one is this profile's.
    var otherValuesText: String? {
        guard let cachedValues else { return nil }
        let others = cachedValues - entries.count { $0.cachedAt != nil }
        guard others > 0 else { return nil }
        return others == 1
            ? "1 value of other entries is in memory." : "\(others) values of other entries are in memory."
    }
}

/// The Today screen.
public struct TodayModel: Equatable, Sendable {
    /// One profile entry from its load to its expiry.
    public struct Lane: Equatable, Sendable, Identifiable {
        public enum State: Equatable, Sendable {
            case fresh, expired, failed, notLoaded
        }

        /// As written: for the audit filter, never shown.
        public let name: String
        public let displayName: String
        public let state: State
        /// Reads since the load, not of today.
        public let reads: Int
        /// Positions, 0 to 1, in the window all lanes share.
        public let marks: [Double]
        public let held: ClosedRange<Double>?
        public let readsText: String
        /// The time left, or why there is none.
        public let remaining: String
        /// The last error of a failed lane, on one line: the sentence for its
        /// code, or the agent's message.
        public let note: String?
        /// The agent's message, where `note` stands in its place.
        public let noteDetail: String?
        /// The lane as one sentence, for accessibility.
        public let sentence: String
        /// The lane above says the same `note`, as after a load that failed as a
        /// whole: once is enough.
        public internal(set) var repeatsNote = false

        public var id: String { name }
    }

    public struct Tick: Equatable, Sendable {
        public let position: Double
        public let label: String
    }

    /// A caller in the table.
    public struct Column: Equatable, Sendable {
        public let title: String
        public let isPerson: Bool
        /// The worst of its reads today.
        public let traced: Traced
        public var isUntraced: Bool { traced != .fully }
        /// Everybody after the five most active ones, those that were fully traced apart
        /// from the rest: the flag, not the title, tells it from a caller of that name.
        public let isOthers: Bool
        /// The whole label, or who the others are.
        public let help: String

        public var header: Header {
            // As `CallerLabel` writes it. The others are no caller: as written, in italics.
            let mark = " (program)"
            let marked = !isOthers && title.hasSuffix(mark)
            return Header(
                name: marked ? String(title.dropLast(mark.count)) : title, mark: marked ? "(program)" : nil,
                untracedMark: traced.mark, isItalic: isOthers, isUppercased: !isOthers)
        }
    }

    /// The parts a column's head is shown in. Only the name may be cut short.
    public struct Header: Equatable, Sendable {
        public let name: String
        /// Says that a program calls itself what reads as the person, the agent
        /// or the app.
        public let mark: String?
        public let untracedMark: String?
        public let isItalic: Bool
        /// How it looks, not what it says.
        public let isUppercased: Bool
    }

    /// A secret in the table.
    public struct Row: Equatable, Sendable, Identifiable {
        public let name: String
        public let displayName: String
        /// One per column.
        public let counts: [Int]

        public var id: String { name }
    }

    /// Why there are no lanes.
    public struct Empty: Equatable, Sendable {
        public let title: String
        public let detail: String?
    }

    /// The green button of the screen.
    public enum MainButton: Equatable, Sendable {
        case load, addFromOnePassword
    }

    private static let maxColumns = 5
    private static let tickCount = 8
    /// Of today.
    public let sentence: String
    /// Nil while every entry is fresh: a load would skip them all.
    public let mainButton: MainButton?
    public let lanes: [Lane]
    public let empty: Empty?
    public let axis: [Tick]
    /// Where the present is in the window; nil when nothing was loaded.
    public let now: Double?
    public let nowLabel: String?
    /// "Who read what", of today.
    public let columns: [Column]
    public let rows: [Row]
    /// Nothing is in memory that could be forgotten.
    /// The agent's count covers every profile; without it, this one's entries.
    public static func holdsNothing(_ status: AgentStatus?) -> Bool {
        if let count = status?.cachedValues { return count == 0 }
        return status?.entries.contains { $0.cachedAt != nil } != true
    }

    /// Load is offered when there is no agent or an entry is not fresh. A fresh
    /// entry with a last error does not count: a load skips it. None while an
    /// earlier 1Password prompt is open.
    public static func mainButton(
        for status: AgentStatus?, promptOpen: Bool = false, route: Route = .load
    ) -> MainButton? {
        switch status?.profileErrorCode {
        case .noProfile?, .emptyProfile?: return .addFromOnePassword
        default:
            if route == .addFromOnePassword { return .addFromOnePassword }
            if promptOpen { return nil }
            guard let status else { return .load }
            return status.entries.contains { !$0.fresh } ? .load : nil
        }
    }

    public init(
        state: MonitorState, status: AgentStatus?, snapshot: AuditSnapshot, now date: Date, route: Route = .load
    ) {
        var calendar = Calendar(identifier: .gregorian)
        calendar.timeZone = snapshot.timeZone
        let clock = { (instant: Date) in
            let parts = calendar.dateComponents([.hour, .minute], from: instant)
            return String(format: "%02d:%02d", parts.hour ?? 0, parts.minute ?? 0)
        }
        let today = calendar.dateInterval(of: .day, for: date) ?? DateInterval(start: date, duration: 0)
        let records = snapshot.records.filter { $0.date >= today.start && $0.date < today.end }

        let entries = status?.entries ?? []
        let others = entries.contains(where: \.fresh) ? nil : status?.otherValuesText
        let held = entries.filter(\.fresh).compactMap { $0.cachedAt.flatMap(RFC3339.date) }.min()
        let earlier = held.flatMap { $0 < today.start ? Self.loaded($0, today: today, calendar, clock: clock) : nil }
        sentence = [Self.sentence(records, earlier: earlier, clock: clock), others].compactMap { $0 }
            .joined(separator: " ")
        mainButton = Self.mainButton(for: status, route: route)

        // The same order as the entries; what failed is first, so that it is seen.
        let all = zip(entries, LaneModel.lanes(status: status, snapshot: snapshot, now: date)).map(Self.lane)
        var sorted =
            all.filter { $0.state == .failed }
            + all.filter { $0.state != .failed }.enumerated()
            .sorted { ($1.element.reads, $0.offset) < ($0.element.reads, $1.offset) }.map(\.element)
        for index in sorted.indices.dropFirst() where sorted[index].note != nil {
            sorted[index].repeatsNote = sorted[index].note == sorted[index - 1].note
        }
        lanes = sorted

        empty = entries.isEmpty ? Self.empty(state: state, status: status, route: route) : nil

        if let window = LoadWindow(status) {
            let length = window.end.timeIntervalSince(window.start)
            let present = window.fraction(date)
            now = present
            nowLabel = clock(date)
            axis = (0..<Self.tickCount).compactMap { index in
                let position = Double(index) / Double(Self.tickCount)
                // A label starts at its position, the present one is centred.
                if position < present + 0.05 && position + 0.09 > present { return nil }
                return Tick(position: position, label: clock(window.start.addingTimeInterval(position * length)))
            }
        } else {
            now = nil
            nowLabel = nil
            axis = []
        }

        (columns, rows) = Self.table(snapshot.readsByActor(on: date), records.filter(\.isRead))
    }

    /// Why there are no lanes. Only a state that says so claims that no agent
    /// runs; where something is wrong the banner says what.
    private static func empty(state: MonitorState, status: AgentStatus?, route: Route) -> Empty {
        switch state {
        case .notRunning where route == .addFromOnePassword:
            return Empty(title: "No secrets yet", detail: "Add the first one from 1Password.")
        case .notRunning:
            return Empty(title: "No agent is running", detail: "Load secrets starts one.")
        case .starting:
            return Empty(title: "The agent is starting", detail: nil)
        case .incompatible, .failed:
            // That agent may still hold secrets.
            return Empty(title: "Nothing to show", detail: nil)
        case .running, .waitingForApproval:
            guard let status else { return Empty(title: "Nothing loaded", detail: nil) }
            return status.profileCannotBeRead
                ? Empty(title: "The profile cannot be read", detail: nil)
                : Empty(title: "No secrets in the profile", detail: "Add one from 1Password.")
        }
    }

    /// Since when the values are held that were loaded before today.
    private static func loaded(
        _ date: Date, today: DateInterval, _ calendar: Calendar, clock: (Date) -> String
    ) -> String {
        if calendar.dateInterval(of: .day, for: today.start.addingTimeInterval(-1))?.contains(date) == true {
            return "Loaded yesterday at \(clock(date))."
        }
        var english = calendar
        english.locale = Locale(identifier: "en_US_POSIX")
        let parts = english.dateComponents([.month, .day], from: date)
        let month = english.shortMonthSymbols[(parts.month ?? 1) - 1]
        return "Loaded on \(parts.day ?? 0) \(month) at \(clock(date))."
    }

    /// `earlier` stands where no load of today can be named.
    private static func sentence(_ today: [AuditRecord], earlier: String?, clock: (Date) -> String) -> String {
        guard let latest = today.last(where: \.isLoad) else {
            // With no load, a row that asked 1Password is a failed attempt, unless
            // it was ended on purpose: by `Cancel`, or by a clear (`Forget`, or
            // a sleep or a screen lock where the policy says so).
            let ended = [AgentErrorCode.cancelled, .cleared].map(\.rawValue)
            let attempt = today.last { $0.entry.cached == false && !ended.contains($0.entry.error ?? "") }
            let failed = attempt.map { " The last attempt failed at \(clock($0.date))." } ?? ""
            return (earlier ?? "Nothing loaded yet today.") + failed
        }
        let count = today.count { $0.isRead && $0.entry.cached == true }
        let answered =
            count == 0
            ? "No reads answered from memory yet."
            : "\(count) \(count == 1 ? "read" : "reads") answered from memory."
        return "\(answered) Last loaded at \(clock(latest.date))."
    }

    private static func lane(_ entry: EntryStatus, _ model: LaneModel) -> Lane {
        let name = model.displayName
        let state: Lane.State
        let remaining: String
        if !entry.fresh && entry.lastError != nil {
            (state, remaining) = (.failed, "failed")
        } else if entry.fresh {
            (state, remaining) = (.fresh, ConsoleRouter.span(model.timeLeft ?? 0))
        } else if entry.cachedAt != nil {
            (state, remaining) = (.expired, "expired")
        } else {
            (state, remaining) = (.notLoaded, "not loaded")
        }
        let error =
            state == .failed
            ? entry.lastError.map {
                ErrorText(code: entry.lastErrorCode ?? AgentErrorCode(rawValue: ""), message: $0)
            } : nil
        let note = error?.sentence
        let reads = "\(model.reads) \(model.reads == 1 ? "read" : "reads") since loading"
        let sentence =
            switch state {
            case .fresh: "\(name), \(reads), \(remaining) left"
            case .expired: "\(name), \(reads), expired"
            case .failed: "\(name), failed: \(note ?? "")"
            case .notLoaded: "\(name), not loaded"
            }
        return Lane(
            name: model.name, displayName: name, state: state, reads: model.reads, marks: model.marks,
            held: model.held, readsText: state == .failed ? "–" : "\(model.reads)", remaining: remaining, note: note,
            noteDetail: error?.detail, sentence: sentence)
    }

    private static func table(_ counts: [String: [String: Int]], _ reads: [AuditRecord]) -> ([Column], [Row]) {
        var totals: [String: Int] = [:]
        for callers in counts.values {
            totals.merge(callers, uniquingKeysWith: +)
        }
        let ranked = totals.sorted { ($1.value, $0.key) < ($0.value, $1.key) }.map(\.key)
        let shown = Array(ranked.prefix(maxColumns))
        let rest = ranked.dropFirst(maxColumns)

        // Who a key stands for comes from its labels, not from its text.
        var labels: [String: (person: Bool, traced: Traced)] = [:]
        // The keys that are drawn as something else.
        var marked: [String: String] = [:]
        for read in reads {
            let caller = read.caller
            let known = labels[caller.key] ?? (false, .fully)
            labels[caller.key] = (known.person || caller.isPerson, max(known.traced, caller.traced))
            if caller.drawnKey != caller.key {
                marked[caller.key] = caller.drawnKey
            }
        }
        let drawn = { (key: String) in marked[key] ?? key }
        var columns = shown.map { key in
            Column(
                title: drawn(key), isPerson: labels[key]?.person ?? false, traced: labels[key]?.traced ?? .fully,
                isOthers: false, help: drawn(key))
        }
        let traced = { (key: String) in labels[key]?.traced ?? .fully }
        let others = [rest.filter { traced($0) == .fully }, rest.filter { traced($0) != .fully }].filter { !$0.isEmpty }
        for keys in others {
            columns.append(
                Column(
                    title: "others", isPerson: false, traced: keys.map(traced).max() ?? .fully, isOthers: true,
                    help: "Everybody else: \(keys.map(drawn).joined(separator: ", "))"))
        }

        let total = { (callers: [String: Int]) in callers.values.reduce(0, +) }
        let rows = counts.sorted { (total($1.value), $0.key) < (total($0.value), $1.key) }.map { name, callers in
            let cells = shown.map { callers[$0] ?? 0 }
            let sums = others.map { $0.reduce(0) { $0 + (callers[$1] ?? 0) } }
            return Row(name: name, displayName: CallerLabel.neutralize(name), counts: cells + sums)
        }
        return (columns, rows)
    }
}

extension TodayModel {
    /// What the Today screen of `monitor` shows at `now`.
    @MainActor
    public init(monitor: AgentMonitor, now: Date) {
        self.init(
            state: monitor.state, status: monitor.status, snapshot: monitor.snapshot, now: now, route: monitor.route)
    }
}
