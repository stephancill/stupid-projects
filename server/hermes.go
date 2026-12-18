package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// hermesChats talks to Hermes Agent's API server on this computer, which its gateway runs when
// API_SERVER_ENABLED and API_SERVER_KEY are in Hermes' .env. Turns are Hermes runs, which go on without a client.
type hermesChats struct {
	// endpoint is the API's address and key, or empty when it isn't set up.
	endpoint func() (string, string)

	chatHub
	files diskFiles

	sendMu   sync.Mutex
	listMu   sync.Mutex
	listed   []pastSession
	listedAt time.Time

	saidMu sync.Mutex
	said   map[string]hermesSaid // the last thing said in each session, by id
}

// hermesSaid is a session's last message, as of when the session was last active.
type hermesSaid struct {
	asOf int64
	text string
}

func newHermesChats(endpoint func() (string, string)) *hermesChats {
	return &hermesChats{endpoint: endpoint, chatHub: newChatHub()}
}

// hermesEndpoint reads Hermes' own settings, so its key lives in one place.
func hermesEndpoint() (string, string) {
	home := os.Getenv("HERMES_HOME")
	if home == "" {
		user, _ := os.UserHomeDir()
		home = filepath.Join(user, ".hermes")
	}
	data, err := os.ReadFile(filepath.Join(home, ".env"))
	if err != nil {
		return "", ""
	}
	values := map[string]string{}
	for _, line := range strings.Split(string(data), "\n") {
		name, value, found := strings.Cut(strings.TrimSpace(line), "=")
		if found {
			values[name] = strings.Trim(strings.TrimSpace(value), `"'`)
		}
	}
	if values["API_SERVER_ENABLED"] != "true" || values["API_SERVER_KEY"] == "" {
		return "", ""
	}
	apiPort := values["API_SERVER_PORT"]
	if apiPort == "" {
		apiPort = "8642"
	}
	return "http://127.0.0.1:" + apiPort, values["API_SERVER_KEY"]
}

func (h *hermesChats) available() bool {
	base, _ := h.endpoint()
	return base != ""
}

func (h *hermesChats) open(ctx context.Context, method, path string, body any) (*http.Response, error) {
	base, key := h.endpoint()
	if base == "" {
		return nil, &requestError{http.StatusNotFound, "Hermes isn't set up on this computer"}
	}
	var reader io.Reader
	if body != nil {
		data, _ := json.Marshal(body)
		reader = bytes.NewReader(data)
	}
	request, err := http.NewRequestWithContext(ctx, method, base+path, reader)
	if err != nil {
		return nil, err
	}
	request.Header.Set("Authorization", "Bearer "+key)
	if body != nil {
		request.Header.Set("Content-Type", "application/json")
	}
	response, err := http.DefaultClient.Do(request)
	if err != nil {
		logEvent("hermes unreachable error=" + err.Error())
		return nil, &requestError{http.StatusServiceUnavailable, "Hermes isn't running, or is still starting"}
	}
	if response.StatusCode/100 == 2 {
		return response, nil
	}
	defer response.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(response.Body, 64<<10))
	var failure struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	message := strings.TrimSpace(string(data))
	if json.Unmarshal(data, &failure) == nil && failure.Error.Message != "" {
		message = failure.Error.Message
	}
	logEvent(fmt.Sprintf("hermes %s %s status=%d error=%s", method, path, response.StatusCode, message))
	switch response.StatusCode {
	case http.StatusNotFound:
		message = "That chat no longer exists"
	case http.StatusTooManyRequests:
		message = "Hermes is busy. Try again in a moment."
	case http.StatusUnauthorized, http.StatusForbidden:
		return nil, &requestError{http.StatusBadGateway, "Hermes refused the request"}
	}
	return nil, &requestError{response.StatusCode, message}
}

func (h *hermesChats) call(method, path string, body, value any) error {
	// Hermes can be slow on a small computer.
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	response, err := h.open(ctx, method, path, body)
	if err != nil {
		return err
	}
	defer response.Body.Close()
	data, err := io.ReadAll(io.LimitReader(response.Body, 32<<20))
	if err != nil {
		return err
	}
	return json.Unmarshal(data, value)
}

