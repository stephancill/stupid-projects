package main

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
)

const platformName = "Linux"

// dataDirectory holds web-password and passkeys.json.
func dataDirectory() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "stupid-projects")
}

// logFile: none, so events go to stderr, which systemd keeps.
func logFile() string { return "" }

// newProjectsRoot is where the web app's New project creates folders.
func newProjectsRoot() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "projects")
}

// scratchFolder is where sessions without a project run.
func scratchFolder() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "scratch")
}

func pathKey(path string) string { return path }

func hideWindow(*exec.Cmd) {}

func runClaude(args []string, directory string) commandResult {
	return runProcess("claude", args, directory)
}

func runOpenCode(args []string, directory string) commandResult {
	return runProcess("opencode2", args, directory)
}

func claudeInstalled() bool   { return isInstalled("claude") }
func openCodeInstalled() bool { return isInstalled("opencode2") }

func isInstalled(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

func hostName() string {
	name, _ := os.Hostname()
	return name
}

func tailscaleExecutable() string {
	path, err := exec.LookPath("tailscale")
	if err != nil {
		return ""
	}
	return path
}

// localWakeMACs: not reported on Linux.
func localWakeMACs() []string { return nil }

func keepAwake() {}

// loadOpenCodeProjects: Linux has no sqlite3 to count on, so only Claude Code's projects are listed.
func loadOpenCodeProjects() []project { return nil }

func runApp() {
	if _, err := startServer(); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	select {}
}

// claudeCommand is `claude` to keep running, rather than run to the end as runClaude does.
func claudeCommand(args []string) (*exec.Cmd, error) {
	return exec.Command("claude", args...), nil
}

// terminateProcess ends another program, such as Claude Code in a terminal.
func terminateProcess(pid int) error {
	return syscall.Kill(pid, syscall.SIGTERM)
}
