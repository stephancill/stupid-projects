package main

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"net/http"
	"net/url"
	"path"
	"path/filepath"
	"strings"
	"sync"
	"time"
)

// openCodeChats talks to OpenCode's background service. It runs every session, so what a session does elsewhere
// shows here too. A watched session's state is asked for again and again: the service's own event stream may drop
// events.
type openCodeChats struct {
	// call is openCodeCall, starting the service if needed.
	call func(method, path string, body, value any) error
	busy time.Duration
	idle time.Duration

	mu     sync.Mutex
	states map[string]chatState
	wakes  map[string]map[chan struct{}]bool
	sent   map[string][]chatEntry // messages the service hasn't listed yet
	denied map[string]bool        // requests answered, until the service forgets them
	files  diskFiles              // that replies send
}

func newOpenCodeChats() *openCodeChats {
	return &openCodeChats{
		call: func(method, path string, body, value any) error {
			_, err := openCodeCall(true, method, path, body, value)
			return err
		},
		busy: 700 * time.Millisecond, idle: 3 * time.Second,
		states: map[string]chatState{}, wakes: map[string]map[chan struct{}]bool{}, sent: map[string][]chatEntry{}, denied: map[string]bool{},
	}
}

type openCodeFile struct {
	Type string `json:"type"`
	Text string `json:"text"`
	URI  string `json:"uri"`
	Mime string `json:"mime"`
	Name string `json:"name"`
	Data string `json:"data"`
}

type openCodeMessage struct {
	ID   string `json:"id"`
	Type string `json:"type"`
	Time struct {
		Created float64 `json:"created"`
	} `json:"time"`
	Text    string         `json:"text"`
	Files   []openCodeFile `json:"files"`
	Command string         `json:"command"`
	Status  string         `json:"status"`
	Output  struct {
		Output string `json:"output"`
	} `json:"output"`
	Outcome string `json:"outcome"`
	Error   struct {
		Message string `json:"message"`
	} `json:"error"`
	Content []struct {
		Type  string `json:"type"`
		Text  string `json:"text"`
		Name  string `json:"name"`
		State struct {
			Status  string          `json:"status"`
			Input   json.RawMessage `json:"input"`
			Content []openCodeFile  `json:"content"`
			Error   struct {
				Message string `json:"message"`
			} `json:"error"`
		} `json:"state"`
	} `json:"content"`
}

// order puts a message's rows after those of the messages before it.
func (m openCodeMessage) order() int64 { return int64(m.Time.Created) * 64 }

const openCodePage = 60

func (c *openCodeChats) fail(err error) error {
	var status *openCodeStatusError
	if errors.As(err, &status) && status.status == http.StatusNotFound {
		return &requestError{http.StatusNotFound, "That chat no longer exists"}
	}
	logEvent("opencode chat error=" + err.Error())
	return &requestError{http.StatusBadGateway, "OpenCode couldn't be reached. Try again."}
}

func openCodeSessionPath(id string) (string, error) {
	if !openCodeSessionIDPattern.MatchString(id) {
		return "", &requestError{http.StatusBadRequest, "Invalid id"}
	}
	return "/api/session/" + id, nil
}

// page is messages oldest first, and the cursor of the ones before them.
func (c *openCodeChats) page(path, cursor string) ([]openCodeMessage, string, error) {
	query := fmt.Sprintf("?limit=%d", openCodePage)
	if cursor == "" {
		query += "&order=desc"
	} else {
		query += "&cursor=" + url.QueryEscape(cursor)
	}
	var list struct {
		Data   []openCodeMessage `json:"data"`
		Cursor struct {
			Next *string `json:"next"`
		} `json:"cursor"`
	}
	if err := c.call(http.MethodGet, path+"/message"+query, nil, &list); err != nil {
		return nil, "", c.fail(err)
	}
	for i, j := 0, len(list.Data)-1; i < j; i, j = i+1, j-1 {
		list.Data[i], list.Data[j] = list.Data[j], list.Data[i]
	}
	next := ""
	if list.Cursor.Next != nil && len(list.Data) == openCodePage {
		next = *list.Cursor.Next
	}
	return list.Data, next, nil
}

// look is what a session is doing: its newest messages, and where the turn in progress starts in them, or -1.
func (c *openCodeChats) look(id string) ([]openCodeMessage, string, int, error) {
	path, err := openCodeSessionPath(id)
	if err != nil {
		return nil, "", -1, err
	}
	var active struct {
		Data map[string]any `json:"data"`
	}
	if err := c.call(http.MethodGet, "/api/session/active", nil, &active); err != nil {
		return nil, "", -1, c.fail(err)
	}
	messages, next, err := c.page(path, "")
	if err != nil {
		return nil, "", -1, err
	}
	if _, running := active.Data[id]; !running {
		return messages, next, -1, nil
	}
	start := 0
	for i, message := range messages {
		if message.Type == "idle" {
			start = i + 1
		}
	}
	return messages, next, start, nil
}

