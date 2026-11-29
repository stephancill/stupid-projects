# Handover: Go server done on Windows, Mac next (2026-11-29)

Branch `feat/passkeys` (on top of `feat/windows-app`). Details in `docs/implementation-notes.md`, entries "2026-11-29 (HTTPS and passkeys)" and "2026-11-29 (Go server)".

## Done and deployed

- Passkeys replace passwords, over HTTPS from `tailscale serve`. Connections between instances use a sign-in popup.
- The web app, API and project discovery are now one Go program in `server/` (standard library only). It replaced the C# Windows app and the Swift web server.
- Windows: the Go build, with its tray icon, is installed on `desktop-kjmruvm` by `scripts\install-windows.ps1` and runs from the `stupid projects` scheduled task. Live at `https://desktop-kjmruvm.tailfc9bef.ts.net`.
  - One passkey (the user's iPhone, iCloud Keychain) is registered there, so the password is refused.
  - The API and browser test suites pass against the Go server. Its project list and host info match the old C# server's.
- Not checked by hand yet: the Windows tray menu (the icon registered, but nobody has clicked through the menu), and spawning or stopping a session through the Go server.

## Next, on the Mac

1. `brew install go` if needed, then `scripts/build-app.sh`. The Swift changes (`ServerProcess.swift`, the trimmed `main.swift`, `Package.swift` without resources) were written on Windows and have never been compiled. Expect small fixes; Swift 6 strict concurrency is on. The Go server cross-compiles for darwin/arm64 and passes `go vet`.
2. Quit the old app, open the new build, and check:
   - the menu lists projects;
   - `http://127.0.0.1:7447` serves the login page;
   - quitting the app also stops `stupid-projects-server`.
3. `tailscale serve --bg --https=443 http://127.0.0.1:7447` (the CLI may be `/Applications/Tailscale.app/Contents/MacOS/Tailscale`). Then `https://stephan-m1.tailfc9bef.ts.net/api/auth` should return its `httpsURL`.
4. Register a passkey on the Mac's HTTPS page. The iPhone's iCloud Keychain passkey is for the PC's domain only, so the Mac needs its own.
5. Connect the two HTTPS pages with `Add connection` (short name, for example `desktop-kjmruvm`). Not tested between two HTTPS instances yet.
6. Rebuild the Tinycast extension install if needed (`scripts/install-tinycast-extension.sh`). It calls the app binary's `--list-json`, which now asks the bundled server.
7. Still open: Claude Code does not trust `C:\Users\axbax\environments\personal`, so `New project` on the PC fails with "Workspace not trusted" until `claude` is run there once and the prompt accepted.

Recovery if locked out: delete `passkeys.json` next to `web-password` (`%APPDATA%\StupidProjects` or `~/Library/Application Support/StupidProjects`). No restart needed.
