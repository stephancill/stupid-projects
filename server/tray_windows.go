package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"time"
	"unsafe"
)

// The tray icon and its menu, the Windows counterpart of the macOS menu bar item, written against Win32 with
// the standard library only. Projects open in Windows Terminal.

//go:embed icon.ico
var trayIconData []byte

const (
	trayMessage        = 0x8001 // WM_APP + 1
	wmDestroy          = 0x0002
	wmLButtonUp        = 0x0202
	wmRButtonUp        = 0x0205
	wmNull             = 0x0000
	menuRunClaude      = 1000
	menuOpenWebApp     = 1001
	menuCopy           = 1002
	menuQuit           = 1003
	recentInMenu       = 10
	projectsInMenu     = 30
	errorAlreadyExists = 183
)

var (
	user32                    = syscall.NewLazyDLL("user32.dll")
	shell32                   = syscall.NewLazyDLL("shell32.dll")
	procRegisterClassEx       = user32.NewProc("RegisterClassExW")
	procCreateWindowEx        = user32.NewProc("CreateWindowExW")
	procDefWindowProc         = user32.NewProc("DefWindowProcW")
	procGetMessage            = user32.NewProc("GetMessageW")
	procTranslateMessage      = user32.NewProc("TranslateMessage")
	procDispatchMessage       = user32.NewProc("DispatchMessageW")
	procPostQuitMessage       = user32.NewProc("PostQuitMessage")
	procCreatePopupMenu       = user32.NewProc("CreatePopupMenu")
	procAppendMenu            = user32.NewProc("AppendMenuW")
	procTrackPopupMenu        = user32.NewProc("TrackPopupMenu")
	procDestroyMenu           = user32.NewProc("DestroyMenu")
	procGetCursorPos          = user32.NewProc("GetCursorPos")
	procSetForegroundWindow   = user32.NewProc("SetForegroundWindow")
	procPostMessage           = user32.NewProc("PostMessageW")
	procLoadImage             = user32.NewProc("LoadImageW")
	procMessageBox            = user32.NewProc("MessageBoxW")
	procRegisterWindowMessage = user32.NewProc("RegisterWindowMessageW")
	procGetSystemMetrics      = user32.NewProc("GetSystemMetrics")
	procOpenClipboard         = user32.NewProc("OpenClipboard")
	procEmptyClipboard        = user32.NewProc("EmptyClipboard")
	procSetClipboardData      = user32.NewProc("SetClipboardData")
	procCloseClipboard        = user32.NewProc("CloseClipboard")
	procShellNotifyIcon       = shell32.NewProc("Shell_NotifyIconW")
	procShellExecute          = shell32.NewProc("ShellExecuteW")
	procCreateMutex           = kernel32.NewProc("CreateMutexW")
	procGetModuleHandle       = kernel32.NewProc("GetModuleHandleW")
	procGlobalAlloc           = kernel32.NewProc("GlobalAlloc")
	procGlobalLock            = kernel32.NewProc("GlobalLock")
	procGlobalUnlock          = kernel32.NewProc("GlobalUnlock")
)

type wndClassEx struct {
	Size       uint32
	Style      uint32
	WndProc    uintptr
	ClsExtra   int32
	WndExtra   int32
	Instance   uintptr
	Icon       uintptr
	Cursor     uintptr
	Background uintptr
	MenuName   *uint16
	ClassName  *uint16
	IconSm     uintptr
}

type msg struct {
	HWnd     uintptr
	Message  uint32
	WParam   uintptr
	LParam   uintptr
	Time     uint32
	Pt       point
	LPrivate uint32
}

type point struct{ X, Y int32 }

type notifyIconData struct {
	Size            uint32
	HWnd            uintptr
	ID              uint32
	Flags           uint32
	CallbackMessage uint32
	Icon            uintptr
	Tip             [128]uint16
	State           uint32
	StateMask       uint32
	Info            [256]uint16
	Version         uint32
	InfoTitle       [64]uint16
	InfoFlags       uint32
	GUIDItem        [16]byte
	BalloonIcon     uintptr
}