func (c *openCodeChats) messages(id, cursor string) ([]chatEntry, string, error) {
	path, err := openCodeSessionPath(id)
	if err != nil {
		return nil, "", err
	}
	if cursor != "" {
		messages, next, err := c.page(path, cursor)
		return openCodeEntries(id, messages, &c.files), next, err
	}
	messages, next, start, err := c.look(id)
	if err != nil {
		return nil, "", err
	}
	if start >= 0 {
		messages = messages[:start]
	}
	return openCodeEntries(id, messages, &c.files), next, nil
}

// openCodeEntries turns a session's messages into rows. Files the agent sends with what it says (mediaFiles) are added
// to files.
func openCodeEntries(id string, messages []openCodeMessage, files *diskFiles) []chatEntry {
	entries := []chatEntry{}
	for _, message := range messages {
		part := int64(0)
		row := func(kind, text string) chatEntry {
			entry := chatEntry{ID: fmt.Sprintf("%s-%d", message.ID, part), Order: message.order() + min(part, 63), Kind: kind, Text: text, At: int64(message.Time.Created)}
			part++
			return entry
		}
		add := func(kind, text string) { entries = append(entries, row(kind, text)) }
		steps := func(step chatStep) {
			if n := len(entries); n == 0 || entries[n-1].Kind != "steps" {
				add("steps", "")
			}
			last := &entries[len(entries)-1]
			last.Steps = append(last.Steps, step)
		}
		switch message.Type {
		case "user":
			text, files := splitUploads(message.Text)
			if len(files) == 0 {
				for i, file := range message.Files {
					files = append(files, openCodeChatFile(id, message.ID, "f", i, 0, file))
				}
			}
			if text != "" || len(files) > 0 {
				add("user", text)
				entries[len(entries)-1].Files = files
			}
		case "assistant":
			for i, content := range message.Content {
				switch content.Type {
				case "text":
					if text, sent := mediaFiles(content.Text, files); text != "" || len(sent) > 0 {
						add("agent", text)
						entries[len(entries)-1].Files = sent
					}
				case "tool":
					state := content.State
					step := chatStep{Title: openCodeToolTitle(content.Name, state.Input), State: "running"}
					var said []string
					var files []chatFile
					for j, output := range state.Content {
						if output.Type == "text" {
							said = append(said, output.Text)
						} else if strings.HasPrefix(output.Mime, "image/") && strings.HasPrefix(output.URI, "data:") {
							files = append(files, openCodeChatFile(id, message.ID, "c", i, j, output))
						}
					}
					step.Detail = limitRunes(strings.TrimSpace(strings.Join(said, "\n")), 2000)
					switch state.Status {
					case "completed":
						step.State = "done"
					case "error":
						step.State = "failed"
						step.Detail = firstNonEmpty(state.Error.Message, step.Detail)
					}
					steps(step)
					if len(files) > 0 {
						entries = addFiles(entries, row("agent", ""), files...)
					}
				}
			}
			if message.Error.Message != "" {
				add("notice", oneLine(message.Error.Message, 500))
			}
		case "shell":
			state := "done"
			if message.Status == "running" {
				state = "running"
			}
			steps(chatStep{Title: oneLine("Run "+message.Command, 100), Detail: limitRunes(strings.TrimSpace(message.Output.Output), 2000), State: state})
		case "compaction":
			if message.Status == "completed" {
				add("notice", "Earlier messages summarized")
			}
		case "idle":
			if message.Outcome == "interrupted" {
				// In place of the interrupted step's error.
				if n := len(entries); n > 0 && entries[n-1].Kind == "notice" {
					entries = entries[:n-1]
				}
				add("notice", "Stopped")
			}
		}
	}
	return entries
}

// openCodeChatFile is a file in a message: the jth of its ith content, or its ith file.
func openCodeChatFile(id, message, kind string, i, j int, file openCodeFile) chatFile {
	name := uploadName(path.Base(filepath.ToSlash(file.Name)))
	if file.Name == "" || uploadImageType(name) == "" && strings.HasPrefix(file.Mime, "image/") {
		name = imageName(file.Mime)
	}
	return chatFile{ID: fmt.Sprintf("oc-%s-%s-%s-%d-%d/%s", id, message, kind, i, j, name), Name: name}
}

