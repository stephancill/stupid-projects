// stupid projects server: the web app and its API, shared by macOS and Windows. On Windows the same binary
// also shows the tray icon. On macOS the menu bar app (Swift) starts it and uses its command-line modes.
//
//	(no arguments)  run the server (and the tray on Windows)
//	--list-json     print every known project as JSON
//	--https-url     print the `tailscale serve` HTTPS address, or nothing
package main

import (
	"encoding/json"
	"fmt"
	"os"
)

func main() {
	args := os.Args[1:]
	if len(args) > 0 {
		os.Exit(runCommandLine(args))
	}
	runApp()
}

func runCommandLine(args []string) int {
	switch args[0] {
	case "--list-json":
		rows := []map[string]any{}
		for _, project := range loadProjects(0) {
			rows = append(rows, project.jsonRow())
		}
		data, err := json.Marshal(rows)
		if err != nil {
			fmt.Fprintln(os.Stderr, "Failed to encode projects:", err)
			return 1
		}
		fmt.Println(string(data))
		return 0
	case "--https-url":
		if err := loadPublicURL(); err != nil {
			fmt.Fprintln(os.Stderr, err)
			return 1
		}
		fmt.Println(httpsURL())
		return 0
	default:
		fmt.Fprintf(os.Stderr, "Unknown argument %s. Use --list-json or --https-url.\n", args[0])
		return 1
	}
}

// startServer loads the password and starts listening. Errors are for the person, like an alert.
func startServer() (*server, error) {
	password, err := loadOrCreatePassword()
	if err != nil {
		return nil, fmt.Errorf("Failed to load the web app password at %s: %v", passwordFile(), err)
	}
	if err := loadPublicURL(); err != nil {
		return nil, fmt.Errorf("Failed to load the public address: %v", err)
	}
	s := newServer(password)
	if err := s.start(); err != nil {
		logEvent(fmt.Sprintf("web server failed error=%v", err))
		return nil, fmt.Errorf("Failed to start the web app on port %d: %v", port, err)
	}
	return s, nil
}
