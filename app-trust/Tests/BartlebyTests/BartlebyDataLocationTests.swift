import Foundation
import Testing
@testable import Bartleby

struct BartlebyDataLocationTests {
    @Test func failingMoveLeavesLegacyIntact() throws {
        let manager = FileManager.default
        let support = manager.temporaryDirectory.appendingPathComponent(UUID().uuidString, isDirectory: true)
        let legacy = support.appendingPathComponent("Bartleby", isDirectory: true)
        // A directory cannot be renamed into one of its descendants (EINVAL).
        let container = legacy.appendingPathComponent("container", isDirectory: true)
        try manager.createDirectory(at: container, withIntermediateDirectories: true)
        defer { try? manager.removeItem(at: support) }
        let database = legacy.appendingPathComponent("bartleby.sqlite")
        let contents = Data("original".utf8)
        try contents.write(to: database)
        let resolved = BartlebyDataLocation.resolve(variant: .production, support: support) { container }
        #expect(resolved == legacy)
        #expect(try Data(contentsOf: database) == contents)
        #expect(try manager.contentsOfDirectory(atPath: container.path).isEmpty)
    }
}

extension BartlebyDataLocationTests {
    @Test func plansForEveryDirectoryCombination() {
        let legacy = FileManager.default.temporaryDirectory.appendingPathComponent("legacy")
        let protected = FileManager.default.temporaryDirectory.appendingPathComponent("protected")
        for (urls, expected): ([URL], BartlebyDataLocation.Plan) in [
            ([], .fresh), ([legacy], .move), ([protected], .useProtected), ([legacy, protected], .bothExist)
        ] {
            #expect(BartlebyDataLocation.plan(legacy: legacy, protected: protected, exists: urls.contains) == expected)
        }
        #expect(BartlebyDataLocation.plan(legacy: legacy, protected: nil, exists: { _ in true }) == .useLegacy)
    }

    @Test func movesDirectoryWithItsIdentityAndContents() throws {
        let manager = FileManager.default
        let support = manager.temporaryDirectory.appendingPathComponent(UUID().uuidString, isDirectory: true)
        let legacy = support.appendingPathComponent("Bartleby", isDirectory: true)
        let container = support.appendingPathComponent("container", isDirectory: true)
        try manager.createDirectory(at: container, withIntermediateDirectories: true)
        defer { try? manager.removeItem(at: support) }
        try manager.createDirectory(at: legacy.appendingPathComponent("Networks/x"), withIntermediateDirectories: true)
        let files = ["bartleby.sqlite", "bartleby.sqlite-wal", "Networks/x/bridge.db"]
        for name in files { try Data(name.utf8).write(to: legacy.appendingPathComponent(name)) }
        let inode = try manager.attributesOfItem(atPath: legacy.path)[.systemFileNumber] as? NSNumber
        let resolved = BartlebyDataLocation.resolve(variant: .production, support: support) { container }
        #expect(resolved == container.appendingPathComponent("Bartleby", isDirectory: true))
        #expect(!manager.fileExists(atPath: legacy.path))
        #expect(inode != nil)
        #expect(try manager.attributesOfItem(atPath: resolved.path)[.systemFileNumber] as? NSNumber == inode)
        for name in files { #expect(try Data(contentsOf: resolved.appendingPathComponent(name)) == Data(name.utf8)) }
    }

    @Test func freshInstallAndBothExistingFolders() throws {
        let manager = FileManager.default
        let support = manager.temporaryDirectory.appendingPathComponent(UUID().uuidString, isDirectory: true)
        let container = support.appendingPathComponent("container", isDirectory: true)
        try manager.createDirectory(at: container, withIntermediateDirectories: true)
        defer { try? manager.removeItem(at: support) }
        func resolve() -> URL { BartlebyDataLocation.resolve(variant: .production, support: support) { container } }
        let protected = container.appendingPathComponent("Bartleby", isDirectory: true)
        let legacy = support.appendingPathComponent("Bartleby", isDirectory: true)
        #expect(resolve() == protected)
        #expect(try manager.contentsOfDirectory(atPath: protected.path).isEmpty)
        try manager.createDirectory(at: legacy, withIntermediateDirectories: false)
        for folder in [legacy, protected] {
            try Data(folder.path.utf8).write(to: folder.appendingPathComponent("sentinel"))
        }
        #expect(resolve() == protected)
        for folder in [legacy, protected] {
            #expect(try manager.contentsOfDirectory(atPath: folder.path) == ["sentinel"])
            #expect(try Data(contentsOf: folder.appendingPathComponent("sentinel")) == Data(folder.path.utf8))
        }
    }

    @Test func devSkipsContainerLookup() {
        let support = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        let resolved = BartlebyDataLocation.resolve(variant: .dev, support: support) {
            Issue.record("Dev looked up the group container")
            return nil
        }
        #expect(resolved == BartlebyVariant.dev.applicationSupportDirectory(in: support))
    }
}
