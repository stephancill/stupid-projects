package main

import (
	"bytes"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

const (
	port             = 7447
	sessionCookie    = "stupid_projects_session"
	sessionCookieAge = 30 * 24 * 60 * 60
)

//go:embed web/app.html
var appHTML []byte

//go:embed web/login.html
var loginHTML []byte

// server is the web app: login (password or passkey), live state over server-sent events, spawning and
// stopping `claude --bg --remote-control` sessions, new projects and Wake-on-LAN. Pages served by other
// instances use it cross-origin with a bearer token.
type server struct {
	password     string
	sessionToken string // HMAC of a fixed label keyed by the password: survives restarts, changes with the password
	passkeys     *passkeyStore
	hermes       *hermesChats
	claude       *claudeChats
	stupid       *stupidAgentChats
	chats        map[string]chatAdapter // by agent

	mu           sync.Mutex
	streams      map[chan []byte]bool
	lastState    []byte
	lastActivity time.Time
	sessionCount int
	refreshing   bool
	refreshAgain bool

	remoteURLsMu sync.Mutex
	remoteURLs   map[string]remoteURLLookup
}

type remoteURLLookup struct {
	url       string
	checkedAt time.Time
}

func newServer(password string) *server {
	mac := hmac.New(sha256.New, []byte(password))
	mac.Write([]byte("stupid-projects-session"))
	hermes := newHermesChats(hermesEndpoint)
	claude := newClaudeChats()
	claude.resumeWaiting()
	stupid := newStupidAgentChats()
	s := &server{
		hermes:       hermes,
		claude:       claude,
		stupid:       stupid,
		chats:        map[string]chatAdapter{"hermes": hermes, "claude": claude, "opencode": newOpenCodeChats(), "stupid": stupid},
		password:     password,
		sessionToken: hex.EncodeToString(mac.Sum(nil)),
		passkeys:     newPasskeyStore(),
		streams:      map[chan []byte]bool{},
		remoteURLs:   map[string]remoteURLLookup{},
	}
	// Its working chats are in the state.
	stupid.onSessions = func() { go s.refresh() }
	return s
}

// start listens on all interfaces, so the tailnet can reach it, but drops every peer that is not loopback or a
// Tailscale address. `tailscale serve` connects from loopback.
func (s *server) start() error {
	listener, err := net.Listen("tcp", fmt.Sprintf(":%d", port))
	if err != nil {
		return err
	}
	httpServer := &http.Server{Handler: http.HandlerFunc(s.handle), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		err := httpServer.Serve(peerFilter{listener})
		logEvent(fmt.Sprintf("web server stopped error=%v", err))
	}()
	logEvent(fmt.Sprintf("web server listening port=%d", port))
	go s.refreshLoop()
	return nil
}

// recentlyActive is for keeping the computer awake: Claude sessions are running, a page is watching, or the web
// app was used in the last 10 minutes.
func (s *server) recentlyActive() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.sessionCount > 0 || len(s.streams) > 0 || time.Since(s.lastActivity) < 10*time.Minute
}

// refreshLoop rebuilds the state every 3 seconds while a stream is open, and sends a comment every 15 seconds
// so pages notice a stream that silently died, for example when this computer sleeps.
func (s *server) refreshLoop() {
	ticker := time.NewTicker(3 * time.Second)
	for tick := 1; ; tick++ {
		<-ticker.C
		s.mu.Lock()
		watching := len(s.streams) > 0
		if watching {
			s.lastActivity = time.Now()
		}
		s.mu.Unlock()
		if !watching {
			continue
		}
		s.refresh()
		if tick%5 == 0 {
			s.broadcast([]byte(": ping\n\n"))
		}
	}
}

type peerFilter struct{ net.Listener }

