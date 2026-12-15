import Foundation
import Testing
@testable import Bartleby

let trustRepositoryRoot = URL(fileURLWithPath: #filePath)
    .deletingLastPathComponent().deletingLastPathComponent().deletingLastPathComponent()

func trustSourceFiles() throws -> [URL] {
    let root = trustRepositoryRoot.appendingPathComponent("Sources")
    let walker = try #require(FileManager.default.enumerator(at: root, includingPropertiesForKeys: nil))
    let files = walker.compactMap { $0 as? URL }.filter { $0.pathExtension == "swift" }
    #expect(!files.isEmpty)
    return files
}

/// Extract literals while skipping comments, so explanatory prose cannot satisfy a source check.
func trustLiterals(_ source: String) throws -> [(value: String, offset: Int)] {
    let regex = try NSRegularExpression(
        pattern: #"//[^\n]*|/\*[\s\S]*?\*/|"((?:\\.|[^"\\])*)""#
    )
    let text = source as NSString
    return regex.matches(in: source, range: NSRange(location: 0, length: text.length)).compactMap {
        guard $0.range(at: 1).location != NSNotFound else { return nil }
        return (text.substring(with: $0.range(at: 1)), $0.range.location)
    }
}

@Suite struct ProtectedPathsTests {
    @Test func everyHomeLocationIsDisclosed() throws {
        // A guard against saving into Messages, not a directory the saver reads wholesale.
        let exemptions = [
            "UI/AttachmentFileSaver.swift": ["Library/Messages"],
            // Tilde-prefix recognition, not a filesystem location.
            "Trust/ProtectedPaths.swift": ["~/"],
            // Remove Bartleby's Data: the parent paths used to construct the disclosed folders it moves to the Trash.
            "Trust/BartlebyDataRemoval.swift": ["Library/Application Support", "Library/Group Containers"],
            // Shortens a path for the bug-report diagnostics the person reads before sending.
            "Feedback/FeedbackDiagnostics.swift": ["~/"],
            // The sync folder chip shortens iCloud Drive in its label; it compares, it reads nothing.
            "UI/Settings/SettingsPanes.swift": ["Library/Mobile Documents/com~apple~CloudDocs"],
            // ANT-967: system framework bundles under /System, loaded for Messages' own emoji search.
            // Code, not a home location, and nothing is read from them as data.
            "Transport/ParkedMessages/EmojiPickerSearch.swift": [
                "/System/Library/PrivateFrameworks/CharacterPicker.framework",
                "/System/Library/PrivateFrameworks/EmojiFoundation.framework",
            ]
        ]
        // Files that name the home directory only to compare a path against it, and read nothing.
        // ANT-1250: LaunchLocation asks whether this copy runs from ~/Applications, and on a Move
        // press copies the app itself there when /Applications can't be written. It reads nothing.
        // FeedbackDiagnostics shortens the watcher's path to `~` for the report.
        let comparesOnly: Set = ["Onboarding/LaunchLocation.swift", "Feedback/FeedbackDiagnostics.swift"]
        for file in try trustSourceFiles() {
            let source = try String(contentsOf: file, encoding: .utf8)
            let relative = file.path.replacingOccurrences(of: trustRepositoryRoot.path + "/Sources/Bartleby/", with: "")
            let literals = try trustLiterals(source)
            for literal in literals where literal.value.contains("Library/") || literal.value.hasPrefix("~/") {
                let line = (source as NSString).substring(to: literal.offset).filter { $0 == "\n" }.count + 1
                let exempt = exemptions[relative]?.contains(literal.value) ?? false
                #expect(exempt || ProtectedPaths.covers(literal.value),
                        "\(relative):\(line): undisclosed protected path: \(literal.value)")
            }
            // Enumerated home directories have no Library/ literal. Check the first component
            // after each construction, rather than trusting a file's name forever.
            for api in [".applicationSupportDirectory", "homeDirectoryForCurrentUser", "NSHomeDirectory()"]
            where !comparesOnly.contains(relative) {
                var search = source.startIndex..<source.endIndex
                while let range = source.range(of: api, range: search) {
                    let tail = String(source[range.upperBound...].prefix(900))
                    let componentRegex = try NSRegularExpression(pattern: #"appendingPathComponent\(\s*"([^"\n]+)""#)
                    let tailText = tail as NSString
                    let match = componentRegex.firstMatch(in: tail, range: NSRange(location: 0, length: tailText.length))
                    // `BartlebyVariant.applicationSupportDirectory(in:)` names the folder itself, so
                    // a construction that goes through it lands in the production folder (or Bartleby
                    // Dev's, which the released app never opens).
                    let before = String(source[..<range.upperBound].suffix(240))
                    let variantRegex = try NSRegularExpression(pattern: #"applicationSupportDirectory\(\s*in:"#)
                    let variantInTail = variantRegex.firstMatch(
                        in: tail, range: NSRange(location: 0, length: tailText.length)
                    ).map { call in match.map { call.range.location < $0.range.location } ?? true } ?? false
                    let isVariantCall = tail.range(of: #"^\(\s*in:"#, options: .regularExpression) != nil
                    let enclosedByVariantCall = variantRegex.firstMatch(
                        in: before, range: NSRange(location: 0, length: (before as NSString).length)
                    ) != nil && !before.contains("appendingPathComponent")
                    let usesVariantFolder = variantInTail || isVariantCall || enclosedByVariantCall
                    let component = usesVariantFolder
                        ? BartlebyVariant.production.applicationSupportFolderName
                        : match.map { tailText.substring(with: $0.range(at: 1)) }
                    let prefix = api == ".applicationSupportDirectory" ? "Library/Application Support/" : ""
                    let line = source[..<range.lowerBound].filter { $0 == "\n" }.count + 1
                    #expect(component.map { ProtectedPaths.covers(prefix + $0) || exemptions[relative]?.contains($0) == true } == true,
                            "\(relative):\(line): undisclosed home directory construction: \(api)")
                    search = range.upperBound..<source.endIndex
                }
            }
            if source.contains(".downloadsDirectory") {
                #expect(ProtectedPaths.covers("Downloads"), "\(relative): Downloads must be disclosed")
            }
        }
    }
}
