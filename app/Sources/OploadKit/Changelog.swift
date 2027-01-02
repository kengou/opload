import Foundation

/// The versions of CHANGELOG.md, newest first: a `## ` heading, then paragraphs and
/// points that each fill one line.
public struct Changelog: Equatable, Sendable {
    public struct Version: Equatable, Sendable {
        public let name: String
        public internal(set) var lines: [Line] = []
    }

    public enum Line: Equatable, Sendable {
        case text(String)
        case point(String)
    }

    public private(set) var versions: [Version] = []

    public init(_ markdown: String) {
        for line in markdown.split(whereSeparator: \.isNewline).map({ $0.trimmingCharacters(in: .whitespaces) }) {
            if line.hasPrefix("## ") {
                versions.append(Version(name: String(line.dropFirst(3))))
            } else if let last = versions.indices.last, !line.isEmpty {
                versions[last].lines.append(line.hasPrefix("- ") ? .point(String(line.dropFirst(2))) : .text(line))
            }
        }
    }
}
