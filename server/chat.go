package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// chatAdapter lets a client read and continue one kind of agent's sessions. Ids are the agent's own.
type chatAdapter interface {
	// messages is a page of a session, oldest first, and the cursor of the page before it, or empty.
	messages(id, cursor string) ([]chatEntry, string, error)
	// send starts a turn, or adds to the one running or waits for it to end, and returns the session's id and the
	// message's row. An empty id is a new session.
	send(message chatMessage) (string, chatEntry, error)
	stop(id string) error
	// answer responds to the request a session is waiting on.
	answer(id, request, choice string) error
	// subscribe signals the channel whenever state(id) changes, until the function it returns is called.
	subscribe(id string) (<-chan struct{}, func())
	state(id string) chatState
}

// chatDeleter is an adapter whose sessions can be deleted, with their messages, for good.
type chatDeleter interface {
	delete(id string) error
}

// chatRewinder is an adapter whose sessions can be edited or forked at one of the user's messages. Edit drops the
// message and everything after it, stopping a turn in progress, and sends the new one in its place. Fork copies the
// session up to the message into a new one, which is sent the new message; the original isn't touched.
type chatRewinder interface {
	edit(at string, message chatMessage) (string, chatEntry, error)
	fork(at string, message chatMessage) (string, chatEntry, error)
}

// chatMover is an adapter whose sessions can be open in other programs on this computer, which move takes them from,
// stopping what they do there.
type chatMover interface {
	move(id string) error
}

// chatMessage is a message to send.
type chatMessage struct {
	id, text string // an empty id is a new session
	files    []chatFile
	folder   string // where a new session works, for agents that work in folders
	takeOver bool   // stop what a session open elsewhere is doing
	model    string // from this message on, for agents that choose models; empty to leave it
}

// chatEntry is a row of a chat. Order orders rows across pages.
type chatEntry struct {
	ID    string     `json:"id"`
	Order int64      `json:"order"`
	Kind  string     `json:"kind"` // user, agent, steps or notice
	Text  string     `json:"text,omitempty"`
	Steps []chatStep `json:"steps,omitempty"`
	Files []chatFile `json:"files,omitempty"`
	At    int64      `json:"at"` // Unix milliseconds
}

type chatStep struct {
	Title  string `json:"title"`
	Detail string `json:"detail,omitempty"`
	State  string `json:"state"` // running, done or failed
	// Agent is the chat of the agent the step started.
	Agent string `json:"agent,omitempty"`

	tool    string
	pending bool // without a result yet
}

// chatState is the turn in progress. Entries are its rows so far, which messages leaves out until it ends; Turn
// changes when one ends, so a client knows to read the messages again.
type chatState struct {
	Status  string       `json:"status"` // idle, running or waiting
	Entries []chatEntry  `json:"entries"`
	Request *chatRequest `json:"request"`
	Error   string       `json:"error,omitempty"`
	Turn    string       `json:"turn"`
	// Agents are those the session started.
	Agents []chatAgent `json:"agents,omitempty"`
	// Context is how full the model's context is, for agents that tell.
	Context *chatContext `json:"context,omitempty"`
	// Elsewhere is set while another program on this computer has the session open, for agents that tell.
	Elsewhere *chatElsewhere `json:"elsewhere,omitempty"`
}

type chatElsewhere struct {
	Busy bool `json:"busy"`
}

// chatRequest is something the agent may only do with permission.
type chatRequest struct {
	ID      string   `json:"id"`
	Title   string   `json:"title"`
	Detail  string   `json:"detail"`
	Choices []string `json:"choices"`
}

// liveOrder puts a running turn's rows after every stored one.
const liveOrder = int64(1) << 50

var chatIDPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:-]{0,127}$`)

var chatModelPattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.:/@+~\[\]-]{0,199}$`)

const maxChatMessage = 100_000

