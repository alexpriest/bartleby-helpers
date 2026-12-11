import Darwin
import Foundation

enum ApplicationSupportPermissions {
    static func prepare(_ directory: URL) {
        // mkdir leaves existing folders alone. The descriptor keeps every lookup in this folder.
        _ = mkdir(directory.path, 0o700)
        let folder = open(directory.path, O_RDONLY | O_DIRECTORY | O_NOFOLLOW | O_CLOEXEC)
        guard folder >= 0 else { return }
        defer { close(folder) }
        _ = fchmod(folder, 0o700)

        for name in ["bartleby.sqlite", "bartleby.sqlite-wal", "bartleby.sqlite-shm",
                     "network-ledger.jsonl", "messages-instances.json"] {
            let file = openat(folder, name, O_RDONLY | O_NONBLOCK | O_NOFOLLOW | O_CLOEXEC)
            guard file >= 0 else { continue }
            defer { close(file) }
            var info = stat()
            if fstat(file, &info) == 0, info.st_mode & S_IFMT == S_IFREG, info.st_nlink == 1 {
                _ = fchmod(file, 0o600)
            }
        }
    }
}
