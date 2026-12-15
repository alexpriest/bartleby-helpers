import Foundation
import Testing

@testable import Bartleby

/// The ANT-689 carve-out, exercised.
///
/// Alex ruled on 2026-08-31 that an update check may carry the app's own version and nothing else.
/// These tests exist because that ruling lived, until this change, only in prose — and prose does
/// not fail a build. Each one corresponds to a clause of it.
struct UpdateConfigurationTests {
    /// A well-formed key: 32 bytes of base64, which is what `generate_keys` emits.
    static let validKey = Data(repeating: 7, count: 32).base64EncodedString()

    static func info(
        feed: Any? = "https://bartleby.app/updates/appcast.xml",
        key: Any? = UpdateConfigurationTests.validKey,
        profiling: Any? = nil,
        version: Any? = "0.3.0"
    ) -> [String: Any] {
        var info: [String: Any] = [:]
        if let feed { info["SUFeedURL"] = feed }
        if let key { info["SUPublicEDKey"] = key }
        if let profiling { info["SUEnableSystemProfiling"] = profiling }
        if let version { info["CFBundleShortVersionString"] = version }
        return info
    }

    static func failure(_ info: [String: Any]) throws -> UpdateConfiguration.ValidationFailure {
        switch UpdateConfiguration.read(from: info) {
        case .success(let configuration):
            Issue.record("expected a validation failure, got \(configuration)")
            throw CancellationError()
        case .failure(let failure):
            return failure
        }
    }

    @Test func acceptsTheShippingConfiguration() throws {
        let configuration = try UpdateConfiguration.read(from: Self.info()).get()
        #expect(configuration.feedURL.absoluteString == "https://bartleby.app/updates/appcast.xml")
        #expect(configuration.publicEDKey == Self.validKey)
    }

    /// The wire carries the app's version and nothing else — not the OS, not the hardware, not an
    /// install id. Sparkle's stock user agent appends its own framework version; this does not.
    @Test func userAgentCarriesTheAppVersionAndNothingElse() throws {
        let configuration = try UpdateConfiguration.read(from: Self.info()).get()
        #expect(configuration.userAgent == "Bartleby/0.3.0")
        #expect(UpdateConfiguration.userAgent(forVersion: nil) == "Bartleby/unknown")
    }

    @Test func refusesAFeedThatIsNotHTTPS() throws {
        let failure = try Self.failure(Self.info(feed: "http://bartleby.app/updates/appcast.xml"))
        #expect(failure == .feedNotHTTPS("http"))
    }

    /// An update feed is an install path. Pointing it anywhere but Alex's own origin means someone
    /// else decides what code runs on his friends' Macs.
    @Test func refusesAFeedOnAnyOtherHost() throws {
        let failure = try Self.failure(Self.info(feed: "https://example.com/appcast.xml"))
        #expect(failure == .feedHostNotPermitted("example.com"))
    }

    @Test func refusesAMissingFeed() throws {
        #expect(try Self.failure(Self.info(feed: nil)) == .missingFeedURL)
        #expect(try Self.failure(Self.info(feed: "   ")) == .missingFeedURL)
    }

    @Test func refusesAMissingOrMalformedSigningKey() throws {
        #expect(try Self.failure(Self.info(key: nil)) == .missingPublicKey)
        #expect(try Self.failure(Self.info(key: "")) == .missingPublicKey)
        #expect(try Self.failure(Self.info(key: "not-base64")) == .malformedPublicKey("not-base64"))
        // Right shape, wrong length: 16 bytes rather than 32. Base64-decodes fine, so only the
        // byte count catches it.
        let short = Data(repeating: 1, count: 16).base64EncodedString()
        #expect(try Self.failure(Self.info(key: short)) == .malformedPublicKey(short))
    }

    /// Sparkle's system profile is macOS version, CPU, model and language. That is the machine,
    /// which the ruling excludes.
    @Test func refusesSystemProfiling() throws {
        #expect(try Self.failure(Self.info(profiling: true)) == .systemProfilingEnabled)
        // Absent and explicitly false are both fine.
        #expect(throws: Never.self) { try UpdateConfiguration.read(from: Self.info(profiling: false)).get() }
    }

