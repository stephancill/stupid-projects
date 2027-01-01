package main

import (
	"strings"
	"sync"
	"testing"
	"time"
)

// elsewhereClaude has another program hold the session, as `claude agents` reports it, until it's closed.
type elsewhereClaude struct {
	mu     sync.Mutex
	status string // of the session elsewhere, or empty once closed
	closed int
}

func (e *elsewhereClaude) set(status string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.status = status
}

func (e *elsewhereClaude) closings() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.closed
}

func watchElsewhere(t *testing.T, c *claudeChats, id, status string) *elsewhereClaude {
	e := &elsewhereClaude{status: status}
	c.waiting.every = 10 * time.Millisecond
	c.agentsCache.keep = 0
	c.agents = func() ([]claudeAgent, error) {
		e.mu.Lock()
		defer e.mu.Unlock()
		agents := []claudeAgent{{PID: 1, Kind: "interactive", SessionID: "another", Status: "busy"}}
		if e.status != "" {
			agents = append(agents, claudeAgent{PID: 2, Kind: "interactive", SessionID: id, Status: e.status})
		}
		return agents, nil
	}
	c.close = func(agent claudeAgent) error {
		if agent.PID != 2 {
			t.Error("closed another session")
		}
		e.mu.Lock()
		defer e.mu.Unlock()
		e.status = ""
		e.closed++
		return nil
	}
	return e
}

func TestClaudeWaitsWhileBusyElsewhere(t *testing.T) {
	c, home := testClaude(t)
	id := sessionID(1)
	writeTranscript(t, home, home, id, 0)
	elsewhere := watchElsewhere(t, c, id, "busy")

	_, first, err := c.send(chatMessage{id: id, text: "one"})
	if err != nil || !strings.HasPrefix(first.ID, "wait-") || first.Text != "one" || elsewhere.closings() != 0 {
		t.Fatal(first, err)
	}
	if _, second, err := c.send(chatMessage{id: id, text: "two"}); err != nil || second.Order <= first.Order {
		t.Fatal(second, err)
	}
	state := c.state(id)
	if state.Status != "idle" || len(state.Entries) != 2 || state.Entries[1].Text != "two" || state.Elsewhere == nil || !state.Elsewhere.Busy {
		t.Errorf("state %+v", state)
	}
	// Kept across a restart.
	if again := newClaudeChats(); len(again.waitingFor(id)) != 2 {
		t.Error("not saved")
	}

	elsewhere.set("idle")
	waitFor(t, "the messages to be sent", func() bool { return len(c.waitingFor(id)) == 0 })
	state = c.state(id)
	var texts []string
	for _, entry := range state.Entries {
		if entry.Kind == "user" {
			texts = append(texts, entry.Text)
		}
	}
	if elsewhere.closings() != 1 || state.Status == "idle" || strings.Join(texts, " ") != "one two" || state.Elsewhere != nil {
		t.Errorf("after sending: closed %d, %+v", elsewhere.closings(), state)
	}
}

func TestClaudeMoveAndStopWhileWaiting(t *testing.T) {
	c, home := testClaude(t)
	id := sessionID(2)
	writeTranscript(t, home, home, id, 0)
	elsewhere := watchElsewhere(t, c, id, "busy")
	c.waiting.every = time.Hour

	if _, _, err := c.send(chatMessage{id: id, text: "one"}); err != nil {
		t.Fatal(err)
	}
	if err := c.stop(id); err != nil || len(c.waitingFor(id)) != 0 || len(c.state(id).Entries) != 0 {
		t.Error("stopping kept the waiting message", err)
	}
	if elsewhere.closings() != 0 {
		t.Error("stopping closed the session elsewhere")
	}

	if _, _, err := c.send(chatMessage{id: id, text: "two"}); err != nil {
		t.Fatal(err)
	}
	if err := c.move(id); err != nil || elsewhere.closings() != 1 || len(c.waitingFor(id)) != 0 {
		t.Fatal(err, elsewhere.closings())
	}
	if state := c.state(id); state.Status == "idle" || state.Entries[0].Text != "two" {
		t.Errorf("after moving: %+v", state)
	}
	if c.move(sessionID(3)) == nil {
		t.Error("moved a missing session")
	}
}

func TestClaudeClosesItsOwnWhenOpenElsewhereToo(t *testing.T) {
	c, home := testClaude(t)
	id := sessionID(4)
	writeTranscript(t, home, home, id, 0)
	elsewhere := watchElsewhere(t, c, id, "")
	c.waiting.every = time.Hour
	if _, _, err := c.send(chatMessage{id: id, text: "please fail"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the turn to end", func() bool { return c.state(id).Status == "idle" })
	c.processMu.Lock()
	own := c.processes[id]
	c.processMu.Unlock()
	if own == nil || c.state(id).Elsewhere != nil {
		t.Fatal("its own Claude Code counted as elsewhere")
	}

	// Then it's opened in a terminal, which works on it.
	elsewhere.set("busy")
	if state := c.state(id); state.Elsewhere == nil || !state.Elsewhere.Busy {
		t.Errorf("not open elsewhere: %+v", state)
	}
	_, entry, err := c.send(chatMessage{id: id, text: "hi"})
	if err != nil || !strings.HasPrefix(entry.ID, "wait-") {
		t.Fatal(entry, err)
	}
	select {
	case <-own.done:
	case <-time.After(5 * time.Second):
		t.Error("its own Claude Code, which hasn't seen the terminal's turns, is still running")
	}
	if elsewhere.closings() != 0 {
		t.Error("closed the terminal's")
	}
}
