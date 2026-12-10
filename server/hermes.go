package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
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

	mu          sync.Mutex
	runs        map[string]*hermesRun // each session's latest
	subscribers map[string]map[chan struct{}]bool

	listMu   sync.Mutex
	listed   []pastSession
	listedAt time.Time
}

type hermesRun struct {
	id      string
	after   int64 // the last message before the turn
	state   chatState
	ended   bool
	lastSeq int64
}

func newHermesChats(endpoint func() (string, string)) *hermesChats {
	return &hermesChats{endpoint: endpoint, runs: map[string]*hermesRun{}, subscribers: map[string]map[chan struct{}]bool{}}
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
		return nil, &resumeError{http.StatusNotFound, "Hermes isn't set up on this computer"}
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
		return nil, &resumeError{http.StatusServiceUnavailable, "Hermes isn't running, or is still starting"}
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
		return nil, &resumeError{http.StatusBadGateway, "Hermes refused the request"}
	}
	return nil, &resumeError{response.StatusCode, message}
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

// hermesSources are the sessions that are conversations, rather than scheduled jobs.
var hermesSources = []string{"telegram", "api_server", "webhook", "cli"}

func (h *hermesChats) history() ([]pastSession, error) {
	h.listMu.Lock()
	defer h.listMu.Unlock()
	if time.Since(h.listedAt) < 5*time.Second {
		return h.listed, nil
	}
	var sessions []pastSession
	for _, source := range hermesSources {
		var list struct {
			Data []struct {
				ID         string   `json:"id"`
				Title      *string  `json:"title"`
				Preview    *string  `json:"preview"`
				StartedAt  float64  `json:"started_at"`
				LastActive *float64 `json:"last_active"`
				Messages   int      `json:"message_count"`
				Internal   bool     `json:"is_internal_child"`
			} `json:"data"`
		}
		if err := h.call(http.MethodGet, "/api/sessions?limit=200&source="+source, nil, &list); err != nil {
			return nil, err
		}
		for _, s := range list.Data {
			if s.Internal || s.Messages == 0 || !chatIDPattern.MatchString(s.ID) {
				continue
			}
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
	}
	h.listed, h.listedAt = sessions, time.Now()
	return sessions, nil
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
			return nil, "", &resumeError{http.StatusBadRequest, "Invalid cursor"}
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
	run := h.runs[id]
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
	return hermesEntries(messages), next, nil
}

// hermesEntries turns Hermes' messages into rows: what was said, and the tool calls between.
func hermesEntries(messages []hermesMessage) []chatEntry {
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
				entry(0, "agent", said, nil)
			}
			if steps := hermesSteps(message.ToolCalls, results); len(steps) > 0 {
				// Calls with nothing said between are one row.
				if n := len(entries); n > 0 && entries[n-1].Kind == "steps" {
					entries[n-1].Steps = append(entries[n-1].Steps, steps...)
				} else {
					entry(1, "steps", "", steps)
				}
			}
		}
	}
	return entries
}

