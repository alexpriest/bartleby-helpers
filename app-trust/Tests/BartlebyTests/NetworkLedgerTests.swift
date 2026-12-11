import Foundation
import Testing
@testable import Bartleby

@MainActor
@Suite struct NetworkLedgerTests {
    private func directory() throws -> URL {
        let url = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        try FileManager.default.createDirectory(at: url, withIntermediateDirectories: true)
        return url
    }

    @Test func recordPersistReloadAndNewestFirst() async throws {
        let directory = try directory()
        defer { try? FileManager.default.removeItem(at: directory) }
        let ledger = NetworkLedger(directory: directory)
        let newer = NetworkLedgerEntry(date: Date(timeIntervalSince1970: 20), purpose: .feedback,
                                       host: "example.test", method: "POST", bytesSent: 2, payload: "{}")
        let older = NetworkLedgerEntry(date: Date(timeIntervalSince1970: 10), purpose: .linkPreview,
                                       host: "example.test", method: "GET")
        ledger.record(newer)
        ledger.record(older)
        #expect(ledger.entries == [newer, older])
        await ledger.flush()
        #expect(NetworkLedger(directory: directory).entries == [newer, older])
    }

    @Test func newestThousandAreKeptOnDisk() async throws {
        let directory = try directory()
        defer { try? FileManager.default.removeItem(at: directory) }
        let ledger = NetworkLedger(directory: directory)
        for index in 0..<1_005 {
            ledger.record(NetworkLedgerEntry(date: Date(timeIntervalSince1970: Double(index)),
                                            purpose: .updateCheck, host: "example.test", method: "GET"))
        }
        #expect(ledger.entries.count == 1_000)
        #expect(ledger.entries.last?.date == Date(timeIntervalSince1970: 5))
        await ledger.flush()
        #expect(NetworkLedger(directory: directory).entries == ledger.entries)
        let text = try String(contentsOf: directory.appendingPathComponent("network-ledger.jsonl"), encoding: .utf8)
        #expect(text.split(separator: "\n").count == 1_000)
    }

    @Test func corruptLinesAreSkipped() throws {
        let directory = try directory()
        defer { try? FileManager.default.removeItem(at: directory) }
        let entry = NetworkLedgerEntry(purpose: .usagePing, host: "example.test", method: "POST")
        let json = String(decoding: try JSONEncoder().encode(entry), as: UTF8.self)
        try Data(("broken\n" + json + "\n{}\n").utf8).write(to: directory.appendingPathComponent("network-ledger.jsonl"))
        #expect(NetworkLedger(directory: directory).entries == [entry])
    }
}

/// Handles requests locally; never forwards to the network.
private final class LedgerURLProtocol: URLProtocol, @unchecked Sendable {
    override class func canInit(with request: URLRequest) -> Bool { true }
    override class func canonicalRequest(for request: URLRequest) -> URLRequest { request }
    static let bodies = LedgerRequestBodies()
    override func startLoading() {
        var body = request.httpBody ?? Data()
        if let stream = request.httpBodyStream {
            stream.open()
            defer { stream.close() }
            var buffer = [UInt8](repeating: 0, count: 1_024)
            while stream.hasBytesAvailable {
                let count = stream.read(&buffer, maxLength: buffer.count)
                guard count > 0 else { break }
                body.append(contentsOf: buffer.prefix(count))
            }
        }
        Self.bodies.record(body, path: request.url!.path)
        let response = HTTPURLResponse(url: request.url!, statusCode: 200, httpVersion: nil, headerFields: nil)!
        client?.urlProtocol(self, didReceive: response, cacheStoragePolicy: .notAllowed)
        client?.urlProtocolDidFinishLoading(self)
    }
    override func stopLoading() {}
}

private final class LedgerRequestBodies: @unchecked Sendable {
    private let lock = NSLock()
    private var storage: [String: Data] = [:]
    func record(_ data: Data, path: String) { lock.withLock { storage[path] = data } }
    func body(path: String) -> Data? { lock.withLock { storage[path] } }
}

private final class LedgerRecorder: @unchecked Sendable {
    private let lock = NSLock()
    private var storage: [NetworkLedgerEntry] = []
    func record(_ entry: NetworkLedgerEntry) { lock.withLock { storage.append(entry) } }
    var entries: [NetworkLedgerEntry] { lock.withLock { storage } }
}

@MainActor
@Suite struct NetworkLedgerTransportTests {
    private func session() -> URLSession {
        let configuration = URLSessionConfiguration.ephemeral
        configuration.protocolClasses = [LedgerURLProtocol.self]
        return URLSession(configuration: configuration)
    }

    private func verify(_ entry: NetworkLedgerEntry, purpose: NetworkPurpose, expected: [String: Any]) async throws {
        #expect(entry.purpose == purpose)
        #expect(entry.host == "example.test")
        #expect(entry.method == "POST")
        let payload = try #require(entry.payload)
        #expect(entry.bytesSent == payload.utf8.count)
        let path = purpose == .usagePing ? "/ping" : "/feedback"
        #expect(Data(payload.utf8) == LedgerURLProtocol.bodies.body(path: path))
        let decoded = try JSONSerialization.jsonObject(with: Data(payload.utf8)) as? NSDictionary
        #expect(decoded == expected as NSDictionary)
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: directory) }
        let ledger = NetworkLedger(directory: directory)
        ledger.record(entry)
        await ledger.flush()
        #expect(NetworkLedger(directory: directory).entries.first?.payload == payload)
    }

    @Test func usageTransportRecordsExactPayload() async throws {
        let recorder = LedgerRecorder()
        let session = session()
        defer { session.invalidateAndCancel() }
        let payload = UsagePingPayload(install: "random-id", version: "1.2.3", build: 42,
                                       macos: "15.0.0", event: .launch, email: "a@example.test")
        try await URLSessionUsagePingTransport(session: session, recordNetwork: recorder.record)
            .send(payload, to: URL(string: "https://example.test/ping")!, userAgent: "Bartleby/1.2.3")
        #expect(recorder.entries.count == 1)
        try await verify(try #require(recorder.entries.first), purpose: .usagePing, expected: [
            "install": "random-id", "version": "1.2.3", "build": 42, "macos": "15.0.0",
            "event": "launch", "email": "a@example.test"
        ])
    }

    @Test func feedbackTransportRecordsExactPayload() async throws {
        let recorder = LedgerRecorder()
        let session = session()
        defer { session.invalidateAndCancel() }
        let report = FeedbackReport(kind: .bug, title: "Test report", details: "Exact details\nquoted: \"yes\"",
                                    email: "a@example.test", name: "Test", diagnostics: "Visible diagnostics")
        try await HTTPFeedbackSubmitter(endpoint: URL(string: "https://example.test/feedback")!,
                                        session: session, recordNetwork: recorder.record).submit(report)
        #expect(recorder.entries.count == 1)
        try await verify(try #require(recorder.entries.first), purpose: .feedback, expected: [
            "kind": "bug", "title": report.title, "details": report.details,
            "email": report.email, "name": report.name, "diagnostics": report.diagnostics
        ])
    }
}
