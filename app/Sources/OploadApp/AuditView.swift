// The audit log: every request the agent handled, newest first, and by click how
// the caller of one was found.
import OploadKit
import SwiftUI

struct AuditView: View {
    @Environment(AgentMonitor.self) private var monitor
    @Environment(ConsoleRouter.self) private var router

    @State private var chosen: Chosen?

    private struct Chosen: Identifiable {
        let record: AuditRecord
        let model: AuditModel
        var id: ObjectIdentifier { ObjectIdentifier(record) }
    }

    var body: some View {
        // Only the date in the time column depends on the clock.
        TimelineView(.periodic(from: .now, by: 60)) { timeline in
            let model = AuditModel(
                snapshot: monitor.snapshot, filter: router.auditShows, secret: router.auditFilter,
                reader: router.auditReader, now: timeline.date)
            AuditContent(
                model: model, filter: Bindable(router).auditShows,
                removeFilter: {
                    router.auditFilter = nil
                    router.auditReader = nil
                },
                choose: { chosen = Chosen(record: $0, model: model) })
        }
        .sheet(item: $chosen) { CallerDetailView(model: $0.model, record: $0.record) }
    }
}

/// What an `AuditModel` looks like. It knows no monitor and no clock.
struct AuditContent: View {
    let model: AuditModel
    @Binding var filter: AuditModel.Filter
    /// False for the pictures: a lazy stack cannot be drawn off screen.
    var lazy = true
    var removeFilter: () -> Void = {}
    var choose: (AuditRecord) -> Void = { _ in }

    @Environment(\.colorScheme) private var scheme
    @Environment(\.colorSchemeContrast) private var contrast

    private var theme: Theme { Theme(scheme, contrast) }

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            header
            GeometryReader { space in
                table(AuditColumns(width: space.size.width))
                    .frame(width: space.size.width, height: space.size.height, alignment: .top)
            }
            Text("Select a row to see how the caller was found. Amber callers could not be fully traced.")
                .font(.system(size: 13))
                .foregroundStyle(theme.secondary)
                .fixedSize(horizontal: false, vertical: true)
        }
        .font(.system(size: 14))
        .padding(.horizontal, 32)
        .padding(.vertical, 26)
    }

    private var header: some View {
        VStack(alignment: .leading, spacing: 8) {
            ViewThatFits(in: .horizontal) {
                HStack {
                    ScreenTitle("Audit log")
                    Spacer(minLength: 16)
                    picker
                }
                VStack(alignment: .leading, spacing: 8) {
                    ScreenTitle("Audit log")
                    picker
                }
            }
            // A name from the log must not push the table off the screen.
            let sentence = model.heading
            Text(verbatim: sentence)
                .foregroundStyle(theme.secondary)
                .lineLimit(2)
                .truncationMode(.middle)
                .fixedSize(horizontal: false, vertical: true)
                .help(sentence)
                .accessibilityLabel(sentence)
            if let unreadable = model.unreadableText {
                Text(verbatim: unreadable)
                    .foregroundStyle(theme.secondary)
                    .fixedSize(horizontal: false, vertical: true)
                    .help(AuditModel.unreadableHelp)
            }
            if model.isScoped {
                Button(action: removeFilter) {
                    Label(model.isReaderScoped ? "Show all requests" : "Show all secrets", systemImage: "xmark.circle")
                }
                .help(model.isReaderScoped ? "Remove the filter for one reader" : "Remove the filter for one secret")
                .accessibilityLabel(
                    model.isReaderScoped
                        ? "Remove the reader filter and show all requests"
                        : "Remove the secret filter and show all secrets")
            }
        }
    }

    private var picker: some View {
        Picker("Filter", selection: $filter) {
            ForEach(AuditModel.Filter.allCases, id: \.self) { Text(verbatim: $0.label).tag($0) }
        }
        .pickerStyle(.segmented)
        .tint(theme.accent)
        .labelsHidden()
        .fixedSize()
        .accessibilityLabel("Filter the requests")
    }

    private func table(_ columns: AuditColumns) -> some View {
        VStack(spacing: 0) {
            columns.line {
                title("Time")
                title("Secret")
                title(columns.answeredTitle)
                if !columns.isCompact {
                    title("Asked by")
                }
            }
            .accessibilityAddTraits(.isHeader)
            Divider()
            if let empty = model.emptyText {
                Text(verbatim: empty)
                    .foregroundStyle(theme.secondary)
                    .frame(maxWidth: .infinity)
                    .padding(.vertical, 28)
                Spacer(minLength: 0)
            } else {
                ScrollView {
                    if lazy {
                        LazyVStack(spacing: 0) { rows(columns) }
                    } else {
                        VStack(spacing: 0) { rows(columns) }
                    }
                }
            }
        }
        .card()
    }

    private func title(_ text: String) -> some View {
        Text(verbatim: text)
            .font(.system(size: 12, weight: .medium))
            .tracking(0.7)
            .textCase(.uppercase)
            .foregroundStyle(theme.secondary)
    }

    private func rows(_ columns: AuditColumns) -> some View {
        ForEach(model.records, id: \.listID) { record in
            let row = model.row(record)
            Button {
                choose(record)
            } label: {
                line(row, columns).contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .help("Show how the caller was found")
            .accessibilityElement(children: .ignore)
            .accessibilityAddTraits(.isButton)
            .accessibilityLabel(row.sentence)
            .accessibilityHint("Shows how the caller was found")
            .accessibilityAction { choose(record) }
            Divider()
        }
    }

    private func line(_ row: AuditModel.Row, _ columns: AuditColumns) -> some View {
        columns.line {
            Text(verbatim: row.time)
                .font(.system(size: 12, design: .monospaced))
                .foregroundStyle(theme.secondary)
            // A name from the log has no limit of its own.
            Text(verbatim: row.secret?.breakable ?? "–")
                .font(.system(size: 12, weight: .medium, design: .monospaced))
                .foregroundStyle(row.secret == nil ? theme.secondary : .primary)
                .lineLimit(4)
                .help(row.secret ?? "")
            if columns.isCompact {
                VStack(alignment: .leading, spacing: 3) {
                    answered(row)
                    caller(row)
                }
            } else {
                answered(row)
                caller(row)
            }
        }
        .font(.system(size: 13))
    }

    private func answered(_ row: AuditModel.Row) -> some View {
        Text(verbatim: row.answer.text)
            .foregroundStyle(row.answer.tone.color(theme))
            .lineLimit(4)
            .help(row.answer.text)
    }

    private func caller(_ row: AuditModel.Row) -> some View {
        let caller = row.caller
        let name = Text(verbatim: row.callerName)
            .fontWeight(caller.isPerson ? .bold : .medium)
            .foregroundStyle(row.callerTone.color(theme))
        let mark = Text(verbatim: row.callerMark.map { " \($0)" } ?? "")
            .foregroundStyle(row.callerTone.color(theme))
        let context = Text(verbatim: caller.context.map { "  \($0)" } ?? "").foregroundStyle(theme.secondary)
        return Text("\(name)\(mark)\(context)")
    }
}