type tray struct {
	window         uintptr
	icon           uintptr
	taskbarCreated uint32
	server         *server
	menuProjects   []project
}

var app tray

// The tray's window and message loop must stay on the thread that created them.
func init() { runtime.LockOSThread() }

func runApp() {
	// One instance per user, so the logon task's repeats do nothing while it runs.
	_, _, err := procCreateMutex.Call(0, 0, uintptr(unsafe.Pointer(wstr(`Local\net.stupidtech.StupidProjects`))))
	if errno, ok := err.(syscall.Errno); ok && errno == errorAlreadyExists {
		return
	}
	if err := app.create(); err != nil {
		logEvent("tray failed error=" + err.Error())
		showError("Failed to create the tray icon: " + err.Error())
		return
	}
	if s, err := startServer(); err != nil {
		showError(err.Error())
	} else {
		app.server = s
	}
	// Windows goes back to sleep minutes after a Wake-on-LAN wake unless asked not to. Stay awake while Claude
	// sessions run, a page is watching, or the web app was used in the last 10 minutes.
	go func() {
		for range time.Tick(30 * time.Second) {
			if app.server != nil && app.server.recentlyActive() {
				keepAwake()
			}
		}
	}()
	var message msg
	for {
		result, _, _ := procGetMessage.Call(uintptr(unsafe.Pointer(&message)), 0, 0, 0)
		if int32(result) <= 0 {
			return
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&message)))
		procDispatchMessage.Call(uintptr(unsafe.Pointer(&message)))
	}
}

func (t *tray) create() error {
	instance, _, _ := procGetModuleHandle.Call(0)
	className := wstr("StupidProjectsTray")
	class := wndClassEx{WndProc: syscall.NewCallback(windowProc), Instance: instance, ClassName: className}
	class.Size = uint32(unsafe.Sizeof(class))
	if atom, _, err := procRegisterClassEx.Call(uintptr(unsafe.Pointer(&class))); atom == 0 {
		return fmt.Errorf("RegisterClassEx: %v", err)
	}
	// Never shown; it receives the icon's messages and owns the popup menu.
	window, _, err := procCreateWindowEx.Call(0, uintptr(unsafe.Pointer(className)), uintptr(unsafe.Pointer(wstr("stupid projects"))), 0, 0, 0, 0, 0, 0, 0, instance, 0)
	if window == 0 {
		return fmt.Errorf("CreateWindowEx: %v", err)
	}
	t.window = window
	// Explorer sends this after it restarts, when tray icons must be added again.
	taskbarCreated, _, _ := procRegisterWindowMessage.Call(uintptr(unsafe.Pointer(wstr("TaskbarCreated"))))
	t.taskbarCreated = uint32(taskbarCreated)

	// LoadImage reads icons from files, so the embedded .ico is written next to the other app data.
	iconPath := filepath.Join(dataDirectory(), "tray.ico")
	if err := os.MkdirAll(dataDirectory(), 0o755); err == nil {
		_ = os.WriteFile(iconPath, trayIconData, 0o644)
	}
	size, _, _ := procGetSystemMetrics.Call(49) // SM_CXSMICON
	t.icon, _, _ = procLoadImage.Call(0, uintptr(unsafe.Pointer(wstr(iconPath))), 1 /* IMAGE_ICON */, size, size, 0x10 /* LR_LOADFROMFILE */)
	// Fails without a taskbar (Explorer not running yet, or a session without a desktop). The server still runs,
	// and the icon is added when Explorer sends TaskbarCreated.
	if !t.notify(0 /* NIM_ADD */) {
		logEvent("tray icon not added yet: Shell_NotifyIcon failed")
	}
	return nil
}

