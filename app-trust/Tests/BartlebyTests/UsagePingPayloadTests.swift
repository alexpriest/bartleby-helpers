import Foundation
import Testing
@testable import Bartleby

/// The wire carries six keys and nothing else. `docs/usage-ping-spec.md`, "What it never carries":
/// the list is enforced here by counting, because a comment cannot fail a build.
struct UsagePingPayloadTests {
    static let sample = UsagePingPayload(
        install: "0F3A2C6E-1B2C-4D5E-8F90-1234567890AB",
        version: "0.4.1",
        build: 13,
        macos: "26.6.1",
        event: .launch,
        email: ""
    )

    @Test func encodesExactlySixKeys() throws {
        let data = try JSONEncoder().encode(Self.sample)
        let object = try #require(JSONSerialization.jsonObject(with: data) as? [String: Any])
        #expect(Set(object.keys) == ["install", "version", "build", "macos", "event", "email"])
    }

    /// Break caught: registration grows a separate request shape instead of staying inside the
    /// six-key usage-ping contract.
    @Test func aRegisterPayloadEncodesExactlySixKeys() throws {
        let payload = UsagePingPayload(
            install: "0F3A2C6E-1B2C-4D5E-8F90-1234567890AB",
            version: "0.4.1",
            build: 13,
            macos: "26.6.1",
            event: .register,
            email: "someone@example.com"
        )
        let data = try JSONEncoder().encode(payload)
        let object = try #require(JSONSerialization.jsonObject(with: data) as? [String: Any])

        #expect(Set(object.keys) == ["install", "version", "build", "macos", "event", "email"])
        #expect(object["event"] as? String == "register")
    }

    @Test func eventsAreTheThreeStringsTheServerAccepts() throws {
        #expect(UsagePingPayload.Event.launch.rawValue == "launch")
        #expect(UsagePingPayload.Event.heartbeat.rawValue == "heartbeat")
        #expect(UsagePingPayload.Event.register.rawValue == "register")
        let data = try JSONEncoder().encode(Self.sample)
        let object = try #require(JSONSerialization.jsonObject(with: data) as? [String: Any])
        #expect(object["event"] as? String == "launch")
        #expect(object["build"] as? Int == 13)
        #expect(object["email"] as? String == "")
    }

    @Test func roundTrips() throws {
        let data = try JSONEncoder().encode(Self.sample)
        #expect(try JSONDecoder().decode(UsagePingPayload.self, from: data) == Self.sample)
    }
}