func (c *openCodeChats) file(id string) ([]byte, error) {
	if strings.HasPrefix(id, "disk-") {
		return c.files.read(id)
	}
	place, _, _ := strings.Cut(id, "/")
	parts := strings.Split(place, "-")
	if len(parts) != 6 || parts[0] != "oc" || !chatIDPattern.MatchString(parts[2]) {
		return nil, errNoFile
	}
	path, err := openCodeSessionPath(parts[1])
	if err != nil {
		return nil, errNoFile
	}
	var i, j int
	if _, err := fmt.Sscan(parts[4], &i); err != nil || i < 0 {
		return nil, errNoFile
	}
	if _, err := fmt.Sscan(parts[5], &j); err != nil || j < 0 {
		return nil, errNoFile
	}
	var found struct {
		Data openCodeMessage `json:"data"`
	}
	if err := c.call(http.MethodGet, path+"/message/"+parts[2], nil, &found); err != nil {
		return nil, errNoFile
	}
	encoded := ""
	switch {
	case parts[3] == "f" && i < len(found.Data.Files):
		encoded = found.Data.Files[i].Data
	case parts[3] == "c" && i < len(found.Data.Content) && j < len(found.Data.Content[i].State.Content):
		_, encoded, _ = strings.Cut(found.Data.Content[i].State.Content[j].URI, ";base64,")
	}
	data, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil || len(data) == 0 {
		return nil, errNoFile
	}
	return data, nil
}

// openCodeToolTitle says what a tool call does.
func openCodeToolTitle(tool string, input json.RawMessage) string {
	arguments := map[string]any{}
	_ = json.Unmarshal(input, &arguments)
	value := func(names ...string) string {
		for _, name := range names {
			if text, ok := arguments[name].(string); ok && text != "" {
				return text
			}
		}
		return ""
	}
	file := filepath.Base(value("filePath", "path", "file"))
	if file == "." {
		file = ""
	}
	title := ""
	switch tool {
	case "bash", "shell":
		if description := value("description"); description != "" {
			return oneLine(description, 100)
		}
		title = "Run " + value("command")
	case "read":
		title = "Read " + file
	case "write":
		title = "Write " + file
	case "edit", "patch", "apply_patch", "multiedit":
		title = "Edit " + file
	case "glob", "grep":
		title = "Search for " + value("pattern")
	case "list":
		title = "List " + file
	case "webfetch":
		title = "Read " + value("url")
	case "websearch":
		title = "Search the web for " + value("query")
	case "task", "subagent":
		title = "Delegate: " + value("description")
	case "skill":
		title = "Use skill " + value("name", "id")
	case "todowrite":
		title = "Update to-do list"
	case "question":
		title = "Ask you"
	default:
		title = strings.ReplaceAll(tool, "_", " ") + " " + value("query", "name", "title", "description")
	}
	return oneLine(title, 100)
}

func (c *openCodeChats) send(message chatMessage) (string, chatEntry, error) {
	id := message.id
	said := message.text
	files := []any{}
	for _, file := range message.files {
		path, found := uploadPath(file.ID)
		if !found {
			continue
		}
		said += "\n\n" + uploadNote(file, path)
		if uploadImageType(file.Name) != "" {
			files = append(files, map[string]any{"uri": (&url.URL{Scheme: "file", Path: filepath.ToSlash("/" + strings.TrimPrefix(path, "/"))}).String(), "name": file.Name})
		}
	}
	var model *openCodeModelRef
	if message.model != "" {
		ref, err := parseOpenCodeModel(message.model)
		if err != nil {
			return id, chatEntry{}, err
		}
		model = &ref
	}
	if id == "" {
		var created struct {
			Data struct {
				ID string `json:"id"`
			} `json:"data"`
		}
		body := map[string]any{"location": map[string]any{"directory": message.folder}}
		if title := oneLine(message.text, 60); title != "" {
			body["title"] = title
		}
		if model != nil {
			body["model"] = model
		}
		if err := c.call(http.MethodPost, "/api/session", body, &created); err != nil {
			return "", chatEntry{}, c.fail(err)
		}
		id = created.Data.ID
	} else if model != nil {
		if err := c.switchModel(id, *model); err != nil {
			return id, chatEntry{}, err
		}
	}
	path, err := openCodeSessionPath(id)
	if err != nil {
		return id, chatEntry{}, err
	}
	// Unchanged, it isn't sent to the model again.
	var ignored any
	if err := c.call(http.MethodPut, "/api/experimental/session/"+id+"/instructions/entries/sending-files", map[string]any{"value": mediaNote}, &ignored); err != nil {
		return id, chatEntry{}, c.fail(err)
	}
	body := map[string]any{"text": strings.TrimSpace(said)}
	if len(files) > 0 {
		body["files"] = files
	}
	var prompted struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := c.call(http.MethodPost, path+"/prompt", body, &prompted); err != nil {
		return id, chatEntry{}, c.fail(err)
	}
	// Its id once it's listed, so the client keeps one row.
	entry := chatEntry{ID: prompted.Data.ID + "-0", Order: time.Now().UnixMilli() * 64, Kind: "user", Text: message.text, Files: message.files, At: time.Now().UnixMilli()}
	c.mu.Lock()
	c.sent[id] = append(c.sent[id], entry)
	if _, found := c.states[id]; !found {
		c.states[id] = chatState{Status: "running", Turn: "running", Entries: []chatEntry{entry}}
	}
	c.mu.Unlock()
	c.wake(id)
	return id, entry, nil
}

