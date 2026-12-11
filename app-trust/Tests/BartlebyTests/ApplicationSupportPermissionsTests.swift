import Foundation
import Testing
@testable import Bartleby

struct ApplicationSupportPermissionsTests {
    @Test func launchRepairsOnlyOwnedFiles() throws {
        let manager = FileManager.default
        let root = manager.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? manager.removeItem(at: root) }
        let names = ["bartleby.sqlite", "bartleby.sqlite-wal", "bartleby.sqlite-shm",
                     "network-ledger.jsonl", "messages-instances.json"]
        func mode(_ url: URL) throws -> Int? {
            try manager.attributesOfItem(atPath: url.path)[.posixPermissions] as? Int
        }
        for variant: BartlebyVariant in [.production, .dev] {
            let directory = variant.applicationSupportDirectory(in: root)
            try manager.createDirectory(at: directory, withIntermediateDirectories: true)
            try manager.setAttributes([.posixPermissions: 0o755], ofItemAtPath: directory.path)
            for name in names {
                let file = directory.appendingPathComponent(name)
                try Data().write(to: file)
                try manager.setAttributes([.posixPermissions: 0o644], ofItemAtPath: file.path)
            }
            for name in ["WhatsApp", "Networks"] {
                let helper = directory.appendingPathComponent(name)
                try manager.createDirectory(at: helper, withIntermediateDirectories: false)
                try manager.setAttributes([.posixPermissions: 0o755], ofItemAtPath: helper.path)
            }
            ApplicationSupportPermissions.prepare(directory)
            ApplicationSupportPermissions.prepare(directory)
            #expect(try mode(directory) == 0o700)
            for name in names {
                #expect(try mode(directory.appendingPathComponent(name)) == 0o600, "\(name)")
            }
            for name in ["WhatsApp", "Networks"] {
                #expect(try mode(directory.appendingPathComponent(name)) == 0o755)
            }
        }
    }
}
