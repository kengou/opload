// The doctor's checks. They run only on the button: one of them may make
// 1Password ask for an approval.
import OploadKit
import SwiftUI

/// Kept while the app runs: a run that is out stays the only one when the user
/// leaves the screen and comes back, and the time of the last one stays.
@MainActor
private enum KeptDoctor {
    private static var kept: DoctorModel?

    static func model(monitor: AgentMonitor, router: ConsoleRouter) -> DoctorModel {
        if let kept, kept.router === router { return kept }
        let model = DoctorModel(monitor: monitor, router: router)
        kept = model
        return model
    }
}

struct DoctorView: View {
    @Environment(AgentMonitor.self) private var monitor
    @Environment(ConsoleRouter.self) private var router

    var body: some View {
        let model = KeptDoctor.model(monitor: monitor, router: router)
        ScrollView {
            DoctorContent(
                screen: model.screen,
                run: { Task { await model.run() } },
                perform: { fix in Task { await model.perform(fix) } },
                openSettings: { router.choose(.settings) })
        }
    }
}

/// What a `DoctorModel.Screen` looks like.
struct DoctorContent: View {
    let screen: DoctorModel.Screen
    var run: () -> Void = {}
    var perform: (DoctorModel.Fix) -> Void = { _ in }
    var openSettings: () -> Void = {}

    @Environment(\.colorScheme) private var scheme
    @Environment(\.colorSchemeContrast) private var contrast

    private static let wordWidth: CGFloat = 92
    private static let nameWidth: CGFloat = 140
    /// Narrower than this a row takes two lines.
    private static let tableWidth: CGFloat = 520

    private var theme: Theme { Theme(scheme, contrast) }

    var body: some View {
        VStack(alignment: .leading, spacing: 18) {
            header
            if let progress = screen.progress {
                HStack(spacing: 8) {
                    ProgressView().controlSize(.small)
                    Text(verbatim: progress)
                }
                .accessibilityElement(children: .combine)
            }
            if let problem = screen.problem {
                card(problem)
            }
            if !screen.rows.isEmpty {
                ViewThatFits(in: .horizontal) {
                    table(wide: true)
                        .frame(minWidth: Self.tableWidth, idealWidth: Self.tableWidth, maxWidth: .infinity)
                    table(wide: false)
                }
                .card()
            }
            Text("The comparison with your shell exists only as `opload doctor` in a terminal.")
                .font(.system(size: 13))
                .foregroundStyle(theme.secondary)
                .fixedSize(horizontal: false, vertical: true)
        }
        .font(.system(size: 14))
        .padding(.horizontal, 32)
        .padding(.vertical, 26)
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    private var header: some View {
        ViewThatFits(in: .horizontal) {
            HStack(spacing: 14) {
                titles
                Spacer(minLength: 0)
                runButton
            }
            VStack(alignment: .leading, spacing: 12) {
                titles.fixedSize(horizontal: false, vertical: true)
                runButton
            }
        }
    }

    private var titles: some View {
        VStack(alignment: .leading, spacing: 2) {
            ScreenTitle("Doctor")
            Text(verbatim: "Checks the setup end to end." + (screen.lastRun.map { " Last run \($0)." } ?? ""))
                .foregroundStyle(theme.secondary)
            Text(verbatim: screen.approvalNote)
                .foregroundStyle(theme.secondary)
        }
    }

    private var runButton: some View {
        Button("Run checks", action: run)
            .controlSize(.large)
            .disabled(!screen.canRun)
            .help("Run the agent's checks now")
    }

    private func card(_ problem: DoctorModel.Problem) -> some View {
        HStack(alignment: .firstTextBaseline, spacing: 12) {
            Image(systemName: "exclamationmark.circle")
                .foregroundStyle(theme.failure)
                .accessibilityHidden(true)
            VStack(alignment: .leading, spacing: 8) {
                if let title = problem.title {
                    Text(verbatim: title)
                        .font(.system(size: 15, weight: .semibold))
                        .accessibilityAddTraits(.isHeader)
                }
                Text(verbatim: problem.message)
                    .lineLimit(8)
                    .textSelection(.enabled)
                    .help(problem.help)
                if let fix = problem.fix {
                    button(fix)
                }
            }
            .fixedSize(horizontal: false, vertical: true)
            .frame(maxWidth: .infinity, alignment: .leading)
        }
        .padding(14)
        .card()
    }

    @ViewBuilder
    private func button(_ fix: DoctorModel.Fix) -> some View {
        switch fix {
        case .restartAgent:
            Button("Restart agent") { perform(fix) }
                .help("Stop the agent and start a new one")
        case .agent(let button):
            Button(button.label) { perform(fix) }
                .help(button.help ?? button.label)
        }
    }

    private func table(wide: Bool) -> some View {
        VStack(spacing: 0) {
            ForEach(screen.rows) { row in
                if row.id != screen.rows.first?.id {
                    Divider()
                }
                Group {
                    if wide {
                        HStack(alignment: .firstTextBaseline, spacing: 12) {
                            status(row).frame(width: Self.wordWidth, alignment: .leading)
                            name(row).frame(width: Self.nameWidth, alignment: .leading)
                            outcome(row)
                        }
                    } else {
                        VStack(alignment: .leading, spacing: 4) {
                            HStack(alignment: .firstTextBaseline, spacing: 12) {
                                status(row)
                                name(row)
                            }
                            outcome(row)
                        }
                    }
                }
                .frame(maxWidth: .infinity, alignment: .leading)
                .padding(.horizontal, 16)
                .padding(.vertical, 12)
                // A row with a button keeps it reachable.
                .accessibilityElement(children: row.offersSettings ? .contain : .ignore)
                .accessibilityLabel(row.spoken)
            }
        }
    }

    private func status(_ row: DoctorModel.Row) -> some View {
        let (symbol, color) =
            switch row.mark {
            case .ok: ("checkmark.circle", theme.accent)
            case .warning: ("exclamationmark.triangle", theme.waiting)
            case .failed: ("xmark.circle", theme.failure)
            }
        return Label {
            Text(verbatim: row.word).lineLimit(1)
        } icon: {
            Image(systemName: symbol)
        }
        .font(.system(size: 13, weight: .semibold))
        .foregroundStyle(color)
        .help(row.word)
    }

    private func name(_ row: DoctorModel.Row) -> some View {
        Text(verbatim: row.name)
            .fontWeight(.medium)
            .fixedSize(horizontal: false, vertical: true)
    }

    /// The text of the check, and the button that does what it advises.
    private func outcome(_ row: DoctorModel.Row) -> some View {
        VStack(alignment: .leading, spacing: 8) {
            detail(row)
            if row.offersSettings {
                Button(DoctorModel.openSettings, action: openSettings)
                    .help("Set the 1Password account")
            }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    private func detail(_ row: DoctorModel.Row) -> some View {
        Text(verbatim: row.detail)
            .foregroundStyle(theme.secondary)
            .lineLimit(10)
            .textSelection(.enabled)
            .fixedSize(horizontal: false, vertical: true)
            .help(row.help)
    }
}