/// The widths of the columns in a table of `width`: four, or three where four do
/// not fit and the caller goes under the answer.
struct AuditColumns {
    let width: CGFloat

    private static let time: CGFloat = 128
    /// Here the date of an older entry takes a line of its own.
    private static let compactTime: CGFloat = 84
    private static let narrowest: CGFloat = 652

    /// Its texts are the longest: a wide window gives it a part of the room.
    private var answered: CGFloat { (188 + (width - Self.narrowest) / 4).rounded(.down) }

    var isCompact: Bool { width < Self.narrowest }
    /// The narrow layout has the caller under the answer and no header of its own.
    var answeredTitle: String { isCompact ? "Answered / asked by" : "Answered" }

    func line(@ViewBuilder _ cells: () -> some View) -> some View {
        let time = isCompact ? Self.compactTime : Self.time
        let rest = width - time - (isCompact ? 0 : answered)
        let secret = (rest * 0.52).rounded(.down)
        let last = (rest * 0.48).rounded(.down)
        let widths = isCompact ? [time, secret, last] : [time, secret, answered, last]
        return HStack(alignment: .firstTextBaseline, spacing: 0) {
            Group(subviews: cells()) { subviews in
                ForEach(Array(subviews.enumerated()), id: \.element.id) { index, cell in
                    cell
                        .fixedSize(horizontal: false, vertical: true)
                        .padding(.horizontal, 8)
                        .frame(width: widths[index], alignment: .leading)
                }
            }
        }
        .padding(.vertical, 9)
        .frame(maxWidth: .infinity, alignment: .leading)
    }
}

extension AuditModel.Tone {
    func color(_ theme: Theme) -> Color {
        switch self {
        case .memory: theme.accent
        case .untraced: theme.waiting
        case .failed: theme.failure
        case .plain: .primary
        }
    }
}

extension AuditRecord {
    fileprivate var listID: ObjectIdentifier { ObjectIdentifier(self) }
}
