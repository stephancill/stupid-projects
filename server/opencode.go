package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// openCodeConnection is how this server reaches OpenCode 2's background service: its loopback URL for API calls,
// its Tailscale URL for links, and a session token from a redeemed pairing code (valid 30 days), which the service
// accepts as the Basic auth password for user `opencode`.
type openCodeConnection struct {
	local, tailnet, token string
}

var (
	openCodeMu     sync.Mutex
	openCodeCached *openCodeConnection
)

// openCode returns the cached connection, or makes one. With start false it doesn't start a stopped service
// (`opencode2 api` would), and returns nil instead.
func openCode(start bool) (*openCodeConnection, error) {
	openCodeMu.Lock()
	defer openCodeMu.Unlock()
	if openCodeCached != nil {
		return openCodeCached, nil
	}
	if !start {
		status := runOpenCode([]string{"service", "status"}, "")
		if status.status != 0 || !strings.HasPrefix(strings.TrimSpace(status.output), "http") {
			return nil, nil
		}
	}
	var info struct {
		URLs []string `json:"urls"`
	}
	if err := runOpenCodeJSON([]string{"api", "server.info"}, &info); err != nil {
		return nil, err
	}
	connection := &openCodeConnection{}
	for _, raw := range info.URLs {
		parsed, err := url.Parse(raw)
		if err != nil {
			continue
		}
		ip := net.ParseIP(parsed.Hostname())
		if ip == nil {
			continue
		}
		if ip.IsLoopback() && connection.local == "" {
			connection.local = strings.TrimSuffix(raw, "/")
		} else if !ip.IsLoopback() && isAllowedPeer(ip) && connection.tailnet == "" {
			connection.tailnet = strings.TrimSuffix(raw, "/")
		}
	}
	if connection.tailnet == "" {
		return nil, fmt.Errorf("OpenCode's background server has no Tailscale address (it lists %v). Run: opencode2 service set hostname 0.0.0.0 && opencode2 service restart", info.URLs)
	}
	if connection.local == "" {
		connection.local = connection.tailnet
	}
	var pair struct {
		Code string `json:"code"`
	}
	if err := runOpenCodeJSON([]string{"api", "server.pair"}, &pair); err != nil {
		return nil, err
	}
	if pair.Code == "" {
		return nil, errors.New("opencode2 api server.pair returned no code")
	}
	var redeemed struct {
		Token string `json:"token"`
	}
	if err := openCodeRequest(http.MethodGet, connection.local+"/auth/connect/"+url.PathEscape(pair.Code), "", nil, &redeemed); err != nil {
		return nil, fmt.Errorf("redeeming an OpenCode pairing code failed: %w", err)
	}
	if redeemed.Token == "" {
		return nil, errors.New("OpenCode's pairing code redeemed to an empty token")
	}
	connection.token = redeemed.Token
	openCodeCached = connection
	return connection, nil
}

func forgetOpenCode(connection *openCodeConnection) {
	openCodeMu.Lock()
	if openCodeCached == connection {
		openCodeCached = nil
	}
	openCodeMu.Unlock()
}

// openCodeCall makes an API call to the service, reconnecting once if the cached connection fails (the service
// restarted on another port, or the token expired): on a connection error or a 401. With start false a stopped service is answered with
// errOpenCodeStopped.
func openCodeCall(start bool, method, path string, body, value any) (*openCodeConnection, error) {
	for attempt := 0; ; attempt++ {
		connection, err := openCode(start)
		if err != nil {
			return nil, err
		}
		if connection == nil {
			return nil, errOpenCodeStopped
		}
		err = openCodeRequest(method, connection.local+path, connection.token, body, value)
		var failed *openCodeStatusError
		if err == nil || (errors.As(err, &failed) && failed.status != http.StatusUnauthorized) {
			return connection, err
		}
		forgetOpenCode(connection)
		if attempt > 0 {
			return nil, err
		}
	}
}

var errOpenCodeStopped = errors.New("OpenCode's background server is not running")

// link opens a session in OpenCode's web app: its session route, which keys the server it is served from by its
// origin (base64url), plus `auth_token`, which the web app stores as that server's password and removes from the
// address bar, so the link works in a browser that never paired with the service.
func (c *openCodeConnection) link(sessionID string) string {
	serverKey := base64.RawURLEncoding.EncodeToString([]byte(c.tailnet))
	authToken := base64.StdEncoding.EncodeToString([]byte("opencode:" + c.token))
	return fmt.Sprintf("%s/server/%s/session/%s?auth_token=%s", c.tailnet, serverKey, url.PathEscape(sessionID), url.QueryEscape(authToken))
}

// openCodeSession creates a session in the service (starting it if needed), sends it the message if there is one, and
// returns its id and link.
func openCodeSession(directory, title, message string) (string, string, error) {
	var created struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	body := map[string]any{"location": map[string]any{"directory": directory}}
	// Without a title, OpenCode names the session from its first message.
	if title != "" {
		body["title"] = title
	}
	connection, err := openCodeCall(true, http.MethodPost, "/api/session", body, &created)
	if err != nil {
		return "", "", fmt.Errorf("creating the OpenCode session failed: %w", err)
	}
	if created.Data.ID == "" {
		return "", "", errors.New("OpenCode created a session without an id")
	}
	if message != "" {
		var ignored any
		if _, err := openCodeCall(true, http.MethodPost, "/api/session/"+url.PathEscape(created.Data.ID)+"/prompt", map[string]any{"text": message}, &ignored); err != nil {
			return "", "", fmt.Errorf("sending the message to OpenCode failed: %w", err)
		}
	}
	return created.Data.ID, connection.link(created.Data.ID), nil
}

