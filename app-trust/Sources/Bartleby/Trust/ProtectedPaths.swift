import Foundation

/// The locations Bartleby uses, including explicit file choices outside protected libraries.
/// This documents access; the structural test prevents new hard-coded locations going undisclosed.
enum ProtectedPaths {
    struct Entry: Equatable, Sendable {
        let pathPattern: String
        let readOnly: Bool
        let purpose: String
        /// Whether macOS gates this place behind Full Disk Access. The onboarding's FDA screen
        /// lists exactly these, so the grant is explained by what it is actually for.
        var needsFullDiskAccess = false
    }

    static var fullDiskAccessEntries: [Entry] { entries.filter(\.needsFullDiskAccess) }

    static let entries: [Entry] = [
        Entry(pathPattern: "~/Library/Messages/chat.db", readOnly: true,
              purpose: "Read your conversations and messages.", needsFullDiskAccess: true),
        Entry(pathPattern: "~/Library/Messages/chat.db-wal", readOnly: true,
              purpose: "Read the latest messages still in the database journal."),
        Entry(pathPattern: "~/Library/Messages/chat.db-shm", readOnly: true,
              purpose: "Read the Messages database's shared journal index."),
        Entry(pathPattern: "~/Library/Messages/Attachments/", readOnly: true,
              purpose: "Show message attachments and saved link previews.", needsFullDiskAccess: true),
        Entry(pathPattern: "~/Library/Application Support/AddressBook/", readOnly: true,
              purpose: "Match phone numbers and email addresses to contact names.", needsFullDiskAccess: true),
        Entry(pathPattern: "~/Library/Group Containers/63TCYJ3UQJ.app.bartleby/Bartleby/", readOnly: false,
              purpose: "Save inbox state, drafts, settings, pasted images, request history and connected network data."),
        Entry(pathPattern: "~/Library/Application Support/Bartleby/", readOnly: false,
              purpose: "Before 0.8.2, Bartleby stored its data here. Builds without container access still use it."),
        Entry(pathPattern: "~/Library/Application Support/Bartleby/messages-instances.json", readOnly: false,
              purpose: "Before 0.8.2, this file tracked hidden Messages helpers."),
        Entry(pathPattern: "~/Library/Application Support/Bartleby/photo-download-failures.json", readOnly: false,
              purpose: "Before 0.8.2, this file recorded failed photo downloads."),
        Entry(pathPattern: "~/Library/Application Support/Bartleby/WhatsApp/", readOnly: false,
              purpose: "Before 0.8.2, the WhatsApp helper kept history and sign-in here."),
        Entry(pathPattern: "~/Library/Application Support/Bartleby/Networks/", readOnly: false,
              purpose: "Before 0.8.2, network helpers kept history and sign-ins here."),
        Entry(pathPattern: "~/Library/Application Support/Bartleby/mcp/", readOnly: false,
              purpose: "Answer AI apps you allow in Settings → AI, through a socket only this Mac's user can reach, and keep a log of what each one asked for, never what it read."),
        Entry(pathPattern: "~/Library/Application Support/Claude/claude_desktop_config.json", readOnly: false,
              purpose: "When you press Add to Claude, take out the entry earlier versions of Bartleby put here, keeping everything else in the file and a dated copy beside it."),
        Entry(pathPattern: "~/Library/Application Support/Claude/extensions-installations.json", readOnly: true,
              purpose: "Show whether Claude has installed the Bartleby extension."),
        Entry(pathPattern: "~/Library/Caches/Bartleby/", readOnly: false,
              purpose: "Keep the text of voice notes this Mac transcribed, so each is recognized once."),
        Entry(pathPattern: "~/Library/Application Support/Relay/", readOnly: true,
              purpose: "Copy inbox state from an earlier Relay installation."),
        Entry(pathPattern: "~/Library/Mobile Documents/com~apple~CloudDocs/Bartleby/sync/", readOnly: false,
              purpose: "Sync inbox state through the default iCloud folder when sync is enabled."),
        Entry(pathPattern: "A Markdown file you choose", readOnly: false,
              purpose: "Append messages you send to your vault file."),
        Entry(pathPattern: "Chosen sync folder", readOnly: false,
              purpose: "Read and write inbox state in the sync folder you choose."),
        Entry(pathPattern: "~/Library/Group Containers/63TCYJ3UQJ.app.bartleby/", readOnly: false,
              purpose: "Receive files you share to Bartleby from another app's Share menu."),
        Entry(pathPattern: "~/Downloads/", readOnly: false,
              purpose: "Offer Downloads as the starting location when you save an attachment."),
        Entry(pathPattern: "Files and save locations you choose", readOnly: false,
              purpose: "Read files you attach and save attachments where you choose.")
    ]

    static func covers(_ literal: String) -> Bool {
        let path = literal.hasPrefix("~/") ? String(literal.dropFirst(2)) : literal
        return entries.contains { entry in
            guard entry.pathPattern.hasPrefix("~/") else { return false }
            let pattern = String(entry.pathPattern.dropFirst(2))
            if pattern.hasSuffix("/") {
                return path == String(pattern.dropLast()) || path.hasPrefix(pattern)
            }
            return path == pattern
        }
    }
}
