# Handover: Windows app done, passkeys next (2026-11-29)

## Done and deployed

- Windows tray app + server (`windows/StupidProjects`, see implementation notes 2026-11-29). It's installed on the Windows PC (`desktop-kjmruvm`, Tailscale `100.78.35.27`) at `%LOCALAPPDATA%\StupidProjects\app`. It runs from the `stupid projects` scheduled task (at logon, every 5 minutes, restart on failure) and keeps the PC awake while it is in use.
- Connections to other instances, CORS with bearer tokens, `/api/wake`. All tested from a real browser: the Mac page lists the PC's projects, and Wake woke the PC from S3 sleep (resuming took 1 to 2 minutes).
- Redeploy from a machine that can SSH into the PC: `scripts/deploy-windows.sh stephan@192.168.111.139`. On the PC itself: `powershell -ExecutionPolicy Bypass -File windows\install.ps1` from the repo root, in an elevated shell.
- Open item: Claude Code does not trust `C:\Users\axbax\environments\personal` yet, so `New project` on the PC fails with "Workspace not trusted" until `claude` is run there once and the prompt accepted.

## Next: passkeys replace passwords (the user chose this)

WebAuthn needs HTTPS and a domain RP ID, so:

1. Serve each instance over HTTPS with `tailscale serve --bg --https=443 http://127.0.0.1:7447` (tailnet certs are enabled; names are `stephan-m1.tailfc9bef.ts.net` and `desktop-kjmruvm.tailfc9bef.ts.net`). Add this to `windows/install.ps1` and document it for the Mac.
   - Unverified: which `Host` and `X-Forwarded-*` headers `tailscale serve` passes to the backend. A quick probe (a header-echo server behind `serve --https=8443`) returned nothing from either machine before the handover. Check this first. If Host is rewritten to `127.0.0.1:7447`, derive the public host from `X-Forwarded-Host` only when the peer is loopback.
   - The same-origin check must accept `https://<host>` as well as `http://<host>`.
2. Server (Swift and C#, same API):
   - `GET /api/auth` (no auth): `{ passkeys: bool, httpsURL }`. `httpsURL` comes from `tailscale status --json` `Self.DNSName`.
   - `POST /api/passkeys/login/options` and `POST /api/passkeys/login`. `POST /api/passkeys/register/options` and `POST /api/passkeys/register` (signed in).
   - Avoid CBOR: the browser sends `response.getPublicKey()` (SPKI DER) and `getPublicKeyAlgorithm()` (require -7, ES256) at registration, plus `getAuthenticatorData()`, `clientDataJSON` and `signature` at login.
   - Verify the clientData type, the challenge (in memory, single use, 2 minute expiry), the origin (`https://<rpId>`), `rpIdHash == SHA256(rpId)` and the UP flag, then check the ES256 signature over `authData || SHA256(clientDataJSON)` (CryptoKit `P256.Signing`, .NET `ECDsa` with `Rfc3279DerSequence`).
   - Store passkeys in `passkeys.json` next to `web-password`.
   - Once a passkey exists, `POST /api/login` with a password returns 403. Deleting `passkeys.json` re-enables passwords (recovery). Keep the token as the HMAC of the password.
3. Page:
   - The login page shows only "Sign in with passkey" when passkeys exist. On plain http it links to `httpsURL`.
   - The main page shows a "Register a passkey" banner until one exists, and an "Add passkey" button.
   - Connections can't log in cross-origin with WebAuthn. Use a popup instead: open `https://<other>/#connect=<this origin>`. The other instance signs in, gets its token from a new same-origin-only `POST /api/token`, asks `confirm()`, and `postMessage`s `{token}` to `window.opener` with `targetOrigin` = that origin. Only allow origins in the same tailnet (`*.tailfc9bef.ts.net`) or `localhost`.
   - Connection bases become `https://<name>`, with short names expanded with the page's tailnet suffix. Saved http/IP connections live in a different origin's localStorage, so they simply won't show.
4. The menu's `Open Web App` (both apps) should open `httpsURL`.
