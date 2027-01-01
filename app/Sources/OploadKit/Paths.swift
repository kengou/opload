/// Where the agent and its files are, asked once from the embedded command and
/// kept. A load that fails is not kept: the next call asks again.
public actor Paths {
    private let load: @Sendable () async throws -> PathsInfo
    private var loading: Task<PathsInfo, any Error>?

    public init(load: @escaping @Sendable () async throws -> PathsInfo) {
        self.load = load
    }

    public init(cli: EmbeddedCLI = EmbeddedCLI()) {
        self.init { try await cli.paths() }
    }

    public func info() async throws -> PathsInfo {
        if let loading {
            return try await loading.value
        }
        let task = Task { [load] in try await load() }
        loading = task
        do {
            return try await task.value
        } catch {
            if loading == task {
                loading = nil
            }
            throw error
        }
    }
}
