import Foundation
import Testing
@testable import Bartleby

/// The fourth carve-out, exercised clause by clause. Alex ruled on 2026-09-03 that Bartleby may
/// send its version, build, macOS version, this Mac's random ID, and a saved email, to
/// bartleby.app and nowhere else. The switch controls launch and heartbeat; each test is one clause.
struct UsagePingConfigurationTests {
    static let install = "0F3A2C6E-1B2C-4D5E-8F90-1234567890AB"

    static func info(
        endpoint: Any? = "https://bartleby.app/api/ping",
        version: Any? = "0.4.1",
        build: Any? = "13"
    ) -> [String: Any] {
        var info: [String: Any] = [:]
        if let endpoint { info[UsagePingConfiguration.endpointKey] = endpoint }
        if let version { info["CFBundleShortVersionString"] = version }
        if let build { info["CFBundleVersion"] = build }
        return info
    }

    static func read(
        _ info: [String: Any] = UsagePingConfigurationTests.info(),
        enabled: Bool = true,
        install: String = UsagePingConfigurationTests.install,
        email: String = "",
        event: UsagePingPayload.Event = .launch
    ) -> Result<UsagePingConfiguration, UsagePingConfiguration.ValidationFailure> {
        UsagePingConfiguration.read(
            from: info,
            enabled: enabled,
            install: install,
            email: email,
            macos: "26.6.1",
            event: event
        )
    }

    static func failure(
        _ info: [String: Any] = UsagePingConfigurationTests.info(),
        enabled: Bool = true,
        install: String = UsagePingConfigurationTests.install,
        email: String = "",
        event: UsagePingPayload.Event = .launch
    ) throws -> UsagePingConfiguration.ValidationFailure {
        switch read(info, enabled: enabled, install: install, email: email, event: event) {
        case .success(let configuration):
            Issue.record("expected a validation failure, got \(configuration)")
            throw CancellationError()
        case .failure(let failure):
            return failure
        }
    }

    @Test func acceptsTheShippingConfiguration() throws {
        let configuration = try Self.read().get()
        #expect(configuration.endpoint.absoluteString == "https://bartleby.app/api/ping")
        #expect(configuration.install == Self.install)
        #expect(configuration.version == "0.4.1")
        #expect(configuration.build == 13)
        #expect(configuration.macos == "26.6.1")
        #expect(configuration.email == "")
        #expect(configuration.userAgent == "Bartleby/0.4.1")
    }

    @Test func thePayloadIsTheConfigurationPlusTheEvent() throws {
        let configuration = try Self.read(email: "someone@example.com").get()
        let payload = configuration.payload(for: .heartbeat)
        #expect(payload == UsagePingPayload(
            install: Self.install, version: "0.4.1", build: 13, macos: "26.6.1",
            event: .heartbeat, email: "someone@example.com"
        ))
    }

    /// A bare `swift build` binary has no Info.plist. It must refuse, so a dev run never pings.
    @Test func refusesWithoutAnEndpoint() throws {
        #expect(try Self.failure(Self.info(endpoint: nil)) == .missingEndpoint)
        #expect(try Self.failure(Self.info(endpoint: "   ")) == .missingEndpoint)
    }

    @Test func refusesAnEndpointThatIsNotHTTPS() throws {
        #expect(try Self.failure(Self.info(endpoint: "http://bartleby.app/api/ping")) == .endpointNotHTTPS("http"))
    }

    @Test func refusesAnEndpointOnAnyOtherHost() throws {
        #expect(try Self.failure(Self.info(endpoint: "https://example.com/api/ping")) == .endpointHostNotPermitted("example.com"))
        #expect(try Self.failure(Self.info(endpoint: "https://api.bartleby.app/ping")) == .endpointHostNotPermitted("api.bartleby.app"))
    }

    /// Off is not "send nothing"; off is "there is no configuration".
    @Test func refusesWhenTheSwitchIsOff() throws {
        #expect(try Self.failure(enabled: false) == .disabled)
    }

    /// Break caught: the usage switch blocks the explicit registration press along with the
    /// scheduled launch and heartbeat that it actually governs.
    @Test func theSwitchOnlyRefusesLaunchAndHeartbeat() throws {
        #expect(try Self.failure(enabled: false, event: .launch) == .disabled)
        #expect(try Self.failure(enabled: false, event: .heartbeat) == .disabled)

        let registration = try Self.read(
            enabled: false,
            email: "someone@example.com",
            event: .register
        ).get()
        #expect(registration.payload(for: .register).event == .register)
        let removal = try Self.read(enabled: false, email: "", event: .register).get()
        #expect(removal.payload(for: .register).email == "")
        #expect(
            try Self.failure(
                Self.info(endpoint: "http://bartleby.app/api/ping"),
                enabled: false,
                email: "someone@example.com",
                event: .register
            ) == .endpointNotHTTPS("http")
        )
        #expect(
            try Self.failure(
                enabled: false,
                install: "not-a-uuid",
                email: "someone@example.com",
                event: .register
            ) == .malformedInstallID("not-a-uuid")
        )
    }

    /// The fake workflow store has no machine ID, which is exactly why tests never ping.
    @Test func refusesAnInstallIDThatIsNotAUUID() throws {
        #expect(try Self.failure(install: "") == .malformedInstallID(""))
        #expect(try Self.failure(install: "not-a-uuid") == .malformedInstallID("not-a-uuid"))
    }

    @Test func refusesAnEmailThatIsNeitherEmptyNorAnAddress() throws {
        #expect(try Self.failure(email: "nope") == .malformedEmail("nope"))
        #expect(try Self.failure(email: "a@@b.com") == .malformedEmail("a@@b.com"))
        #expect(
            try Self.failure(email: "<script>@example.com")
                == .malformedEmail("<script>@example.com")
        )
        #expect(try Self.read(email: " someone@example.com ").get().email == "someone@example.com")
    }

    @Test func refusesABundleWithoutAVersionOrWithANonIntegerBuild() throws {
        #expect(try Self.failure(Self.info(version: nil)) == .missingVersion)
        #expect(try Self.failure(Self.info(build: "thirteen")) == .malformedBuild("thirteen"))
        #expect(try Self.failure(Self.info(build: nil)) == .malformedBuild(""))
    }

    @Test func macOSVersionIsThreeIntegers() {
        let version = UsagePingConfiguration.macOSVersion()
        #expect(version.split(separator: ".").count == 3)
        #expect(version.allSatisfy { $0.isNumber || $0 == "." })
    }

    /// What Settings shows under the toggle: the whole payload in one sentence, filled in live.
    @Test func theSummaryLineNamesEverythingSentAndNothingElse() {
        let line = UsagePingConfiguration.summaryLine(version: "0.4.1", build: "13", macos: "26.6.1")
        #expect(line == "Sends this Mac's random ID, Bartleby 0.4.1 (13), macOS 26.6.1, and whether this is a launch or a daily check-in. Never anything about your messages or contacts.")
    }

    @Test func everyFailureExplainsItself() {
        let failures: [UsagePingConfiguration.ValidationFailure] = [
            .missingEndpoint, .endpointNotHTTPS("http"), .endpointHostNotPermitted("x"),
            .disabled, .malformedInstallID(""), .malformedEmail("x"), .missingVersion,
            .malformedBuild("x"),
        ]
        for failure in failures {
            #expect(!failure.description.isEmpty)
        }
    }
}