func (l peerFilter) Accept() (net.Conn, error) {
	for {
		connection, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		address, _ := connection.RemoteAddr().(*net.TCPAddr)
		if address != nil && isAllowedPeer(address.IP) {
			return connection, nil
		}
		logEvent(fmt.Sprintf("web connection rejected remote=%v", connection.RemoteAddr()))
		connection.Close()
	}
}

// isAllowedPeer: loopback, Tailscale's IPv4 range (100.64.0.0/10) and its IPv6 prefix (fd7a:115c:a1e0::/48).
func isAllowedPeer(ip net.IP) bool {
	if ip.IsLoopback() {
		return true
	}
	if v4 := ip.To4(); v4 != nil {
		return v4[0] == 100 && v4[1]&0xC0 == 64
	}
	return bytes.HasPrefix(ip, []byte{0xFD, 0x7A, 0x11, 0x5C, 0xA1, 0xE0})
}

func (s *server) handle(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	// Reject other hosts (DNS rebinding), since the API spawns processes.
	host := r.Host
	if !isAllowedHost(host) {
		text(w, http.StatusForbidden, "Forbidden host")
		return
	}
	// Pages served by another instance call this one cross-origin. Only origins on hosts that pass the same check
	// as Host are allowed, and cross-origin requests must use a bearer token: the session cookie only counts for
	// same-origin requests. `tailscale serve` keeps Host, so the page's own origin is https://<Host> through it
	// and http://<Host> on the plain port.
	origin := r.Header.Get("Origin")
	crossOrigin := origin != "" && origin != "http://"+host && origin != "https://"+host
	if crossOrigin {
		if !isAllowedOrigin(origin) {
			text(w, http.StatusForbidden, "Forbidden origin")
			return
		}
		w.Header().Set("Access-Control-Allow-Origin", origin)
		w.Header().Set("Vary", "Origin")
	}
	if r.Method == http.MethodOptions {
		if !crossOrigin {
			text(w, http.StatusNotFound, "Not found")
			return
		}
		w.Header().Set("Access-Control-Allow-Methods", "GET, POST")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type")
		w.Header().Set("Access-Control-Max-Age", "600")
		// Chromium's Private Network Access preflight.
		if r.Header.Get("Access-Control-Request-Private-Network") == "true" {
			w.Header().Set("Access-Control-Allow-Private-Network", "true")
		}
		w.WriteHeader(http.StatusNoContent)
		return
	}
	// A JSON body forces a CORS preflight for cross-origin writes.
	contentType := "application/json"
	isUpload := r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/api/chats/") && strings.HasSuffix(r.URL.Path, "/upload")
	if isUpload {
		// Forces a preflight too.
		contentType = "application/octet-stream"
	}
	if r.Method != http.MethodGet && !strings.HasPrefix(r.Header.Get("Content-Type"), contentType) {
		text(w, http.StatusUnsupportedMediaType, "Expected "+contentType)
		return
	}
	var body []byte
	if r.Method == http.MethodPost && !isUpload {
		body, _ = io.ReadAll(io.LimitReader(r.Body, 1<<20))
	}

	route := r.Method + " " + r.URL.Path
	switch route {
	case "POST /api/login":
		s.login(w, r, body)
		return
	case "POST /api/logout":
		setSessionCookie(w, "", 0)
		writeJSON(w, http.StatusOK, map[string]any{})
		return
	case "GET /api/auth":
		address := any(nil)
		if value := httpsURL(); value != "" {
			address = value
		}
		writeJSON(w, http.StatusOK, map[string]any{"passkeys": s.passkeys.any(), "httpsURL": address})
		return
	case "POST /api/passkeys/login/options":
		rpID := passkeyRPID(r)
		if rpID == "" {
			text(w, http.StatusBadRequest, passkeysNeedHTTPS())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"challenge": s.passkeys.newChallenge("webauthn.get", rpID), "rpId": rpID})
		return
	case "POST /api/passkeys/login":
		s.passkeyLogin(w, r, body)
		return
	}
	if !s.isAuthenticated(r, crossOrigin) {
		if route == "GET /" {
			html(w, loginHTML)
		} else {
			text(w, http.StatusUnauthorized, "Log in first")
		}
		return
	}
	s.mu.Lock()
	s.lastActivity = time.Now()
	s.mu.Unlock()

	if strings.HasPrefix(r.URL.Path, "/api/chats/") {
		s.chat(w, r, body)
		return
	}
	switch route {
	case "GET /":
		html(w, appHTML)
	case "GET /api/state":
		w.Header().Set("Content-Type", "application/json")
		w.Write(s.loadState())
	case "GET /events":
		s.eventStream(w, r)
	case "POST /api/token":
		// For the connect popup, which hands the token to a page on another instance. Same-origin only: other
		// pages already have the token they would ask for.
		if crossOrigin {
			text(w, http.StatusForbidden, "Same-origin only")
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"token": s.sessionToken})
	case "POST /api/passkeys/register/options":
		rpID := passkeyRPID(r)
		if crossOrigin || rpID == "" {
			text(w, http.StatusBadRequest, passkeysNeedHTTPS())
			return
		}
		passkeys, _ := s.passkeys.load()
		credentialIDs := []string{}
		for _, p := range passkeys {
			if p.RPID == rpID {
				credentialIDs = append(credentialIDs, p.ID)
			}
		}
		userID := make([]byte, 16)
		_, _ = rand.Read(userID)
		writeJSON(w, http.StatusOK, map[string]any{
			"challenge":     s.passkeys.newChallenge("webauthn.create", rpID),
			"rpId":          rpID,
			"userId":        base64URL(userID),
			"userName":      fmt.Sprintf("stupid projects (%s)", strings.SplitN(rpID, ".", 2)[0]),
			"credentialIds": credentialIDs,
		})
	case "POST /api/passkeys/register":
		rpID := passkeyRPID(r)
		if crossOrigin || rpID == "" {
			text(w, http.StatusBadRequest, passkeysNeedHTTPS())
			return
		}
		if message := s.passkeys.register(body, rpID, "https://"+strings.ToLower(r.Host)); message != "" {
			logEvent("web passkey registration failed error=" + message)
			text(w, http.StatusBadRequest, message)
			return
		}
		logEvent("web passkey registered rpId=" + rpID)
		writeJSON(w, http.StatusOK, map[string]any{})
	case "GET /api/sessions":
		s.listHistory(w, r.URL.Query())
	case "POST /api/sessions/resume":
		var request struct {
			ID    string `json:"id"`
			Agent string `json:"agent"`
		}
		if json.Unmarshal(body, &request) != nil || !isValidAgent(request.Agent) ||
			(request.Agent == "opencode" && !openCodeSessionIDPattern.MatchString(request.ID)) ||
			(request.Agent != "opencode" && !transcriptIDPattern.MatchString(request.ID)) {
			text(w, http.StatusBadRequest, `Expected {"id": string, "agent"?: "claude" | "opencode"}`)
			return
		}
		s.resumeSession(w, request.ID, request.Agent)
	case "POST /api/sessions":
		var request struct {
			Path  string `json:"path"`
			Agent string `json:"agent"`
			Text  string `json:"text"`
			Wait  bool   `json:"wait"`
		}
		if json.Unmarshal(body, &request) != nil || !isValidAgent(request.Agent) || len(request.Text) > maxChatMessage {
			text(w, http.StatusBadRequest, `Expected {"path"?: string, "agent"?: "claude" | "opencode", "text"?: string, "wait"?: boolean}`)
			return
		}
		s.spawnSession(w, sessionStart{path: request.Path, agent: request.Agent, message: request.Text, wait: request.Wait}, "")
	case "POST /api/projects":
		var request struct {
			Name  *string `json:"name"`
			Agent string  `json:"agent"`
			Text  string  `json:"text"`
			Wait  bool    `json:"wait"`
		}
		if json.Unmarshal(body, &request) != nil || request.Name == nil || !isValidAgent(request.Agent) || len(request.Text) > maxChatMessage {
			text(w, http.StatusBadRequest, `Expected {"name": string, "agent"?: "claude" | "opencode"}`)
			return
		}
		if !isValidProjectName(*request.Name) {
			text(w, http.StatusBadRequest, projectNameRule)
			return
		}
		s.createProject(w, *request.Name, sessionStart{agent: request.Agent, message: request.Text, wait: request.Wait})
	case "POST /api/sessions/stop":
		var request struct {
			ID    string `json:"id"`
			Agent string `json:"agent"`
		}
		if json.Unmarshal(body, &request) != nil || !isValidAgent(request.Agent) ||
			(request.Agent == "opencode" && !openCodeSessionIDPattern.MatchString(request.ID)) ||
			(request.Agent != "opencode" && !sessionIDPattern.MatchString(request.ID)) {
			text(w, http.StatusBadRequest, `Expected {"id": string, "agent"?: "claude" | "opencode"}`)
			return
		}
		s.stopSession(w, request.ID, request.Agent)
	case "POST /api/wake":
		var request struct {
			MAC string `json:"mac"`
		}
		mac, ok := []byte(nil), false
		if json.Unmarshal(body, &request) == nil {
			mac, ok = parseMAC(request.MAC)
		}
		if !ok {
			text(w, http.StatusBadRequest, `Expected {"mac": "aa:bb:cc:dd:ee:ff"}`)
			return
		}
		targets, err := sendWakeOnLAN(mac)
		if err != nil {
			text(w, http.StatusInternalServerError, "Wake-on-LAN failed: "+err.Error())
			return
		}
		logEvent(fmt.Sprintf("web wake mac=%x targets=%v", mac, targets))
		writeJSON(w, http.StatusOK, map[string]any{"sentTo": targets})
	default:
		text(w, http.StatusNotFound, "Not found")
	}
}

