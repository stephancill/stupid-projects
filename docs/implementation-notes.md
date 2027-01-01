# Implementation Notes

## 2026-07-18

- Scaffolded a Swift Package Manager executable for a macOS AppKit status bar app.
- The app reads recent OpenCode session directories from `~/.local/share/opencode/opencode.db` using the system `sqlite3` CLI.
- Recent directories are ordered by latest `session.time_updated` and displayed by the last path segment.
- OpenCode directory rows must be single absolute paths; malformed SQLite rows containing separators such as `|` are ignored.
- Selecting a project always opens a new Ghostty window at that directory. ProjectsBar no longer attempts to focus or reuse existing Ghostty windows.
- ProjectsBar does not use Accessibility APIs, AppleScript, or Ghostty window-title mutation.
- The menu includes a persisted `Run opencode on Open` toggle backed by `UserDefaults` key `runOpenCodeOnOpen`.
- When `Run opencode on Open` is enabled, ProjectsBar first checks whether the selected directory is already active in Ghostty. If it is already active, it opens a normal Ghostty window without running a command. If it is not active, it launches Ghostty via `open -na` with `-e /bin/zsh -lc 'cd <path> && exec opencode'`, because Ghostty's existing-instance Service does not expose a command parameter and direct `-e opencode` did not reliably preserve cwd.
- The build script ad-hoc signs the generated `.app` bundle so the bundle identifier and `Info.plist` are bound for macOS permissions.
- The menu shows `●` next to projects detected as active in Ghostty.
- The menu bar status item title is `● <N>`, where `N` is the number of listed recent projects detected as active in Ghostty.
- Active detection uses exact cwd paths from processes descended from Ghostty, with the descendant tree derived from `ps` and cwd paths read via `lsof`.
- `lsof -Fn` cwd results are parsed from `n<path>` records; non-path records are ignored.
- Active Ghostty state is refreshed at app launch and manual Refresh; the menu does not perform synchronous process scans while opening.
- Clicking a project opens a new Ghostty window using Ghostty's native macOS Service `New Ghostty Window Here` with a fresh named pasteboard containing a file URL inside the target directory.
- Ghostty's `New Ghostty Window Here` service opens the containing directory of the pasteboard item, so ProjectsBar passes a file inside the target directory rather than the directory itself. If no file exists, it creates `.projects-bar-open-here` in the target directory and passes that marker file.
- If the Ghostty Service cannot be invoked, the app shows an error and does not fall back. Silent fallback behavior was removed because it could open an incorrect directory.
- `scripts/build-app.sh` builds a release executable and packages `.build/ProjectsBar.app` with `LSUIElement` enabled so the app runs as a menu bar accessory.
- `scripts/install-login-item.sh` installs `~/Library/LaunchAgents/net.stupidtech.ProjectsBar.plist`, which opens the built app at login using LaunchAgent `RunAtLoad`.
- `scripts/uninstall-login-item.sh` unloads and removes that LaunchAgent.
- Process helpers drain stdout before waiting for exit to avoid deadlocking on commands with larger output, such as `ps`.

## 2026-08-16

- The menu now loads up to 30 recent projects and shows the most recent 10 directly. Remaining projects appear in a `More` submenu that opens when highlighted; the `More` item is omitted when there are no extra projects.
- Each project row shows the relative time since its most recent session update (`time_updated`, stored in `Date` milliseconds), appended inline to the project name (e.g. `1m`, `2h`, `3d`, `1w`).

## 2026-08-28

- The project list is now read from the opencode2 `project` table instead of the legacy `session` table.
- The query selects `worktree`, `name`, and `time_updated`, ordered by `time_updated DESC`. `worktree` is used as the project path and `time_updated` as its last activity time.
- Projects with a non-empty `name` column are displayed using that name; otherwise the row falls back to the last path segment of `worktree`, matching previous behavior. The `global` project (worktree `/`) renders an empty label, consistent with the previous "keep everything" filtering (only non-absolute paths are skipped).
- Rows are still parsed from the sqlite3 CLI `|`-separated output; exactly three columns are required, and NULL/empty names become `nil`.

## 2026-08-28 (revision)

- Corrected the source of project recency: `project.time_updated` is not a reliable "last activity" timestamp (it can lag real session activity by days), so the list is now built from `session_v2` instead.
- The query groups `session_v2` rows by `directory`, taking the most recent `time_updated` per directory (`ROW_NUMBER() ... PARTITION BY directory`), and orders by that latest session time. `session_v2.directory` is used as the project path.
- The optional display name is still pulled from the `project` table by joining on the project that owns the directory's latest session. In practice no `project.name` values are currently set, so rows fall back to the last path segment; the `global`-mapped directories (sessions with no dedicated project) render by their real path segment.
- Rows are parsed from the sqlite3 CLI `|`-separated output; exactly three columns (`directory`, `name`, `time_updated`) are required.
- Net effect: the list's order and relative times now reflect actual session activity (e.g. a project last touched today orders high), instead of the sometimes-stale `project.time_updated`.
- The project list refreshes automatically every time the menu opens. `AppDelegate` now conforms to `NSMenuDelegate`, `menu.delegate` is set at launch, and `menuWillOpen(_:)` calls `refreshProjects()` so the shown list is always current without needing the manual `Refresh` item. The manual `Refresh` item remains available.

## 2026-10-16

- Claude Code projects are now listed alongside OpenCode projects. They are read from `~/.claude/projects/<encoded-cwd>/*.jsonl`.
- Claude encodes the project cwd in the folder name by replacing every non-alphanumeric character with `-`, which is lossy. The real path is recovered by scanning the first 16 MB of each transcript (newest first) for a JSON line whose `cwd` re-encodes to the folder name. Lines longer than 64 KB are skipped, not the end of the search: a first message with screenshots is a line of megabytes, and stopping there made the chat's folder look missing, so it couldn't be resumed. Folders with no matching `cwd` are skipped and logged.
- A Claude project's last activity time is the newest transcript file modification date in its folder.
- OpenCode and Claude projects are merged by exact path (keeping the most recent time and any OpenCode `name`), sorted by recency, and capped at 30 as before.
- The empty-state label is now `No Projects`. The `Run opencode on Open` toggle still applies to every project, including Claude ones.

## 2026-10-22

