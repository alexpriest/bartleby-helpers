import Foundation

enum TrustClaim: CaseIterable {
    case readsOnly, sendsOnlyWhenYouAct, limitedFiles, disclosedNetwork, staysInMessages

    var title: String {
        switch self {
        case .readsOnly: "Reads your messages on this Mac and never writes to them."
        case .sendsOnlyWhenYouAct: "Sends only when you act."
        case .limitedFiles: "Opens only what it needs."
        case .disclosedNetwork: "Tells you everything it sends."
        case .staysInMessages: "Your conversations stay in Messages."
        }
    }

    var detail: String {
        switch self {
        case .readsOnly:
            "The Messages database is opened read-only. When you finish with a conversation here, by reading or archiving it, Bartleby asks Messages to mark it read, so your other devices catch up. Messages writes that itself."
        case .sendsOnlyWhenYouAct:
            "Send, Reply, a reaction, a message you scheduled, or an automatic reply you turned on. By default each send waits five seconds, so you can take it back before it goes."
        case .limitedFiles:
            "macOS can only grant broad disk access. Bartleby uses it for the three places on the next screen, all read-only. Beyond those it opens only its own folder and files you choose."
        case .disclosedNetwork:
            "Every kind of request is listed, and each one is recorded where you can see it."
        case .staysInMessages:
            "Messages keeps working, with every message where it was. Quit Bartleby or delete it, and only read and unread marks have changed."
        }
    }
}