var (
	sessionIDPattern         = regexp.MustCompile(`^[A-Za-z0-9]+$`)
	openCodeSessionIDPattern = regexp.MustCompile(`^ses_[A-Za-z0-9]+$`)
)

func (s *server) isAuthenticated(r *http.Request, crossOrigin bool) bool {
	if authorization := r.Header.Get("Authorization"); authorization != "" {
		token, found := strings.CutPrefix(authorization, "Bearer ")
		return found && constantTimeEquals(token, s.sessionToken)
	}
	if crossOrigin {
		return false
	}
	cookie, err := r.Cookie(sessionCookie)
	return err == nil && constantTimeEquals(cookie.Value, s.sessionToken)
}

// login checks the password. Passwords are off once a passkey exists; deleting passkeys.json turns them back on.
// Failed attempts are answered after a second to slow down guessing.
func (s *server) login(w http.ResponseWriter, r *http.Request, body []byte) {
	var request struct {
		Password *string `json:"password"`
	}
	if json.Unmarshal(body, &request) != nil || request.Password == nil {
		text(w, http.StatusBadRequest, `Expected {"password": string}`)
		return
	}
	if s.passkeys.any() {
		text(w, http.StatusForbidden, "Passwords are off because a passkey is registered. Sign in with a passkey.")
		return
	}
	if !constantTimeEquals(*request.Password, s.password) {
		logEvent("web login failed remote=" + r.RemoteAddr)
		time.Sleep(time.Second)
		text(w, http.StatusUnauthorized, "Wrong password")
		return
	}
	logEvent("web login succeeded remote=" + r.RemoteAddr)
	setSessionCookie(w, s.sessionToken, sessionCookieAge)
	// Also returned for pages on other instances, which send it as a bearer token.
	writeJSON(w, http.StatusOK, map[string]any{"token": s.sessionToken})
}

