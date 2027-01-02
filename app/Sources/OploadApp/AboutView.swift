// The window About Opload: the version, updates and what is new.
import AppKit
import OploadKit
import SwiftUI

enum AboutInfo {
    /// Nil where the program runs outside its bundle.
    static let version = Bundle.main.infoDictionary?["CFBundleShortVersionString"] as? String

    /// The file that the Makefile puts into the bundle.
    static func changelog() -> Changelog {
        let file = Bundle.main.url(forResource: "CHANGELOG", withExtension: "md")
        return Changelog(file.flatMap { try? String(contentsOf: $0, encoding: .utf8) } ?? "")
    }
}

/// The window of the running app.
struct AboutView: View {
    let updates: Updates

    @State private var changelog = Changelog("")

    var body: some View {
        AboutContent(
            version: AboutInfo.version ?? "–", changelog: changelog, canCheck: updates.canCheck,
            checksDaily: updates.checksDaily, check: updates.check, setChecksDaily: updates.setChecksDaily
        )
        .onAppear { changelog = AboutInfo.changelog() }
    }
}

/// What the window looks like. It knows no bundle and no updater.
struct AboutContent: View {
    static let size = CGSize(width: 440, height: 560)

    let version: String
    let changelog: Changelog
    var canCheck = false
    var checksDaily = false
    var check: @MainActor () -> Void = {}
    var setChecksDaily: @MainActor (Bool) -> Void = { _ in }

    @Environment(\.colorScheme) private var scheme
    @Environment(\.colorSchemeContrast) private var contrast

    private var theme: Theme { Theme(scheme, contrast) }

    var body: some View {
        VStack(spacing: 16) {
            VStack(spacing: 4) {
                Image(nsImage: NSApplication.shared.applicationIconImage)
                    .resizable()
                    .frame(width: 88, height: 88)
                    .accessibilityHidden(true)
                Text("Opload")
                    .font(.system(size: 22, weight: .semibold))
                    .accessibilityAddTraits(.isHeader)
                Text(verbatim: "Version \(version)")
                    .foregroundStyle(theme.secondary)
                    .textSelection(.enabled)
            }
            VStack(spacing: 10) {
                Button("Check for updates…", action: check)
                    .disabled(!canCheck)
                    .help("Ask GitHub for a newer version")
                Toggle("Check daily", isOn: Binding(get: { checksDaily }, set: { setChecksDaily($0) }))
                    .toggleStyle(.checkbox)
                    .tint(theme.accent)
                    .help("Ask GitHub for a newer version once a day")
                Text("Nothing is installed without your click. An update restarts the agent, so 1Password asks once more.")
                    .font(.system(size: 12))
                    .foregroundStyle(theme.secondary)
                    .multilineTextAlignment(.center)
                    .fixedSize(horizontal: false, vertical: true)
            }
            VStack(alignment: .leading, spacing: 8) {
                Text("What's new")
                    .font(.system(size: 14, weight: .semibold))
                    .accessibilityAddTraits(.isHeader)
                ScrollView {
                    ChangelogText(changelog: changelog).padding(14)
                }
                .frame(maxWidth: .infinity, maxHeight: .infinity)
                .card(padding: 0)
            }
            Link("github.com/kengou/opload", destination: URL(string: "https://github.com/kengou/opload")!)
                .font(.system(size: 12))
                .foregroundStyle(theme.accent)
        }
        .font(.system(size: 14))
        .padding(20)
        .frame(width: Self.size.width, height: Self.size.height)
    }
}

/// Every version with its text.
struct ChangelogText: View {
    let changelog: Changelog

    @Environment(\.colorScheme) private var scheme
    @Environment(\.colorSchemeContrast) private var contrast

    var body: some View {
        VStack(alignment: .leading, spacing: 18) {
            ForEach(changelog.versions, id: \.name) { version in
                VStack(alignment: .leading, spacing: 6) {
                    Text(verbatim: version.name)
                        .fontWeight(.semibold)
                        .accessibilityAddTraits(.isHeader)
                    ForEach(Array(version.lines.enumerated()), id: \.offset) { _, line in
                        switch line {
                        case .text(let text): Text(inline(text))
                        case .point(let text):
                            HStack(alignment: .firstTextBaseline, spacing: 6) {
                                Text(verbatim: "•").foregroundStyle(Theme(scheme, contrast).secondary)
                                    .accessibilityHidden(true)
                                Text(inline(text))
                            }
                        }
                    }
                }
            }
        }
        .font(.system(size: 13))
        .textSelection(.enabled)
        .fixedSize(horizontal: false, vertical: true)
        .frame(maxWidth: .infinity, alignment: .leading)
    }

    /// Bold, code and links.
    private func inline(_ text: String) -> AttributedString {
        (try? AttributedString(markdown: text)) ?? AttributedString(text)
    }
}
