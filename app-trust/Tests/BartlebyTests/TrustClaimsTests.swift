import Foundation
import Testing
@testable import Bartleby

@Suite struct TrustClaimsTests {
    @Test func readOnlyPromiseHasConnectionEnforcement() throws {
        let source = try String(contentsOf: trustRepositoryRoot.appendingPathComponent(
            "Sources/Bartleby/Data/ReadOnlyDatabase.swift"
        ), encoding: .utf8)
        #expect(source.contains("sqlite3_open_v2(path, &connection, SQLITE_OPEN_READONLY, nil)"))
        #expect(source.contains("PRAGMA query_only = ON;"))
        #expect(!source.contains("SQLITE_OPEN_READWRITE"))
        #expect(!source.contains("SQLITE_OPEN_CREATE"))
        #expect(!TrustClaim.readsOnly.detail.isEmpty)
    }

    /// ANT-760 shipped read sync on by default; the first-run screen said the opposite until 0.7.0.
    @Test func readOnlyDetailMatchesReadSyncDefault() {
        let defaults = UserDefaults(suiteName: "TrustClaimsTests.\(UUID().uuidString)")!
        #expect(BartlebyFeatures.messagesReadSyncEnabled(defaults: defaults))
        let detail = TrustClaim.readsOnly.detail
        #expect(!detail.contains("never marks"))
        #expect(detail.contains("mark it read"))
    }

    @Test func sendPromiseHasFiveSecondDefault() {
        #expect(BartlebySettings.undoSendDelay.defaultValue == .fiveSeconds)
        #expect(UndoSendDelay.fiveSeconds.rawValue == 5)
        #expect(!TrustClaim.sendsOnlyWhenYouAct.detail.isEmpty)
    }

    @Test func filePromiseHasAnAuditedList() {
        #expect(!ProtectedPaths.entries.isEmpty)
        #expect(FileManager.default.fileExists(atPath: trustRepositoryRoot.appendingPathComponent(
            "Tests/BartlebyTests/ProtectedPathsTests.swift"
        ).path))
        #expect(!TrustClaim.limitedFiles.detail.isEmpty)
    }

    /// "Messages feels sacred" (a tester, 2026-12-10). The promise is that nothing Bartleby opens
    /// under Messages' folder is writable, and that the one change it asks Messages to make has a
    /// switch a person can find, on the same key the queue reads.
    @Test func conversationsStayInMessages() throws {
        let messages = ProtectedPaths.entries.filter { $0.pathPattern.hasPrefix("~/Library/Messages/") }
        #expect(messages.count >= 2)
        #expect(!messages.contains { !$0.readOnly })
        #expect(TrustClaim.staysInMessages.detail.contains("read and unread"))
        #expect(SettingsItem.messagesReadSync.pane == .privacy)

        let defaults = UserDefaults(suiteName: "TrustClaimsTests.\(UUID().uuidString)")!
        defaults.set(false, forKey: BartlebyFeatures.messagesReadSyncKey)
        #expect(!BartlebyFeatures.messagesReadSyncEnabled(defaults: defaults))
        defaults.set(true, forKey: BartlebyFeatures.messagesReadSyncKey)
        #expect(BartlebyFeatures.messagesReadSyncEnabled(defaults: defaults))
    }

    @Test func everyNetworkCallSiteRecordsItsRequest() throws {
        // Six app-wide kinds, nine chat networks (WhatsApp and the eight bridge networks), and
        // the sign-in window those networks open (docs/network-bridge-spec.md), and Settings → Calendar's
        // Google and Zoom (docs/calendar-accounts-spec.md).
        #expect(NetworkPurpose.allCases.count == 17)
        // These files only construct the injected transport; the transport records at issue time.
        let exemptions: [String: String] = [
            "Sources/Bartleby/BartlebyStore.swift": "Supplies the default usage transport.",
            "Sources/Bartleby/Usage/UsagePingController.swift": "Calls the injected usage transport."
        ]
        for file in try trustSourceFiles() {
            let source = try String(contentsOf: file, encoding: .utf8)
            let path = file.path.replacingOccurrences(of: trustRepositoryRoot.path + "/", with: "")
            guard ["URLSession", "LPMetadataProvider", "SPUStandardUpdaterController", "WKWebView"].contains(where: source.contains),
                  exemptions[path] == nil else { continue }
            #expect(source.contains("NetworkLedger.recordIssued(") || source.contains("recordNetwork(NetworkLedgerEntry("),
                    "\(path): network call site has no NetworkLedger recording call")
        }
        #expect(!TrustClaim.disclosedNetwork.detail.isEmpty)
    }
}
