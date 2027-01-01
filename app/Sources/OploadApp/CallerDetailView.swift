// One request: what happened, who asked, and who else read the secret. The
// process chain is not stored, so how a caller is named is told in words, folded.
import OploadKit
import SwiftUI

/// The sheet over the audit log.
struct CallerDetailView: View {
    let model: AuditModel
    let record: AuditRecord

    @Environment(\.dismiss) private var dismiss

    var body: some View {
        VStack(spacing: 0) {
            ScrollView {
                CallerDetailContent(model: model, record: record)
            }
            Divider()
            HStack {
                Spacer()
                Button("Done") { dismiss() }
                    .keyboardShortcut(.cancelAction)
                    .help("Close and go back to the audit log")
            }
            .padding(14)
        }
        .frame(width: 560, height: 460)
    }
}

struct CallerDetailContent: View {
    let model: AuditModel
    let record: AuditRecord

    @Environment(\.colorScheme) private var scheme
    @Environment(\.colorSchemeContrast) private var contrast

    @State var explains = false

    private var theme: Theme { Theme(scheme, contrast) }

    var body: some View {
        let row = model.row(record)
        VStack(alignment: .leading, spacing: 18) {
            Text(verbatim: row.secret ?? "Request without a secret")
                .font(.system(size: 17, weight: .semibold, design: row.secret == nil ? .default : .monospaced))
                .textSelection(.enabled)
                .accessibilityAddTraits(.isHeader)
            request(row)
            if let readers = model.readers(of: record) {
                section("Who has read it") { list(readers) }
            }
            explanation
        }
        .font(.system(size: 13))
        .fixedSize(horizontal: false, vertical: true)
        .padding(24)
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    /// Only the lines that have something to say.
    private func request(_ row: AuditModel.Row) -> some View {
        let entry = record.entry
        let caller = row.caller
        return VStack(alignment: .leading, spacing: 7) {
            field("What happened", row.answer.text, row.answer.tone.color(theme))
            // `skipped` alone does not say why.
            if row.answer.text == "skipped", let error = entry.error {
                field("Reason", CallerLabel.neutralize(String(error.prefix(200))))
            }
            field(
                "Asked by", [row.callerName, row.callerMark].compactMap(\.self).joined(separator: " "),
                caller.isUntraced ? theme.waiting : .primary)
            // A complete chain is the normal case and needs no words.
            if caller.isUntraced || AuditModel.isAgentsOwn(entry) {
                field("", AuditModel.traceText(entry), theme.secondary)
            }
            if let context = caller.context { field("Where", context) }
            field("When", row.time)
            if let vault = entry.vault, !vault.isEmpty { field("Vault", CallerLabel.clean(vault)) }
        }
        .frame(maxWidth: .infinity, alignment: .leading)
        .card(padding: 14)
    }

    @ViewBuilder
    private func list(_ readers: [AuditModel.Reader]) -> some View {
        if readers.isEmpty {
            Text(verbatim: AuditModel.noReadersText(record.entry))
                .foregroundStyle(theme.secondary)
        }
        ForEach(Array(readers.enumerated()), id: \.offset) { _, reader in
            HStack(alignment: .firstTextBaseline, spacing: 10) {
                Text(verbatim: [reader.name, reader.traced.mark].compactMap(\.self).joined(separator: " "))
                    .fontWeight(.medium)
                    .foregroundStyle(reader.traced == .fully ? .primary : theme.waiting)
                Spacer()
                Text(verbatim: reader.text)
                    .monospacedDigit()
                    .foregroundStyle(theme.secondary)
            }
            .accessibilityElement(children: .combine)
        }
    }

    private var explanation: some View {
        VStack(alignment: .leading, spacing: 8) {
            Button {
                explains.toggle()
            } label: {
                HStack(spacing: 6) {
                    Image(systemName: explains ? "chevron.down" : "chevron.right")
                        .font(.system(size: 10, weight: .semibold))
                        .frame(width: 10)
                    Text(verbatim: "How Opload finds out who asked")
                }
                .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .foregroundStyle(theme.secondary)
            .accessibilityValue(explains ? "expanded" : "collapsed")
            if explains {
                ForEach(Array(AuditModel.rule.enumerated()), id: \.offset) { index, sentence in
                    item("\(index + 1).", sentence)
                }
                heading("Limits").padding(.top, 6)
                ForEach(AuditModel.limits, id: \.self) { item("•", $0) }
            }
        }
    }

    private func field(_ name: String, _ value: String, _ color: Color = .primary) -> some View {
        HStack(alignment: .firstTextBaseline, spacing: 10) {
            Text(verbatim: name)
                .foregroundStyle(theme.secondary)
                .frame(width: 120, alignment: .leading)
            Text(verbatim: value)
                .foregroundStyle(color)
                .textSelection(.enabled)
        }
        .accessibilityElement(children: .combine)
    }

    private func item(_ mark: String, _ text: String) -> some View {
        HStack(alignment: .firstTextBaseline, spacing: 8) {
            Text(verbatim: mark)
                .foregroundStyle(theme.secondary)
                .frame(width: 16, alignment: .trailing)
            Text(verbatim: text)
        }
        .accessibilityElement(children: .combine)
    }

    private func section(_ title: String, @ViewBuilder _ content: () -> some View) -> some View {
        VStack(alignment: .leading, spacing: 6) {
            heading(title)
            content()
        }
    }

    private func heading(_ text: String) -> some View {
        Text(verbatim: text)
            .font(.system(size: 12, weight: .medium))
            .tracking(0.7)
            .textCase(.uppercase)
            .foregroundStyle(theme.secondary)
            .accessibilityAddTraits(.isHeader)
    }
}
