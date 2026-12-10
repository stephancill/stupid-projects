package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// chatAdapter lets a client read and continue one kind of agent's sessions. Ids are the agent's own.
type chatAdapter interface {
	// messages is a page of a session, oldest first, and the cursor of the page before it, or empty.
	messages(id, cursor string) ([]chatEntry, string, error)
	// send starts a turn, or adds to the one running, and returns the session's id and the message's row. An empty
	// id is a new session.
	send(id, message string, files []chatFile) (string, chatEntry, error)
	stop(id string) error
	// answer responds to the request a session is waiting on.
	answer(id, request, choice string) error
	// subscribe signals the channel whenever state(id) changes, until the function it returns is called.
	subscribe(id string) (<-chan struct{}, func())
	state(id string) chatState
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

	tool string
}

// chatState is the turn in progress. Entries are its rows so far, which messages leaves out until it ends; Turn
// changes when one ends, so a client knows to read the messages again.
type chatState struct {
	Status  string       `json:"status"` // idle, running or waiting
	Entries []chatEntry  `json:"entries"`
	Request *chatRequest `json:"request"`
	Error   string       `json:"error,omitempty"`
	Turn    string       `json:"turn"`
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
		sendUpload(w, r)
		return
	}
	query := r.URL.Query()
	var request struct {
		ID      string   `json:"id"`
		Text    string   `json:"text"`
		Files   []string `json:"files"`
		Request string   `json:"request"`
		Choice  string   `json:"choice"`
	}
	id := query.Get("id")
	if r.Method == http.MethodPost {
		if json.Unmarshal(body, &request) != nil {
			text(w, http.StatusBadRequest, "Expected a JSON object")
			return
		}
		id = request.ID
	}
	isNew := r.Method == http.MethodPost && action == "messages" && id == ""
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
	case "POST messages":
		message := strings.TrimSpace(request.Text)
		if (message == "" && len(request.Files) == 0) || len(message) > maxChatMessage || len(request.Files) > maxChatFiles {
			text(w, http.StatusBadRequest, "Expected text or files")
			return
		}
		var files []chatFile
		for _, id := range request.Files {
			path, found := uploadPath(id)
			if !found {
				text(w, http.StatusBadRequest, "A file is missing. Send it again.")
				return
			}
			files = append(files, chatFile{ID: id, Name: filepath.Base(path)})
		}
		started, entry, err := adapter.send(id, message, files)
		logEvent(fmt.Sprintf("chat send agent=%s id=%s error=%v", agent, started, err))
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
	case "POST answer":
		if err := adapter.answer(id, request.Request, request.Choice); err != nil {
			chatFailure(w, err)
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{})
	case "GET events":
		streamChat(w, r, adapter, id)
	default:
		text(w, http.StatusNotFound, "Not found")
	}
}

func chatFailure(w http.ResponseWriter, err error) {
	var failed *resumeError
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
