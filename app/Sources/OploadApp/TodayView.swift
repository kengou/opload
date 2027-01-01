// The Today screen: every secret from its load to its expiry, and who read what.
import OploadKit
import SwiftUI

struct TodayView: View {
    @Environment(AgentMonitor.self) private var monitor
    @Environment(ConsoleRouter.self) private var router
    @Environment(\.colorScheme) private var scheme
    @Environment(\.colorSchemeContrast) private var contrast

    var body: some View {
        // The times move on while nothing else changes.
        TimelineView(.periodic(from: .now, by: 10)) { timeline in
            ScrollView {
                TodayContent(model: TodayModel(monitor: monitor, now: timeline.date)) {
                    router.showAudit(of: $0)
                }
            }
        }
        .toolbar { actions }
    }

    @ToolbarContentBuilder
    private var actions: some ToolbarContent {
        ToolbarItemGroup(placement: .primaryAction) {
            if let main = TodayModel.mainButton(
                for: monitor.status, promptOpen: monitor.promptIsOpen, route: monitor.route)
            {
                let adds = main == .addFromOnePassword
                let label = adds ? "Add from 1Password" : "Load secrets"
                Button {
                    if adds {
                        router.addFromOnePassword()
                    } else {
                        Task { await monitor.load() }
                    }
                } label: {
                    Label(label, systemImage: adds ? "plus" : "touchid")
                        .labelStyle(.titleAndIcon)
                }
                .buttonStyle(.borderedProminent)
                .tint(Theme(scheme, contrast).accent)
                .onAccent(enabled: !(monitor.isLoading || monitor.promptIsOpen))
                .disabled(monitor.isLoading || monitor.promptIsOpen)
                .help(monitor.promptIsOpen ? ErrorText(code: .promptOpen, message: "").sentence : label)
                .accessibilityLabel(label)
            }

            Button {
                Task { await monitor.clear() }
            } label: {
                Label("Forget", systemImage: "trash")
            }
            .disabled(TodayModel.holdsNothing(monitor.status))
            .help("Forget the loaded secrets")
            .accessibilityLabel("Forget the loaded secrets")
        }
    }
}

/// What a `TodayModel` looks like. It knows no monitor and no clock.
struct TodayContent: View {
    let model: TodayModel
    var choose: (String) -> Void = { _ in }

    @Environment(\.colorScheme) private var scheme
    @Environment(\.colorSchemeContrast) private var contrast

    private static let nameWidth: CGFloat = 220
    private static let rightWidth: CGFloat = 132
    /// Within it: between the reads and the time left, and the latter's column.
    private static let figuresSpacing: CGFloat = 12
    private static let remainingWidth: CGFloat = 80
    /// The name column of the narrow layout, with the reads and the time left
    /// under each name.
    private static let narrowNameWidth: CGFloat = 164
    private static let spacing: CGFloat = 14
    /// Narrower than this the reads and the time left go under the name.
    private static let lanesWidth: CGFloat = 760
    private static let secretColumnWidth: CGFloat = 230
    /// What the secret's name gives way down to before the table scrolls: with
    /// three callers it fits the narrowest detail area.
    private static let leastSecretWidth: CGFloat = 88
    private static let callerColumnWidth: CGFloat = 96
    private static let tableWidth: CGFloat = 720

    private var theme: Theme { Theme(scheme, contrast) }