func (s *server) passkeyLogin(w http.ResponseWriter, r *http.Request, body []byte) {
	rpID := passkeyRPID(r)
	if rpID == "" {
		text(w, http.StatusBadRequest, passkeysNeedHTTPS())
		return
	}
	if message := s.passkeys.verify(body, rpID, "https://"+strings.ToLower(r.Host)); message != "" {
		logEvent("web passkey login failed error=" + message)
		time.Sleep(time.Second)
		text(w, http.StatusUnauthorized, message)
		return
	}
	logEvent("web passkey login succeeded rpId=" + rpID)
	setSessionCookie(w, s.sessionToken, sessionCookieAge)
	writeJSON(w, http.StatusOK, map[string]any{"token": s.sessionToken})
}

// passkeyRPID is the WebAuthn RP ID when the request came through a proxy on this computer over HTTPS (a loopback
// peer with X-Forwarded-Proto: https): the Host name, which must be a MagicDNS name or publicURL's. Browsers only allow WebAuthn on
// HTTPS with a domain RP ID. Empty otherwise.
func passkeyRPID(r *http.Request) string {
	peer, _, err := net.SplitHostPort(r.RemoteAddr)
	ip := net.ParseIP(peer)
	if err != nil || ip == nil || !ip.IsLoopback() || r.Header.Get("X-Forwarded-Proto") != "https" {
		return ""
	}
	name := strings.ToLower(strings.SplitN(r.Host, ":", 2)[0])
	if !strings.HasSuffix(name, ".ts.net") && !isPublicHost(name) {
		return ""
	}
	return name
}

