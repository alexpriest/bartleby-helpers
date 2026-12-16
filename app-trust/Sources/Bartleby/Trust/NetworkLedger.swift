import Foundation
import Combine

enum NetworkPurpose: String, Codable, CaseIterable, Sendable {
    case linkPreview, feedback, updateCheck, updateDownload, usagePing, whatsApp
    // The chat networks a bridge helper connects (docs/network-bridge-spec.md), and the sign-in
    // window some of them need. Raw values are persisted in the ledger file: never rename one.
    case telegram, signal, messenger, instagram, discord, linkedIn, x, networkSignIn
    case bluesky
    // Settings → Calendar's accounts (docs/calendar-accounts-spec.md): only after a Sign in press.
    case googleCalendar, zoom

    var title: String {
        switch self {
        case .linkPreview: "Link preview"
        case .feedback: "Feedback"
        case .updateCheck: "Update check"
        case .updateDownload: "Update download"
        case .usagePing: "Usage ping"
        case .whatsApp: "WhatsApp"
        case .telegram: "Telegram"
        case .signal: "Signal"
        case .bluesky: "Bluesky"
        case .messenger: "Messenger"
        case .instagram: "Instagram"
        case .discord: "Discord"
        case .linkedIn: "LinkedIn"
        case .x: "X"
        case .networkSignIn: "Network sign-in"
        case .googleCalendar: "Google Calendar"
        case .zoom: "Zoom"
        }
    }

    var summary: String {
        switch self {
        case .linkPreview: "A request to the link's own website, for a link Messages had no preview for."
        case .feedback: "Only what you typed and the diagnostics you saw before pressing Send."
        case .updateCheck: "Bartleby's version, nothing else."
        case .updateDownload: "A download of the new version from bartleby.app, after you choose to install."
        case .usagePing: "Version, build, macOS version, this Mac's random ID, the event, and your email. The email also goes once when you give it, even with the ping off."
        case .whatsApp: "Only if you connect WhatsApp: your WhatsApp messages, sent and received directly between this Mac and WhatsApp, end-to-end encrypted."
        case .telegram: Self.chatNetworkSummary("Telegram")
        case .signal: Self.chatNetworkSummary("Signal", encryption: "End-to-end encrypted.")
        case .bluesky: "Only if you connect Bluesky: your Bluesky direct messages, between this Mac and Bluesky, and a lookup of your handle, at its own domain and Bluesky's account directory, to find your account's server."
        case .messenger: Self.chatNetworkSummary("Messenger", encryption: "Encrypted chats stay end-to-end encrypted.")
        case .instagram: Self.chatNetworkSummary("Instagram")
        case .discord: Self.chatNetworkSummary("Discord")
        case .linkedIn: Self.chatNetworkSummary("LinkedIn")
        case .x: Self.chatNetworkSummary("X", encryption: "X Chat messages stay end-to-end encrypted.")
        case .networkSignIn: "Only while you sign in to a network: that network's own sign-in page, in a private window whose cookies go to that network's helper and are then discarded."
        case .googleCalendar: "Only if you sign in to Google in Settings › Calendar: an event you add with a Meet link or an invite, its title, time, notes and the person's email, sent to your Google Calendar."
        case .zoom: "Only if you sign in to Zoom in Settings › Calendar: the title and time of an event you add with a Zoom link, to make that link."
        }
    }

    /// A network whose messages travel only once the person connects it in Settings → Networks.
    var isChatNetwork: Bool {
        switch self {
        case .whatsApp, .telegram, .signal, .bluesky, .messenger, .instagram, .discord, .linkedIn, .x: true
        case .linkPreview, .feedback, .updateCheck, .updateDownload, .usagePing, .networkSignIn, .googleCalendar, .zoom: false
        }
    }

    /// The chat networks this build ships. `.discord` stays defined, and in `allCases`, so ledger
    /// rows already written still decode, but while Discord is parked
    /// (`BartlebyFeatures.discordEnabled`) no screen lists a connection the app can't make.
    static var chatNetworks: [NetworkPurpose] { allCases.filter { $0.isChatNetwork && $0.ships } }

    /// Whether this build makes the call at all.
    var ships: Bool {
        switch self {
        case .discord: BartlebyFeatures.discordEnabled
        // Only once this build carries the provider's client ID (CalendarOAuthProvider).
        case .googleCalendar: CalendarAccountService.google.isAvailable
        case .zoom: CalendarAccountService.zoom.isAvailable
        default: true
        }
    }

    /// What a bridge helper does once connected, unprompted (docs/network-bridge-spec.md, "What it
    /// does do unprompted"). End-to-end encryption is named only where it is true.
    private static func chatNetworkSummary(_ name: String, encryption: String? = nil) -> String {
        let base = "Only if you connect \(name): your \(name) messages, sent and received between this Mac and \(name), with recent history, incoming photos and files, and contact names and pictures."
        return encryption.map { base + " " + $0 } ?? base
    }
}

struct NetworkLedgerEntry: Codable, Equatable, Identifiable, Sendable {
    var id = UUID()
    var date = Date()
    let purpose: NetworkPurpose
    let host: String
    let method: String
    var bytesSent: Int? = nil
    var payload: String? = nil
    var outcome: String? = nil
}

@MainActor
final class NetworkLedger: ObservableObject {
    /// The variant's own folder: Bartleby Dev must never read or write the real app's files.
    static let shared = NetworkLedger(directory: BartlebyDataLocation.directory)

    @Published private(set) var entries: [NetworkLedgerEntry]
    private let fileURL: URL
    private let writer = DispatchQueue(label: "Bartleby.NetworkLedger", qos: .utility)

    init(directory: URL) {
        fileURL = directory.appendingPathComponent("network-ledger.jsonl")
        let data = (try? Data(contentsOf: fileURL)) ?? Data()
        entries = String(decoding: data, as: UTF8.self).split(separator: "\n").compactMap {
            try? JSONDecoder().decode(NetworkLedgerEntry.self, from: Data($0.utf8))
        }.sorted { $0.date > $1.date }
        entries = Array(entries.prefix(1_000))
    }

    /// Transport callers enqueue recording without waiting on the main actor or disk.
    nonisolated static func recordIssued(_ entry: NetworkLedgerEntry) {
        Task { @MainActor in shared.record(entry) }
    }

    func record(_ entry: NetworkLedgerEntry) {
        entries.append(entry)
        entries.sort { $0.date > $1.date }
        entries = Array(entries.prefix(1_000))
        let snapshot = entries
        let fileURL = fileURL
        writer.async {
            do {
                let encoder = JSONEncoder()
                let lines = try snapshot.map { String(decoding: try encoder.encode($0), as: UTF8.self) }
                try FileManager.default.createDirectory(
                    at: fileURL.deletingLastPathComponent(), withIntermediateDirectories: true
                )
                try Data((lines.joined(separator: "\n") + "\n").utf8).write(to: fileURL, options: .atomic)
            } catch {
                // A disk failure must never interrupt a request or the inbox.
            }
        }
    }

    /// Wait for queued writes when verifying persistence; sending never waits for this.
    func flush() async {
        await withCheckedContinuation { continuation in
            writer.async { continuation.resume() }
        }
    }
}
