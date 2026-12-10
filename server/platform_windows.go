package main

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"unsafe"
)

const platformName = "Windows"

// dataDirectory is %APPDATA%\StupidProjects: web-password, passkeys.json, settings.json and the log.
func dataDirectory() string {
	config, err := os.UserConfigDir()
	if err != nil {
		config = filepath.Join(os.Getenv("USERPROFILE"), "AppData", "Roaming")
	}
	return filepath.Join(config, "StupidProjects")
}

func logFile() string { return filepath.Join(dataDirectory(), "StupidProjects.log") }

// newProjectsRoot is where the web app's New project creates folders.
func newProjectsRoot() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "environments", "personal")
}

// scratchFolder is where sessions without a project run.
func scratchFolder() string {
	return filepath.Join(newProjectsRoot(), "scratch")
}

// pathKey compares paths case-insensitively, like Windows.
func pathKey(path string) string { return strings.ToLower(path) }

// hideWindow stops console programs (claude.exe, tailscale.exe) from flashing a window, since this app has none.
func hideWindow(command *exec.Cmd) {
	command.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: 0x08000000} // CREATE_NO_WINDOW
}

// claudeExecutable is the native claude.exe: first on PATH, then the npm global install that claude.cmd wraps,
// then the native installer's location. Running it directly avoids cmd.exe quoting.
func claudeExecutable() (string, error) {
	if path, err := exec.LookPath("claude.exe"); err == nil {
		return path, nil
	}
	home, _ := os.UserHomeDir()
	config, _ := os.UserConfigDir()
	for _, candidate := range []string{
		filepath.Join(config, "npm", "node_modules", "@anthropic-ai", "claude-code", "bin", "claude.exe"),
		filepath.Join(home, ".local", "bin", "claude.exe"),
	} {
		if _, err := os.Stat(candidate); err == nil {
			return candidate, nil
		}
	}
	return "", errors.New("claude.exe was not found on PATH or in the npm global folder")
}

func runClaude(args []string, directory string) commandResult {
	executable, err := claudeExecutable()
	if err != nil {
		return commandResult{"", err.Error(), -1}
	}
	return runProcess(executable, args, directory)
}

// openCodeExecutable is OpenCode 2's binary: opencode2.exe on PATH, then Bun's global bin folder.
func openCodeExecutable() (string, error) {
	if path, err := exec.LookPath("opencode2.exe"); err == nil {
		return path, nil
	}
	home, _ := os.UserHomeDir()
	candidate := filepath.Join(home, ".bun", "bin", "opencode2.exe")
	if _, err := os.Stat(candidate); err == nil {
		return candidate, nil
	}
	return "", errors.New("opencode2.exe was not found on PATH or in ~/.bun/bin")
}

func runOpenCode(args []string, directory string) commandResult {
	executable, err := openCodeExecutable()
	if err != nil {
		return commandResult{"", err.Error(), -1}
	}
	return runProcess(executable, args, directory)
}

func hostName() string {
	name, err := os.Hostname()
	if err != nil {
		return "Windows PC"
	}
	return strings.ToUpper(name)
}

func tailscaleExecutable() string {
	if path, err := exec.LookPath("tailscale.exe"); err == nil {
		return path
	}
	candidate := filepath.Join(os.Getenv("ProgramFiles"), "Tailscale", "tailscale.exe")
	if _, err := os.Stat(candidate); err == nil {
		return candidate
	}
	return ""
}

// localWakeMACs are the MAC addresses of Ethernet and Wi-Fi adapters with a default gateway (so up and on a
// LAN), skipping virtual ones, for other instances to wake this computer.
func localWakeMACs() []string {
	size := uint32(16 * 1024)
	var buffer []byte
	for attempt := 0; attempt < 3; attempt++ {
		buffer = make([]byte, size)
		err := syscall.GetAdaptersInfo((*syscall.IpAdapterInfo)(unsafe.Pointer(&buffer[0])), &size)
		if err == nil {
			break
		}
		if err != syscall.ERROR_BUFFER_OVERFLOW {
			return nil
		}
		buffer = nil
	}
	if buffer == nil {
		return nil
	}
	const typeEthernet, typeWiFi = 6, 71
	var macs []string
	for adapter := (*syscall.IpAdapterInfo)(unsafe.Pointer(&buffer[0])); adapter != nil; adapter = adapter.Next {
		description := strings.ToLower(cString(adapter.Description[:]))
		gateway := cString(adapter.GatewayList.IpAddress.String[:])
		if (adapter.Type != typeEthernet && adapter.Type != typeWiFi) || adapter.AddressLength != 6 ||
			strings.Contains(description, "virtual") || strings.Contains(description, "hyper-v") ||
			gateway == "" || gateway == "0.0.0.0" {
			continue
		}
		a := adapter.Address
		macs = append(macs, fmt.Sprintf("%02x:%02x:%02x:%02x:%02x:%02x", a[0], a[1], a[2], a[3], a[4], a[5]))
	}
	return macs
}