- Projects now open in [Scotty](https://scottyterm.com) instead of Ghostty. Ghostty support was removed entirely, including the `New Ghostty Window Here` Service, the `.projects-bar-open-here` marker file, and the self-spawned `--open-ghostty-window` helper mode.
- Clicking a project runs Scotty's bundled CLI, `/Applications/Scotty.app/Contents/Helpers/scotty --workspace <display name> --working-directory <path>`. Scotty adds the terminal to an open workspace with that exact name, or creates one in the active window. The `global` project (empty display name) uses its path as the workspace name.
- Scotty has no API to query or focus existing terminals, so clicking an already-open project adds another terminal to its workspace.
- The `Run opencode on Open` toggle was replaced by `Run claude on Open`, stored under the new `UserDefaults` key `runClaudeOnOpen`. The old `runOpenCodeOnOpen` value is not migrated.
- With `Run claude on Open` enabled and the project not active, the CLI is passed `-e /bin/zsh -lc 'exec claude'`. The login shell resolves `claude` from the user's PATH instead of Scotty's child environment; the CLI's `--working-directory` sets the cwd, so no `cd` is needed.
- The CLI can wait up to 30 seconds for Scotty, so it runs in a detached task. A non-zero exit shows the CLI's stderr in an error alert, with no fallback.
- Active detection now walks the process tree under `/Applications/Scotty.app/Contents/MacOS/ScottyApp` instead of Ghostty.
- `runProcessWithStatus` now also captures stderr.
- The CLI asks Scotty to open terminals with Apple Events, and macOS attributes those to ProjectsBar. `Info.plist` therefore declares `NSAppleEventsUsageDescription`; without it the launch failed with `Scotty rejected the launch.` macOS prompts for Automation permission the first time ProjectsBar opens a Scotty terminal.

## 2026-10-25

- Requires Scotty 0.5.0 or later. Projects open with `scotty terminal --name <project path> --if-existing focus --workspace <display name> --working-directory <path> [-- /bin/zsh -ilc claude]`.
- Each project gets one named Scotty terminal. Clicking a project focuses that terminal (activating its window and workspace) instead of adding another one; it is created only if no terminal with that name exists in the workspace. Names persist across Scotty session restore.
- The terminal name is the project path rather than the display name, so projects sharing a display name (and therefore a workspace) keep separate terminals.
- A focused terminal keeps its existing directory and command, so `Run claude on Open` only takes effect when the terminal is created. ProjectsBar no longer skips `claude` for projects detected as active.
- Terminals opened by earlier versions are unnamed and are not reused; the first click after upgrading creates a new named terminal.
- The `●` active markers are still derived from Scotty's process tree, since Scotty has no API to list terminals.

## 2026-10-25 (fix)

- `Run claude on Open` failed with `zsh:1: command not found: claude`: Scotty's child environment has a minimal PATH, and a login-only shell (`zsh -lc`) does not read `~/.zshrc`, where `claude` is typically added to PATH or aliased. The command is now `/bin/zsh -ilc claude`; the interactive login shell loads `~/.zshrc` like a normal terminal, and dropping `exec` lets aliases and shell functions resolve.

## 2026-10-25 (launcher extension)

- The `ProjectsBar` executable has a command-line mode for launcher integrations, handled before `NSApplication` starts:
  - `--list-json` prints the merged project list (same discovery, merge and 30-project cap as the menu) as a JSON array of `{ path, name, active, lastOpenedAt }`. `name` is the display name (the path for the `global` project), `active` comes from the Scotty process-tree scan, and `lastOpenedAt` is Unix milliseconds, omitted when unknown.
  - `--open <absolute path>` opens the project exactly like a menu click and blocks until the Scotty CLI exits, forwarding its exit status and stderr. It looks the path up in the project list to get the display name (workspace) and falls back to the last path segment. It honors the `Run claude on Open` setting, since the binary inside the bundle shares the app's `UserDefaults` domain.
  - Any other argument prints a usage error and exits 1. `-psn_…` arguments from LaunchServices are ignored, so a normal launch still starts the menu bar app.
- The Scotty launch was split into `runScottyTerminal` (blocking, shared by both modes) and `openScottyTerminal` (menu wrapper that runs it detached and shows an alert on failure).
- `extensions/projects-bar/` is a Raycast-format extension with one `Open Project` list command, built for Tinycast (which runs Raycast extensions in JavaScriptCore) and also usable in Raycast. It is a thin wrapper over the CLI mode so project discovery lives only in Swift.
  - The `ProjectsBar App` preference is the path to `ProjectsBar.app` (`~` is expanded).
  - The list is loaded with `execFileSync(... --list-json)` and validated with zod. Tinycast's runtime test harness returned empty stdout for a promisified async `execFile`, so the quick list call is synchronous; opening uses callback `execFile` because the Scotty CLI can wait up to 30 seconds.
  - Opening closes the palette first and reports failures with a HUD.
  - Build with `bun install && bun run build` (`ray build -e dist -o dist`), then install `dist/` in Tinycast via Settings → Extensions → Add from folder. Folder installs do not auto-update, so rebuild and re-add after changes.
- Opening from Tinycast runs the Scotty CLI as a descendant of Tinycast, so macOS may ask for Automation permission for Tinycast rather than ProjectsBar.
- Tinycast has no CLI. Its only external entry points are its URL schemes (which run commands of already-installed extensions) and settings import.
- `scripts/install-tinycast-extension.sh` installs the extension without the Settings UI. It builds `extensions/projects-bar` and copies `package.json`, the built `*.js` command bundles and `assets/` into `~/Library/Application Support/com.tinycast.app/extensions/projects-bar/`, which is what Tinycast's `ExtensionCatalog.install` (Add from folder) copies. The installed manifest gets `appPath`'s `default` set to the repo's `.build/ProjectsBar.app`, so no manual preference is needed. The source manifest has no default.
- Tinycast rescans that directory (`ExtensionManager.refresh`) when extensions are enabled at launch, when they are switched on, and when Settings → Extensions opens. Command bundles are read when a command runs, so a reinstall of an already-known extension applies on its next run. The script does not enable extensions (`extensionsEnabled`), since that goes through Tinycast's consent flow.

## 2026-10-30

- The launcher CLI is no longer capped: `--list-json` prints every known OpenCode and Claude Code project, and `--open` looks the path up in that full list. The Tinycast extension can therefore search all projects, not just the 30 most recent. The menu keeps its 30-project cap (10 shown, the rest under `More`).
- `loadAllRecentProjects`, `loadRecentProjects` and `mergeProjects` take an optional `limit`; `nil` means no limit (`LIMIT -1` in the SQLite query).

## 2026-11-02 (web app)

- The menu bar app now hosts a web app on port 7447 for the lifetime of the app (`WebServer.swift`, page in `WebApp.swift`). It uses the Network framework (`NWListener`) and a hand-written HTTP/1.1 parser, so the app stays dependency-free. The menu has an `Open Web App` item that opens `http://127.0.0.1:7447`. If the port cannot be bound, the app shows an error alert and does not fall back to another port.
- The page lists active Claude Code sessions and every known project (same discovery as `--list-json`, no cap), with a filter box. It updates live: `/events` is a server-sent events stream that receives the full state JSON whenever it changes. The server rebuilds the state every 3 seconds while at least one stream is open, plus right after a spawn or stop.
- `New session` on a project runs `claude --bg --remote-control <name> --name <name>` in the project directory (`POST /api/sessions {path}`). The path must be a known project. Sessions run under Claude Code's own background service, so they outlive ProjectsBar. `Stop` runs `claude stop <id>` (`POST /api/sessions/stop {id}`) and is only offered for background sessions.
- Sessions come from `claude agents --json` (interactive and background). A background session's claude.ai Remote Control URL is not in that JSON, so it is parsed from `claude logs <id>` (`https://claude.ai/code/session_…`). Found URLs are cached per id for the life of the app, because `claude logs` only keeps recent output. Misses are rechecked on every refresh during a session's first 2 minutes, then every 30 seconds. If ProjectsBar restarts after the URL has scrolled out of the logs, that session shows no link.
- All `claude` calls run through `/bin/zsh -ilc 'claude "$@"'` with the arguments as positional parameters, so `~/.zshrc` PATH entries and aliases apply (`claude` is an alias here) without shell quoting. If `claude agents --json` fails, the page shows the error.
- `runProcessWithStatus` takes an optional working directory and now gives child processes `/dev/null` as stdin.
- Tailscale access: the listener binds all interfaces, but `accept` drops every peer that is not loopback, in `100.64.0.0/10` or in `fd7a:115c:a1e0::/48`, so other LAN hosts cannot connect. There is no authentication beyond being on the tailnet.
- Because the API spawns processes, requests are checked against DNS rebinding and cross-site requests. The `Host` header must be an IP literal, `localhost`, a `*.ts.net` MagicDNS name or a single-label name. Non-GET requests must be `application/json`, which forces a CORS preflight that the server never approves, and any `Origin` must equal `http://<Host>`.
- Tailscale's Shields Up blocks all incoming tailnet connections, including this one, so it must be off on the Mac for remote access.

## 2026-11-02 (web app password)

- The web app requires a password. On first launch ProjectsBar generates one and writes it to `~/Library/Application Support/ProjectsBar/web-password` with mode 0600. It is 20 random characters from a 32-character lowercase alphabet without `i`, `l`, `o` and `1` (100 bits), in groups of 5 separated by `-`. To change it, edit the file and restart ProjectsBar; the password is read once at launch. An empty or unreadable file stops the web app from starting and shows an error alert.
- The menu has a `Copy Web App Password` item.
- `GET /` serves a login page until the browser has a valid session cookie. Every other route except `POST /api/login` and `POST /api/logout` returns 401 without one. The main page reloads to the login page when a request or the event stream gets a 401.
- `POST /api/login {password}` sets `projectsbar_session`: `HttpOnly`, `SameSite=Strict`, `Max-Age` 30 days, and no `Secure`, since the app is plain HTTP (Tailscale encrypts it). The cookie value is the hex HMAC-SHA256 of a fixed label keyed by the password (CryptoKit), so sessions survive app restarts and changing the password logs everyone out. Passwords and cookies are compared in constant time, and wrong passwords are answered after a 1 second delay.
- `POST /api/logout` clears the cookie.

## 2026-11-07 (new projects)

- The web app has a `New project` form. `POST /api/projects {name}` creates `~/environments/personal/pus/<name>` and spawns a Remote Control session in it, the same way `New session` does. The parent folder is the `newProjectsRoot` constant in `WebServer.swift`.
- Names must match `[A-Za-z0-9][A-Za-z0-9._-]{0,99}`, so they cannot contain `/`, start with `.` or escape the parent folder. An existing folder returns 409 and is never reused. If the spawn fails, the new folder is kept and the error starts with `Created <path>, but`.
- A new project is not in the project list until Claude Code writes its first transcript, so `POST /api/sessions` also accepts an existing folder directly inside `newProjectsRoot`.
- Claude Code refuses to start a background session in an untrusted folder ("Workspace not trusted"). ProjectsBar does not write trust into `~/.claude.json`. It relies on `~/environments/personal/pus` being trusted, which also covers new folders inside it (checked 2026-11-07). Without that trust, the page shows Claude's error.
- Command failures now fall back to stdout when stderr is empty, because `claude --bg` prints "Workspace not trusted" to stdout.

## 2026-11-16 (Scotty 0.7 CLI)

- Requires Scotty 0.7.2 or later. Scotty replaced `scotty terminal --name … --if-existing focus` with `scotty new --alias … --reuse`. Projects now open with `scotty new --alias <alias> --reuse --workspace <display name> --cwd <path> [-- /bin/zsh -ilc claude]`.
- Aliases must be unique across Scotty, at most 128 UTF-8 bytes and free of slashes, so the project path can't be used directly. `scottyAlias(forProjectPath:)` replaces the home directory with `~` and slashes with `:` (e.g. `~:code:my-app`). A path whose alias would exceed 128 bytes uses its last component (up to 100 bytes) plus `-` and the first 16 hex digits of the SHA-256 of the full path.
- `--reuse` focuses the terminal with that alias wherever it is, not only in the project's workspace, and never re-runs its command. Aliases persist across session restore.
- Terminals opened by earlier versions with `--name` have no alias, so the first click on such a project after upgrading opens a new terminal.
- The `●` active markers now come from `scotty ls --kind terminal --json` (each terminal's `workingDirectory`) instead of walking Scotty's process tree with `ps` and `lsof`. `scotty ls` never starts Scotty and takes about 70 ms. If it fails, the failure is logged and no projects are marked active. A project is active when a terminal's working directory equals its path exactly, as before.

## 2026-11-16 (Tinycast New Project)

- The Tinycast extension has a no-view `New Project` command with a required `name` argument. It validates the name with zod using the web app's rule (`[A-Za-z0-9][A-Za-z0-9._-]{0,99}`, trimmed), then runs `ProjectsBar --new-project <Projects Folder>/<name>` and reports failures with a HUD.
- `Projects Folder` is a command preference (default `~/Projects`, leading `~` expanded). `scripts/install-tinycast-extension.sh --projects-folder <path>` sets that default in the installed manifest only, so no personal path is committed.
- `--new-project <absolute path>` validates the last path component with the same rule (`isValidProjectName`, now shared with the web app), requires the parent folder to exist and the folder not to, creates it, then opens it exactly like `--open`, honoring `Run claude on Open`. The new folder has no transcripts yet, so it opens in a workspace named after the folder. If Scotty fails after the folder was created, the error starts with `Created <path>, but`.
- The web app's `New project` still uses its own `newProjectsRoot` constant; the Tinycast preference does not change it.
- `tsconfig.json` now includes `raycast-env.d.ts`, so commands can use the generated `Preferences.*` and `Arguments.*` types. With two commands, ray externalises shared dependencies into `dist/node_modules`, which the install script now copies.

## 2026-11-16 (Tinycast bundle ID)

- Tinycast 0.12 changed its bundle ID from `com.tinycast.app` to `com.abueammar.tinycast`, and its data moved to `~/Library/Application Support/com.abueammar.tinycast`. The install script now copies the extension into `.../com.abueammar.tinycast/extensions/projects-bar` and fails if that folder does not exist.

## 2026-11-16 (rebrand to stupid projects)

- The app is now called "stupid projects" (always lowercase) everywhere a person reads the name: menu bar app name (`CFBundleName`, `CFBundleDisplayName`), web app title and heading, error alerts, README and the Tinycast extension title. Earlier entries in these notes use the old name, ProjectsBar.
- Identifiers changed with it: Swift package and target `StupidProjects` (`Sources/StupidProjects`), executable and bundle `StupidProjects.app`, bundle ID and launch agent label `net.stupidtech.StupidProjects`, log `~/Library/Logs/StupidProjects.log`, web password `~/Library/Application Support/StupidProjects/web-password`, and the Tinycast extension `extensions/stupid-projects` (installed as `.../extensions/stupid-projects`).
- No migration code. The new bundle ID has its own `UserDefaults` domain and macOS Automation grant, so settings (`Run claude on Open`), the web password and the Automation permission for Scotty start fresh unless copied over by hand. The web session cookie is now `stupid_projects_session` with HMAC label `stupid-projects-session`, so existing web logins are signed out.

## 2026-11-29 (Windows app, connections, wake)

- The web pages moved out of Swift strings into `Sources/StupidProjects/Web/app.html` and `login.html`, shared by both apps. SwiftPM embeds them with `.embedInCode` (`PackageResources.app_html`), and the Windows project embeds the same files as resources.
- `windows/StupidProjects` is a Windows version: a .NET 8 WinForms tray app hosting the same HTTP API on port 7447 with Kestrel (from the ASP.NET Core shared framework, so there are no NuGet dependencies).
  - Projects come from `%USERPROFILE%\.claude\projects` (same cwd matching as macOS; `C:\Users\me` encodes to `C--Users-me`) and OpenCode's `opencode.db`, read through Windows' built-in `winsqlite3.dll`. OpenCode stores `C:/...` paths, which are normalized to `C:\...` before merging. Paths are compared case-insensitively.
  - The tray menu lists 10 recent projects plus `More`, `Run claude on Open`, `Open Web App`, `Copy Web App Password` and `Quit`. Left-clicking the icon opens the web app. A project opens as a Windows Terminal tab (`wt -w 0 new-tab -d <path>`), running `powershell -NoExit -Command claude` when `Run claude on Open` is on. There are no active markers, since there is no Scotty.
  - `claude` runs as the native `claude.exe` (PATH, then the npm global install that `claude.cmd` wraps, then `~/.local/bin`), with arguments passed through `ProcessStartInfo.ArgumentList`, so no shell quoting is involved.
  - Data lives in `%APPDATA%\StupidProjects`: `web-password` (same format as macOS), `settings.json` and `StupidProjects.log`. New projects go into `%USERPROFILE%\environments\personal`.
  - While Claude sessions are running, an event stream is open or the web app was used in the last 10 minutes, the app calls `SetThreadExecutionState(ES_SYSTEM_REQUIRED)` every 30 seconds. Windows otherwise goes back to sleep minutes after a Wake-on-LAN wake.
  - `windows/install.ps1` (run elevated on the PC) publishes to `%LOCALAPPDATA%\StupidProjects\app`, adds an inbound firewall rule for the program on TCP 7447 limited to `100.64.0.0/10` and `fd7a:115c:a1e0::/48`, and registers the `stupid projects` scheduled task. The task runs at logon in the interactive session (the tray needs a desktop), repeats every 5 minutes with `IgnoreNew` so it comes back if it exits, and restarts on failure. A per-user mutex makes extra launches exit. It only runs once someone signs in, so after a reboot it waits for a login.
  - `scripts/deploy-windows.sh <user@host>` copies `windows/` and the shared pages over SSH (tar, with `COPYFILE_DISABLE=1` so macOS `._` files do not reach the C# build) and runs `install.ps1`. The PC needs the .NET 8 SDK (`winget install Microsoft.DotNet.SDK.8`).
  - Claude Code on Windows supports `--bg`, `agents --json`, `logs` and `stop` like macOS. It only starts sessions in trusted folders, so `environments\personal` must be trusted once by running `claude` there.
- Connections to other instances (both apps serve the same page):
  - The page's `Add connection` form takes a Tailscale IP or name (port 7447 by default) and that instance's password. It calls the other instance's `POST /api/login`, which now also returns `{token}` (the same HMAC as the cookie), and saves `{token, wakeMAC}` in `localStorage` under `stupid-projects:connections`, keyed by `host:port`.
  - Each instance (this computer first, then connections) gets its own section with sessions, projects, `New session` and `Stop`. `New project` has a computer picker. The filter applies to every section.
  - Event streams are read with `fetch` instead of `EventSource`, so they can send `Authorization: Bearer <token>` and time out: 8 seconds to connect, then 40 seconds of silence. Servers send `: ping` every 15 seconds. An offline instance is retried every 5 seconds. A 401 from a connection shows a password field; a 401 from this computer reloads to the login page.
  - State now includes `host: {name, platform, wakeMACs?}`. Windows reports the MACs of its up physical Ethernet and Wi-Fi adapters that have a gateway, and the page stores the first one with the connection.
- CORS: a request is cross-origin when it has an `Origin` other than `http://<Host>`. The origin must be http(s) on a host that passes the same rule as `Host` (IP literal, `localhost`, `*.ts.net` or a single-label name), or the request gets 403. Allowed origins are echoed in `Access-Control-Allow-Origin` (with `Vary: Origin`). `OPTIONS` preflights allow `GET, POST` and `Authorization, Content-Type`, and answer Chromium's Private Network Access header. Cross-origin requests must use the bearer token, and the cookie is ignored for them. No `Access-Control-Allow-Credentials` is sent. Non-GET requests still need `application/json`.
- `POST /api/wake {mac}` (authenticated) sends a Wake-on-LAN magic packet from the instance serving the page to UDP 7 and 9 on `255.255.255.255` and every up IPv4 interface's broadcast address. The page shows `Wake` on an offline connection with a known MAC, and the wake is sent through this computer, which must be on the sleeping computer's LAN. The macOS app declares `NSLocalNetworkUsageDescription` for this.
- Checked 2026-11-29: packets from the macOS app and from `wol.py` arrive at the PC identically (captured with `pktmon`). The PC took 1 to 2 minutes from packet to resumed, so the page says a wake can take a few minutes.

## 2026-11-29 (HTTPS and passkeys)

- Each instance is also served over HTTPS by `tailscale serve --bg --https=443 http://127.0.0.1:7447`, at `https://<MagicDNS name>`. `windows/install.ps1` sets this up; on the Mac it is a one-time manual step (README). Checked 2026-11-29: `tailscale serve` keeps the public `Host` header, connects from `127.0.0.1`, and adds `X-Forwarded-Proto: https`, `X-Forwarded-Host` and `X-Forwarded-For`. The first request after setting it up can take about a minute while the certificate is issued.
- The same-origin check accepts `https://<Host>` as well as `http://<Host>`.
- `GET /api/auth` (no auth) returns `{ passkeys, httpsURL }`. `httpsURL` comes from `tailscale serve status --json`: the `Web` entry on `:443` whose `/` handler proxies to `http://127.0.0.1:7447`. It is null until that exists, and rechecked at most once a minute. Both apps' `Open Web App` open it, falling back to `http://127.0.0.1:7447`. The CLI is looked up at `/Applications/Tailscale.app/Contents/MacOS/Tailscale`, `/opt/homebrew/bin/tailscale` and `/usr/local/bin/tailscale` on macOS, and on PATH or in `Program Files\Tailscale` on Windows.
- Passkeys (WebAuthn, ES256 only) without CBOR (first written as `Passkeys.swift` and `Passkeys.cs`, now `server/passkeys.go`):
  - Passkey routes only work when the request came through `tailscale serve`: a loopback peer with `X-Forwarded-Proto: https` and a `*.ts.net` `Host`. The RP ID is that host name, and the expected origin is `https://<RP ID>`. Otherwise they return 400 with the HTTPS address to use.
  - `POST /api/passkeys/register/options` and `POST /api/passkeys/register` (signed in, same-origin). The page sends `id`, `clientDataJSON`, `getAuthenticatorData()`, `getPublicKey()` (SPKI DER) and `getPublicKeyAlgorithm()` (must be -7), all base64url. Discoverable credentials are requested, the user ID is random per registration, and the instance's existing passkeys are excluded.
  - `POST /api/passkeys/login/options` and `POST /api/passkeys/login` (no auth). The server checks the clientData type, a challenge it issued (in memory, single use, 2 minute expiry, tied to type and RP ID), the origin, `rpIdHash == SHA256(rpId)` and the user-present flag, then the ES256 signature over `authData || SHA256(clientDataJSON)` (CryptoKit `P256.Signing`, .NET `ECDsa` with `Rfc3279DerSequence`). The signature counter is ignored. Success sets the same session cookie and returns the same token as a password login. Failures are answered after 1 second.
  - Passkeys live in `passkeys.json` next to `web-password` (`[{ id, publicKey, rpId, createdAt }]`, mode 0600 on macOS), read on every use. Once it has a passkey, `POST /api/login` returns 403. Deleting the file turns passwords back on without a restart. An unreadable file counts as having passkeys. The token is still the HMAC of the password, so existing logins and connection tokens keep working.
- `POST /api/token` (signed in, same-origin only) returns the token, for the connect popup.
- Pages:
  - The login page asks `/api/auth`. Without passkeys it shows the password form. With passkeys it shows only `Sign in with passkey` on HTTPS, and on plain HTTP a link to `httpsURL` (keeping the URL hash).
  - The main page shows a banner: on plain HTTP a link to `httpsURL` (or the `tailscale serve` command), and on HTTPS `Register a passkey` until one exists. `Add passkey` registers more.
  - WebAuthn can't sign in to another origin, so `Add connection` now takes a Tailscale name and opens a popup at `https://<name>/#connect=<this origin>`. Short names get the tailnet suffix of this page's host (or of `httpsURL`). The popup signs in if needed (the hash survives the reload), checks that the opener origin is `https://*.<same tailnet suffix>` without a port, or `localhost`/`127.0.0.1`/`[::1]`, asks `confirm()`, gets the token from `POST /api/token`, `postMessage`s `{ stupidProjectsToken }` to `window.opener` with that origin as `targetOrigin`, and closes. The opener only accepts the message from the popup's window and origin.
  - Connections are saved as `{ base, token, wakeMAC }` keyed by the base URL. Older entries keyed by `host:port` without `base` still load as `http://<key>`. Signing in again (after a 401) uses the popup too; the password field is gone.
  - `SameSite=Strict` means the popup has no cookie when the opener is on another site (such as `http://127.0.0.1:7447`), so it shows the login page first.
- Tested 2026-11-29 on the Windows app through `tailscale serve`: a simulated authenticator against the API (registration, login, password lockout, and rejection of reused or unknown challenges, wrong type, origin, RP ID, missing user presence, wrong signature and unknown passkeys), and headless Edge with a virtual authenticator for the pages (registration banner, passkey-only login, passkey sign-in, the HTTP link, and the connect popup from `http://127.0.0.1:7447`). Not tested yet: a real platform authenticator (Windows Hello, Touch ID, iPhone), a connection between two HTTPS instances, and the Mac build (the Swift side was written on Windows and has not been compiled).
- Checked 2026-11-29 with an iPhone (iCloud Keychain passkey, Safari): registering a passkey on the PC's HTTPS page worked, and the password was refused afterwards.
- The banner rule `.banner { display: flex }` overrode the `hidden` attribute, so an empty banner stayed on screen after registering. `.banner[hidden] { display: none }` fixes it.

## 2026-11-29 (Go server)

- The web app, its API and project discovery are one Go program in `server/` (standard library only), replacing both the Swift `WebServer.swift`/`Passkeys.swift` and the C# Windows app. The API, pages, password and token, passkey checks and `passkeys.json` format are unchanged, so existing logins, connection tokens and the registered passkey keep working. The pages moved to `server/web/` and are embedded with `go:embed`.
- Platform differences live in `platform_darwin.go` and `platform_windows.go`:
  - Data: `~/Library/Application Support/StupidProjects` (log `~/Library/Logs/StupidProjects.log`, shared with the menu bar app) and `%APPDATA%\StupidProjects`.
  - New projects: `~/environments/personal/pus` and `%USERPROFILE%\environments\personal`.
  - `claude`: through `/bin/zsh -ilc 'claude "$@"'` on macOS, and `claude.exe` (PATH, the npm global install, `~/.local/bin`) on Windows, where child processes get `CREATE_NO_WINDOW`, since the app has no console.
  - OpenCode's database: the `/usr/bin/sqlite3` CLI on macOS, and the built-in `winsqlite3.dll` through `syscall` on Windows.
  - Host name: `scutil --get ComputerName` on macOS. Wake-on-LAN MACs (Ethernet and Wi-Fi adapters with a gateway, not virtual, from `GetAdaptersInfo`) and keeping awake (`SetThreadExecutionState`) are Windows only, as before.
- Project paths are compared case-insensitively on Windows. A Claude folder whose cwd can't be matched is now logged once per run instead of on every refresh. The Claude folder-name encoding counts characters outside the Basic Multilingual Plane as two dashes, like Claude Code's UTF-16 replacement.
- Command-line modes: `--list-json` (every project as `{ path, name, lastOpenedAt }`, without `active`) and `--https-url`.
- Windows (`tray_windows.go`): the same binary, built with `-H=windowsgui`, shows the tray icon through Win32 calls (`Shell_NotifyIconW`, a hidden window, `TrackPopupMenu`). The menu is unchanged (10 projects, `More` with up to 30, `Run claude on Open`, `Open Web App`, `Quit`; left-click opens the web app), except that `Copy Web App Password` is disabled once a passkey exists. `settings.json` keeps the C# field name `RunClaudeOnOpen`. The per-user mutex has the same name as before. If the tray icon can't be added (no taskbar yet), the server still runs and the icon is added when Explorer sends `TaskbarCreated`. The tray icon is written to `tray.ico` in the data folder for `LoadImageW`.
- `scripts/install-windows.ps1` (moved from `windows/install.ps1`) builds with Go (`winget install GoLang.Go`) before stopping the running app, replaces the install folder (which held the .NET app's files) with the single exe, and keeps the firewall rule, scheduled task and `tailscale serve` setup. `scripts/deploy-windows.sh` copies `server/` and the script.
- macOS: the menu bar app only does UI now. `scripts/build-app.sh` builds the server with Go into `Contents/MacOS/stupid-projects-server` and signs it. `ServerProcess.swift` starts it at launch and stops it on quit. It passes a pipe as stdin with `STUPID_PROJECTS_PARENT_PIPE=1`, and the server exits when that pipe closes, so it can't outlive a crashed app and hold port 7447. If the server exits within 10 seconds, its stderr is shown in an alert and it is retried after 30 seconds; otherwise it is restarted after 2. The menu, `--list-json`, `--open` and `--new-project` get projects from `stupid-projects-server --list-json`; `Open Web App` uses `--https-url`. Scotty (opening terminals and the `●` markers) stays in Swift.
- Tested 2026-11-29 on Windows: the API and headless-browser suites from the passkeys work pass unchanged against the Go server. Its project list and host info match the C# server's. Host, origin, CORS preflight (with Private Network Access), cookie versus bearer, content type, wrong password, unknown project, input validation and Wake-on-LAN all behave as before. The macOS build cross-compiles and passes `go vet`, but neither it nor the Swift changes have run on a Mac yet. Not tested: spawning and stopping sessions through the Go server (`claude agents --json` and `claude logs` do run), and the tray menu by hand.

## 2026-12-05 (OpenCode sessions)

- The web app has a `Start sessions with` picker: `Claude Code` (the default) or `OpenCode`. The choice is saved in the browser (`localStorage` key `stupid-projects:agent`) and applies to every computer's `New session` buttons and to `New project`. `POST /api/sessions` and `POST /api/projects` take an optional `agent` (`"claude"` or `"opencode"`; missing means Claude Code). Other values are a 400.
- OpenCode means OpenCode 2 (`opencode2`, v2.2.5 when written), whose background service (`opencode2 service`) hosts sessions and serves OpenCode's web app. `server/opencode.go`:
  - `opencode2 api server.info` for the service's URLs. `opencode2 api` starts the service when it is stopped. The link uses the first Tailscale address (the same ranges as `isAllowedPeer`), so the service must listen on all interfaces (`opencode2 service set hostname 0.0.0.0`). Without a Tailscale address the spawn fails with that command in the error instead of falling back to a LAN or loopback URL.
  - `opencode2 api server.pair` for a one-time pairing code, redeemed with `GET /auth/connect/<code>` and `Accept: application/json` on the loopback URL. That returns a session token (30 days), which the service accepts as the Basic auth password for user `opencode`.
  - `POST /api/session {title, location: {directory}}` with that token creates an empty session titled with the project name.
  - The response is `{ id, path, url }`. `url` is `<tailscale origin>/server/<base64url(origin)>/session/<id>?auth_token=<base64("opencode:" + token)>`, the web app's session route (it keys the server it is served from by its origin) plus the `auth_token` parameter it reads at startup, stores as that server's password and removes from the address bar. So the link works in a browser that never paired with the service. Each spawn mints a new token.
- The page opens a blank tab during the click (`tab.opener = null`) and points it at `url` once the request returns, since browsers block popups opened after an `await`. It closes the tab when the spawn fails. If the tab could not be opened, it tries again and then shows the URL in an alert.
- Windows looks for `opencode2.exe` on PATH, then in `~/.bun/bin`.
- Setting up OpenCode on a Windows PC: install Bun (`winget install Oven-sh.Bun`), then `bun add -g @opencode/cli` and `bun pm -g trust @opencode/cli`, since Bun blocks the postinstall that puts the real binary in place. Then run `opencode2 service set hostname 0.0.0.0`. The service runs `~/.bun/install/global/node_modules/@opencode/cli/bin/opencode.exe`, which needs an inbound firewall rule for the Tailscale ranges. Windows had already added Block rules for that program when its first-run firewall prompt went unanswered, and Block wins over Allow, so those had to be deleted. A service started over SSH stops when the SSH session ends. The app's own `opencode2 api` call starts it in the desktop session instead.
- Checked 2026-12-05 on the Mac: `openCodeSession` against the running service, and the returned link in headless Chrome with a fresh profile, which opened the new session directly. Also checked on the Windows PC through its web API and headless Chrome. Not tested: the page's tab handling by hand.

## 2026-12-05 (Remote Control links from transcripts)

- After an app restart, background sessions started earlier kept showing `Connecting…`: their Remote Control URL had scrolled out of `claude logs`, and on the Mac `claude logs` failed outright because the daemon's control socket in `/tmp/cc-daemon-<uid>` was gone while `claude agents --json` still listed the sessions.
- When `claude logs` has no URL, `transcriptRemoteURL` reads the session's transcript, `~/.claude/projects/*/<sessionId>.jsonl` (`sessionId` from `claude agents --json`, checked to be a UUID before globbing). Claude Code records the URL as `{"type":"system","subtype":"bridge_status","url":…}`, and a forked session as an attachment of type `remote_session_change` with a `url`. The last one wins. Only lines containing either marker are parsed, since transcripts reach tens of MB. Same caching and recheck timing as before.
- A background session with no URL after 2 minutes now shows `No Remote Control link` instead of `Connecting…`.

## 2026-12-05 (OpenCode sessions in the list)

- Sessions now include OpenCode's: the service's top-level, unarchived sessions that are running (`GET /api/session/active`) or were updated in the last 24 hours, from the newest 50 (`GET /api/session?limit=50&order=desc`, which spans every folder). They have `kind: "opencode"`, the title as `name`, `location.directory` (cleaned, so `C:/` becomes `C:\`) as `cwd`, `status` `running` or `idle`, and the same sign-in link as a new session as `remoteURL`. Only running ones count toward keeping Windows awake.
- The server keeps one connection to the service (loopback URL, Tailscale URL and a token from one redeemed pairing code) and calls its HTTP API directly, rather than running `opencode2` on every 3-second refresh. On a connection error or a 401 (service restarted on another port, token expired) it reconnects once. Listing never starts the service: while nothing is cached it checks `opencode2 service status` first, and a stopped service has no sessions. Starting a session still starts it. OpenCode failures show as `openCodeError` on the page, apart from Claude's `error`.
- A running OpenCode session has `Interrupt` instead of `Stop`: `POST /api/sessions/stop {id, agent: "opencode"}` calls `POST /api/session/<id>/interrupt`, which ends its current turn and keeps the session. OpenCode ids must match `ses_[A-Za-z0-9]+`.
- The Windows PC had a second OpenCode 2, a pnpm beta (`@opencode-ai/cli@0.0.0-beta-19157`), which `opencode2` ran in a terminal. Both installs share one background service, and each CLI refuses the other's ("incompatible health protocol"), so starting a session failed while the beta's service ran. Its pnpm shims were removed and `~/.bun/bin` put first on the user PATH. pnpm could not uninstall the package over SSH (its global folder is behind a link Windows won't follow there), so its files remain.

## 2026-12-10 (connections from stupid agent)

- stupid agent, the iPhone app, connects to instances like the web app does. It opens `https://<name>/#connect=stupidagent://connect` in an `ASWebAuthenticationSession`. After signing in and approving, the page gets the token from `POST /api/token` and redirects to `stupidagent://connect#token=<token>`, or to `#error=denied` when declined. The app then uses the same API with `Authorization: Bearer <token>`.
- Unlike the popup there is no opener origin to check. The approval prompt and iOS handing the scheme only to the app that started the sign-in sheet stand in for it.

## 2026-12-10 (addresses other than Tailscale's)

- An optional `public-url` file in the data folder holds the one `https://<host>` address (no port or path) that a reverse proxy or tunnel on the same computer serves the app at. It is read at startup; anything else in it stops the server from starting. That host passes the `Host` and `Origin` checks and can be a passkey RP ID, under the same conditions as `tailscale serve` (loopback peer, `X-Forwarded-Proto: https`). `/api/auth` and `Open Web App` report it ahead of `tailscale serve`'s address. Without the file nothing changes.
- Direct connections are still only accepted from loopback and Tailscale addresses, since port 7447 is plain HTTP and would send the token unencrypted over a LAN.
- The web page only takes a tailnet suffix from `*.ts.net` hosts. On another domain the suffix could cover other people's hosts, which a connect popup must not trust.

## 2026-12-10 (session history and resuming)

- `GET /api/sessions?path=&cursor=&limit=` lists sessions on disk, running or not, newest first: of one project, or of all without `path`. It answers `{ sessions: [{ agent, id, title, preview, path, project, updatedAt }], next }`, where `next` is the cursor of the next page or null. The limit is 30 by default and at most 100. The web page expands a project to it with `Show sessions`.
- Claude Code's sessions are the transcripts in `~/.claude/projects`, ordered by their last message: the newest `timestamp` of a user or assistant entry, or the file's modification time when the start and end of the file have none. An open session writes to its transcript without anything being said (metadata, the away summary), so the file's time would move an idle chat back to the top. Their title, preview and last message time come from the first 128 KB and last 256 KB of the file (Claude Code keeps rewriting `custom-title`, `ai-title` and `last-prompt` at the end), read for every transcript and cached until the file changes. Sessions without a prompt and those run by scripts (`entrypoint` starting with `sdk`) are left out. OpenCode's come from its service, so they are missing while it's stopped.
- `POST /api/sessions/resume {id, agent}` resumes one and answers `{ id, path, url }`, with a null `url` when no link appeared within 15 seconds. For Claude Code, `id` is the session's UUID. Checked 2026-12-10 with Claude Code 2.1.337:
  - Resuming a running session makes a copy, so a running background session is only opened, and one in a terminal answers 409. Running means `claude agents --json --all` lists it with a `pid`.
  - A stopped background session keeps its ID and Remote Control link when resumed with `claude --bg --resume <id>` and nothing else. Any other option makes a copy.
  - A session that only ran in a terminal keeps its ID with `claude --bg --resume <id> --remote-control <title>`.

## 2026-12-10 (chats, Hermes and Linux)

- `/api/chats/<agent>/<action>` lets a client read and continue an agent's sessions, through a `chatAdapter` per agent (`server/chat.go`). Hermes is the only one so far. `GET messages?id=&cursor=` is a page of rows (`user`, `agent`, `steps`, `notice`), oldest first; `POST messages {id, text}` sends, with an empty id for a new chat, and can be sent during a turn (see 2026-12-11); `POST stop {id}`; `POST answer {id, request, choice}` answers a permission request; `GET events?id=` streams the turn in progress. A running turn's rows are only in the stream, and `messages` leaves them out until the turn ends, when the state's `turn` changes.
- `server/hermes.go` uses Hermes' API server on loopback, found through `API_SERVER_ENABLED`, `API_SERVER_KEY` and `API_SERVER_PORT` in `~/.hermes/.env` (or `HERMES_HOME`). Turns are Hermes runs (`/v1/runs` with a `session_id`), which go on when the phone disconnects. Its event stream is followed from the server, resuming with `last_seq`. After a restart of stupid projects, a run in progress is no longer followed, but its messages are stored. A turn started elsewhere, such as from Telegram, shows once it's stored.
- Hermes' conversations are in `GET /api/sessions` (agent `hermes`, project `Hermes`, no path), but not its scheduled jobs (see 2026-12-18 for which sources).
- `/api/state` reports `host.agents`: `claude`, `opencode` and `hermes`, as installed. macOS and Windows always report the first two.
- Linux: `platform_linux.go`, installed by `scripts/deploy-linux.sh` as the systemd service `stupid-projects` with a 128 MB memory limit. It logs to the journal. OpenCode's projects aren't listed there. Tested on a Raspberry Pi 3.
- `tailscale serve` may use any HTTPS port; 443 is preferred when several proxy to the app. Passkeys check the origin with its port.
- Tested 2026-12-10 against Hermes on the Pi: a new chat with a terminal command, stopping a turn, and paging a Telegram conversation. Permission requests and steering are only tested against a fake.

## 2026-12-10 (sessions without a project)

- `POST /api/sessions` without a `path` starts the session in the scratch folder, made if it's missing: `~/scratch` on macOS and Linux, and `%USERPROFILE%\environments\personal\scratch` on Windows. Claude Code must trust it, like any folder.
- `wait: true` on `POST /api/sessions` and `POST /api/projects` waits up to 15 seconds for a new Claude Code session's link and adds it as `url`.
- `text` on both starts the session on that message, which also names it. stupid agent always sends one, so it starts nothing until the first message is written.
- `POST /api/projects` accepts an existing folder when it's empty, so a project whose session failed to start can be tried again.

## 2026-12-10 (files in chats)

- `POST /api/chats/<agent>/upload?name=` with the file as an `application/octet-stream` body (up to 25 MB) saves it and answers `{ id, name }`. `POST messages` takes such ids in `files`, and rows list theirs in `files`. `GET files?file=<id>` returns one, always as data to download.
- They are saved in `uploads` in the data folder, or in `STUPID_PROJECTS_UPLOADS`, each in a folder with a random name, and are never deleted.
- Hermes gets a note with each file's path, in the words it uses for files from its other platforms, so its tools can open them. JPEG, PNG, GIF and WebP images also go to the model as images, up to 6 MB together, since Hermes takes requests up to 10 MB; larger ones only by path. The notes are taken out again when messages are read.

## 2026-12-11 (Claude Code chats)

- `/api/chats/claude/…` reads and continues Claude Code sessions (`server/claude.go`). A turn runs in `claude --print --input-format stream-json --output-format stream-json --permission-prompt-tool stdio`, with `--resume <id>`, or `--session-id` for a new one. This is the protocol the Agent SDK speaks; its control messages aren't documented, so they were taken from what SDK 0.3.337 exchanges with Claude Code 2.1.337. Using it directly avoids shipping the SDK, a 60 MB program, to every computer. The process stays for 10 minutes after its last turn, then ends.
- Reading never starts Claude Code: `server/claude_transcript.go` pages backwards through the transcript, whose byte offsets order the rows. While a client watches, a growing transcript (such as of a session in a terminal) counts as a change. Claude Code's transcript format isn't documented either.
- Two programs writing to one session lose messages, so sending to one that is open elsewhere closes it there first (`claude stop` for a background one, else ending its process). When it's busy, `POST messages` answered 428 unless it had `takeOver: true`; since 2027-01-01 the message waits instead (see below).
- Permission requests offer once, for this session (the rules Claude Code suggests, never saved), or deny. `AskUserQuestion` is asked one question at a time.
- `POST messages` for a new session takes `path` or `name`, like `/api/sessions` and `/api/projects`.
- Agents a Claude Code session starts (`server/claude_agents.go`) are in the state's `agents`: `{id, title, working, updatedAt}`, the working ones first. Claude Code keeps each in `<session>/subagents` (`agent-<id>.jsonl` and `.meta.json`, which gets `finished`). One counts as working when it isn't finished or stopped, its session is open (a file in `~/.claude/sessions`), and it has written something since the session opened and in the last hour. An agent's chat id is `<session>:<agent>`: `messages` and `events` take it, sending and stopping don't. Its report, a `SubagentHandback` call, is a message. A step that started an agent has the chat's id in `agent`.
- A session with working agents isn't closed for being idle, and counts as running for keeping the computer awake. Closing it stopped its agents.
- Claude Code marks these sessions as a script's, which the history leaves out, so their ids are kept in `claude-chats` in the data folder. They don't have Remote Control.
- `STUPID_PROJECTS_PARENT_PIPE` is no longer passed on to programs the server starts, such as Claude Code and everything run in it.

## 2026-12-11 (what sessions are working on)

- `/api/state` and `/events` list the sessions at work in `working`: `{ id, status, doing }`, with the ids of `GET /api/sessions`, `status` `running` or `waiting` (on the user), and `doing` the latest step or words of the turn, or empty. `server/working.go` takes them from `claude agents` (`busy` or `waiting`; a stopped background session's `state` doesn't count) and OpenCode's running sessions. A Claude Code session's `doing` is read from the last 256 KB of its transcript. Turns run by this server replace those, since they also know of permission requests. OpenCode's have no `doing`, and Hermes turns started elsewhere aren't listed.
- The first stream to open gets the last state without `working`, since it may be old.
- stupid agent's chat list shows it.

## 2026-12-11 (OpenCode chats, images in chats)

- `/api/chats/opencode/…` reads and continues OpenCode sessions (`server/opencode_chat.go`) through its background service's HTTP API. While a client watches a session, its newest messages, whether it's active, and its permission requests and forms are asked for every 0.7 seconds while it runs and every 3 otherwise; the service's own event stream may drop events. Messages after the last `idle` message are the turn in progress, and `messages` leaves them out until it ends. Rows are ordered by their message's time, and keep their ids and places when the turn ends. A form with one field of options can be answered; others only skipped.
- Images show in chats as `agent` rows with `files` and no text. An adapter with files of its own implements `fileAdapter` (`server/chat_files.go`), which `GET files` asks when the id isn't an upload's:
  - Claude Code: images in tool results and messages are read from the transcript, by line offset and block. Those of a turn in progress are kept in memory until the next one starts.
  - OpenCode: images in tool results and messages are fetched from its message.
  - Hermes: images its tool calls name by absolute path, and files it sends with `MEDIA:<path>` (which is taken out of the text). Only files that were in a row can be fetched, by a hash of their path, up to 25 MB.
- Checked against real Claude Code transcripts and a real OpenCode session reading an image. Permission requests and forms are only tested against a fake.

## 2026-12-11 (messages sent while an agent works)

- Claude Code queues them itself: it takes one in after the current tool call, or as the next turn when there isn't one or the turn is stopped. One taken in mid-turn is in the transcript as a `queued_command` attachment instead of a user's message, so `claude_transcript.go` reads those too.
- Hermes' wait in stupid projects and start the next turn together, as one message. They used to steer the turn, which lost them: Hermes adds steering to a tool's result, so it's never stored as a message, and drops it when the turn is stopped or uses no more tools. Waiting messages are lost if stupid projects restarts.

## 2026-12-12 (choosing a chat's model)

- `GET /api/chats/<agent>/models?id=` answers `{ models: [{id, name, detail?, group?}], current? }`: what the agent can work with, and the session's model, or a new one's without an id. Claude Code and OpenCode have it (`chatModelChooser`, `server/chat_models.go`); Hermes answers 404.
- `POST messages` takes `model`, an id from that list, and the session works with it from that message on. Without one, nothing changes.
- Model ids may contain `~`, as OpenRouter's aliases for a family's latest model do (`openrouter/~openai/gpt-luna-latest`). Until 2026-12-15 these were listed but refused as `Invalid model` when a message was sent with one.
- Claude Code: the list is the `models` of its `initialize` response, from a `claude --print` started only for that and kept for 10 minutes. A session's model is the one chosen here, else its transcript's last answer's (mapped from the full id to the list's name, such as `opus`, where it has one). A new process gets `--model`; a resumed one gets its last model when none is chosen, since Claude Code would otherwise start on its own choice. A running one gets a `set_model` control request when the model changes.
- OpenCode: the enabled models from `/api/model`, not deprecated, with their provider's name from `/api/provider`. Ids are `<provider>/<model>` (a model's own id may have slashes). The session's model is its `model`, else `/api/model/default`. A new session is created with the model; an existing one switches with `POST /api/session/<id>/model` when it differs.
- Checked 2026-12-12 against Claude Code 2.1.337 (14 models; a session's model from its transcript) and the OpenCode service (431 models; a session's and the default). Switching mid-turn is only tested against a fake.

## 2026-12-13 (one list across computers)

- The web page no longer has a section per computer. `Sessions` lists every online computer's live sessions, newest first, and `Projects` every computer's projects, most recently opened first, as stupid agent's chat list merges computers. With more than one computer, each row's details start with its computer's name, and the filter also matches it. A project is one row per computer, even when two computers have one with the same name, since its sessions and `New session` belong to that computer.
- An offline computer's sessions are left out, since they may have ended; its projects stay from its last state, with `New session` disabled.
- `Computers` lists each instance's status, errors and its `Sign in`, `Wake` and `Remove`, above `Add connection`.
- `New project` is a button beside the filter that opens a modal `<dialog>` with the folder name and computer. It closes once the project is made; on an error it stays open with the name kept.

## 2026-12-13 (chats stay on claude.ai)

- Sending a message to a background Claude Code session closes it there and resumes it in a `claude --print` run by stupid projects (`moveHere`). Closing it archived its Remote Control session on claude.ai, and `--print` has no Remote Control, so the chat disappeared from the claude.ai list. `--remote-control` does nothing with `--print`.
- Each process the app starts now sends a `remote_control` control request after `initialize`: `enabled: true`, `keep_session_on_exit: true` (the claude.ai session isn't archived when the process ends) and either `reattach_session_id` (the `session_…` part of the session's last link, which keeps the same link) or, for a session without one, `name` (the folder's name). The answer's `response.session_url` is the link. A failed request is logged.
- Claude Code doesn't write that link to the transcript when it runs with `--print`, so the app saves it in `claude-links` in its data folder (a line per session and link, the last one wins). `transcriptRemoteURL` checks that file first, so the session list and the next run find it.
- Turns started from claude.ai come out of the same process, and show as a turn Claude Code started by itself, as when something it left running finishes; the message that started one only shows once its transcript is written.
- Checked 2026-12-13 with Claude Code 2.1.337: the request answers with a link in `--print` mode, and `reattach_session_id` with `keep_session_on_exit` connects to the same link again.

## 2026-12-18 (deleting chats, and Hermes' list)

- `POST /api/chats/<agent>/delete {id}` deletes a session and its messages for good, through an adapter's `chatDeleter`. Agents without one answer 501.
  - Claude Code: removes `~/.claude/projects/*/<id>.jsonl` from every folder the session worked in, and the `<id>/` folder beside each (its agents' transcripts and large tool results). A session working here answers 409, as does one open in Claude Code on the computer (in `claude agents`), since it would write the transcript again. An idle process run by this server is ended first. Ids of a session's agents are refused.
  - Hermes: `DELETE /api/sessions/<id>` on its API server. A turn in progress answers 409.
  - OpenCode: not supported. Its v2 API, which the service speaks, has no way to delete a session (OpenCode's own web app still uses the v1 API for that), so it answers 501 rather than guess at an untested route.
- Hermes' conversations come from every chat source: its messaging platforms (Telegram, Discord, WhatsApp, Slack, Signal, Matrix, Mattermost, email, SMS, BlueBubbles, relay), webhooks, its API and its browser, dashboard and desktop clients, and its terminals (`cli`, `tui`, `gui`, `local`). They used to be only Telegram, webhooks, the CLI and the API. Scheduled jobs (`cron`), scripted runs (`oneshot`) and delegated work (`kanban`) stay out. Each source is listed separately: listing every session at once took 8.7 seconds on the Pi, with over a thousand scheduled runs, against 1.5 for all sources one by one.
- Each source is paged, 200 at a time, until a page has fewer (pinned sessions, which come after every page, don't count). Hermes' `has_more` can't be trusted: it said false with more to come. It used to stop at 200 per source, which Telegram's 198 was about to pass.
- A Hermes session's preview is its last message, the user's or Hermes' (without `MEDIA:` lines), as for the other agents. Hermes' own `preview` is the first message, which repeated the title. Only the page being returned is asked about, ten messages per session in parallel, and each is kept until the session is active again.
- Checked 2026-12-18 against Hermes on the Pi: 212 conversations listed, previews from their last messages, a page of 30 in about 1.4 seconds the first time.

## 2026-12-18 (session titles)

- A session started without a message is no longer named after its project. Claude Code runs as `claude --bg --remote-control` (no name, no `--name`) and OpenCode's session is created without a `title`, so each agent titles the session itself from its first message. With a message, its first line (up to 60 characters) is still the title. Before, the project name stuck: a `custom-title` wins over Claude Code's `ai-title`, and OpenCode doesn't title a session that was given one. The app hides the `project /` prefix when it matches the title, so these chats showed only the project name.
- Resuming a terminal-only session passes `--remote-control <title>` only when the transcript has a title; it no longer falls back to the project name.
- In the session list, a Claude Code session whose title equals its project name shows its generated title (or first prompt) instead, which fixes sessions started before this change. OpenCode sessions named that way keep the name: there is nothing else to show.
- OpenCode's placeholder title (`New session - <ISO time>`, `Child session - …`) is listed as empty, so the session shows as its project until OpenCode titles it.

## 2026-12-18 (titles for chats run here)

- Claude Code doesn't generate a title (`ai-title`) for sessions run with `--print`, which is how chats from clients run (`claudeChats`). The only `ai-title` such a transcript gets is the folder name, written when Remote Control attaches, and the list already passes over that. So these chats were named after their first message.
- After a chat's turn ends without an error, if it has no title yet, the server asks Haiku for one in the background: `claude --print --model haiku --no-session-persistence --tools "" --setting-sources "" --system-prompt <prompt> "User: <first message>\n\nAssistant: <first answer>"`, each part up to 1,500 characters, run from the temporary folder. It took about 3 seconds on the Mac. `--no-session-persistence` keeps it out of `~/.claude/projects`, and `--setting-sources ""` keeps the user's hooks and settings out of it.
- Titles are kept in `claude-titles` in the data folder, a JSON object by session id, written atomically. The transcript is not changed. A failure is logged (`claude chat title failed`) and tried again after the next turn. An agent's chat (`<session>/<agent>`) and a session with a `custom-title` aren't titled.
- In the session list a made title comes after a `custom-title` and before Claude Code's `ai-title` and the first message. Sessions from before this change get a title after their next turn here.

## 2026-12-28 (context in Claude Code chats)

- A Claude Code chat's state (`GET /api/chats/claude/events`) has `context: { used, window? }` in tokens, which stupid agent shows around the model menu (`server/claude_context.go`). It's missing before the session's first answer, for its agents' own chats, and for OpenCode and Hermes.
- `used` comes from the last 1 MB of the transcript, so it also works for sessions running elsewhere: the last answer's `usage` (input, cache written and read, and output), or `compactMetadata.postTokens` when a summary came after it. It's read again only when the transcript has grown, and the last figure stands when the end has neither.
- `window` is `maxTokens` from a `get_context_usage` control request, asked of a `claude --print --model <model>` started only for that. It's kept for an hour by model, as is a failure (older versions don't have the request). The state doesn't wait for it: watched sessions are told when it arrives. The model is the one chosen here, else the last answer's.
- A transcript doesn't say when a terminal session uses a larger variant of its model (`[1m]`), so a window smaller than what's used is left out.
- Checked 2026-12-28 with Claude Code 2.1.358 on Linux: a real session before and after `/compact`, and windows of 1M and 200K for different models, in about 0.6 seconds each.

## 2026-12-31 (files in Claude Code and OpenCode replies)

- Claude Code and OpenCode chats run through the chat API can send files with a reply the way Hermes does: a `MEDIA:<absolute path>` in an agent's text is taken out of it and the file is put on that row (`Files`), with a `disk-<hash>/<name>` id readable through `GET /api/chats/<agent>/files?file=<id>`. The extraction is shared (`mediaFiles` and `mediaPattern` in `server/chat_files.go`) and Hermes uses it too. Only real files are taken (absolute, regular, at most 25 MB; `diskFiles.add`); any other path stays in the text. Paths can't contain spaces or quotes. A Windows path (`C:\...`) is matched as well.
- A row whose text was only `MEDIA:` lines still shows, with its files and no text. Row ids and orders don't change: in Claude Code's live turn the streamed text can show the `MEDIA:` line until the finished text block replaces it, and rows read from the transcript (`claudeEntries`) and from OpenCode's messages (`openCodeEntries`) get the same treatment. Like Hermes', the ids are only known after a row naming the file has been read since the server started. The session list's preview of a Claude Code reply leaves `MEDIA:` out.
- The agents are told only in chats run here. Claude Code gets `--append-system-prompt "To send the user a file with your reply, write MEDIA:<absolute path> on a line of its own. That line is taken out of your message and the file is attached to it."` on every `claude --print`, new or resumed. Claude Code 2.1.358 records the system prompt on a conversation's first request and reuses it on resume until the conversation is compacted (`--system-prompt-snapshot`), so a session started in a terminal learns about it only after its next compaction here, and one started here keeps it when resumed in a terminal. Checked 2026-12-31 with Claude Code 2.1.358 on the Mac: a session started with the note and resumed with it again answered with a `MEDIA:` line both times, and its transcript read back as two rows with the file and no text; a session started without it and resumed with it didn't use it.
- OpenCode's prompt endpoint has no system field (its body allows no other properties). Before every prompt the server puts the same sentence on the session as an instruction entry, `PUT /api/experimental/session/<id>/instructions/entries/sending-files {"value": ...}`, which the model sees as `<context key="sending-files">`. Putting an unchanged value again isn't announced to the model again. A failure fails the send. Checked 2026-12-31 against OpenCode 2.4.3 on the Mac: the endpoint takes it (twice) and lists it back.

## 2027-01-01 (editing and forking chats)

- `POST /api/chats/<agent>/edit` and `/fork` take `{id, message, text, files, takeOver}`, where `message` is the row id of one of the user's messages, and answer like `POST messages` (`{id, entry}`). Edit drops the message and everything after it, stopping a turn in progress, and sends the text in its place; fork starts a new session with the history before the message and sends it the text there, leaving the original alone. Adapters do it through `chatRewinder`; Hermes has none and answers 501. Files that aren't uploads on this computer (such as images pasted in a terminal) can't be sent again and are refused.
- Claude Code (`server/claude_rewind.go`) works on the transcript, which Claude Code reads again when it resumes. The row id `l<offset>-<part>` gives the line where the message starts; it must be a user row there. Edit ends the session's Claude Code here (interrupting a turn, then closing stdin, killing it after 20 seconds), closes it where else it's open as sending does, truncates the file at that line and resumes. Fork copies the lines before it into `<new id>.jsonl` in the same folder with `"sessionId"` changed, leaves `custom-title` lines out, copies the agents whose starting call is in the kept part (their `subagents/agent-*` files, also renamed), saves the title "Fork of <title>" in `claude-titles`, and resumes the copy. With nothing before the message the fork is a new session in the same folder. Checked 2027-01-01 with Claude Code 2.1.358: a truncated transcript and a renamed copy each resumed with only the earlier messages, an edit during a reply stopped it, and the Agents list kept agents started in the part an edit dropped.
- OpenCode (`server/opencode_rewind.go`) edits with `POST /api/session/<id>/revert/stage {messageID, files: false}` and `/revert/commit`, which drop the message and all after it and leave files as they are, after interrupting a working session and waiting (up to 20 seconds) until `/api/session/active` no longer lists it. Fork is `POST /api/session/<id>/fork {before: messageID}`; OpenCode titles it "<title> (fork #n)". A row id `<messageID>-0` must be a user message (`GET /api/session/<id>/message/<messageID>`). Checked 2027-01-01 against OpenCode 2.4.3; its v1 `/session/<id>/fork` isn't served there.

## 2027-01-01 (messages wait while Claude Code is busy elsewhere)

- A message to a Claude Code session that another program on this computer is busy with (a terminal or background session in `claude agents --json` whose status isn't `idle`) now waits instead of answering 428: Claude Code has no way to take the user's message into a session another program runs. Its local messaging socket (`/tmp/cc-socks/<pid>.sock`) can deliver into a running turn, but only as a `<cross-session-message>`, which Claude treats as information from another session, not the user's words.
- Waiting messages (`server/claude_waiting.go`) are kept in `claude-waiting` in the data folder, by session, so they survive a restart (`resumeWaiting`). A message sent while others wait waits behind them. The state (`events`) lists them after the turn's rows (`wait-<uuid>` ids, orders from `waitingOrder`), and has `elsewhere: {busy}` while another program has the session open. An idle state's `turn` counts them, so clients read again when one is sent.
- A watcher per session looks every 2 seconds and, once the session is idle or closed there, moves it here (closing it there, as sending does) and sends the messages in order with the model each was sent with. One that fails is reported as the state's error, and it and the rest are dropped. `claude agents --json` (about 0.13 seconds) is kept for 2 seconds, shared by watchers and states.
- "Elsewhere" leaves out the Claude Code this server runs for the session, by pid: `zsh -ilc 'claude "$@"'` ends by becoming Claude Code, so the started process's pid is the one `claude agents` lists. When another program has the session open too, this server's idle Claude Code for it hasn't seen what happened there, so sending (and `move`) ends it first and resumes afresh (`dropStale`). Moving a session here never closes this server's own.
- Checked 2027-01-01 in stupid agent on a simulator, against this server with Claude Code 2.1.358 resumed in a terminal: chat info said it was open, then working there; a message sent meanwhile showed and waited, and was sent (and answered) a few seconds after the terminal's reply ended, closing it there; Move Here during another reply stopped it there and sent the waiting message at once.
- `POST /api/chats/<agent>/move {id}` (`chatMover`, Claude Code only) closes the session wherever else it's open, stopping what it's doing there, and sends what's waiting. Stop without a turn here takes back the waiting messages; editing and deleting drop them.


## 2027-01-01 (stupid agent chats)

- `/api/chats/stupid/…` reads and continues chats with stupid agent, the iPhone app's own agent, run on this Mac by its host program, `stupid-agent-host` from the stupid-agent repository (`server/stupid_agent.go`). The host answers every call as JSON lines on stdin and stdout, in this API's own row, state, request and model shapes, so the adapter passes them through: `{id, method, params}` out, `{id, result}` or `{id, error}` back, and events `{event: "changed", session}` (watchers are told) and `{event: "sessions"}` (a run started or ended, or a chat was deleted: the state is rebuilt, for `working`). The protocol is documented in the stupid-agent repository's `docs/IMPLEMENTATION.md`.
- The host is `~/Applications/stupid agent host.app/Contents/MacOS/stupid-agent-host` (`STUPID_AGENT_HOST` overrides it). It reads the accounts, servers and secrets the user's iPhone syncs through iCloud Keychain, so it must be that signed bundle: the stupid-agent repository's `scripts/build-host.sh ~/Applications` builds and installs it. Macs only. `host.agents` lists `stupid` while it's installed.
- One host serves every chat. It starts on the first call that needs it and stays, since its runs go on only while it does; it exits when this server does (its stdin closes). A host that stops fails the calls waiting on it, and the next call starts a new one. Listing chats (`GET /api/sessions`) starts it only once a chat has been saved (its `Conversations/index.json` in `~/Library/Application Support/stupid agent`); the working list never starts it.
- Like Claude Code and OpenCode, a new chat works in a folder (`path`, `name` or the scratch folder) and can choose a model: ids are `<account>/<model>` (such as `openRouter/openai/gpt-5-mini`), grouped by account. Its models also say whether they think and take images (`reasoning`, `images` on `chatModel`, left out for the other agents), which the iPhone shows as Choose Model… does for its own. The host lists models within about 5 seconds: a server that doesn't answer is left out rather than holding the list up. Files are sent to the host by their upload path. Chats can be deleted (409 while one works), not edited, forked or moved. Host errors are 400, except "No such chat" (404) and a working chat's delete (409).
- The web app doesn't offer it: its chats have no page of their own, only the iPhone app's chat screen.
- Checked 2027-01-01 on the Mac with the real host: a new chat in a folder ran `pwd` with its shell and answered, showed in `working` while it ran and in the session list with its folder, listed 1,292 models with its own as current, and was deleted. The server itself wasn't restarted for it; `TestStupidAgentChats` covers the adapter against a fake host.

## 2027-01-01 (the first stream waits for a current `working`)

- The first stream to open no longer gets the last state without `working`. It gets nothing until the refresh it starts sends a current state. A client took a state without `working` as nothing at work: stupid agent's chat list dropped every working ring and re-sorted its chats until the refresh's state came, seconds later. Streams that open while another is open still get the last state at once, since it is current.
- A refresh looks up the background sessions' Remote Control URLs (`claude logs`, then the transcript) at the same time rather than one after another. With five background sessions and no cached lookups, as after 30 seconds without a stream, a refresh took about 7.5 s on the Mac and now takes about 2 s.
- `TestFirstStreamWaitsForAFreshState` covers the first stream.