// chat answers /api/chats/<agent>/<action>.
func (s *server) chat(w http.ResponseWriter, r *http.Request, body []byte) {
	agent, action, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, "/api/chats/"), "/")
	adapter := s.chats[agent]
	if adapter == nil {
		text(w, http.StatusNotFound, "Not found")
		return
	}
	switch r.Method + " " + action {
	case "POST upload":
		receiveUpload(w, r)
		return
	case "GET files":
		sendChatFile(w, r, adapter)
		return
	}
	query := r.URL.Query()
	var request struct {
		ID      string   `json:"id"`
		Text    string   `json:"text"`
		Files   []string `json:"files"`
		Request string   `json:"request"`
		Choice  string   `json:"choice"`
		// For a new session of an agent that works in folders: a project's path, a new project's name, or neither
		// for the scratch folder.
		Path     string `json:"path"`
		Name     string `json:"name"`
		TakeOver bool   `json:"takeOver"`
		Model    string `json:"model"`
		// For edit and fork: the row of the user's message.
		Message string `json:"message"`
	}
	id := query.Get("id")
	if r.Method == http.MethodPost {
		if json.Unmarshal(body, &request) != nil {
			text(w, http.StatusBadRequest, "Expected a JSON object")
			return
		}
		id = request.ID
	}
	isNew := (r.Method == http.MethodPost && action == "messages" || r.Method == http.MethodGet && action == "models") && id == ""
	if !isNew && !chatIDPattern.MatchString(id) {
		text(w, http.StatusBadRequest, "Invalid id")
		return
	}
	switch r.Method + " " + action {
	case "GET messages":
		entries, next, err := adapter.messages(id, query.Get("cursor"))
		if err != nil {
			chatFailure(w, err)
			return
		}
		answer := map[string]any{"entries": entries, "next": nil}
		if next != "" {
			answer["next"] = next
		}
		writeJSON(w, http.StatusOK, answer)
	case "POST messages", "POST edit", "POST fork":
		rewinder, rewinds := adapter.(chatRewinder)
		if action != "messages" && !rewinds {
			text(w, http.StatusNotImplemented, "This agent's chats can't be edited or forked from here")
			return
		}
		if action != "messages" && !chatIDPattern.MatchString(request.Message) {
			text(w, http.StatusBadRequest, "Invalid message")
			return
		}
		message := strings.TrimSpace(request.Text)
		if (message == "" && len(request.Files) == 0) || len(message) > maxChatMessage || len(request.Files) > maxChatFiles {
			text(w, http.StatusBadRequest, "Expected text or files")
			return
		}
		var files []chatFile
		for _, id := range request.Files {
			path, found := uploadPath(id)
			if !found && action != "messages" {
				text(w, http.StatusBadRequest, "This message's files can't be sent again from here.")
				return
			}
			if !found {
				text(w, http.StatusBadRequest, "A file is missing. Send it again.")
				return
			}
			files = append(files, chatFile{ID: id, Name: filepath.Base(path)})
		}
		sending := chatMessage{id: id, text: message, files: files, takeOver: request.TakeOver, model: request.Model}
		if sending.model != "" {
			if _, chooses := adapter.(chatModelChooser); !chooses || !chatModelPattern.MatchString(sending.model) {
				text(w, http.StatusBadRequest, "Invalid model")
				return
			}
		}
		if isNew && agent != "hermes" {
			var err error
			if sending.folder, err = sessionFolder(request.Path, request.Name); err != nil {
				chatFailure(w, err)
				return
			}
		}
		var started string
		var entry chatEntry
		var err error
		switch action {
		case "edit":
			started, entry, err = rewinder.edit(request.Message, sending)
		case "fork":
			started, entry, err = rewinder.fork(request.Message, sending)
		default:
			started, entry, err = adapter.send(sending)
		}
		verb := action
		if verb == "messages" {
			verb = "send"
		}
		logEvent(fmt.Sprintf("chat %s agent=%s id=%s error=%v", verb, agent, started, err))
		if err != nil {
			chatFailure(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"id": started, "entry": entry})
	case "POST stop":
		if err := adapter.stop(id); err != nil {
			chatFailure(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{})
	case "POST delete":
		deleter, deletes := adapter.(chatDeleter)
		if !deletes {
			text(w, http.StatusNotImplemented, "This agent's chats can't be deleted from here")
			return
		}
		err := deleter.delete(id)
		logEvent(fmt.Sprintf("chat delete agent=%s id=%s error=%v", agent, id, err))
		if err != nil {
			chatFailure(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{})
		go s.refresh()
	case "POST move":
		mover, moves := adapter.(chatMover)
		if !moves {
			text(w, http.StatusNotImplemented, "This agent's chats can't be moved")
			return
		}
		if err := mover.move(id); err != nil {
			chatFailure(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{})
	case "POST answer":
		if err := adapter.answer(id, request.Request, request.Choice); err != nil {
			chatFailure(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{})
	case "GET models":
		chooser, chooses := adapter.(chatModelChooser)
		if !chooses {
			text(w, http.StatusNotFound, "Not found")
			return
		}
		models, err := chooser.models(id)
		if err != nil {
			chatFailure(w, err)
			return
		}
		writeJSON(w, http.StatusOK, models)
	case "GET events":
		streamChat(w, r, adapter, id)
	default:
		text(w, http.StatusNotFound, "Not found")
	}
}

func chatFailure(w http.ResponseWriter, err error) {
	var failed *requestError
	if errors.As(err, &failed) {
		text(w, failed.status, failed.message)
		return
	}
	logEvent("chat failed error=" + err.Error())
	text(w, http.StatusBadGateway, err.Error())
}

// streamChat sends a session's state now and whenever it changes, at most a few times a second.
func streamChat(w http.ResponseWriter, r *http.Request, adapter chatAdapter, id string) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		text(w, http.StatusInternalServerError, "Streaming unsupported")
		return
	}
	changes, unsubscribe := adapter.subscribe(id)
	defer unsubscribe()
	w.Header().Set("Content-Type", "text/event-stream")
	w.WriteHeader(http.StatusOK)
	ping := time.NewTicker(15 * time.Second)
	defer ping.Stop()
	for {
		data, _ := json.Marshal(adapter.state(id))
		if _, err := w.Write(sseData(data)); err != nil {
			return
		}
		flusher.Flush()
		for waiting := true; waiting; {
			select {
			case <-r.Context().Done():
				return
			case <-changes:
				waiting = false
			case <-ping.C:
				if _, err := w.Write([]byte(": ping\n\n")); err != nil {
					return
				}
				flusher.Flush()
			}
		}
		select {
		case <-r.Context().Done():
			return
		case <-time.After(250 * time.Millisecond):
		}
	}
}

// chatTurn is a session's latest turn.
type chatTurn struct {
	id      string
	after   int64 // where the stored messages before the turn end
	state   chatState
	ended   bool
	lastSeq int64
	next    []chatMessage // sent during the turn, for the next one
}

func (t *chatTurn) add(kind, text string) chatEntry {
	n := len(t.state.Entries)
	entry := chatEntry{ID: fmt.Sprintf("live-%s-%d", t.id, n), Order: liveOrder + int64(n), Kind: kind, Text: text, At: time.Now().UnixMilli()}
	t.state.Entries = append(t.state.Entries, entry)
	return entry
}

func (t *chatTurn) addMessage(text string, files []chatFile) chatEntry {
	t.add("user", text)
	entry := &t.state.Entries[len(t.state.Entries)-1]
	entry.Files = files
	return *entry
}

// newest is the last row of the kind, wherever it is.
func (t *chatTurn) newest(kind string) *chatEntry {
	for i := len(t.state.Entries) - 1; i >= 0; i-- {
		if t.state.Entries[i].Kind == kind {
			return &t.state.Entries[i]
		}
	}
	return nil
}

// last is the row being added to, when it is of the kind.
func (t *chatTurn) last(kind string) *chatEntry {
	if n := len(t.state.Entries); n > 0 && t.state.Entries[n-1].Kind == kind {
		return &t.state.Entries[n-1]
	}
	return nil
}

// chatHub keeps sessions' turns and tells clients when they change.
type chatHub struct {
	mu          sync.Mutex
	turns       map[string]*chatTurn
	subscribers map[string]map[chan struct{}]bool
}

func newChatHub() chatHub {
	return chatHub{turns: map[string]*chatTurn{}, subscribers: map[string]map[chan struct{}]bool{}}
}

func (h *chatHub) change(id string, turn *chatTurn, apply func(*chatTurn)) {
	h.mu.Lock()
	apply(turn)
	h.mu.Unlock()
	h.notify(id)
}

func (h *chatHub) finish(id string, turn *chatTurn, failure string) {
	h.change(id, turn, func(turn *chatTurn) {
		turn.ended = true
		turn.state.Status = "idle"
		turn.state.Request = nil
		turn.state.Entries = nil
		turn.state.Error = failure
		turn.state.Turn = turn.id + "-ended"
	})
}

func (h *chatHub) notify(id string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for channel := range h.subscribers[id] {
		select {
		case channel <- struct{}{}:
		default:
		}
	}
}

// notifyAll signals every session that is watched.
func (h *chatHub) notifyAll() {
	h.mu.Lock()
	ids := []string{}
	for id := range h.subscribers {
		ids = append(ids, id)
	}
	h.mu.Unlock()
	for _, id := range ids {
		h.notify(id)
	}
}

func (h *chatHub) subscribe(id string) (<-chan struct{}, func()) {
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

func (h *chatHub) state(id string) chatState {
	h.mu.Lock()
	defer h.mu.Unlock()
	turn := h.turns[id]
	if turn == nil {
		return chatState{Status: "idle", Entries: []chatEntry{}}
	}
	// A copy, since the turn goes on changing.
	state := turn.state
	state.Entries = make([]chatEntry, len(turn.state.Entries))
	for i, entry := range turn.state.Entries {
		entry.Steps = append([]chatStep(nil), entry.Steps...)
		state.Entries[i] = entry
	}
	return state
}