// hermesSources are where Hermes' conversations come from: its messaging platforms, its API (this server and its
// browser and desktop clients) and its terminals. Scheduled jobs (cron), scripted runs (oneshot) and delegated work
// (kanban) are left out. Each source is asked for separately, since listing every session at once is slow with
// thousands of scheduled runs.
var hermesSources = []string{
	"telegram", "discord", "whatsapp", "whatsapp_cloud", "slack", "signal", "mattermost", "matrix", "email", "sms",
	"bluebubbles", "relay", "webhook", "msgraph_webhook", "api_server", "hermes_browser", "dashboard", "desktop",
	"cli", "tui", "gui", "local",
}

// hermesListPage is the most sessions Hermes lists at once.
const hermesListPage = 200

func (h *hermesChats) history() ([]pastSession, error) {
	h.listMu.Lock()
	defer h.listMu.Unlock()
	if time.Since(h.listedAt) < 5*time.Second {
		return h.listed, nil
	}
	var sessions []pastSession
	seen := map[string]bool{}
	for _, source := range hermesSources {
	pages:
		for offset := 0; ; offset += hermesListPage {
			var list struct {
				Data []struct {
					ID         string   `json:"id"`
					Title      *string  `json:"title"`
					Preview    *string  `json:"preview"`
					StartedAt  float64  `json:"started_at"`
					LastActive *float64 `json:"last_active"`
					Messages   int      `json:"message_count"`
					Internal   bool     `json:"is_internal_child"`
					Pinned     bool     `json:"pinned"`
				} `json:"data"`
			}
			if err := h.call(http.MethodGet, fmt.Sprintf("/api/sessions?limit=%d&offset=%d&source=%s", hermesListPage, offset, source), nil, &list); err != nil {
				return nil, err
			}
			// Pinned sessions come with every page, after it. Hermes' has_more can be wrong, so a full page means more.
			windowed := 0
			for _, s := range list.Data {
				if !s.Pinned {
					windowed++
				}
				if seen[s.ID] || s.Internal || s.Messages == 0 || !chatIDPattern.MatchString(s.ID) {
					continue
				}
				seen[s.ID] = true
				updated := s.StartedAt
				if s.LastActive != nil {
					updated = *s.LastActive
				}
				title, preview := "", ""
				if s.Title != nil {
					title = *s.Title
				}
				if s.Preview != nil {
					preview = *s.Preview
					// Hermes cuts previews short, so the note of a file may not be whole.
					if strings.HasPrefix(preview, "[The user sent an image") {
						preview = "Image"
					} else if strings.HasPrefix(preview, "[The user sent a file") {
						preview = "File"
					}
				}
				sessions = append(sessions, pastSession{
					Agent: "hermes", ID: s.ID, Title: firstNonEmpty(oneLine(title, 100), oneLine(preview, 100), "Hermes"),
					Preview: oneLine(preview, 200), Project: "Hermes", UpdatedAt: int64(updated * 1000),
				})
			}
			if windowed < hermesListPage {
				break pages
			}
		}
	}
	h.listed, h.listedAt = sessions, time.Now()
	return sessions, nil
}

// previews replaces the sessions' previews, which Hermes makes from their first message, with the last thing said
// in each. It asks Hermes only about sessions active since it last asked.
func (h *hermesChats) previews(sessions []pastSession) {
	var wait sync.WaitGroup
	for i := range sessions {
		if sessions[i].Agent != "hermes" {
			continue
		}
		h.saidMu.Lock()
		said, known := h.said[sessions[i].ID]
		h.saidMu.Unlock()
		if known && said.asOf == sessions[i].UpdatedAt {
			sessions[i].Preview = said.text
			continue
		}
		wait.Add(1)
		go func(session *pastSession) {
			defer wait.Done()
			messages, err := h.page(session.ID, 0, 10)
			if err != nil {
				// The first message is better than nothing while Hermes is busy.
				logEvent(fmt.Sprintf("hermes preview failed id=%s error=%v", session.ID, err))
				return
			}
			text, found := hermesLastSaid(messages)
			if !found {
				return
			}
			session.Preview = text
			h.saidMu.Lock()
			if h.said == nil {
				h.said = map[string]hermesSaid{}
			}
			h.said[session.ID] = hermesSaid{asOf: session.UpdatedAt, text: text}
			h.saidMu.Unlock()
		}(&sessions[i])
	}
	wait.Wait()
}

