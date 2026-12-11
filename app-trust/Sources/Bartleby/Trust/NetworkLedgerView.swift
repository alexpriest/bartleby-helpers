import SwiftUI

struct NetworkLedgerView: View {
    @Environment(\.bartlebyPalette) private var palette
    @Environment(\.dismiss) private var dismiss
    @ObservedObject var ledger: NetworkLedger = .shared
    @State private var selection: NetworkLedgerEntry.ID?
    @FocusState private var listFocused: Bool

    var body: some View {
        VStack(alignment: .leading, spacing: 16) {
            Text("What Bartleby Has Sent").font(.title3.bold())
            Text("Every request Bartleby makes, recorded as it is made. Your Mac and the servers may add headers and see your IP address; this lists what Bartleby itself sends.")
                .font(BartlebyType.messageBody)
                .foregroundStyle(palette.secondaryText)
            if ledger.entries.isEmpty {
                Text("Nothing yet. Every request Bartleby makes will appear here as it happens.")
                    .font(BartlebyType.messageBody)
                    .frame(maxWidth: .infinity, maxHeight: .infinity, alignment: .center)
            } else {
                Table(ledger.entries, selection: $selection) {
                    TableColumn("Time") { entry in
                        Text(entry.date, style: .relative)
                            .help(entry.date.formatted(date: .complete, time: .complete))
                    }
                    TableColumn("Purpose") { entry in
                        Text(entry.purpose.title).help(entry.purpose.summary)
                    }
                    TableColumn("Host", value: \.host)
                    TableColumn("Size") { entry in
                        Text(entry.bytesSent.map { "\($0) bytes" } ?? "Unknown")
                    }
                }
                .font(BartlebyType.metadata)
                .focused($listFocused)
                .onKeyPress("j") { moveSelection(1); return .handled }
                .onKeyPress("k") { moveSelection(-1); return .handled }
                if let entry = ledger.entries.first(where: { $0.id == selection }) {
                    Text(entry.purpose.summary).font(BartlebyType.metadata)
                    if let payload = entry.payload {
                        ScrollView {
                            Text(payload)
                                .font(BartlebyType.messageBody.monospaced())
                                .textSelection(.enabled)
                                .frame(maxWidth: .infinity, alignment: .leading)
                                .padding(12)
                        }
                        .frame(height: 150)
                        .background(palette.chrome)
                    }
                }
            }
            HStack {
                Spacer()
                Button("Done") { dismiss() }.keyboardShortcut(.cancelAction)
            }
        }
        .padding(24)
        .frame(width: 760, height: 560)
        .background(palette.content)
        .onAppear { listFocused = true }
        .onExitCommand { dismiss() }
    }

    private func moveSelection(_ delta: Int) {
        guard !ledger.entries.isEmpty else { return }
        let current = ledger.entries.firstIndex { $0.id == selection }
        let next = current.map { min(ledger.entries.count - 1, max(0, $0 + delta)) } ?? 0
        selection = ledger.entries[next].id
    }
}
