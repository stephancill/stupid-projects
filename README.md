# stupid projects

A macOS menu bar app that lists your recent [OpenCode](https://opencode.ai) and [Claude Code](https://claude.com/claude-code) projects and opens them as workspaces in [Scotty](https://scottyterm.com).

The menu bar app is Swift/AppKit. The web app and project discovery are a Go server (`server/`) that the app bundles and runs; the same server, with a tray icon, is the Windows version. No dependencies beyond the Swift and Go standard libraries.

## Features

- Lists recent projects from OpenCode (`~/.local/share/opencode/opencode.db`) and Claude Code (`~/.claude/projects`), merged and sorted by last activity.
- Shows the 10 most recent projects with relative times (`5m`, `2h`, `3d`), with up to 20 more under `More`.
- Marks projects that already have a Scotty shell open with `●`, and shows the active count in the menu bar.
- Clicking a project focuses its terminal in a Scotty workspace named after the project, creating the workspace and terminal if needed.
- Optional `Run claude on Open` toggle starts `claude` when a project's terminal is first created.
- The web app expands each project to its earlier sessions, which can be resumed.
- The list refreshes every time the menu opens.
- A built-in web app (`Open Web App`, port 7447) lists projects and Claude Code sessions with live updates. It can start `claude --bg --remote-control` sessions in any project, link to them on claude.ai, and stop them. It is reachable on localhost and over Tailscale.

## Requirements

- macOS 14 or later
- Swift 6 toolchain (Xcode or Command Line Tools)
- Go 1.24 or later (`brew install go`)
- Scotty 0.7.2 or later installed at `/Applications/Scotty.app` (uses its bundled `scotty` CLI)

## Build and run

```sh
scripts/build-app.sh
open .build/StupidProjects.app
```

The build script produces an ad-hoc signed `.build/StupidProjects.app` that runs as a menu bar accessory (no Dock icon), with the Go server at `Contents/MacOS/stupid-projects-server`.

## Launch at login

```sh
scripts/install-login-item.sh    # installs a LaunchAgent that opens the app at login
scripts/uninstall-login-item.sh  # removes it
```

## Web app

While stupid projects runs, it serves a web app at `http://127.0.0.1:7447`, which is also reachable from your tailnet at `http://<machine>:7447`. Connections from other networks are refused. The page is password protected: stupid projects generates a password on first launch at `~/Library/Application Support/StupidProjects/web-password`, and the menu's `Copy Web App Password` copies it. Tailscale's Shields Up must be off on the Mac for tailnet access. Each `New session` starts a background Claude Code session with Remote Control in that project. `New project` creates `~/environments/personal/pus/<name>` and starts a session there. Claude Code only starts sessions in trusted folders, so run `claude` once in `~/environments/personal/pus` and accept the trust prompt. Open it from the page, from claude.ai/code or from the Claude app.

## HTTPS and passkeys

Passkeys need HTTPS on a domain name, which Tailscale provides. Enable HTTPS certificates for your tailnet in the Tailscale admin console, then on the Mac run once:

```sh
tailscale serve --bg --https=443 http://127.0.0.1:7447
```

(With the Mac App Store or standalone app, the CLI is `/Applications/Tailscale.app/Contents/MacOS/Tailscale`.) The web app is then at `https://<machine>.<tailnet>.ts.net`, and `Open Web App` opens that address. The first request can take a while, because Tailscale fetches the certificate then.

On the HTTPS page, `Register a passkey` adds a passkey for that computer. Once one exists, the password no longer works and the login page only offers `Sign in with passkey`. `Add passkey` registers more, for example on your phone. To get the password back, delete `passkeys.json` next to `web-password`.

### Without Tailscale

Any reverse proxy or tunnel running on the same computer works, such as Caddy or Cloudflare Tunnel. It must serve HTTPS on port 443, forward to `http://127.0.0.1:7447`, keep the `Host` header and send `X-Forwarded-Proto: https`. Put its address in `public-url` next to `web-password`, then restart stupid projects:

```
https://my-pc.example.com
```

Anyone who can reach that address sees the sign-in page, and signing in allows starting sessions on the computer, so register a passkey. A passkey belongs to one address: if you already have one for another address, delete `passkeys.json` and sign in with the password to register again. `Add connection` in the web app still needs Tailscale names; stupid agent accepts any address.

## Windows

On Windows the Go server runs on its own, with a tray icon whose menu opens projects in Windows Terminal. It needs Go on the PC (`winget install GoLang.Go`). On the PC itself, in an elevated PowerShell from the repository root:

```powershell
powershell -ExecutionPolicy Bypass -File scripts\install-windows.ps1
```

Or from a computer that can SSH into the PC as an administrator:

```sh
scripts/deploy-windows.sh user@windows-pc
```

This builds `%LOCALAPPDATA%\StupidProjects\app\StupidProjects.exe`, `%LOCALAPPDATA%\StupidProjects\app`, opens TCP 7447 to Tailscale addresses in Windows Firewall, runs `tailscale serve` for HTTPS, and registers a scheduled task that starts it at logon and restarts it if it exits. The password is in `%APPDATA%\StupidProjects\web-password` (or use `Copy Web App Password` in the tray menu until a passkey is registered). New projects go into `%USERPROFILE%\environments\personal`. Run `claude` there once and accept the trust prompt. While it is in use, or Claude sessions are running, the app keeps Windows from sleeping.

## Linux and Hermes

On Linux the Go server runs on its own as a systemd service. From a computer with Go that can SSH into it as a user with passwordless sudo:

```sh
scripts/deploy-linux.sh user@linux-pc [https-port]
```

This also runs `tailscale serve` on the HTTPS port (443 unless given, for example `10000` when something else has 443). The password is in `~/.local/share/stupid-projects/web-password` until a passkey is registered.

If [Hermes Agent](https://github.com/NousResearch/hermes-agent) runs there, stupid agent can chat with it. Turn on Hermes' API server by adding this to `~/.hermes/.env` and restarting its gateway:

```sh
API_SERVER_ENABLED=true
API_SERVER_HOST=127.0.0.1
API_SERVER_KEY=<a long random string>
```

## Connections and Wake-on-LAN

The web app can show other stupid projects instances next to its own. Under `Add connection`, enter the other computer's Tailscale name (for example `my-pc`). Its web app opens in a popup, where you sign in and approve the connection. Both computers need `tailscale serve` set up. The connection is saved in your browser, and its sessions and projects are listed whenever it is online. When a connected Windows PC is asleep, `Wake` asks the computer serving the page to send a Wake-on-LAN packet on its local network. That computer must be on the same LAN, and the PC's network adapter must allow Wake-on-LAN.

## Tinycast / Raycast extension

`extensions/stupid-projects` is a Raycast-format extension for [Tinycast](https://github.com/abue-ammar/tinycast) (or Raycast) with two commands:

- `Open Project` lists the same projects and opens one in Scotty.
- `New Project <name>` creates `<Projects Folder>/<name>` and opens it in Scotty. The `Projects Folder` preference defaults to `~/Projects` and must already exist.

Both call the stupid projects binary's command-line mode:

```sh
.build/StupidProjects.app/Contents/MacOS/StupidProjects --list-json             # merged project list as JSON
.build/StupidProjects.app/Contents/MacOS/StupidProjects --open <path>           # open like a menu click
.build/StupidProjects.app/Contents/MacOS/StupidProjects --new-project <path>    # create the folder, then open it
```

To build and install it into Tinycast (rerun after changes):

```sh
scripts/install-tinycast-extension.sh [--projects-folder <path>]
```

The script copies the build into `~/Library/Application Support/com.abueammar.tinycast/extensions/stupid-projects`, like Tinycast's Add from folder does, and defaults the `stupid projects app` preference to this repo's `.build/StupidProjects.app`. `--projects-folder` changes the default `Projects Folder`; a value set in Tinycast's settings still wins. Extensions must be enabled in Tinycast's Settings → Extensions. Tinycast picks up a new install at launch or when that pane opens. To use the extension in Raycast instead, run `bun run build` in `extensions/stupid-projects` and set the preference by hand.

## How it works

See [docs/implementation-notes.md](docs/implementation-notes.md) for details on project discovery, active-shell detection, and how Scotty terminals are opened.