func passkeysNeedHTTPS() string {
	if address := httpsURL(); address != "" {
		return "Passkeys only work on " + address
	}
	return fmt.Sprintf("Passkeys need HTTPS. Run: tailscale serve --bg --https=443 http://127.0.0.1:%d", port)
}

// setSessionCookie has no Secure flag, since the app is also served over plain HTTP, which Tailscale's WireGuard
// tunnel encrypts.
func setSessionCookie(w http.ResponseWriter, value string, maxAge int) {
	w.Header().Add("Set-Cookie", fmt.Sprintf("%s=%s; Path=/; Max-Age=%d; HttpOnly; SameSite=Strict", sessionCookie, value, maxAge))
}

var backgroundedPattern = regexp.MustCompile(`backgrounded · ([0-9a-f]+)`)

// isValidAgent: which agent a new session uses. Empty means Claude Code.
func isValidAgent(agent string) bool { return agent == "" || agent == "claude" || agent == "opencode" }

// sessionStart is a new session. With a message, the session starts on it; with wait, the answer to a Claude Code
// session has its link too.
type sessionStart struct {
	path, agent, message string
	wait                 bool
}

// spawnSession starts a session in a known project, in a folder directly inside newProjectsRoot, or in the scratch
// folder with an empty path. Claude Code:
// `claude --bg --remote-control <name>`, under Claude Code's own background service, so it outlives this app.
// OpenCode: a session in opencode2's background service, answered with a link to it in OpenCode's web app.
func (s *server) spawnSession(w http.ResponseWriter, start sessionStart, failurePrefix string) {
	agent := start.agent
	path, _, err := projectFolder(start.path)
	if err != nil {
		chatFailure(w, err)
		return
	}
	message := strings.TrimSpace(start.message)
	// Without a message the agent names the session itself, from the first one it gets.
	name := oneLine(message, 60)
	if strings.HasPrefix(name, "-") {
		name = ""
	}
	if agent == "opencode" {
		id, link, err := openCodeSession(path, name, message)
		logEvent(fmt.Sprintf("web spawn opencode path=%s id=%s error=%v", path, id, err))
		if err != nil {
			text(w, http.StatusInternalServerError, failurePrefix+err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": id, "path": path, "url": link})
		return
	}
	args := []string{"--bg", "--remote-control"}
	if name != "" {
		args = append(args, name, "--name", name)
	}
	if message != "" {
		args = append(args, "--", message)
	}
	result := runClaude(args, path)
	logEvent(fmt.Sprintf("web spawn path=%s status=%d output=%s error=%s", path, result.status, result.output, result.errorOutput))
	match := backgroundedPattern.FindStringSubmatch(result.output)
	if result.status != 0 || match == nil {
		text(w, http.StatusInternalServerError, failurePrefix+result.failure("claude --bg"))
		return
	}
	answer := map[string]any{"id": match[1], "path": path}
	if start.wait {
		if link := s.waitForRemoteURL(match[1]); link != "" {
			answer["url"] = link
		}
	}
	writeJSON(w, http.StatusOK, answer)
	go s.refresh()
}

// projectFolder is a known project, a folder directly inside newProjectsRoot, or the scratch folder for an empty
// path; with its name.
func projectFolder(path string) (string, string, error) {
	if path == "" {
		path = scratchFolder()
		// Mkdir (not MkdirAll), so a missing parent is an error rather than created.
		if err := os.Mkdir(path, 0o755); err != nil && !os.IsExist(err) {
			return "", "", &requestError{http.StatusInternalServerError, fmt.Sprintf("Failed to create %s: %v", path, err)}
		}
		return path, filepath.Base(path), nil
	}
	if p, found := findProject(path); found {
		return p.Path, p.displayName(), nil
	}
	if isNewProjectFolder(path) {
		return path, filepath.Base(filepath.Clean(path)), nil
	}
	return "", "", &requestError{http.StatusNotFound, "Unknown project " + path}
}

// makeProjectFolder makes <newProjectsRoot>/<name>. An existing folder is an error unless it's empty.
func makeProjectFolder(name string) (string, error) {
	if !isValidProjectName(name) {
		return "", &requestError{http.StatusBadRequest, projectNameRule}
	}
	directory := filepath.Join(newProjectsRoot(), name)
	if entries, err := os.ReadDir(directory); !os.IsNotExist(err) && (err != nil || len(entries) > 0) {
		return "", &requestError{http.StatusConflict, directory + " already exists"}
	}
	// Mkdir (not MkdirAll), so a missing projects folder is an error rather than created.
	if err := os.Mkdir(directory, 0o755); err != nil && !os.IsExist(err) {
		return "", &requestError{http.StatusInternalServerError, fmt.Sprintf("Failed to create %s: %v", directory, err)}
	}
	logEvent("web created project path=" + directory)
	return directory, nil
}

// sessionFolder is where a new session works: a new project's folder, or projectFolder's.
func sessionFolder(path, name string) (string, error) {
	if name != "" {
		return makeProjectFolder(name)
	}
	folder, _, err := projectFolder(path)
	return folder, err
}

// createProject makes <newProjectsRoot>/<name> and spawns a session in it. An existing folder is an error
// unless it's empty. If the spawn fails the folder is kept, and the error says so, so trying again uses it.
func (s *server) createProject(w http.ResponseWriter, name string, start sessionStart) {
	directory, err := makeProjectFolder(name)
	if err != nil {
		chatFailure(w, err)
		return
	}
	start.path = directory
	s.spawnSession(w, start, fmt.Sprintf("Created %s, but ", directory))
}

func (s *server) stopSession(w http.ResponseWriter, id, agent string) {
	if agent == "opencode" {
		err := stopOpenCodeSession(id)
		logEvent(fmt.Sprintf("web stop opencode id=%s error=%v", id, err))
		if err != nil {
			text(w, http.StatusInternalServerError, "Stopping the OpenCode session failed: "+err.Error())
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": id})
		go s.refresh()
		return
	}
	result := runClaude([]string{"stop", id}, "")
	logEvent(fmt.Sprintf("web stop id=%s status=%d output=%s error=%s", id, result.status, result.output, result.errorOutput))
	if result.status != 0 {
		text(w, http.StatusInternalServerError, result.failure("claude stop"))
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"id": id})
	go s.refresh()
}

func (s *server) eventStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		text(w, http.StatusInternalServerError, "Streaming unsupported")
		return
	}
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	flusher.Flush()
	channel := make(chan []byte, 16)
	s.mu.Lock()
	if len(s.streams) == 0 {
		// The last state may be old, and what was being worked on then says nothing about now. The refresh below
		// sends a new one; a state without `working` would tell clients nothing is at work until then.
		s.lastState = nil
	}
	s.streams[channel] = true
	if s.lastState != nil {
		channel <- sseData(s.lastState)
	}
	s.mu.Unlock()
	defer func() {
		s.mu.Lock()
		delete(s.streams, channel)
		s.mu.Unlock()
	}()
	go s.refresh()
	for {
		select {
		case <-r.Context().Done():
			return
		case message := <-channel:
			if _, err := w.Write(message); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

func sseData(state []byte) []byte { return append(append([]byte("data: "), state...), "\n\n"...) }

// broadcast drops a message for a stream that is too far behind; the next state catches it up.
func (s *server) broadcast(message []byte) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for channel := range s.streams {
		select {
		case channel <- message:
		default:
		}
	}
}

// refresh loads the state and pushes it to streams when it changed. Refreshes don't overlap; one requested
// during a refresh runs right after it.
func (s *server) refresh() {
	s.mu.Lock()
	if s.refreshing {
		s.refreshAgain = true
		s.mu.Unlock()
		return
	}
	s.refreshing = true
	s.mu.Unlock()
	for {
		state := s.loadState()
		s.mu.Lock()
		changed := !bytes.Equal(state, s.lastState)
		s.lastState = state
		again := s.refreshAgain
		s.refreshAgain = false
		if !again {
			s.refreshing = false
		}
		s.mu.Unlock()
		if changed {
			s.broadcast(sseData(state))
		}
		if !again {
			return
		}
	}
}

func (s *server) loadState() []byte {
	projects := []map[string]any{}
	for _, p := range loadProjects(0) {
		projects = append(projects, p.jsonRow())
	}
	host := map[string]any{"name": hostName(), "platform": platformName}
	agents := []string{}
	if claudeInstalled() {
		agents = append(agents, "claude")
	}
	if openCodeInstalled() {
		agents = append(agents, "opencode")
	}
	if s.hermes.available() {
		agents = append(agents, "hermes")
	}
	if s.stupid.available() {
		agents = append(agents, "stupid")
	}
	host["agents"] = agents
	if macs := localWakeMACs(); len(macs) > 0 {
		host["wakeMACs"] = macs
	}
	state := map[string]any{"host": host, "projects": projects}
	result := commandResult{output: "[]"}
	if claudeInstalled() {
		result = runClaude([]string{"agents", "--json"}, "")
	}
	var sessions []map[string]any
	decoder := json.NewDecoder(strings.NewReader(result.output))
	decoder.UseNumber()
	if result.status != 0 || decoder.Decode(&sessions) != nil || sessions == nil {
		state["sessions"] = []any{}
		state["error"] = result.failure("claude agents --json")
		sessions = nil
	} else {
		// Each lookup may run `claude logs`, so they run together: one after another they held up the state by
		// seconds with a few background sessions.
		var lookups sync.WaitGroup
		for _, session := range sessions {
			id, _ := session["id"].(string)
			if session["kind"] == "background" && id != "" {
				var startedAt float64
				if number, ok := session["startedAt"].(json.Number); ok {
					startedAt, _ = number.Float64()
				}
				sessionID, _ := session["sessionId"].(string)
				session["remoteURL"] = nil
				lookups.Add(1)
				go func() {
					defer lookups.Done()
					if remote := s.remoteURL(id, sessionID, startedAt); remote != "" {
						session["remoteURL"] = remote
					}
				}()
			}
		}
		lookups.Wait()
	}
	// OpenCode sessions follow Claude's, and count for keeping awake only while running.
	activeCount := len(sessions) + s.claude.running()
	openCode, err := openCodeSessions()
	if err != nil {
		state["openCodeError"] = "OpenCode: " + err.Error()
	}
	for _, session := range openCode {
		sessions = append(sessions, session)
		if session["status"] == "running" {
			activeCount++
		}
	}
	if sessions == nil {
		sessions = []map[string]any{}
	}
	state["sessions"] = sessions
	state["working"] = s.working(sessions)
	s.mu.Lock()
	s.sessionCount = activeCount
	s.mu.Unlock()
	data, _ := json.Marshal(state)
	return data
}

var remoteURLPattern = regexp.MustCompile(`https://claude\.ai/code/session_[A-Za-z0-9]+`)

// remoteURL finds a background session's claude.ai Remote Control URL in `claude logs`, else in its transcript
// (`claude logs` only keeps recent output, and fails when the daemon's socket is gone). Found URLs are cached for
// good. Misses are rechecked every refresh while a session is new (2 minutes) and still connecting, then every
// 30 seconds.
func (s *server) remoteURL(id, sessionID string, startedAtMillis float64) string {
	s.remoteURLsMu.Lock()
	cached, found := s.remoteURLs[id]
	s.remoteURLsMu.Unlock()
	if cached.url != "" {
		return cached.url
	}
	isNew := startedAtMillis > 0 && float64(time.Now().UnixMilli())-startedAtMillis < 2*60*1000
	if found && !isNew && time.Since(cached.checkedAt) < 30*time.Second {
		return ""
	}
	matches := remoteURLPattern.FindAllString(runClaude([]string{"logs", id}, "").output, -1)
	remote := ""
	if len(matches) > 0 {
		remote = matches[len(matches)-1]
	} else {
		remote = transcriptRemoteURL(sessionID)
	}
	s.remoteURLsMu.Lock()
	s.remoteURLs[id] = remoteURLLookup{remote, time.Now()}
	s.remoteURLsMu.Unlock()
	return remote
}

// isAllowedHost guards against DNS rebinding: IP literals, localhost, Tailscale MagicDNS names (*.ts.net),
// single-label names and publicURL's host cannot be a name an attacker controls.
func isAllowedHost(hostHeader string) bool {
	if strings.HasPrefix(hostHeader, "[") {
		end := strings.Index(hostHeader, "]")
		if end < 0 {
			return false
		}
		ip := net.ParseIP(hostHeader[1:end])
		return ip != nil && ip.To4() == nil
	}
	return isAllowedHostName(strings.SplitN(hostHeader, ":", 2)[0])
}

func isAllowedHostName(host string) bool {
	name := strings.ToLower(host)
	if name == "" {
		return false
	}
	if ip := net.ParseIP(name); ip != nil {
		return true
	}
	return name == "localhost" || strings.HasSuffix(name, ".ts.net") || !strings.Contains(name, ".") || isPublicHost(name)
}

func isPublicHost(name string) bool { return publicURL != "" && name == publicHost() }

// isAllowedOrigin: an Origin of a page served by another instance, http(s) on a host that isAllowedHost accepts,
// so a page on an arbitrary website is refused even before it would need a token.
func isAllowedOrigin(origin string) bool {
	parsed, err := url.Parse(origin)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" ||
		parsed.Path != "" || parsed.RawQuery != "" || parsed.User != nil {
		return false
	}
	return isAllowedHostName(parsed.Hostname())
}

func constantTimeEquals(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}

func text(w http.ResponseWriter, status int, message string) {
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.WriteHeader(status)
	io.WriteString(w, message)
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	data, _ := json.Marshal(value)
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	w.Write(data)
}

func html(w http.ResponseWriter, page []byte) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(http.StatusOK)
	w.Write(page)
}