// hermesLastSaid is the last message the user or Hermes wrote, newest first in messages, on one line.
func hermesLastSaid(messages []hermesMessage) (string, bool) {
	sort.Slice(messages, func(i, j int) bool { return messages[i].ID > messages[j].ID })
	for _, message := range messages {
		if message.Kind != nil && (*message.Kind == "hidden" || *message.Kind == "internal_notification" || *message.Kind == "failed_turn") {
			continue
		}
		said := messageText(message.Content)
		switch message.Role {
		case "user":
			said, files := splitUploads(said)
			if said == "" && len(files) > 0 {
				said = "File"
				switch strings.ToLower(filepath.Ext(files[0].Name)) {
				case ".png", ".jpg", ".jpeg", ".gif", ".webp", ".heic":
					said = "Image"
				}
			}
			if said != "" {
				return oneLine(said, 200), true
			}
		case "assistant":
			if said = strings.TrimSpace(hermesMedia.ReplaceAllString(said, "")); said != "" {
				return oneLine(said, 200), true
			}
		}
	}
	return "", false
}

// delete removes a session and its messages from Hermes. One that is working is stopped first.
func (h *hermesChats) delete(id string) error {
	h.mu.Lock()
	run := h.turns[id]
	running := run != nil && !run.ended
	h.mu.Unlock()
	if running {
		return &requestError{http.StatusConflict, "Hermes is working in this chat. Stop it first."}
	}
	var ignored any
	if err := h.call(http.MethodDelete, "/api/sessions/"+url.PathEscape(id), nil, &ignored); err != nil {
		return err
	}
	h.mu.Lock()
	delete(h.turns, id)
	h.mu.Unlock()
	h.listMu.Lock()
	h.listedAt = time.Time{}
	h.listMu.Unlock()
	h.saidMu.Lock()
	delete(h.said, id)
	h.saidMu.Unlock()
	return nil
}

type hermesMessage struct {
	ID         int64           `json:"id"`
	Role       string          `json:"role"`
	Content    json.RawMessage `json:"content"`
	ToolCallID string          `json:"tool_call_id"`
	ToolCalls  json.RawMessage `json:"tool_calls"`
	Timestamp  float64         `json:"timestamp"`
	Kind       *string         `json:"display_kind"`
}

// hermesPage is how many of Hermes' messages, most of them tool calls and their results, are in a page.
const hermesPage = 100

func (h *hermesChats) page(id string, offset, limit int) ([]hermesMessage, error) {
	var list struct {
		Data []hermesMessage `json:"data"`
	}
	err := h.call(http.MethodGet, fmt.Sprintf("/api/sessions/%s/messages?order=latest&inline_images=false&limit=%d&offset=%d", url.PathEscape(id), limit, offset), nil, &list)
	return list.Data, err
}

func (h *hermesChats) messages(id, cursor string) ([]chatEntry, string, error) {
	offset := 0
	if cursor != "" {
		var err error
		if offset, err = strconv.Atoi(cursor); err != nil || offset < 0 {
			return nil, "", &requestError{http.StatusBadRequest, "Invalid cursor"}
		}
	}
	messages, err := h.page(id, offset, hermesPage)
	if err != nil {
		return nil, "", err
	}
	sort.Slice(messages, func(i, j int) bool { return messages[i].ID < messages[j].ID })
	next := ""
	if len(messages) == hermesPage {
		next = strconv.Itoa(offset + hermesPage)
	}
	// The running turn's own messages are in its state.
	h.mu.Lock()
	run := h.turns[id]
	if run != nil && !run.ended {
		kept := messages[:0]
		for _, message := range messages {
			if message.ID <= run.after {
				kept = append(kept, message)
			}
		}
		messages = kept
	}
	h.mu.Unlock()
	return h.entries(messages), next, nil
}