func (c *openCodeChats) stop(id string) error {
	path, err := openCodeSessionPath(id)
	if err != nil {
		return err
	}
	var ignored any
	if err := c.call(http.MethodPost, path+"/interrupt", map[string]any{}, &ignored); err != nil {
		return c.fail(err)
	}
	c.wake(id)
	return nil
}

// openCodeForm is questions OpenCode asks. Only choices can be answered here.
type openCodeForm struct {
	ID     string `json:"id"`
	Title  string `json:"title"`
	Fields []struct {
		Key         string `json:"key"`
		Title       string `json:"title"`
		Description string `json:"description"`
		Type        string `json:"type"`
		Options     []struct {
			Value       string `json:"value"`
			Label       string `json:"label"`
			Description string `json:"description"`
		} `json:"options"`
	} `json:"fields"`
}

// request is what a running session waits for, or nil.
func (c *openCodeChats) request(path string) (*chatRequest, error) {
	var permissions struct {
		Data []struct {
			ID        string   `json:"id"`
			Action    string   `json:"action"`
			Resources []string `json:"resources"`
			Message   string   `json:"message"`
		} `json:"data"`
	}
	if err := c.call(http.MethodGet, path+"/permission", nil, &permissions); err != nil {
		return nil, err
	}
	var forms struct {
		Data []openCodeForm `json:"data"`
	}
	if err := c.call(http.MethodGet, path+"/form", nil, &forms); err != nil {
		return nil, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, permission := range permissions.Data {
		if c.denied[permission.ID] {
			continue
		}
		title := "Allow " + permission.Action + "?"
		if permission.Action == "bash" || permission.Action == "shell" {
			title = "Run this command?"
		} else if permission.Action == "edit" {
			title = "Change this file?"
		}
		return &chatRequest{ID: permission.ID, Title: title, Detail: limitRunes(firstNonEmpty(permission.Message, strings.Join(permission.Resources, "\n")), 2000), Choices: []string{"once", "always", "deny"}}, nil
	}
	for _, form := range forms.Data {
		if c.denied[form.ID] {
			continue
		}
		request := &chatRequest{ID: form.ID, Title: form.Title, Choices: []string{}}
		if len(form.Fields) == 1 && len(form.Fields[0].Options) > 0 {
			field := form.Fields[0]
			request.Title = firstNonEmpty(field.Title, form.Title)
			details := []string{}
			if field.Description != "" {
				details = append(details, field.Description)
			}
			for _, option := range field.Options {
				request.Choices = append(request.Choices, option.Label)
				if option.Description != "" {
					details = append(details, option.Label+": "+option.Description)
				}
			}
			request.Detail = strings.Join(details, "\n\n")
		} else {
			request.Detail = "Answer this in OpenCode on " + hostName() + "."
		}
		request.Choices = append(request.Choices, "deny")
		return request, nil
	}
	return nil, nil
}

func (c *openCodeChats) answer(id, request, choice string) error {
	path, err := openCodeSessionPath(id)
	if err != nil {
		return err
	}
	if !chatIDPattern.MatchString(request) {
		return &requestError{http.StatusBadRequest, "Invalid request"}
	}
	var forms struct {
		Data []openCodeForm `json:"data"`
	}
	if err := c.call(http.MethodGet, path+"/form", nil, &forms); err != nil {
		return c.fail(err)
	}
	method, target := http.MethodPost, path+"/permission/"+request+"/reply"
	var body any
	switch choice {
	case "once", "always":
		body = map[string]any{"decision": choice}
	case "deny":
		body = map[string]any{"decision": "reject"}
	}
	for _, form := range forms.Data {
		if form.ID != request {
			continue
		}
		if choice == "deny" {
			method, target, body = http.MethodDelete, path+"/form/"+request, nil
			break
		}
		body = nil
		target = path + "/form/" + request + "/reply"
		if len(form.Fields) == 1 {
			for _, option := range form.Fields[0].Options {
				if option.Label == choice {
					var value any = option.Value
					if form.Fields[0].Type == "multiselect" {
						value = []string{option.Value}
					}
					body = map[string]any{"answer": map[string]any{form.Fields[0].Key: value}}
				}
			}
		}
		if body == nil {
			return &requestError{http.StatusBadRequest, "That isn't one of the choices"}
		}
	}
	if body == nil && method == http.MethodPost {
		return &requestError{http.StatusBadRequest, "That isn't one of the choices"}
	}
	var ignored any
	if err := c.call(method, target, body, &ignored); err != nil {
		return c.fail(err)
	}
	c.mu.Lock()
	c.denied[request] = true
	c.mu.Unlock()
	c.wake(id)
	return nil
}

func (c *openCodeChats) state(id string) chatState {
	c.mu.Lock()
	defer c.mu.Unlock()
	if state, found := c.states[id]; found {
		return state
	}
	return chatState{Status: "idle", Entries: []chatEntry{}}
}

func (c *openCodeChats) wake(id string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for channel := range c.wakes[id] {
		select {
		case channel <- struct{}{}:
		default:
		}
	}
}

func (c *openCodeChats) subscribe(id string) (<-chan struct{}, func()) {
	changes, wake, done := make(chan struct{}, 1), make(chan struct{}, 1), make(chan struct{})
	c.mu.Lock()
	if c.wakes[id] == nil {
		c.wakes[id] = map[chan struct{}]bool{}
	}
	c.wakes[id][wake] = true
	c.mu.Unlock()
	go func() {
		for {
			if c.refresh(id) {
				select {
				case changes <- struct{}{}:
				default:
				}
			}
			wait := c.idle
			if c.state(id).Status != "idle" {
				wait = c.busy
			}
			select {
			case <-done:
				return
			case <-wake:
			case <-time.After(wait):
			}
		}
	}()
	return changes, func() {
		close(done)
		c.mu.Lock()
		defer c.mu.Unlock()
		delete(c.wakes[id], wake)
		if len(c.wakes[id]) == 0 {
			delete(c.wakes, id)
			delete(c.states, id)
		}
	}
}

// refresh asks what a session is doing, and says whether that changed.
func (c *openCodeChats) refresh(id string) bool {
	messages, _, start, err := c.look(id)
	if err != nil {
		return false
	}
	listed := map[string]bool{}
	for _, message := range messages {
		listed[message.ID+"-0"] = true
	}
	c.mu.Lock()
	waiting := []chatEntry{}
	for _, entry := range c.sent[id] {
		// One never listed was dropped, such as by a stop.
		if !listed[entry.ID] && time.Since(time.UnixMilli(entry.At)) < 10*time.Second {
			waiting = append(waiting, entry)
		}
	}
	c.sent[id] = waiting
	if len(waiting) == 0 {
		delete(c.sent, id)
	}
	c.mu.Unlock()

	state := chatState{Status: "idle", Entries: []chatEntry{}}
	if start >= 0 || len(waiting) > 0 {
		state.Status, state.Turn = "running", "running"
		if start >= 0 {
			state.Entries = openCodeEntries(id, messages[start:], &c.files)
		}
		state.Entries = append(state.Entries, waiting...)
		if path, err := openCodeSessionPath(id); err == nil {
			if state.Request, err = c.request(path); err != nil {
				logEvent("opencode requests error=" + err.Error())
			}
		}
		if state.Request != nil {
			state.Status = "waiting"
		}
	} else {
		sum := fnv.New64a()
		for _, message := range messages[max(0, len(messages)-3):] {
			data, _ := json.Marshal(message)
			_, _ = sum.Write(data)
		}
		state.Turn = fmt.Sprintf("read-%x", sum.Sum64())
		if n := len(messages); n > 0 && messages[n-1].Type == "idle" && messages[n-1].Outcome == "failed" {
			state.Error = firstNonEmpty(oneLine(messages[n-1].Error.Message, 500), "OpenCode couldn't finish.")
		}
	}
	after, _ := json.Marshal(state)
	c.mu.Lock()
	defer c.mu.Unlock()
	before, _ := json.Marshal(c.states[id])
	c.states[id] = state
	return string(before) != string(after)
}