func hermesSteps(calls json.RawMessage, results map[string]string) []chatStep {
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
	var steps []chatStep
	for _, call := range list {
		arguments := map[string]any{}
		raw := call.Function.Arguments
		if json.Unmarshal(raw, &encoded) == nil {
			raw = json.RawMessage(encoded)
		}
		_ = json.Unmarshal(raw, &arguments)
		result, found := results[call.ID]
		if !found {
			result = results[call.CallID]
		}
		step := chatStep{Title: hermesToolTitle(call.Function.Name, hermesToolSubject(arguments)), Detail: hermesResult(result), State: "done"}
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

func (h *hermesChats) send(id, message string, files []chatFile) (string, chatEntry, error) {
	// Hermes' tools open files by path; images it also sees.
	said := message
	for _, file := range files {
		if path, found := uploadPath(file.ID); found {
			message += "\n\n" + uploadNote(file, path)
		}
	}
	message = strings.TrimSpace(message)
	h.mu.Lock()
	current := h.runs[id]
	running := current != nil && !current.ended
	h.mu.Unlock()
	if running {
		if err := h.call(http.MethodPost, "/v1/runs/"+current.id+"/steer", map[string]any{"input": message}, &struct{}{}); err != nil {
			return id, chatEntry{}, err
		}
		var entry chatEntry
		h.change(id, current, func(run *hermesRun) { entry = run.addMessage(said, files) })
		return id, entry, nil
	}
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
	run := &hermesRun{lastSeq: -1, state: chatState{Status: "running"}}
	if len(latest) > 0 {
		run.after = latest[len(latest)-1].ID
	}
	var started struct {
		ID string `json:"run_id"`
	}
	input := any(message)
	if images := imageURLs(files); len(images) > 0 {
		parts := []any{map[string]any{"type": "text", "text": message}}
		for _, image := range images {
			parts = append(parts, map[string]any{"type": "image_url", "image_url": map[string]any{"url": image}})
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
	h.runs[id] = run
	h.mu.Unlock()
	h.notify(id)
	go h.follow(id, run)
	return id, entry, nil
}

func (r *hermesRun) add(kind, text string) chatEntry {
	n := len(r.state.Entries)
	entry := chatEntry{ID: fmt.Sprintf("live-%s-%d", r.id, n), Order: liveOrder + int64(n), Kind: kind, Text: text, At: time.Now().UnixMilli()}
	r.state.Entries = append(r.state.Entries, entry)
	return entry
}

func (r *hermesRun) addMessage(text string, files []chatFile) chatEntry {
	r.add("user", text)
	entry := &r.state.Entries[len(r.state.Entries)-1]
	entry.Files = files
	return *entry
}

// last is the row being added to, when it is of the kind.
func (r *hermesRun) last(kind string) *chatEntry {
	if n := len(r.state.Entries); n > 0 && r.state.Entries[n-1].Kind == kind {
		return &r.state.Entries[n-1]
	}
	return nil
}

// follow reads a run's events until it ends, reconnecting where it left off.
func (h *hermesChats) follow(id string, run *hermesRun) {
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
			var failed *resumeError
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

func (h *hermesChats) readEvents(id string, run *hermesRun) (ended, read bool) {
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
				h.change(id, run, func(run *hermesRun) { run.apply(event) })
			}
		}
		if err != nil {
			return false, read
		}
	}
}

func (r *hermesRun) apply(event hermesEvent) {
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

func (h *hermesChats) end(id string, run *hermesRun, status, failure string) {
	h.change(id, run, func(run *hermesRun) {
		run.ended = true
		run.state.Status = "idle"
		run.state.Request = nil
		run.state.Entries = nil
		run.state.Turn = run.id + "-ended"
		switch status {
		case "failed":
			run.state.Error = firstNonEmpty(failure, "Hermes couldn't finish.")
		case "interrupted":
			run.state.Error = "Hermes restarted before it finished."
		}
	})
	h.listMu.Lock()
	h.listedAt = time.Time{}
	h.listMu.Unlock()
}

func (h *hermesChats) change(id string, run *hermesRun, apply func(*hermesRun)) {
	h.mu.Lock()
	apply(run)
	h.mu.Unlock()
	h.notify(id)
}

func (h *hermesChats) notify(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for channel := range h.subscribers[id] {
		select {
		case channel <- struct{}{}:
		default:
		}
	}
}

func (h *hermesChats) subscribe(id string) (<-chan struct{}, func()) {
	channel := make(chan struct{}, 1)
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.subscribers[id] == nil {
		h.subscribers[id] = map[chan struct{}]bool{}
	}
	h.subscribers[id][channel] = true
	return channel, func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		delete(h.subscribers[id], channel)
		if len(h.subscribers[id]) == 0 {
			delete(h.subscribers, id)
		}
	}
}

func (h *hermesChats) state(id string) chatState {
	h.mu.Lock()
	defer h.mu.Unlock()
	run := h.runs[id]
	if run == nil {
		return chatState{Status: "idle", Entries: []chatEntry{}}
	}
	// A copy, since the run goes on changing.
	state := run.state
	state.Entries = make([]chatEntry, len(run.state.Entries))
	for i, entry := range run.state.Entries {
		entry.Steps = append([]chatStep(nil), entry.Steps...)
		state.Entries[i] = entry
	}
	return state
}

func (h *hermesChats) running(id string) (*hermesRun, error) {
	h.mu.Lock()
	defer h.mu.Unlock()
	run := h.runs[id]
	if run == nil || run.ended {
		return nil, &resumeError{http.StatusConflict, "Hermes isn't working on anything here"}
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