// hermesEntries turns Hermes' messages into rows: what was said, and the tool calls between.
func (h *hermesChats) entries(messages []hermesMessage) []chatEntry {
	results := map[string]string{}
	for _, message := range messages {
		if message.Role == "tool" {
			results[message.ToolCallID] = messageText(message.Content)
		}
	}
	entries := []chatEntry{}
	for _, message := range messages {
		kind := ""
		if message.Kind != nil {
			kind = *message.Kind
		}
		if kind == "hidden" || kind == "internal_notification" {
			continue
		}
		at := int64(message.Timestamp * 1000)
		entry := func(part int64, kind, text string, steps []chatStep) {
			entries = append(entries, chatEntry{ID: fmt.Sprintf("m%d-%d", message.ID, part), Order: message.ID*2 + part, Kind: kind, Text: text, Steps: steps, At: at})
		}
		said := messageText(message.Content)
		switch message.Role {
		case "user":
			said, files := splitUploads(said)
			if said != "" || len(files) > 0 {
				entry(0, "user", said, nil)
				entries[len(entries)-1].Files = files
			}
		case "assistant":
			if said != "" && kind == "failed_turn" {
				entry(0, "notice", said, nil)
			} else if said != "" {
				said, files := h.deliverables(said)
				if said != "" {
					entry(0, "agent", said, nil)
				}
				if len(files) > 0 {
					entries = addFiles(entries, chatEntry{ID: fmt.Sprintf("m%d-f", message.ID), Order: message.ID * 2, At: at}, files...)
				}
			}
			if steps := hermesSteps(message.ToolCalls, results); len(steps) > 0 {
				// Calls with nothing said between are one row.
				if n := len(entries); n > 0 && entries[n-1].Kind == "steps" {
					entries[n-1].Steps = append(entries[n-1].Steps, steps...)
				} else {
					entry(1, "steps", "", steps)
				}
				if files := h.images(message.ToolCalls); len(files) > 0 {
					entries = addFiles(entries, chatEntry{ID: fmt.Sprintf("m%d-i", message.ID), Order: message.ID*2 + 1, At: at}, files...)
				}
			}
		}
	}
	return entries
}

// images are the images tool calls look at.
func (h *hermesChats) images(calls json.RawMessage) []chatFile {
	var files []chatFile
	for _, call := range hermesCalls(calls) {
		for _, value := range call.arguments {
			path, _ := value.(string)
			if uploadImageType(path) == "" {
				continue
			}
			if file, found := h.files.add(strings.TrimPrefix(path, "file://")); found {
				files = append(files, file)
			}
		}
	}
	return files
}

// hermesMedia is how Hermes sends a file with a reply.
var hermesMedia = regexp.MustCompile("[`\"']?MEDIA:\\s*(/[^\\s`\"']+)[`\"']?")

// deliverables takes the files out of a reply.
func (h *hermesChats) deliverables(said string) (string, []chatFile) {
	var files []chatFile
	said = hermesMedia.ReplaceAllStringFunc(said, func(media string) string {
		file, found := h.files.add(hermesMedia.FindStringSubmatch(media)[1])
		if !found {
			return media
		}
		files = append(files, file)
		return ""
	})
	return strings.TrimSpace(said), files
}

func (h *hermesChats) file(id string) ([]byte, error) { return h.files.read(id) }

type hermesCall struct {
	id, callID, name string
	arguments        map[string]any
}

func hermesCalls(calls json.RawMessage) []hermesCall {
	// Older messages hold the list as a string.
	var encoded string
	if json.Unmarshal(calls, &encoded) == nil {
		calls = json.RawMessage(encoded)
	}
	var list []struct {
		ID       string `json:"id"`
		CallID   string `json:"call_id"`
		Function struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		} `json:"function"`
	}
	if json.Unmarshal(calls, &list) != nil {
		return nil
	}
	var found []hermesCall
	for _, call := range list {
		arguments := map[string]any{}
		raw := call.Function.Arguments
		if json.Unmarshal(raw, &encoded) == nil {
			raw = json.RawMessage(encoded)
		}
		_ = json.Unmarshal(raw, &arguments)
		found = append(found, hermesCall{call.ID, call.CallID, call.Function.Name, arguments})
	}
	return found
}

