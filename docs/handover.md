# Handover: passkeys done on Windows, Mac build next (2026-11-29)

Branch `feat/passkeys` (on top of `feat/windows-app`). Details in `docs/implementation-notes.md`, entry "2026-11-29 (HTTPS and passkeys)".

## Done and deployed

- HTTPS through `tailscale serve`, passkeys replacing passwords, and connections through a sign-in popup. Both apps and the shared pages are changed.
- Windows: built, tested and installed on `desktop-kjmruvm` with `windows\install.ps1`, which now also runs `tailscale serve --bg --https=443 http://127.0.0.1:7447`. Live at `https://desktop-kjmruvm.tailfc9bef.ts.net`. No passkey is registered there yet, so the password still works.
- Tested on Windows through `tailscale serve`: a simulated authenticator against the API, and headless Edge with a virtual authenticator for the pages (the test programs were throwaway and are not in the repo).
- Header probe: `tailscale serve` keeps `Host`, connects from `127.0.0.1`, and adds `X-Forwarded-Proto: https`. The probe that "returned nothing" before was waiting about a minute for the first certificate.

## Next

1. On the Mac: `swift build` / `scripts/build-app.sh`. The Swift side (`Passkeys.swift`, `WebServer.swift`, `main.swift` `openWebApp`) was written on Windows and has never been compiled, so expect small fixes (Swift 6 strict concurrency is on).
2. On the Mac: `tailscale serve --bg --https=443 http://127.0.0.1:7447` (the CLI may be `/Applications/Tailscale.app/Contents/MacOS/Tailscale`). Check `https://stephan-m1.tailfc9bef.ts.net/api/auth` returns its `httpsURL`.
3. Register real passkeys on both instances (Touch ID, Windows Hello, iPhone) from their HTTPS pages, then check that the password returns 403 and passkey sign-in works.
4. Connect the two HTTPS pages to each other with `Add connection` (short name, for example `desktop-kjmruvm`). Not tested between two HTTPS instances yet. Old `http://<ip>:7447` connections stay in the old origin's localStorage, so re-add them on the HTTPS page.
5. Still open from before: Claude Code does not trust `C:\Users\axbax\environments\personal`, so `New project` on the PC fails with "Workspace not trusted" until `claude` is run there once and the prompt accepted.

Recovery if locked out: delete `passkeys.json` next to `web-password` (`%APPDATA%\StupidProjects` or `~/Library/Application Support/StupidProjects`). No restart needed.
