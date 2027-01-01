// Runs one program and collects what it prints, within a time limit.
import Foundation

enum CommandError: Error, Equatable {
    case notStarted
    case timedOut
}

struct CommandOutput: Sendable {
    var status: Int32
    var stdout: Data
    var stderr: String
}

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
    defer {
        for pipe in pipes {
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
    var open = pipes.map {
        pollfd(fd: $0.fileHandleForReading.fileDescriptor, events: Int16(POLLIN), revents: 0)
    }
    var received = [Data(), Data()]
    var buffer = [UInt8](repeating: 0, count: 65536)
    while true {
        // Before the pipes are looked at: they then hold all the program wrote.
        let ended = !process.isRunning
        if ended && !open.contains(where: { $0.fd >= 0 }) { break }
        guard ContinuousClock.now < deadline else {
            stop(process)
            throw .timedOut
        }
        // `poll` skips a negative descriptor, and with none left it only waits.
        guard poll(&open, nfds_t(open.count), 10) > 0 else {
            if ended && endsWithExit { break }
            continue
        }
        for index in open.indices where open[index].revents != 0 {
            let count = read(open[index].fd, &buffer, buffer.count)
            if count > 0 {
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