// openCodeSessionWindow: sessions last updated longer ago than this are left out unless they are running.
const openCodeSessionWindow = 24 * time.Hour

// openCodeSessions lists the service's top-level, unarchived sessions that are running or were updated in the
// last day, shaped like `claude agents --json` rows with kind "opencode". A stopped service has none. Only the
// newest 50 are checked.
func openCodeSessions() ([]map[string]any, error) {
	var list struct {
		Data []struct {
			ID       string `json:"id"`
			Title    string `json:"title"`
			ParentID string `json:"parentID"`
			Archived any    `json:"archived"`
			Time     struct {
				Created float64 `json:"created"`
				Updated float64 `json:"updated"`
			} `json:"time"`
			Location struct {
				Directory string `json:"directory"`
			} `json:"location"`
		} `json:"data"`
	}
	connection, err := openCodeCall(false, http.MethodGet, "/api/session?limit=50&order=desc", nil, &list)
	if errors.Is(err, errOpenCodeStopped) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var active struct {
		Data map[string]any `json:"data"`
	}
	if _, err := openCodeCall(false, http.MethodGet, "/api/session/active", nil, &active); err != nil {
		return nil, err
	}
	cutoff := float64(time.Now().Add(-openCodeSessionWindow).UnixMilli())
	sessions := []map[string]any{}
	for _, s := range list.Data {
		_, running := active.Data[s.ID]
		if s.ParentID != "" || (s.Archived != nil && s.Archived != false) || (!running && s.Time.Updated < cutoff) {
			continue
		}
		status := "idle"
		if running {
			status = "running"
		}
		// OpenCode stores `C:/...` on Windows; Clean turns it into `C:\...` like project paths.
		sessions = append(sessions, map[string]any{
			"id":        s.ID,
			"kind":      "opencode",
			"name":      s.Title,
			"cwd":       filepath.Clean(s.Location.Directory),
			"startedAt": s.Time.Created,
			"status":    status,
			"remoteURL": connection.link(s.ID),
		})
	}
	return sessions, nil
}

// openCodeHistory is every top-level, unarchived session of the service, or none while it's stopped.
func openCodeHistory() ([]pastSession, error) {
	var list struct {
		Data []struct {
			ID    string `json:"id"`
			Title string `json:"title"`
			Time  struct {
				Updated float64 `json:"updated"`
			} `json:"time"`
			Location struct {
				Directory string `json:"directory"`
			} `json:"location"`
		} `json:"data"`
	}
	_, err := openCodeCall(false, http.MethodGet, "/api/session?limit=1000&order=desc&parentID=null&archived=false", nil, &list)
	if errors.Is(err, errOpenCodeStopped) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var sessions []pastSession
	for _, s := range list.Data {
		sessions = append(sessions, pastSession{
			Agent: "opencode", ID: s.ID, Title: oneLine(openCodeTitle(s.Title), 100),
			Path: filepath.Clean(s.Location.Directory), UpdatedAt: int64(s.Time.Updated),
		})
	}
	return sessions, nil
}

// openOpenCodeSession returns a session's folder and link, starting the service if needed.
func openOpenCodeSession(id string) (string, string, error) {
	var found struct {
		Data struct {
			Location struct {
				Directory string `json:"directory"`
			} `json:"location"`
		} `json:"data"`
	}
	connection, err := openCodeCall(true, http.MethodGet, "/api/session/"+url.PathEscape(id), nil, &found)
	var failed *openCodeStatusError
	if errors.As(err, &failed) && failed.status == http.StatusNotFound {
		return "", "", &requestError{http.StatusNotFound, "That session no longer exists"}
	}
	if err != nil {
		return "", "", fmt.Errorf("opening the OpenCode session failed: %w", err)
	}
	return filepath.Clean(found.Data.Location.Directory), connection.link(id), nil
}

// stopOpenCodeSession interrupts a running session's current turn. The session itself stays.
func stopOpenCodeSession(id string) error {
	var ignored any
	_, err := openCodeCall(false, http.MethodPost, "/api/session/"+url.PathEscape(id)+"/interrupt", map[string]any{}, &ignored)
	return err
}

func runOpenCodeJSON(args []string, value any) error {
	result := runOpenCode(args, "")
	command := "opencode2 " + strings.Join(args, " ")
	if result.status != 0 {
		return errors.New(result.failure(command))
	}
	if err := json.Unmarshal([]byte(result.output), value); err != nil {
		return fmt.Errorf("%s returned unexpected output: %s", command, strings.TrimSpace(result.output))
	}
	return nil
}

func openCodeRequest(method, target, password string, body any, value any) error {
	var reader io.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		reader = bytes.NewReader(data)
	}
	request, err := http.NewRequest(method, target, reader)
	if err != nil {
		return err
	}
	request.Header.Set("Accept", "application/json")
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	if password != "" {
		request.SetBasicAuth("opencode", password)
	}
	client := http.Client{Timeout: 15 * time.Second}
	response, err := client.Do(request)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(response.Body, 64<<20))
	if response.StatusCode/100 != 2 {
		return &openCodeStatusError{response.StatusCode, fmt.Sprintf("%s %s: %d %s", method, target, response.StatusCode, strings.TrimSpace(string(data)))}
	}
	if len(bytes.TrimSpace(data)) == 0 {
		return nil
	}
	return json.Unmarshal(data, value)
}

type openCodeStatusError struct {
	status  int
	message string
}

func (e *openCodeStatusError) Error() string { return e.message }

var openCodeDefaultTitle = regexp.MustCompile(`^(New session|Child session) - \d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}\.\d{3}Z$`)

// openCodeTitle is a session's title, or empty while it has OpenCode's placeholder.
func openCodeTitle(title string) string {
	if openCodeDefaultTitle.MatchString(title) {
		return ""
	}
	return title
}
