import Foundation
import Testing

@testable import Terminal

/// The rows the parser of this module has to take, and those it must not:
/// one Go-quoted string on each line that is no comment.
func rowExamples(_ name: String) throws -> [String] {
    var url = URL(filePath: #filePath)
    for _ in 0..<5 { url.deleteLastPathComponent() }
    return try String(contentsOf: url.appending(path: "internal/proto/testdata/rows/\(name).txt"), encoding: .utf8)
        .split(separator: "\n").map(String.init).filter { $0.hasPrefix("\"") }
}

@Test func theRowExamplesAreFound() throws {
    #expect(try !rowExamples("valid").isEmpty && !rowExamples("invalid").isEmpty)
}
