import BartlebyShareInbox
import Darwin
import Foundation
import OSLog

enum BartlebyDataLocation {
    enum Plan { case useProtected, move, useLegacy, fresh, bothExist }

    static let directory: URL = {
        let manager = FileManager.default
        // Other test suites construct shared services through their production defaults.
        // Give the test host its own process-local folder before any real path lookup.
        if Bundle.allBundles.contains(where: { $0.bundleURL.pathExtension == "xctest" }) {
            return manager.temporaryDirectory.appendingPathComponent(UUID().uuidString, isDirectory: true)
        }
        return resolve(
            variant: .current,
            support: manager.urls(for: .applicationSupportDirectory, in: .userDomainMask)[0],
            container: { manager.containerURL(forSecurityApplicationGroupIdentifier: ShareInbox.appGroupIdentifier) }
        )
    }()

    /// Where the data folder was before 0.8.2 moved it into the app group container.
    static let legacyDirectory: URL = BartlebyVariant.current.applicationSupportDirectory(
        in: FileManager.default.urls(for: .applicationSupportDirectory, in: .userDomainMask)[0]
    )

    /// A file path a helper wrote into its own store before the move still names the old folder,
    /// and the file moved with the folder. Such a path is read against the folder in use now; any
    /// other path comes back as it was. On the Mini on 2026-12-14 that was every WhatsApp group
    /// picture and about 230 photos, all drawn blank after the move.
    static func relocated(_ path: String, from legacy: URL = legacyDirectory, to current: URL = directory) -> String {
        let old = legacy.standardizedFileURL.path
        let new = current.standardizedFileURL.path
        guard old != new, path.hasPrefix(old + "/") else { return path }
        return new + path.dropFirst(old.count)
    }

    static func plan(legacy: URL, protected: URL?, exists: (URL) -> Bool) -> Plan {
        guard let protected else { return .useLegacy }
        switch (exists(legacy), exists(protected)) {
        case (true, true): return .bothExist
        case (true, false): return .move
        case (false, true): return .useProtected
        case (false, false): return .fresh
        }
    }

    static func resolve(variant: BartlebyVariant, support: URL, container: () -> URL?) -> URL {
        let legacy = variant.applicationSupportDirectory(in: support)
        guard variant == .production, let root = container() else { return legacy }
        let protected = root.appendingPathComponent("Bartleby", isDirectory: true)
        do {
            let manager = FileManager.default
            func list(_ url: URL) throws {
                let attributes = try manager.attributesOfItem(atPath: url.path)
                guard attributes[.type] as? FileAttributeType == .typeDirectory else {
                    throw CocoaError(.fileReadUnknown)
                }
                _ = try manager.contentsOfDirectory(atPath: url.path)
            }
            try list(root)
            // Distinguish missing entries from inaccessible entries and dangling links.
            func present(_ url: URL) throws -> Bool {
                var info = stat()
                if lstat(url.path, &info) == 0 { return true }
                if errno == ENOENT { return false }
                throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
            }
            let existing = try Set([legacy, protected].filter(present))
            switch plan(legacy: legacy, protected: protected, exists: existing.contains) {
            case .bothExist:
                Logger(subsystem: "app.bartleby", category: "Storage").notice("Both data folders exist. Keeping both.")
                fallthrough
            case .useProtected:
                try list(protected)
            case .move:
                try list(legacy)
                // A cross-volume moveItem can copy then delete. This call can only rename,
                // and refuses an existing destination even if another launch created it.
                guard renamex_np(legacy.path, protected.path, UInt32(RENAME_EXCL)) == 0 else {
                    throw POSIXError(POSIXErrorCode(rawValue: errno) ?? .EIO)
                }
            case .fresh:
                try manager.createDirectory(at: protected, withIntermediateDirectories: false,
                                            attributes: [.posixPermissions: 0o700])
                try list(protected)
            case .useLegacy:
                return legacy
            }
            return protected
        } catch {
            // Nothing was moved or changed. The older place keeps working; the log says why.
            Logger(subsystem: "app.bartleby", category: "Storage")
                .error("Protected data folder unavailable, using Application Support: \(String(describing: error), privacy: .public)")
            return legacy
        }
    }
}