    var body: some View {
        VStack(alignment: .leading, spacing: 24) {
            VStack(alignment: .leading, spacing: 2) {
                ScreenTitle("Today")
                Text(verbatim: model.sentence)
                    .foregroundStyle(theme.secondary)
            }
            timeline
            if !model.rows.isEmpty {
                table
            }
        }
        .font(.system(size: 14))
        .padding(.horizontal, 32)
        .padding(.vertical, 26)
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    @ViewBuilder
    private var timeline: some View {
        if let empty = model.empty {
            VStack(spacing: 4) {
                Text(verbatim: empty.title).font(.system(size: 15, weight: .semibold))
                if let detail = empty.detail {
                    Text(verbatim: detail).foregroundStyle(theme.secondary)
                }
            }
            .frame(maxWidth: .infinity)
            .padding(.vertical, 20)
            .card()
        } else {
            VStack(alignment: .leading, spacing: 10) {
                ViewThatFits(in: .horizontal) {
                    HStack {
                        heading("From loading to expiry")
                        Spacer(minLength: 20)
                        legend
                    }
                    VStack(alignment: .leading, spacing: 6) {
                        heading("From loading to expiry")
                        legend
                    }
                }
                ViewThatFits(in: .horizontal) {
                    lanes(narrow: false)
                        .frame(minWidth: Self.lanesWidth, idealWidth: Self.lanesWidth, maxWidth: .infinity)
                    lanes(narrow: true)
                }
            }
        }
    }

    private var legend: some View {
        HStack(spacing: 18) {
            key("loaded from 1Password", theme.waiting, width: 3)
            key("read from memory", theme.accent, width: 2)
            key("now", .primary, width: 1)
        }
        .font(.system(size: 12))
        .foregroundStyle(theme.secondary)
    }

    private func key(_ text: String, _ color: Color, width: CGFloat) -> some View {
        HStack(spacing: 6) {
            Rectangle().fill(color).frame(width: width, height: 14)
            Text(verbatim: text)
        }
        .accessibilityElement(children: .combine)
    }

    private func heading(_ text: String) -> some View {
        Text(verbatim: text)
            .font(.system(size: 12, weight: .medium))
            .tracking(0.7)
            .textCase(.uppercase)
            .foregroundStyle(theme.secondary)
            .accessibilityAddTraits(.isHeader)
    }

    private func lanes(narrow: Bool) -> some View {
        VStack(spacing: narrow ? 10 : 4) {
            axis(narrow: narrow)
            ForEach(model.lanes) { lane in
                Button {
                    choose(lane.name)
                } label: {
                    Group {
                        if narrow {
                            narrowRow(lane)
                        } else {
                            row(lane)
                        }
                    }
                    .contentShape(Rectangle())
                }
                .buttonStyle(.plain)
                // The whole name: the lane may cut it.
                .help("Show \(lane.displayName) in audit log")
                .accessibilityLabel(lane.sentence)
                .accessibilityHint("Shows the reads of this secret in the audit log")
            }
        }
    }

    private func axis(narrow: Bool) -> some View {
        let expiry = model.axis.isEmpty ? "" : "expires in"
        // Half the ticks where there is half the room.
        let ticks = narrow ? model.axis.filter { Int(($0.position * 8).rounded()) % 2 == 0 } : model.axis
        return HStack(spacing: Self.spacing) {
            if narrow {
                Text(verbatim: expiry.isEmpty ? "reads" : "reads · \(expiry)")
                    .padding(.leading, 10)
                    .frame(width: Self.narrowNameWidth, alignment: .leading)
            } else {
                Color.clear.frame(width: Self.nameWidth, height: 16)
            }
            GeometryReader { space in
                ZStack(alignment: .topLeading) {
                    ForEach(ticks.filter { clear($0, of: space.size.width) }, id: \.position) { tick in
                        Text(verbatim: tick.label)
                            .fixedSize()
                            .offset(x: tick.position * space.size.width)
                    }
                    if let now = model.now, let label = model.nowLabel {
                        Text(verbatim: label)
                            .foregroundStyle(Color.primary)
                            .fixedSize()
                            .position(x: centre(now, space.size.width), y: 7)
                    }
                }
                .frame(maxWidth: .infinity, alignment: .topLeading)
            }
            .frame(height: 16)
            if !narrow {
                // In the columns of `figures`.
                HStack(spacing: Self.figuresSpacing) {
                    Text("reads")
                    Text(verbatim: expiry)
                        .frame(minWidth: Self.remainingWidth, alignment: .trailing)
                }
                .fixedSize()
                .padding(.trailing, 6)
                .frame(width: Self.rightWidth, alignment: .trailing)
            }
        }
        .font(.system(size: 11, design: .monospaced))
        .foregroundStyle(theme.secondary)
        .accessibilityHidden(true)
    }

    /// The middle of the present's label: inside the track.
    private func centre(_ now: Double, _ width: CGFloat) -> CGFloat {
        min(max(now * width, 18), width - 18)
    }

    /// Whether the label of `tick` stays off the present's one in a track of
    /// `width`: a label is about 36 pt and starts at its position.
    private func clear(_ tick: TodayModel.Tick, of width: CGFloat) -> Bool {
        guard let now = model.now else { return true }
        let start = tick.position * width
        return start + 40 < centre(now, width) - 18 || start > centre(now, width) + 22
    }

    private func row(_ lane: TodayModel.Lane) -> some View {
        HStack(spacing: Self.spacing) {
            name(lane)
                .frame(width: Self.nameWidth, alignment: .leading)
            track(lane)
                .overlay(alignment: .leading) {
                    if !lane.repeatsNote {
                        note(lane).lineLimit(2)
                    }
                }
            figures(lane)
                .padding(.trailing, 6)
                .frame(width: Self.rightWidth, alignment: .trailing)
        }
        .font(.system(size: 13, design: .monospaced))
        .padding(.vertical, 3)
    }

    /// The reads and the time left under the name, and an error under both.
    private func narrowRow(_ lane: TodayModel.Lane) -> some View {
        VStack(alignment: .leading, spacing: 4) {
            HStack(spacing: Self.spacing) {
                VStack(alignment: .leading, spacing: 2) {
                    name(lane)
                    figures(lane)
                        .font(.system(size: 12, design: .monospaced))
                        .padding(.leading, 10)
                }
                .frame(width: Self.narrowNameWidth, alignment: .leading)
                track(lane)
            }
            if lane.note != nil && !lane.repeatsNote {
                note(lane)
                    .fixedSize(horizontal: false, vertical: true)
                    .frame(maxWidth: .infinity, alignment: .leading)
            }
        }
        .font(.system(size: 13, design: .monospaced))
    }

    private func name(_ lane: TodayModel.Lane) -> some View {
        Text(verbatim: lane.displayName)
            .lineLimit(1)
            .truncationMode(.middle)
            .foregroundStyle(lane.state == .failed ? theme.failure : .primary)
            .padding(.leading, 10)
    }

    private func figures(_ lane: TodayModel.Lane) -> some View {
        let failed = lane.state == .failed
        return HStack(spacing: Self.figuresSpacing) {
            Text(verbatim: lane.readsText)
                .foregroundStyle(failed ? theme.secondary : theme.accent)
            Text(verbatim: lane.remaining)
                .foregroundStyle(failed ? theme.failure : theme.secondary)
                .frame(minWidth: Self.remainingWidth, alignment: .trailing)
        }
        .fixedSize()
    }

    @ViewBuilder
    private func note(_ lane: TodayModel.Lane) -> some View {
        if let note = lane.note {
            Text(verbatim: note)
                .font(.system(size: 12))
                .foregroundStyle(theme.failure)
                .padding(.leading, 10)
                .help(lane.noteDetail ?? note)
        }
    }

    private func track(_ lane: TodayModel.Lane) -> some View {
        // The line of the present reaches 4 pt above and below the track.
        Canvas { context, size in
            let track = CGRect(x: 0, y: 4, width: size.width, height: size.height - 8)
            let corners = CGSize(width: 4, height: 4)
            context.fill(Path(roundedRect: track, cornerSize: corners), with: .color(.primary.opacity(0.05)))
            let x = { (position: Double, width: CGFloat) in min(position * size.width, size.width - width) }
            let bar = { (position: Double, width: CGFloat, height: CGFloat) in
                Path(CGRect(x: x(position, width), y: (size.height - height) / 2, width: width, height: height))
            }
            if let held = lane.held, lane.state != .failed {
                let span = CGRect(
                    x: held.lowerBound * size.width, y: track.minY,
                    width: (held.upperBound - held.lowerBound) * size.width, height: track.height)
                context.fill(
                    Path(roundedRect: span, cornerSize: corners),
                    with: .color(theme.accent.opacity(lane.state == .expired ? 0.05 : 0.13)))
            }
            for mark in lane.marks {
                context.fill(bar(mark, 2, 14), with: .color(theme.accent))
            }
            if let held = lane.held {
                context.fill(
                    bar(held.lowerBound, 3, 20), with: .color(lane.state == .failed ? theme.failure : theme.waiting))
            } else if lane.state == .failed {
                context.fill(bar(0, 3, 20), with: .color(theme.failure))
            }
            if let now = model.now {
                context.fill(bar(now, 1, size.height), with: .color(.primary))
            }
        }
        .frame(height: 38)
        .padding(.vertical, -4)
    }

    private var table: some View {
        VStack(alignment: .leading, spacing: 10) {
            heading("Who read what today")
            // Sideways on its own where the columns do not fit.
            ViewThatFits(in: .horizontal) {
                grid(secretWidth: Self.leastSecretWidth)
                    .frame(minWidth: leastWidth, idealWidth: leastWidth, maxWidth: .infinity)
                ScrollView(.horizontal) {
                    grid(secretWidth: Self.secretColumnWidth).frame(width: neededWidth)
                }
            }
            Text(
                "The caller is the program that started the work, not the shell or terminal it ran in. "
                    + "\"you\" is a command typed straight into a shell."
            )
            .font(.system(size: 12))
            .foregroundStyle(theme.secondary)
            .fixedSize(horizontal: false, vertical: true)
        }
        // With many callers it takes more than the usual width, if there is room.
        .frame(maxWidth: max(Self.tableWidth, neededWidth), alignment: .leading)
    }

    private var callersWidth: CGFloat {
        CGFloat(model.columns.count) * Self.callerColumnWidth
    }

    private var neededWidth: CGFloat { Self.secretColumnWidth + callersWidth }

    private var leastWidth: CGFloat { Self.leastSecretWidth + callersWidth }

    private func grid(secretWidth: CGFloat) -> some View {
        Grid(alignment: .leading, horizontalSpacing: 0, verticalSpacing: 0) {
            GridRow(alignment: .bottom) {
                cell(heading("Secret"))
                    .frame(minWidth: secretWidth, maxWidth: .infinity, alignment: .leading)
                ForEach(Array(model.columns.enumerated()), id: \.offset) { _, column in
                    cell(header(column))
                        .frame(width: Self.callerColumnWidth, alignment: .trailing)
                        .gridColumnAlignment(.trailing)
                }
            }
            ForEach(model.rows) { row in
                Divider().gridCellUnsizedAxes(.horizontal)
                GridRow {
                    cell(
                        Text(verbatim: row.displayName)
                            .font(.system(size: 13, weight: .medium, design: .monospaced))
                            .lineLimit(1)
                            .truncationMode(.middle)
                            .help(row.displayName)
                    )
                    .accessibilityAddTraits(.isHeader)
                    ForEach(Array(zip(model.columns, row.counts).enumerated()), id: \.offset) { _, pair in
                        count(pair.1, of: row, by: pair.0)
                    }
                }
            }
        }
        .font(.system(size: 13))
        .card()
        .accessibilityElement(children: .contain)
        .accessibilityLabel("Who read what today")
    }

    private func cell(_ content: some View) -> some View {
        content
            .padding(.horizontal, 12)
            .padding(.vertical, 9)
    }

    /// A long name takes two lines and is then cut in the middle; the marks have
    /// lines of their own and are never cut. The whole label is the help.
    private func header(_ column: TodayModel.Column) -> some View {
        let parts = column.header
        let label = [column.help, column.traced.words].compactMap(\.self).joined(separator: ", ")
        return VStack(alignment: .trailing, spacing: 1) {
            Text(verbatim: parts.name)
                .font(.system(size: 11, weight: column.isPerson ? .bold : parts.isItalic ? .regular : .medium))
                .italic(parts.isItalic)
                .tracking(0.7)
                .textCase(parts.isUppercased ? .uppercase : nil)
                .lineLimit(parts.mark == nil ? 2 : 1)
                .truncationMode(.middle)
            ForEach([parts.mark, parts.untracedMark].compactMap(\.self), id: \.self) { mark in
                Text(verbatim: mark)
                    .font(.system(size: 11))
                    .fixedSize()
            }
        }
        .foregroundStyle(column.isUntraced ? theme.waiting : column.isPerson ? .primary : theme.secondary)
        .multilineTextAlignment(.trailing)
        .fixedSize(horizontal: false, vertical: true)
        .help(label)
        .accessibilityElement(children: .ignore)
        .accessibilityLabel(label)
        .accessibilityAddTraits(.isHeader)
    }

    private func count(_ count: Int, of row: TodayModel.Row, by column: TodayModel.Column) -> some View {
        let reads = count == 0 ? "no reads" : "\(count) \(count == 1 ? "read" : "reads")"
        let name = column.isOthers ? "everybody else" : column.title
        let who = [name, column.traced.words].compactMap(\.self).joined(separator: ", ")
        return cell(
            Text(verbatim: count == 0 ? "·" : "\(count)")
                .foregroundStyle(count == 0 ? theme.secondary : .primary)
        )
        .accessibilityLabel("\(row.displayName), \(who): \(reads)")
    }
}