func (t *tray) notify(action uintptr) bool {
	data := notifyIconData{HWnd: t.window, ID: 1, Flags: 0x1 | 0x2 | 0x4, CallbackMessage: trayMessage, Icon: t.icon} // NIF_MESSAGE | NIF_ICON | NIF_TIP
	data.Size = uint32(unsafe.Sizeof(data))
	copy(data.Tip[:len(data.Tip)-1], syscall.StringToUTF16("stupid projects"))
	result, _, _ := procShellNotifyIcon.Call(action, uintptr(unsafe.Pointer(&data)))
	return result != 0
}

func windowProc(window, message, wParam, lParam uintptr) uintptr {
	switch {
	case message == trayMessage:
		switch lParam & 0xFFFF {
		case wmLButtonUp:
			openWebApp()
		case wmRButtonUp:
			app.showMenu()
		}
		return 0
	case app.taskbarCreated != 0 && uint32(message) == app.taskbarCreated:
		app.notify(0)
		return 0
	case message == wmDestroy:
		procPostQuitMessage.Call(0)
		return 0
	}
	result, _, _ := procDefWindowProc.Call(window, message, wParam, lParam)
	return result
}

// showMenu lists 10 recent projects plus the rest of the 30 newest under More, then the app's items.
func (t *tray) showMenu() {
	menu, _, _ := procCreatePopupMenu.Call()
	defer procDestroyMenu.Call(menu)
	t.menuProjects = loadProjects(projectsInMenu)
	if len(t.menuProjects) == 0 {
		appendMenu(menu, 0x1 /* MF_GRAYED */, 0, "No Projects")
	}
	var more uintptr
	for i, p := range t.menuProjects {
		label := strings.ReplaceAll(p.displayName(), "&", "&&")
		if !p.LastOpenedAt.IsZero() {
			label += "\t" + relativeTime(p.LastOpenedAt)
		}
		if i < recentInMenu {
			appendMenu(menu, 0, uintptr(i+1), label)
			continue
		}
		if more == 0 {
			more, _, _ = procCreatePopupMenu.Call()
		}
		appendMenu(more, 0, uintptr(i+1), label)
	}
	if more != 0 {
		appendMenu(menu, 0x10 /* MF_POPUP */, more, "More")
	}
	appendMenu(menu, 0x800 /* MF_SEPARATOR */, 0, "")
	runClaudeFlags := uintptr(0)
	if runClaudeOnOpen() {
		runClaudeFlags = 0x8 // MF_CHECKED
	}
	appendMenu(menu, runClaudeFlags, menuRunClaude, "Run claude on Open")
	appendMenu(menu, 0, menuOpenWebApp, "Open Web App")
	// The password only matters until a passkey is registered.
	copyFlags := uintptr(0)
	if t.server == nil || t.server.passkeys.any() {
		copyFlags = 0x1
	}
	appendMenu(menu, copyFlags, menuCopy, "Copy Web App Password")
	appendMenu(menu, 0x800, 0, "")
	appendMenu(menu, 0, menuQuit, "Quit")

	var cursor point
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&cursor)))
	// Without this the menu doesn't close when clicking elsewhere.
	procSetForegroundWindow.Call(t.window)
	command, _, _ := procTrackPopupMenu.Call(menu, 0x0100|0x0080|0x0002 /* RETURNCMD | NONOTIFY | RIGHTBUTTON */, uintptr(cursor.X), uintptr(cursor.Y), 0, t.window, 0)
	procPostMessage.Call(t.window, wmNull, 0, 0)

	switch {
	case command >= 1 && int(command) <= len(t.menuProjects):
		openProject(t.menuProjects[command-1])
	case command == menuRunClaude:
		setRunClaudeOnOpen(!runClaudeOnOpen())
	case command == menuOpenWebApp:
		openWebApp()
	case command == menuCopy:
		if t.server != nil {
			copyToClipboard(t.server.password)
		}
	case command == menuQuit:
		t.notify(2) // NIM_DELETE
		os.Exit(0)
	}
}

