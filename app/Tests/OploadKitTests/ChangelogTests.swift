import Foundation
import Testing

@testable import OploadKit

@Test func theChangelogIsReadByVersion() {
    let changelog = Changelog("# Changelog\n\nAbout this file.\n\n## 1.1.0\n\nSmall.\n\n- A **new** thing\n- B\n\n## 1.0.0\n\n- C\n")
    #expect(
        changelog.versions == [
            .init(name: "1.1.0", lines: [.text("Small."), .point("A **new** thing"), .point("B")]),
            .init(name: "1.0.0", lines: [.point("C")]),
        ])
}

// Each line of a point that went on in the next one would be drawn as a paragraph.
@Test func theRealChangelogFits() throws {
    let file = URL(filePath: #filePath).deletingLastPathComponent().appending(path: "../../../CHANGELOG.md")
    let changelog = Changelog(try String(contentsOf: file, encoding: .utf8))
    #expect(!changelog.versions.isEmpty)
    for version in changelog.versions {
        #expect(version.name.wholeMatch(of: /\d+\.\d+\.\d+/) != nil, "\(version.name)")
        #expect(!version.lines.isEmpty, "\(version.name)")
        let points = version.lines.drop { if case .text = $0 { true } else { false } }
        #expect(points.allSatisfy { if case .point = $0 { true } else { false } }, "a point of \(version.name) has two lines")
    }
}
