package main

import (
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// workingSession is a session busy with a turn, or waiting on the user in one.
type workingSession struct {
	ID     string `json:"id"`     // as in `GET /api/sessions`
	Status string `json:"status"` // running or waiting
	Doing  string `json:"doing"`  // its latest step or words, or empty
}

// working lists the sessions at work: those running elsewhere, from the rows of `claude agents` and OpenCode, and the
// chats running here, which say more.
func (s *server) working(sessions []map[string]any) []workingSession {
	found := []workingSession{}
	places := map[string]int{}
	add := func(session workingSession) {
		if i, known := places[session.ID]; known {
			found[i] = session
			return
		}
		places[session.ID] = len(found)
		found = append(found, session)
	}
	for _, row := range sessions {
		id, _ := row["sessionId"].(string)
		if row["kind"] == "opencode" {
			id, _ = row["id"].(string)
		}
		status := ""
		switch row["status"] {
		case "busy", "running":
			status = "running"
		case "waiting":
			status = "waiting"
		}
		if id == "" || status == "" {
			continue
		}
		session := workingSession{ID: id, Status: status}
		if row["kind"] != "opencode" {
			session.Doing = claudeDoing(s.claude.transcript(id))
		}
		add(session)
	}
	for _, hub := range []*chatHub{&s.claude.chatHub, &s.hermes.chatHub} {
		for _, session := range hub.working() {
			add(session)
		}
	}
	for _, session := range s.stupid.working() {
		add(session)
	}
	return found
}

// working lists the turns in progress, in a fixed order.
func (h *chatHub) working() []workingSession {
	h.mu.Lock()
	defer h.mu.Unlock()
	found := []workingSession{}
	for id, turn := range h.turns {
		if !turn.ended {
			found = append(found, workingSession{ID: id, Status: turn.state.Status, Doing: doing(turn.state.Entries)})
		}
	}
	sort.Slice(found, func(i, j int) bool { return found[i].ID < found[j].ID })
	return found
}

// doing is the latest step or words of the turn that ends the rows, or empty when it has none yet.
func doing(entries []chatEntry) string {
	for i := len(entries) - 1; i >= 0 && entries[i].Kind != "user"; i-- {
		said := entries[i].Text
		if n := len(entries[i].Steps); n > 0 {
			said = entries[i].Steps[n-1].Title
		}
		if said = oneLine(said, 200); said != "" && entries[i].Kind != "notice" {
			return said
		}
	}
	return ""
}

// claudeDoing is what the end of a transcript says its session is doing.
func claudeDoing(path string) string {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return ""
	}
	// A first line that was cut off doesn't parse and is skipped.
	start := max(0, info.Size()-transcriptTail)
	data, err := io.ReadAll(io.NewSectionReader(file, start, info.Size()-start))
	if err != nil {
		return ""
	}
	return doing(claudeEntries(strings.TrimSuffix(filepath.Base(path), ".jsonl"), data, start, &diskFiles{}))
}
