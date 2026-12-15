import BartlebyShareInbox
import Foundation

enum BartlebyDataRemoval {
    static func removeAll(home: URL = FileManager.default.homeDirectoryForCurrentUser,
                          trash: (URL) throws -> Void) -> [URL] {
        remove(locations: locations(home: home, variant: .current), home: home, trash: trash)
    }

    static func locations(home: URL, variant: BartlebyVariant) -> [URL] {
        let support = home.appendingPathComponent("Library/Application Support", isDirectory: true)
        let local = variant.applicationSupportDirectory(in: support)
        guard variant == .production else { return [local] }

        let cacheFile = home.appendingPathComponent(String(VoiceNoteTranscriptCache.fileLocation.dropFirst(2)))
        let container = home.appendingPathComponent("Library/Group Containers", isDirectory: true)
            .appendingPathComponent(ShareInbox.appGroupIdentifier, isDirectory: true)
        return [local, container.appendingPathComponent("Bartleby", isDirectory: true),
                cacheFile.deletingLastPathComponent(),
                container.appendingPathComponent("Share Inbox", isDirectory: true)]
    }

    static func remove(locations: [URL], home: URL,
                       trash: (URL) throws -> Void) -> [URL] {
        let planned = Self.locations(home: home, variant: .current)
        let realHome = home.resolvingSymlinksInPath()
        return locations.filter { url in
            guard url.isFileURL, !url.path.localizedCaseInsensitiveContains("Messages"),
                  let target = planned.first(where: { $0.path == url.path }) else { return true }
            // The home itself may have an alias. Every component below it must lead to the
            // planned folder, even if a Library subfolder has been replaced by a symlink.
            let relative = target.pathComponents.dropFirst(home.pathComponents.count)
            let expected = relative.reduce(realHome) { $0.appendingPathComponent($1) }
            guard url.resolvingSymlinksInPath().path == expected.path else { return true }
            do {
                _ = try FileManager.default.attributesOfItem(atPath: url.path)
            } catch let error as CocoaError where error.code == .fileReadNoSuchFile || error.code == .fileNoSuchFile {
                return false
            } catch {
                return true
            }
            do {
                try trash(url)
                return false
            } catch {
                return true
            }
        }
    }
}