func cString(bytes []byte) string {
	for i, b := range bytes {
		if b == 0 {
			return string(bytes[:i])
		}
	}
	return string(bytes)
}

// keepAwake resets Windows' idle timer once. Windows goes back to sleep minutes after a Wake-on-LAN wake unless
// something keeps asking it not to.
func keepAwake() {
	const systemRequired = 0x00000001
	procSetThreadExecutionState.Call(systemRequired)
}

var (
	kernel32                    = syscall.NewLazyDLL("kernel32.dll")
	procSetThreadExecutionState = kernel32.NewProc("SetThreadExecutionState")

	// The SQLite that ships with Windows, so there is no dependency.
	winsqlite          = syscall.NewLazyDLL("winsqlite3.dll")
	sqliteOpen         = winsqlite.NewProc("sqlite3_open_v2")
	sqliteClose        = winsqlite.NewProc("sqlite3_close")
	sqlitePrepare      = winsqlite.NewProc("sqlite3_prepare_v2")
	sqliteStep         = winsqlite.NewProc("sqlite3_step")
	sqliteFinalize     = winsqlite.NewProc("sqlite3_finalize")
	sqliteColumnText   = winsqlite.NewProc("sqlite3_column_text")
	sqliteColumnInt64  = winsqlite.NewProc("sqlite3_column_int64")
	sqliteColumnType   = winsqlite.NewProc("sqlite3_column_type")
	sqliteErrorMessage = winsqlite.NewProc("sqlite3_errmsg")
)

// loadOpenCodeProjects reads OpenCode's database read-only. Without `immutable`, a concurrent OpenCode write is
// respected.
func loadOpenCodeProjects() []project {
	const ok, row, null, openReadOnly = 0, 100, 5, 1
	path := openCodeDatabasePath()
	if _, err := os.Stat(path); err != nil {
		return nil
	}
	if err := winsqlite.Load(); err != nil {
		logEvent("winsqlite3.dll unavailable: " + err.Error())
		return nil
	}
	pathBytes := append([]byte(path), 0)
	var db uintptr
	status, _, _ := sqliteOpen.Call(uintptr(unsafe.Pointer(&pathBytes[0])), uintptr(unsafe.Pointer(&db)), openReadOnly, 0)
	defer sqliteClose.Call(db)
	if status != ok {
		logEvent("opencode db open failed path=" + path)
		return nil
	}
	query := append([]byte(openCodeQuery), 0)
	var statement uintptr
	status, _, _ = sqlitePrepare.Call(db, uintptr(unsafe.Pointer(&query[0])), ^uintptr(0), uintptr(unsafe.Pointer(&statement)), 0)
	if status != ok {
		message, _, _ := sqliteErrorMessage.Call(db)
		logEvent("opencode query failed error=" + goString(message))
		return nil
	}
	defer sqliteFinalize.Call(statement)
	var projects []project
	for {
		status, _, _ = sqliteStep.Call(statement)
		if status != row {
			break
		}
		directory, _, _ := sqliteColumnText.Call(statement, 0)
		name, _, _ := sqliteColumnText.Call(statement, 1)
		columnType, _, _ := sqliteColumnType.Call(statement, 2)
		updated, _, _ := sqliteColumnInt64.Call(statement, 2)
		if p, valid := openCodeProject(goString(directory), goString(name), int64(updated), columnType != null); valid {
			projects = append(projects, p)
		}
	}
	return projects
}

// goString copies a NUL-terminated UTF-8 string that SQLite owns.
func goString(pointer uintptr) string {
	if pointer == 0 {
		return ""
	}
	length := 0
	for *(*byte)(unsafe.Add(unsafe.Pointer(pointer), length)) != 0 {
		length++
	}
	return string(unsafe.Slice((*byte)(unsafe.Pointer(pointer)), length))
}

// Both are assumed, so that a missing one shows as an error.
func claudeInstalled() bool   { return true }
func openCodeInstalled() bool { return true }

// claudeCommand is `claude` to keep running, rather than run to the end as runClaude does.
func claudeCommand(args []string) (*exec.Cmd, error) {
	executable, err := claudeExecutable()
	if err != nil {
		return nil, err
	}
	return exec.Command(executable, args...), nil
}

// terminateProcess ends another program, such as Claude Code in a terminal.
func terminateProcess(pid int) error {
	result := runProcess("taskkill", []string{"/F", "/T", "/PID", strconv.Itoa(pid)}, "")
	if result.status != 0 {
		return errors.New(result.failure("taskkill"))
	}
	return nil
}
