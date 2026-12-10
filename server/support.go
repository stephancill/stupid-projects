package main

import (
	"bytes"
	"crypto/rand"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

var logMutex sync.Mutex

func logEvent(message string) {
	logMutex.Lock()
	defer logMutex.Unlock()
	if logFile() == "" {
		fmt.Fprintln(os.Stderr, message)
		return
	}
	_ = os.MkdirAll(filepath.Dir(logFile()), 0o755)
	file, err := os.OpenFile(logFile(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return
	}
	defer file.Close()
	fmt.Fprintf(file, "%s %s\n", time.Now().Format(time.RFC3339), message)
}

func passwordFile() string  { return filepath.Join(dataDirectory(), "web-password") }
func publicURLFile() string { return filepath.Join(dataDirectory(), "public-url") }
func passkeysFile() string  { return filepath.Join(dataDirectory(), "passkeys.json") }

// loadOrCreatePassword reads the web app password, creating a random one on first launch: 4 groups of 5
// characters from a 32-letter alphabet without i, l, o and 1 (100 bits), easy to type on a phone. The file is
// only readable by the user on macOS.
func loadOrCreatePassword() (string, error) {
	data, err := os.ReadFile(passwordFile())
	if err == nil {
		password := strings.TrimSpace(string(data))
		if password == "" {
			return "", errors.New("the password file is empty")
		}
		return password, nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return "", err
	}
	const alphabet = "abcdefghjkmnpqrstuvwxyz023456789"
	random := make([]byte, 20)
	if _, err := rand.Read(random); err != nil {
		return "", err
	}
	groups := make([]string, 0, 4)
	for group := 0; group < 4; group++ {
		var builder strings.Builder
		for _, b := range random[group*5 : group*5+5] {
			builder.WriteByte(alphabet[int(b)%len(alphabet)])
		}
		groups = append(groups, builder.String())
	}
	password := strings.Join(groups, "-")
	if err := os.MkdirAll(dataDirectory(), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(passwordFile(), []byte(password+"\n"), 0o600); err != nil {
		return "", err
	}
	logEvent("web password created path=" + passwordFile())
	return password, nil
}

type commandResult struct {
	output      string
	errorOutput string
	status      int
}

// failure describes a failed command. Some failures, such as "Workspace not trusted", are printed to stdout.
func (r commandResult) failure(command string) string {
	detail := strings.TrimSpace(r.errorOutput)
	if detail == "" {
		detail = strings.TrimSpace(r.output)
	}
	if detail == "" {
		return fmt.Sprintf("%s failed (exit %d)", command, r.status)
	}
	return fmt.Sprintf("%s failed (exit %d): %s", command, r.status, detail)
}

// runProcess runs a command with no stdin and returns its output. Arguments are passed without a shell.
func runProcess(executable string, args []string, directory string) commandResult {
	command := exec.Command(executable, args...)
	command.Dir = directory
	hideWindow(command)
	var stdout, stderr bytes.Buffer
	command.Stdout = &stdout
	command.Stderr = &stderr
	err := command.Run()
	status := 0
	if err != nil {
		var exitError *exec.ExitError
		if errors.As(err, &exitError) {
			status = exitError.ExitCode()
		} else {
			return commandResult{"", err.Error(), -1}
		}
	}
	return commandResult{stdout.String(), stderr.String(), status}
}
