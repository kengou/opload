// The one place that turns the caller fields of the agent into text. The Go side
// decides who the caller is (caller*.go); nothing here guesses or renames.

/// How far the agent could follow the chain of processes behind a request. The
/// larger one is the worse one.
public enum Traced: Int, Sendable, Hashable, Comparable {
    case fully, partly, not

    /// A word this app does not know, and none at all, count as not traced.
    public init(_ trace: String?) {
        self = trace == "traced" ? .fully : trace == "partly" ? .partly : .not
    }

    /// Nil for a whole chain: that is the normal case and needs no words.
    public var words: String? {
        switch self {
        case .fully: nil
        case .partly: "partly traced"
        case .not: "not traced"
        }
    }

    /// Behind a name.
    public var mark: String? { words.map { "(\($0))" } }

    public static func < (one: Self, other: Self) -> Bool { one.rawValue < other.rawValue }
}

/// A caller as the app shows it. Attribution only: nothing is allowed or refused
/// because of a label.
public struct CallerLabel: Sendable, Hashable {
    /// Who asked, without `via`: the key that reads are grouped by.
    public let key: String
    /// `key` as it is drawn: marked when it reads as the app or the agent.
    public let drawnKey: String
    /// The program or script closest to the client, as it is drawn.
    public let via: String?
    /// Where the session runs, such as `in iTerm2`: the detail line.
    public let context: String?
    /// True only when the actor is exactly `you`: a person typed the command.
    public let isPerson: Bool
    public let traced: Traced
    /// True when the chain was not fully traced: shown in amber.
    public var isUntraced: Bool { traced != .fully }

    /// `claude`, `you via release.sh`: as it is drawn.
    public var name: String { via.map { "\(drawnKey) via \($0)" } ?? drawnKey }

    public init(actor: String?, via: String?, context: String?, trace: String?, pname: String) {
        // Only the actor field, exact scalar by scalar, gives the bare words.
        let bare = ["you", "unknown"].first { word in
            actor?.unicodeScalars.elementsEqual(word.unicodeScalars) ?? false
        }
        isPerson = bare == "you"
        traced = Traced(trace)
        var logged = ""
        if let named = bare ?? Self.marked(actor) {
            key = named
            logged = actor ?? ""
        } else if trace == nil || trace == "untraceable", let claimed = Self.marked(pname) {
            // The client's own claim.
            key = claimed
            logged = pname
        } else {
            key = "unknown"
        }
        drawnKey = Self.drawn(key, loggedAs: logged)
        self.via = Self.marked(via).map { Self.drawn($0, loggedAs: via ?? "") }
        self.context = context.flatMap { $0.isEmpty ? nil : Self.clean($0) }
    }

    public init(entry: AuditEntry) {
        self.init(
            actor: entry.actor, via: entry.via, context: entry.context, trace: entry.trace,
            pname: entry.pname)
    }

    /// The caller of the batch in flight. It carries no trace, so `isUntraced`
    /// says nothing here.
    public init(fetching: Fetching) {
        self.init(actor: fetching.actor, via: fetching.via, context: nil, trace: nil, pname: "")
    }

    public var detail: String? { context }

    /// A name a process chose, cleaned, cut and trimmed; nil when nothing is
    /// left. One that reads as the person or as `unknown` gets ` (program)`, as
    /// the Go side writes it (`processLabel` in caller_darwin.go).
    private static func marked(_ text: String?) -> String? {
        // Trimmed after the cut, so padding cannot push a mark out.
        let label = trimmed(clean(text ?? ""))
        guard !label.isEmpty else { return nil }
        let folded = label.lowercased()
        let afterYou = folded.unicodeScalars.dropFirst(3).first
        let claims = folded == "you" || folded == "unknown"
            || (folded.hasPrefix("you") && afterYou?.properties.isWhitespace == true)
        let mark = " (program)"
        guard claims, !label.hasSuffix(mark) else { return label }
        let room = 64 - mark.unicodeScalars.count
        return trimmed(String(String.UnicodeScalarView(label.unicodeScalars.prefix(room)))) + mark
    }

    /// `label` with ` (program)` when the name reads as the agent or the app.
    /// Both the logged name and the label count: a label would show a tab as `?`,
    /// and it is cut, so that padding leaves only the name of what stood before it.
    /// The app's and the agent's own rows are told apart before this is asked.
    private static func drawn(_ label: String, loggedAs logged: String) -> String {
        let mark = " (program)"
        guard looksLikeADrawnName(logged) || looksLikeADrawnName(label), !label.hasSuffix(mark) else {
            return label
        }
        return label + mark
    }

    /// Whether `name` is `agent`, `Opload agent` or `Opload app`, or begins with
    /// one of them and a space, whatever its case and its whitespace.
    private static func looksLikeADrawnName(_ name: String) -> Bool {
        let words = name.unicodeScalars.split(whereSeparator: \.properties.isWhitespace).map(String.init)
        // A space after the last word too: `agent` is, `agents` is not.
        let folded = (words.joined(separator: " ").lowercased() + " ").unicodeScalars
        return ["agent ", "opload agent ", "opload app "].contains { folded.starts(with: $0.unicodeScalars) }
    }

    private static func trimmed(_ text: String) -> String {
        var scalars = Substring(text).unicodeScalars
        while scalars.first?.properties.isWhitespace == true { scalars.removeFirst() }
        while scalars.last?.properties.isWhitespace == true { scalars.removeLast() }
        return String(scalars)
    }

    /// `text` safe to display, at most 64 scalars: for caller labels and other
    /// free text.
    public static func clean(_ text: String) -> String {
        neutralize(String(String.UnicodeScalarView(text.unicodeScalars.prefix(64))))
    }

    /// `text` safe to display, whole: for secret names. The audit files are
    /// user-writable. Controls and invisible characters become `?`, as the Go side
    /// writes them; removing them could turn a fake into `you`.
    public static func neutralize(_ text: String) -> String {
        var result = String.UnicodeScalarView()
        for scalar in text.unicodeScalars {
            result.append(isHidden(scalar) ? "?" : scalar)
        }
        return String(result)
    }

    private static func isHidden(_ scalar: Unicode.Scalar) -> Bool {
        switch scalar.properties.generalCategory {
        case .control, .format, .lineSeparator, .paragraphSeparator: true
        // Soft hyphen, fillers, variation selectors, unassigned invisibles.
        default: scalar.properties.isDefaultIgnorableCodePoint || scalar == "\u{FFFD}"
        }
    }
}
