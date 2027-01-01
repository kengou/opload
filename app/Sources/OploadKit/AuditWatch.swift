// Says when the audit log may have grown. It reads nothing: the store does, with
// its own checks.
import Foundation

/// File-system events of the audit directory and of one day file in it. The
/// closure runs on the main actor (the sources deliver to the main queue).
@MainActor
public final class AuditWatch {
    private let onEvent: @MainActor () -> Void
    private var directorySource: (any DispatchSourceFileSystemObject)?
    private var fileSource: (any DispatchSourceFileSystemObject)?

    public init(onEvent: @escaping @MainActor () -> Void) {
        self.onEvent = onEvent
    }

    isolated deinit {
        stop()
    }

    /// Both the directory and the file are watched. False after a removal or a
    /// rename of either: then set it up again, at the latest at the next poll.
    public var isWatching: Bool { directorySource != nil && fileSource != nil }

    /// Watches `directory` and the log of `day` (a UTC day) in it, in place of
    /// whatever was watched; returns `isWatching`. A missing file leaves the
    /// directory watched, so that its creation is seen.
    @discardableResult
    public func watch(directory: URL, day: Date) -> Bool {
        let name = "access-\(day.formatted(.iso8601.year().month().day())).log"
        directorySource = source(directory, type: S_IFDIR, slot: \.directorySource)
        fileSource = source(directory.appending(path: name), type: S_IFREG, slot: \.fileSource)
        return isWatching
    }

    public func stop() {
        directorySource?.cancel()
        directorySource = nil
        fileSource?.cancel()
        fileSource = nil
    }

    private func source(
        _ url: URL, type: mode_t,
        slot: ReferenceWritableKeyPath<AuditWatch, (any DispatchSourceFileSystemObject)?>
    ) -> (any DispatchSourceFileSystemObject)? {
        let path = url.path(percentEncoded: false)
        // Called on every poll and write event. Keep the existing source until
        // the path actually changes; cancellation closes its descriptor later.
        if let current = self[keyPath: slot] {
            var watched = stat()
            var target = stat()
            if fstat(Int32(current.handle), &watched) == 0, lstat(path, &target) == 0,
                watched.st_dev == target.st_dev, watched.st_ino == target.st_ino
            {
                return current
            }
            current.cancel()
        }
        // As the store opens: no symlink is followed, and a FIFO must not block.
        let descriptor = open(path, O_RDONLY | O_NOFOLLOW | O_NONBLOCK | O_CLOEXEC)
        guard descriptor >= 0 else { return nil }
        var info = stat()
        guard fstat(descriptor, &info) == 0, info.st_mode & S_IFMT == type else {
            close(descriptor)
            return nil
        }
        let source = DispatchSource.makeFileSystemObjectSource(
            fileDescriptor: descriptor, eventMask: [.write, .extend, .delete, .rename, .revoke], queue: .main)
        source.setEventHandler { [weak self] in
            guard let self, let current = self[keyPath: slot], Int32(current.handle) == descriptor else { return }
            // What was opened is no longer at this path.
            if !current.data.isDisjoint(with: [.delete, .rename, .revoke]) {
                current.cancel()
                self[keyPath: slot] = nil
            }
            onEvent()
        }
        source.setCancelHandler { close(descriptor) }
        source.resume()
        return source
    }
}