func hermesSteps(calls json.RawMessage, results map[string]string) []chatStep {
	var steps []chatStep
	for _, call := range hermesCalls(calls) {
		result, found := results[call.id]
		if !found {
			result = results[call.callID]
		}
		step := chatStep{Title: hermesToolTitle(call.name, hermesToolSubject(call.arguments)), Detail: hermesResult(result), State: "done"}
		var outcome struct {
			Error    any  `json:"error"`
			ExitCode *int `json:"exit_code"`
		}
		if json.Unmarshal([]byte(result), &outcome) == nil && (outcome.Error != nil && outcome.Error != "" && outcome.Error != false || outcome.ExitCode != nil && *outcome.ExitCode != 0) {
			step.State = "failed"
		}
		steps = append(steps, step)
	}
	return steps
}

// hermesToolSubject is the argument that says most about a call.
func hermesToolSubject(arguments map[string]any) string {
	for _, name := range []string{"command", "query", "path", "file_path", "url", "name", "title", "pattern", "text", "prompt", "action"} {
		if value, ok := arguments[name].(string); ok && value != "" {
			return value
		}
	}
	return ""
}

var hermesToolVerbs = map[string]string{
	"terminal": "Run", "execute_code": "Run code", "read_file": "Read", "write_file": "Write", "patch": "Edit",
	"search_files": "Search for", "web_search": "Search the web for", "web_extract": "Read web page",
	"skill_view": "Load skill", "skills_list": "List skills", "memory": "Update memory", "todo": "Update to-do list",
	"session_search": "Search conversations", "cronjob": "Schedule", "vision_analyze": "Look at image", "delegate_task": "Delegate",
}

func hermesToolTitle(tool, subject string) string {
	verb, found := hermesToolVerbs[tool]
	if !found {
		verb = strings.ReplaceAll(tool, "_", " ")
		if verb != "" {
			verb = strings.ToUpper(verb[:1]) + verb[1:]
		}
	}
	return strings.TrimSpace(verb + " " + oneLine(subject, 100))
}

// hermesResult is a tool's result to read: a command's output rather than the JSON around it.
func hermesResult(result string) string {
	var command struct {
		Output *string `json:"output"`
		Error  any     `json:"error"`
	}
	if json.Unmarshal([]byte(result), &command) == nil && command.Output != nil {
		result = *command.Output
		if failure, _ := command.Error.(string); failure != "" {
			result = strings.TrimSpace(result + "\n" + failure)
		}
	}
	return limitRunes(strings.TrimSpace(result), 2000)
}

func limitRunes(value string, limit int) string {
	if runes := []rune(value); len(runes) > limit {
		return string(runes[:limit]) + "…"
	}
	return value
}

