import Foundation

let webServerURL = URL(string: "http://127.0.0.1:7447")!
let webPasswordURL = FileManager.default.homeDirectoryForCurrentUser
    .appendingPathComponent("Library/Application Support/StupidProjects/web-password")

/// The Go server (`server/`), bundled next to this executable. It serves the web app and discovers projects.
let serverExecutableURL = Bundle.main.executableURL!
    .deletingLastPathComponent()
    .appendingPathComponent("stupid-projects-server")

/// Runs the bundled server for the lifetime of the app and restarts it if it exits. It gets a pipe as stdin and
/// `STUPID_PROJECTS_PARENT_PIPE=1`, so it exits when this app does, even after a crash.
@MainActor
final class ServerProcess {
    private var process: Process?
    private var input: Pipe?
    private var startedAt = Date()
    private var isStopping = false

    func start() {
        let process = Process()
        process.executableURL = serverExecutableURL
        var environment = ProcessInfo.processInfo.environment
        environment["STUPID_PROJECTS_PARENT_PIPE"] = "1"
        process.environment = environment
        let input = Pipe()
        let errorPipe = Pipe()
        process.standardInput = input
        process.standardOutput = FileHandle.nullDevice
        process.standardError = errorPipe
        process.terminationHandler = { [weak self] finished in
            // The server only writes to stderr when it fails to start, so this can't fill up while it runs.
            let errorOutput = String(data: errorPipe.fileHandleForReading.readDataToEndOfFile(), encoding: .utf8) ?? ""
            let status = finished.terminationStatus
            Task { @MainActor in self?.didExit(status: status, errorOutput: errorOutput) }
        }
        do {
            try process.run()
        } catch {
            showError("Failed to start the web app server at \(serverExecutableURL.path): \(error.localizedDescription)")
            return
        }
        self.process = process
        self.input = input
        startedAt = Date()
        logEvent("server started pid=\(process.processIdentifier)")
    }

    func stop() {
        isStopping = true
        process?.terminate()
    }

    /// A server that fails right away (for example because port 7447 is taken) shows its error and is retried
    /// after 30 seconds; one that ran for a while is restarted after 2.
    private func didExit(status: Int32, errorOutput: String) {
        process = nil
        input = nil
        guard !isStopping else { return }
        let message = errorOutput.trimmingCharacters(in: .whitespacesAndNewlines)
        logEvent("server exited status=\(status) error=\(message)")
        let failedAtStart = Date().timeIntervalSince(startedAt) < 10
        if failedAtStart, !message.isEmpty {
            showError(message)
        }
        Task { @MainActor [weak self] in
            try? await Task.sleep(for: .seconds(failedAtStart ? 30 : 2))
            self?.start()
        }
    }
}

/// Every known project from the server's `--list-json`, newest first. A nil `limit` returns all of them.
func loadAllRecentProjects(limit: Int?) -> [Project] {
    let result = runProcessWithStatus(executableURL: serverExecutableURL, arguments: ["--list-json"])
    guard result.status == EXIT_SUCCESS,
          let rows = try? JSONSerialization.jsonObject(with: Data(result.output.utf8)) as? [[String: Any]]
    else {
        logEvent("server --list-json failed status=\(result.status) error=\(result.errorOutput)")
        return []
    }
    let projects = rows.compactMap { row -> Project? in
        guard let path = row["path"] as? String else { return nil }
        let lastOpenedAt = (row["lastOpenedAt"] as? Double).map { Date(timeIntervalSince1970: $0 / 1000) }
        return Project(path: path, name: row["name"] as? String, lastOpenedAt: lastOpenedAt)
    }
    return limit.map { Array(projects.prefix($0)) } ?? projects
}

/// The `tailscale serve` HTTPS address from the server's `--https-url`, or nil. Runs a process, so call it off
/// the main thread.
func webAppHTTPSURL() -> URL? {
    let output = runProcessWithStatus(executableURL: serverExecutableURL, arguments: ["--https-url"]).output
    guard let url = URL(string: output.trimmingCharacters(in: .whitespacesAndNewlines)), url.scheme == "https" else { return nil }
    return url
}
