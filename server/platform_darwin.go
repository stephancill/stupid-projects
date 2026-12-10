package main

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
)

const platformName = "macOS"

// dataDirectory holds web-password and passkeys.json.
func dataDirectory() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "Application Support", "StupidProjects")
}

// logFile is shared with the menu bar app.
func logFile() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "Logs", "StupidProjects.log")
}

// newProjectsRoot is where the web app's New project creates folders.
func newProjectsRoot() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "environments", "personal", "pus")
}

// scratchFolder is where sessions without a project run.
func scratchFolder() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "scratch")
}

func pathKey(path string) string { return path }

func hideWindow(*exec.Cmd) {}

// runClaude runs `claude` from an interactive login shell, so `~/.zshrc` PATH entries and aliases apply, like a
// normal terminal. Arguments are positional parameters, so they need no shell quoting.
func runClaude(args []string, directory string) commandResult {
	return runProcess("/bin/zsh", append([]string{"-ilc", `claude "$@"`, "zsh"}, args...), directory)
}

// runOpenCode runs the opencode2 CLI (OpenCode 2's binary, next to the user's v1 `opencode` function) the same
// way as runClaude.
func runOpenCode(args []string, directory string) commandResult {
	return runProcess("/bin/zsh", append([]string{"-ilc", `opencode2 "$@"`, "zsh"}, args...), directory)
}

// hostName is the name shown in Sharing settings, like "Stephan's MacBook".
func hostName() string {
	if result := runProcess("/usr/sbin/scutil", []string{"--get", "ComputerName"}, ""); result.status == 0 {
		if name := strings.TrimSpace(result.output); name != "" {
			return name
		}
	}
	name, _ := os.Hostname()
	return name
}

// tailscaleExecutable: the Mac App Store and standalone apps ship the CLI inside the app bundle; Homebrew
// installs `tailscale`.
func tailscaleExecutable() string {
	for _, candidate := range []string{
		"/Applications/Tailscale.app/Contents/MacOS/Tailscale",
		"/opt/homebrew/bin/tailscale",
		"/usr/local/bin/tailscale",
	} {
		if info, err := os.Stat(candidate); err == nil && info.Mode()&0o111 != 0 {
			return candidate
		}
	}
	return ""
}

// localWakeMACs: not reported on macOS.
func localWakeMACs() []string { return nil }

func keepAwake() {}

// loadOpenCodeProjects reads OpenCode's database with the system sqlite3 CLI, whose rows are `|`-separated.
func loadOpenCodeProjects() []project {
	path := openCodeDatabasePath()
	if _, err := os.Stat(path); err != nil {
		return nil
	}
	result := runProcess("/usr/bin/sqlite3", []string{path, openCodeQuery + ";"}, "")
	if result.status != 0 {
		logEvent("opencode query failed " + result.failure("sqlite3"))
		return nil
	}
	var projects []project
	for _, line := range strings.Split(result.output, "\n") {
		parts := strings.Split(line, "|")
		if len(parts) != 3 {
			continue
		}
		var updated int64
		_, err := fmt.Sscan(strings.TrimSpace(parts[2]), &updated)
		if p, valid := openCodeProject(parts[0], parts[1], updated, err == nil); valid {
			projects = append(projects, p)
		}
	}
	return projects
}

// runApp runs the server for the menu bar app. It exits with the error on stderr if it can't start, and when
// STUPID_PROJECTS_PARENT_PIPE is set, once stdin closes, so it doesn't outlive the app that started it.
func runApp() {
	followsParent := os.Getenv("STUPID_PROJECTS_PARENT_PIPE") != ""
	// Not for the programs this starts.
	_ = os.Unsetenv("STUPID_PROJECTS_PARENT_PIPE")
	if _, err := startServer(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	if followsParent {
		_, _ = io.Copy(io.Discard, os.Stdin)
		logEvent("web server exiting: the app that started it is gone")
		os.Exit(0)
	}
	select {}
}

// Both are assumed, so that a missing one shows as an error.
func claudeInstalled() bool   { return true }
func openCodeInstalled() bool { return true }

// claudeCommand is `claude` to keep running, rather than run to the end as runClaude does.
func claudeCommand(args []string) (*exec.Cmd, error) {
	return exec.Command("/bin/zsh", append([]string{"-ilc", `claude "$@"`, "zsh"}, args...)...), nil
}

// terminateProcess ends another program, such as Claude Code in a terminal.
func terminateProcess(pid int) error {
	return syscall.Kill(pid, syscall.SIGTERM)
}