func appendMenu(menu, flags, id uintptr, label string) {
	if label == "" {
		procAppendMenu.Call(menu, flags, id, 0)
		return
	}
	procAppendMenu.Call(menu, flags, id, uintptr(unsafe.Pointer(wstr(label))))
}

// openProject opens a new Windows Terminal tab in the project, running claude when Run claude on Open is on.
// PowerShell resolves claude (an npm .cmd/.ps1 shim) like a normal terminal would.
func openProject(p project) {
	args := []string{"-w", "0", "new-tab", "--title", p.displayName(), "-d", p.Path}
	if runClaudeOnOpen() {
		args = append(args, "powershell.exe", "-NoLogo", "-NoExit", "-Command", "claude")
	}
	logEvent("menu selected path=" + p.Path)
	if err := exec.Command("wt.exe", args...).Start(); err != nil {
		showError("Failed to open Windows Terminal: " + err.Error())
	}
}

// openWebApp opens the `tailscale serve` HTTPS address when there is one, since passkeys only work there.
func openWebApp() {
	target := tailscaleHTTPSURL()
	if target == "" {
		target = fmt.Sprintf("http://127.0.0.1:%d", port)
	}
	procShellExecute.Call(0, uintptr(unsafe.Pointer(wstr("open"))), uintptr(unsafe.Pointer(wstr(target))), 0, 0, 1 /* SW_SHOWNORMAL */)
}

func copyToClipboard(value string) {
	if result, _, _ := procOpenClipboard.Call(app.window); result == 0 {
		return
	}
	defer procCloseClipboard.Call()
	procEmptyClipboard.Call()
	text := syscall.StringToUTF16(value)
	handle, _, _ := procGlobalAlloc.Call(0x2 /* GMEM_MOVEABLE */, uintptr(len(text)*2))
	if handle == 0 {
		return
	}
	pointer, _, _ := procGlobalLock.Call(handle)
	copy(unsafe.Slice((*uint16)(unsafe.Pointer(pointer)), len(text)), text)
	procGlobalUnlock.Call(handle)
	procSetClipboardData.Call(13 /* CF_UNICODETEXT */, handle)
}

func showError(message string) {
	logEvent("error " + message)
	procMessageBox.Call(0, uintptr(unsafe.Pointer(wstr(message))), uintptr(unsafe.Pointer(wstr("stupid projects"))), 0x10 /* MB_ICONERROR */)
}

// settings.json keeps the field name the C# app used.
type settings struct {
	RunClaudeOnOpen bool `json:"RunClaudeOnOpen"`
}

func settingsFile() string { return filepath.Join(dataDirectory(), "settings.json") }

func runClaudeOnOpen() bool {
	var value settings
	data, err := os.ReadFile(settingsFile())
	return err == nil && json.Unmarshal(data, &value) == nil && value.RunClaudeOnOpen
}

func setRunClaudeOnOpen(on bool) {
	data, _ := json.Marshal(settings{on})
	_ = os.MkdirAll(dataDirectory(), 0o755)
	_ = os.WriteFile(settingsFile(), data, 0o644)
}

func relativeTime(date time.Time) string {
	seconds := int(time.Since(date).Seconds())
	switch {
	case seconds < 60:
		return fmt.Sprintf("%ds", max(seconds, 0))
	case seconds < 3600:
		return fmt.Sprintf("%dm", seconds/60)
	case seconds < 86400:
		return fmt.Sprintf("%dh", seconds/3600)
	case seconds < 7*86400:
		return fmt.Sprintf("%dd", seconds/86400)
	}
	return fmt.Sprintf("%dw", seconds/(7*86400))
}

// wstr converts to a NUL-terminated UTF-16 string. Convert it with uintptr(unsafe.Pointer(...)) inside the
// Call expression, so the buffer stays alive for the call.
func wstr(value string) *uint16 {
	pointer, _ := syscall.UTF16PtrFromString(value)
	return pointer
}
