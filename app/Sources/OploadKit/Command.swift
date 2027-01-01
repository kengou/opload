// Runs one program and collects what it prints, within a time limit.
import Foundation

enum CommandError: Error, Equatable {
    case notStarted
    case timedOut
    case tooMuchOutput
}

struct CommandOutput: Sendable {
    var status: Int32
    var stdout: Data
    var stderr: String
}

/// Paths, settings and the shell check return only a few lines. A noisy startup
/// script must not grow the app's memory for the entire duration of the check.
private let maxBytesPerPipe = 1024 * 1024

/// Blocks its thread. With `endsWithExit` what the program leaves running may
/// keep the pipes open: the run is over once the program itself has ended.
func runCommand(
    _ executable: URL, _ arguments: [String], environment: [String: String], within limit: Duration,
    endsWithExit: Bool = false
) throws(CommandError) -> CommandOutput {
    let process = Process()
    process.executableURL = executable
    process.arguments = arguments
    process.environment = environment
    process.standardInput = FileHandle.nullDevice
    let pipes = [Pipe(), Pipe()]
    process.standardOutput = pipes[0]
    process.standardError = pipes[1]
    // A child may close both streams early or leave a grandchild holding them
    // open. Wait for exit alongside the streams without waking every 10 ms.
    let exitSignal = Pipe()
    process.terminationHandler = { _ in try? exitSignal.fileHandleForWriting.close() }
    defer {
        for pipe in pipes + [exitSignal] {
            try? pipe.fileHandleForReading.close()
        }
    }
    let deadline = ContinuousClock.now + limit
    do {
        try process.run()
    } catch {
        throw .notStarted
    }

    // One thread polls both pipes, so a full one never stalls the command
    // and no reader stays behind when the limit has passed.
    var open = (pipes + [exitSignal]).map {
        pollfd(fd: $0.fileHandleForReading.fileDescriptor, events: Int16(POLLIN), revents: 0)
    }
    let exitIndex = pipes.count
    var received = [Data(), Data()]
    var buffer = [UInt8](repeating: 0, count: 65536)
    while open.contains(where: { $0.fd >= 0 }) {
        let left = (deadline - .now) / .milliseconds(1)
        guard left > 0 else {
            stop(process)
            throw .timedOut
        }
        // After the shell exits, drain what it wrote without waiting for any
        // descendants. For the embedded command, still require EOF on both.
        let draining = endsWithExit && open[exitIndex].fd < 0
        let wait: Int32 = draining ? 0 : Int32(min(left.rounded(.up), Double(Int32.max)))
        let ready = poll(&open, nfds_t(open.count), wait)
        if ready == 0 && draining { break }
        guard ready > 0 else {
            if ready < 0 && errno != EINTR {
                stop(process)
                throw .notStarted
            }
            continue
        }
        if open[exitIndex].revents != 0 { open[exitIndex].fd = -1 }
        for index in pipes.indices where open[index].revents != 0 {
            let count = read(open[index].fd, &buffer, buffer.count)
            if count > 0 {
                guard received[index].count + count <= maxBytesPerPipe else {
                    stop(process)
                    throw .tooMuchOutput
                }
                received[index].append(contentsOf: buffer[..<count])
            } else if count == 0 || errno != EINTR {
                open[index].fd = -1
            }
        }
    }
    process.waitUntilExit()

    return CommandOutput(
        status: process.terminationStatus, stdout: received[0],
        stderr: String(decoding: received[1], as: UTF8.self))
}

/// SIGTERM, SIGKILL a second later if that was not enough, and reap.
private func stop(_ process: Process) {
    guard process.isRunning else { return }
    process.terminate()
    let deadline = ContinuousClock.now + .seconds(1)
    while process.isRunning && ContinuousClock.now < deadline {
        usleep(10_000)
    }
    if process.isRunning {
        kill(process.processIdentifier, SIGKILL)
    }
    process.waitUntilExit()
}
