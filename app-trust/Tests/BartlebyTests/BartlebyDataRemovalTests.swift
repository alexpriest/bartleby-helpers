import Foundation
import Testing
@testable import Bartleby

struct BartlebyDataRemovalTests {
    private func withHome(_ body: (URL) throws -> Void) throws {
        let home = FileManager.default.temporaryDirectory.resolvingSymlinksInPath()
            .appendingPathComponent(UUID().uuidString, isDirectory: true)
        try FileManager.default.createDirectory(at: home, withIntermediateDirectories: true)
        defer { try? FileManager.default.removeItem(at: home) }
        try body(home)
    }

    @Test func planCoversDocumentedLocalWrites() throws {
        try withHome { home in
            let plan = BartlebyDataRemoval.locations(home: home, variant: .production)
            let relative = plan.map { $0.path.replacingOccurrences(of: home.path + "/", with: "~/") }
            #expect(relative == ["~/Library/Application Support/Bartleby",
                                 "~/Library/Group Containers/63TCYJ3UQJ.app.bartleby/Bartleby",
                                 "~/Library/Caches/Bartleby",
                                 "~/Library/Group Containers/63TCYJ3UQJ.app.bartleby/Share Inbox"])
            for entry in ProtectedPaths.entries where !entry.readOnly &&
                ["~/Library/Application Support/Bartleby/", "~/Library/Caches/Bartleby/"]
                .contains(where: entry.pathPattern.hasPrefix) {
                #expect(relative.contains { entry.pathPattern.hasPrefix($0 + "/") })
            }
            #expect(BartlebyDataRemoval.locations(home: home, variant: .dev).map(\.path) ==
                    [home.appendingPathComponent("Library/Application Support/Bartleby Dev").path])
        }
    }

    @Test func refusesUnsafeLocations() throws {
        try withHome { home in
            let paths = ["Library/Messages", "Downloads", "Library/Caches/Messages",
                         "Library/Application Support/AddressBook",
                         "Library/Group Containers/63TCYJ3UQJ.app.bartleby"]
            let urls = paths.map { home.appendingPathComponent($0, isDirectory: true) }
            for url in urls {
                try FileManager.default.createDirectory(at: url, withIntermediateDirectories: true)
            }
            let alias = home.appendingPathComponent("Library/Caches/Bartleby", isDirectory: true)
            try FileManager.default.createSymbolicLink(at: alias, withDestinationURL: urls[0])
            var attempted: [URL] = []
            let unsafe = urls + [alias]
            let refused = BartlebyDataRemoval.remove(locations: unsafe, home: home) { attempted.append($0) }
            #expect(refused.count == unsafe.count)
            #expect(attempted.isEmpty)
        }
    }

    @Test func reportsOneFailureAndMovesTheOthers() throws {
        try withHome { home in
            let plan = BartlebyDataRemoval.locations(home: home, variant: .production)
            for url in plan {
                try FileManager.default.createDirectory(at: url, withIntermediateDirectories: true)
            }
            let failures = BartlebyDataRemoval.remove(locations: plan, home: home) { url in
                if url == plan[1] { throw CocoaError(.fileWriteNoPermission) }
                try FileManager.default.moveItem(at: url, to: home.appendingPathComponent(UUID().uuidString))
            }
            #expect(failures == [plan[1]])
            #expect(plan.filter { FileManager.default.fileExists(atPath: $0.path) } == failures)
            #expect(BartlebyDataRemoval.remove(locations: plan, home: home) { _ in }.isEmpty)
        }
    }

    @Test func theActionLivesInPrivacyAndSaysWhatItDoes() {
        #expect(SettingsItem.removeData.pane == .privacy)
        #expect(SettingsItem.removeData.detail.contains("Trash"))
        #expect(SettingsItem.removeData.detail.contains("Your messages stay in Messages."))
    }
}