func (h *hermesChats) send(sent chatMessage) (string, chatEntry, error) {
	h.sendMu.Lock()
	defer h.sendMu.Unlock()
	id, message, files := sent.id, sent.text, sent.files
	// A message sent while Hermes works waits for the turn to end. Steering the turn instead would lose the message:
	// Hermes drops it when the turn is stopped or uses no more tools, and never stores it as one.
	h.mu.Lock()
	if current := h.turns[id]; current != nil && !current.ended {
		entry := current.addMessage(message, files)
		current.next = append(current.next, sent)
		h.mu.Unlock()
		h.notify(id)
		return id, entry, nil
	}
	h.mu.Unlock()
	// Hermes' tools open files by path; images it also sees.
	said := message
	for _, file := range files {
		if path, found := uploadPath(file.ID); found {
			message += "\n\n" + uploadNote(file, path)
		}
	}
	message = strings.TrimSpace(message)
	if id == "" {
		var created struct {
			Session struct {
				ID string `json:"id"`
			} `json:"session"`
		}
		if err := h.call(http.MethodPost, "/api/sessions", map[string]any{}, &created); err != nil {
			return "", chatEntry{}, err
		}
		id = created.Session.ID
		if !chatIDPattern.MatchString(id) {
			return "", chatEntry{}, errors.New("Hermes made a chat without an id")
		}
	}
	latest, err := h.page(id, 0, 1)
	if err != nil {
		return id, chatEntry{}, err
	}
	run := &chatTurn{lastSeq: -1, state: chatState{Status: "running"}}
	if len(latest) > 0 {
		run.after = latest[len(latest)-1].ID
	}
	var started struct {
		ID string `json:"run_id"`
	}
	input := any(message)
	if images := uploadedImages(files); len(images) > 0 {
		parts := []any{map[string]any{"type": "text", "text": message}}
		for _, image := range images {
			parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": "data:" + image.kind + ";base64," + base64.StdEncoding.EncodeToString(image.data)}})
		}
		input = []any{map[string]any{"role": "user", "content": parts}}
	}
	if err := h.call(http.MethodPost, "/v1/runs", map[string]any{"input": input, "session_id": id}, &started); err != nil {
		return id, chatEntry{}, err
	}
	if started.ID == "" {
		return id, chatEntry{}, errors.New("Hermes started a turn without an id")
	}
	run.id = started.ID
	run.state.Turn = started.ID
	entry := run.addMessage(said, files)
	h.mu.Lock()
	h.turns[id] = run
	h.mu.Unlock()
	h.notify(id)
	go h.follow(id, run)
	return id, entry, nil
}

// follow reads a run's events until it ends, reconnecting where it left off.
func (h *hermesChats) follow(id string, run *chatTurn) {
	failures := 0
	for {
		ended, read := h.readEvents(id, run)
		if ended {
			return
		}
		if read {
			failures = 0
		}
		var status struct {
			Status string `json:"status"`
			Error  string `json:"error"`
		}
		err := h.call(http.MethodGet, "/v1/runs/"+run.id, nil, &status)
		switch status.Status {
		case "completed", "failed", "cancelled", "interrupted":
			h.end(id, run, status.Status, status.Error)
			return
		}
		if err != nil {
			var failed *requestError
			failures++
			// A restarted gateway has forgotten the run.
			if failures >= 60 || errors.As(err, &failed) && failed.status == http.StatusNotFound {
				h.end(id, run, "interrupted", "")
				return
			}
		}
		time.Sleep(2 * time.Second)
	}
}

type hermesEvent struct {
	Event           string   `json:"event"`
	Seq             *int64   `json:"seq"`
	Delta           string   `json:"delta"`
	Text            string   `json:"text"`
	AlreadyStreamed bool     `json:"already_streamed"`
	Tool            string   `json:"tool"`
	Preview         any      `json:"preview"`
	Failed          any      `json:"error"`
	Output          string   `json:"output"`
	RequestID       string   `json:"request_id"`
	Command         string   `json:"command"`
	Description     string   `json:"description"`
	Choices         []string `json:"choices"`
}

func (h *hermesChats) readEvents(id string, run *chatTurn) (ended, read bool) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	// Hermes sends something every 10 seconds.
	quiet := time.AfterFunc(45*time.Second, cancel)
	defer quiet.Stop()
	path := "/v1/runs/" + run.id + "/events"
	if run.lastSeq >= 0 {
		path += "?last_seq=" + strconv.FormatInt(run.lastSeq, 10)
	}
	response, err := h.open(ctx, http.MethodGet, path, nil)
	if err != nil {
		return false, false
	}
	defer response.Body.Close()
	reader := bufio.NewReaderSize(response.Body, 64<<10)
	for {
		line, err := reader.ReadBytes('\n')
		quiet.Reset(45 * time.Second)
		if data, found := bytes.CutPrefix(line, []byte("data:")); found {
			var event hermesEvent
			if json.Unmarshal(bytes.TrimSpace(data), &event) == nil {
				read = true
				if event.Seq != nil {
					run.lastSeq = *event.Seq
				}
				if status, isEnd := strings.CutPrefix(event.Event, "run."); isEnd && (status == "completed" || status == "failed" || status == "cancelled" || status == "interrupted") {
					failure, _ := event.Failed.(string)
					h.end(id, run, status, failure)
					return true, true
				}
				h.change(id, run, func(run *chatTurn) { run.apply(event) })
			}
		}
		if err != nil {
			return false, read
		}
	}
}