    /// The shipped Info.plist must itself satisfy every rule above. Without this the validator
    /// could be perfect and the app still ship pointed at nothing.
    @Test func theShippedInfoPlistPasses() throws {
        let configuration = try UpdateConfiguration.read(from: Self.shippedInfoPlist()).get()
        #expect(configuration.feedURL.host() == UpdateConfiguration.permittedHost)
    }

    /// Alex, 2026-12-10 (decision card): automatic checks are on from the first launch. Without the
    /// key Sparkle waits to ask on a later launch, and a tester who opened 0.6.3 once and left it
    /// running for three weeks never checked at all. See docs/usage-ping-spec.md.
    @Test func automaticChecksAreOnFromTheFirstLaunch() throws {
        let plist = try Self.shippedInfoPlist()
        #expect(plist["SUEnableAutomaticChecks"] as? Bool == true)
        #expect(plist["SUScheduledCheckInterval"] as? Int == 86400)
    }

    /// Build 93 is a local WhatsApp build that never shipped, and it is the number Sparkle compares.
    /// A public build at 93 or below is one no copy of 93 believes is newer, so public builds start at 94.
    @Test func theShippedBuildNumberIsAboveTheLocalWhatsAppBuild() throws {
        let build = try #require(Self.shippedInfoPlist()["CFBundleVersion"] as? String)
        #expect((Int(build) ?? 0) >= 94, "CFBundleVersion \(build) is not above the local build 93")
    }

    /// 🔑 The cross-boundary check: the feed URL in the app must name a file that exists in the
    /// site this repo deploys.
    ///
    /// The app and the website are shipped by different commands on different schedules, so a
    /// rename on one side is invisible to the other. The failure it prevents is silent and total —
    /// every installed copy asks for a 404 forever and no one is ever told a new version exists.
    @Test func theFeedURLNamesAFileTheSiteActuallyShips() throws {
        let configuration = try UpdateConfiguration.read(from: Self.shippedInfoPlist()).get()
        let path = configuration.feedURL.path()
        let onDisk = Self.repositoryRoot
            .appendingPathComponent("site")
            .appendingPathComponent(path)
        #expect(
            FileManager.default.fileExists(atPath: onDisk.path),
            "SUFeedURL points at a path site/ does not contain. Either the appcast moved or the app is pointed at a 404 — and a 404 here means no one is ever offered an update."
        )
    }

    static var repositoryRoot: URL {
        URL(fileURLWithPath: #filePath)
            .deletingLastPathComponent()
            .deletingLastPathComponent()
            .deletingLastPathComponent()
    }

    static func shippedInfoPlist() throws -> [String: Any] {
        let data = try Data(contentsOf: repositoryRoot.appendingPathComponent("Resources/Info.plist"))
        return try #require(
            PropertyListSerialization.propertyList(from: data, format: nil) as? [String: Any]
        )
    }
}

/// The version string shown in the `?` sheet footer. Small, but it is what a person reads back
/// when asked which build they are on — and since 0.3.0 it is how anyone confirms an update landed.
struct DisplayVersionTests {
    @Test func namesTheAppAndItsVersion() {
        #expect(UpdateConfiguration.displayVersion(from: ["CFBundleShortVersionString": "0.3.1"]) == "Bartleby 0.3.1")
    }

    /// Degrades to the app's name rather than showing "Bartleby unknown" or an empty gap.
    @Test func survivesAMissingVersion() {
        #expect(UpdateConfiguration.displayVersion(from: [:]) == "Bartleby")
        #expect(UpdateConfiguration.displayVersion(from: ["CFBundleShortVersionString": ""]) == "Bartleby")
    }

    /// The shipped plist must produce something a person can act on.
    @Test func theShippedPlistProducesARealVersion() throws {
        let shown = UpdateConfiguration.displayVersion(from: try UpdateConfigurationTests.shippedInfoPlist())
        #expect(shown.hasPrefix("Bartleby "))
        #expect(shown != "Bartleby")
    }
}