func (r *chatTurn) apply(event hermesEvent) {
	switch event.Event {
	case "message.delta":
		if r.last("agent") == nil {
			if strings.TrimSpace(event.Delta) == "" {
				return
			}
			r.add("agent", "")
		}
		r.last("agent").Text += event.Delta
	case "message.interim":
		if !event.AlreadyStreamed {
			r.add("agent", event.Text)
		}
	case "tool.started":
		if r.last("steps") == nil {
			r.add("steps", "")
		}
		subject, _ := event.Preview.(string)
		steps := &r.last("steps").Steps
		*steps = append(*steps, chatStep{Title: hermesToolTitle(event.Tool, subject), State: "running", tool: event.Tool})
	case "tool.completed":
		for e := len(r.state.Entries) - 1; e >= 0; e-- {
			steps := r.state.Entries[e].Steps
			for i := range steps {
				if steps[i].State == "running" && steps[i].tool == event.Tool {
					steps[i].State = "done"
					if failed, _ := event.Failed.(bool); failed {
						steps[i].State = "failed"
					}
					result, _ := event.Preview.(string)
					steps[i].Detail = hermesResult(result)
					return
				}
			}
		}
	case "approval.request":
		r.state.Status = "waiting"
		r.state.Request = &chatRequest{
			ID: event.RequestID, Title: firstNonEmpty(oneLine(event.Description, 200), "Hermes wants to run a command"),
			Detail: limitRunes(event.Command, 2000), Choices: event.Choices,
		}
	case "approval.responded":
		r.state.Status = "running"
		r.state.Request = nil
	}
}

func (h *hermesChats) end(id string, run *chatTurn, status, failure string) {
	switch status {
	case "failed":
		failure = firstNonEmpty(failure, "Hermes couldn't finish.")
	case "interrupted":
		failure = "Hermes restarted before it finished."
	default:
		failure = ""
	}
	h.finish(id, run, failure)
	h.listMu.Lock()
	h.listedAt = time.Time{}
	h.listMu.Unlock()
	h.sendWaiting(id, run)
}

// sendWaiting starts a turn on the messages sent during the last one.
func (h *hermesChats) sendWaiting(id string, run *chatTurn) {
	h.mu.Lock()
	waiting := run.next
	run.next = nil
	h.mu.Unlock()
	if len(waiting) == 0 {
		return
	}
	together := chatMessage{id: id}
	var texts []string
	for _, message := range waiting {
		if message.text != "" {
			texts = append(texts, message.text)
		}
		together.files = append(together.files, message.files...)
	}
	together.text = strings.Join(texts, "\n\n")
	if _, _, err := h.send(together); err != nil {
		logEvent("hermes waiting message failed error=" + err.Error())
		h.change(id, run, func(run *chatTurn) { run.state.Error = "Your message wasn't sent: " + err.Error() })
	}
}

func (h *hermesChats) running(id string) (*chatTurn, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	run := h.turns[id]
	if run == nil || run.ended {
		return nil, &requestError{http.StatusConflict, "Hermes isn't working on anything here"}
	}
	return run, nil
}

func (h *hermesChats) stop(id string) error {
	run, err := h.running(id)
	if err != nil {
		return err
	}
	return h.call(http.MethodPost, "/v1/runs/"+run.id+"/stop", map[string]any{}, &struct{}{})
}

func (h *hermesChats) answer(id, request, choice string) error {
	run, err := h.running(id)
	if err != nil {
		return err
	}
	body := map[string]any{"choice": choice}
	if request != "" {
		body["request_id"] = request
	}
	return h.call(http.MethodPost, "/v1/runs/"+run.id+"/approval", body, &struct{}{})
}
