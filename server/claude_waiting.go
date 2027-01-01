package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// A message sent to a session that Claude Code is busy with somewhere else on this computer, such as in a terminal,
// waits here: two programs writing to one transcript lose messages, and Claude Code can't take a message into a
// session another program runs as the user's. Waiting messages are kept in claude-waiting, by session, so a restart
// keeps them. Once the session is idle or closed there, the server moves it here and sends them; move does it now,
// stopping what Claude is doing there.

type claudeWaiting struct {
	ID    string     `json:"id"`
	Text  string     `json:"text"`
	Files []chatFile `json:"files,omitempty"`
	Model string     `json:"model,omitempty"`
	At    int64      `json:"at"` // Unix milliseconds
}

// waitingOrder puts waiting messages after the turn in progress.
const waitingOrder = liveOrder + int64(1)<<40

type claudeWaitingList struct {
	mu       sync.Mutex
	watching map[string]bool
	every    time.Duration // how often a session with waiting messages is looked at
	quit     chan struct{} // closed to stop watching
}

// claudeAgentsCache keeps `claude agents --json` for a moment, since every watched chat asks.
type claudeAgentsCache struct {
	keep   time.Duration
	mu     sync.Mutex
	at     time.Time
	agents []claudeAgent
	err    error
}

func claudeWaitingFile() string { return filepath.Join(dataDirectory(), "claude-waiting") }

// loadClaudeWaiting is every waiting message, by session. The list's lock is held.
func loadClaudeWaiting() (map[string][]claudeWaiting, error) {
	waiting := map[string][]claudeWaiting{}
	data, err := os.ReadFile(claudeWaitingFile())
	if errors.Is(err, os.ErrNotExist) {
		return waiting, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &waiting); err != nil {
		return nil, fmt.Errorf("%s: %w", claudeWaitingFile(), err)
	}
	return waiting, nil
}

// saveClaudeWaiting writes every waiting message. The list's lock is held.
func saveClaudeWaiting(waiting map[string][]claudeWaiting) error {
	if err := os.MkdirAll(dataDirectory(), 0o755); err != nil {
		return err
	}
	data, err := json.Marshal(waiting)
	if err != nil {
		return err
	}
	temporary := claudeWaitingFile() + ".new"
	if err := os.WriteFile(temporary, data, 0o600); err != nil {
		return err
	}
	return os.Rename(temporary, claudeWaitingFile())
}

// changeWaiting applies a change to a session's waiting messages and saves them.
func (c *claudeChats) changeWaiting(id string, change func([]claudeWaiting) []claudeWaiting) error {
	c.waiting.mu.Lock()
	defer c.waiting.mu.Unlock()
	all, err := loadClaudeWaiting()
	if err != nil {
		return err
	}
	if changed := change(all[id]); len(changed) > 0 {
		all[id] = changed
	} else {
		delete(all, id)
	}
	return saveClaudeWaiting(all)
}

func (c *claudeChats) waitingFor(id string) []claudeWaiting {
	c.waiting.mu.Lock()
	defer c.waiting.mu.Unlock()
	all, err := loadClaudeWaiting()
	if err != nil {
		logEvent("claude waiting not read error=" + err.Error())
		return nil
	}
	return all[id]
}

func (w claudeWaiting) entry(n int) chatEntry {
	return chatEntry{ID: w.ID, Order: waitingOrder + int64(n), Kind: "user", Text: w.Text, Files: w.Files, At: w.At}
}

// waitingEntries are the rows of a session's waiting messages.
func (c *claudeChats) waitingEntries(id string) []chatEntry {
	entries := []chatEntry{}
	for n, waiting := range c.waitingFor(id) {
		entries = append(entries, waiting.entry(n))
	}
	return entries
}

// cachedAgents is `claude agents --json`, at most a couple of seconds old.
func (c *claudeChats) cachedAgents() ([]claudeAgent, error) {
	c.agentsCache.mu.Lock()
	defer c.agentsCache.mu.Unlock()
	if time.Since(c.agentsCache.at) > c.agentsCache.keep {
		c.agentsCache.agents, c.agentsCache.err = c.agents()
		c.agentsCache.at = time.Now()
	}
	return c.agentsCache.agents, c.agentsCache.err
}

func (c *claudeChats) forgetAgents() {
	c.agentsCache.mu.Lock()
	c.agentsCache.at = time.Time{}
	c.agentsCache.mu.Unlock()
}

// openElsewhere is the Claude Code that has a session open on this computer other than the one this server runs,
// or nil.
func (c *claudeChats) openElsewhere(id string) (*claudeAgent, error) {
	if id == "" {
		return nil, nil
	}
	c.processMu.Lock()
	own := 0
	if process := c.processes[id]; process != nil {
		own = process.pid
	}
	c.processMu.Unlock()
	agents, err := c.cachedAgents()
	if err != nil {
		return nil, err
	}
	for i := range agents {
		if agents[i].SessionID == id && agents[i].PID != 0 && agents[i].PID != own {
			return &agents[i], nil
		}
	}
	return nil, nil
}

// dropStale ends this server's idle Claude Code for a session that another program has open too: it hasn't seen
// what happened there, so the session is resumed afresh. sendMu is held.
func (c *claudeChats) dropStale(id string) error {
	c.processMu.Lock()
	process := c.processes[id]
	c.processMu.Unlock()
	if process == nil {
		return nil
	}
	c.mu.Lock()
	busy := process.turn != nil && !process.turn.ended
	c.mu.Unlock()
	if busy {
		return nil
	}
	if open, err := c.openElsewhere(id); err != nil || open == nil {
		return err
	}
	logEvent("claude chat open elsewhere too, closing here id=" + id)
	return c.closeHere(id)
}

// elsewhere is where the session is open other than here, for clients, or nil.
func (c *claudeChats) elsewhere(id string) *chatElsewhere {
	open, err := c.openElsewhere(id)
	if err != nil || open == nil {
		return nil
	}
	return &chatElsewhere{Busy: open.Status != "idle"}
}

// shouldWait is whether a message to a session that isn't running here waits: Claude is busy with it elsewhere, or
// earlier messages are waiting.
func (c *claudeChats) shouldWait(id string) (bool, error) {
	if len(c.waitingFor(id)) > 0 {
		return true, nil
	}
	open, err := c.openElsewhere(id)
	if err != nil {
		return false, err
	}
	return open != nil && open.Status != "idle", nil
}

// wait keeps a message until the session is free.
func (c *claudeChats) wait(message chatMessage) (string, chatEntry, error) {
	waiting := claudeWaiting{ID: "wait-" + newUUID(), Text: message.text, Files: message.files, Model: message.model, At: time.Now().UnixMilli()}
	n := 0
	if err := c.changeWaiting(message.id, func(list []claudeWaiting) []claudeWaiting {
		n = len(list)
		return append(list, waiting)
	}); err != nil {
		return message.id, chatEntry{}, err
	}
	logEvent(fmt.Sprintf("claude chat message waits id=%s", message.id))
	c.watchWaiting(message.id)
	c.notify(message.id)
	return message.id, waiting.entry(n), nil
}

// dropWaiting forgets a session's waiting messages, and says whether there were any.
func (c *claudeChats) dropWaiting(id string) bool {
	dropped := false
	if err := c.changeWaiting(id, func(list []claudeWaiting) []claudeWaiting {
		dropped = len(list) > 0
		return nil
	}); err != nil {
		logEvent("claude waiting not saved error=" + err.Error())
	}
	return dropped
}

// resumeWaiting watches the sessions that had messages waiting when the server stopped.
func (c *claudeChats) resumeWaiting() {
	c.waiting.mu.Lock()
	all, err := loadClaudeWaiting()
	c.waiting.mu.Unlock()
	if err != nil {
		logEvent("claude waiting not read error=" + err.Error())
		return
	}
	for id := range all {
		c.watchWaiting(id)
	}
}

// watchWaiting sends a session's waiting messages once Claude isn't busy with it elsewhere.
func (c *claudeChats) watchWaiting(id string) {
	c.waiting.mu.Lock()
	if c.waiting.watching[id] {
		c.waiting.mu.Unlock()
		return
	}
	c.waiting.watching[id] = true
	c.waiting.mu.Unlock()
	go func() {
		for {
			select {
			case <-c.waiting.quit:
				return
			case <-time.After(c.waiting.every):
			}
			c.waiting.mu.Lock()
			all, err := loadClaudeWaiting()
			if err == nil && len(all[id]) == 0 {
				delete(c.waiting.watching, id)
				c.waiting.mu.Unlock()
				return
			}
			c.waiting.mu.Unlock()
			open, err := c.openElsewhere(id)
			if err != nil || open != nil && open.Status != "idle" {
				continue
			}
			c.sendMu.Lock()
			c.sendWaiting(id)
			c.sendMu.Unlock()
		}
	}()
}

// sendWaiting sends a session's waiting messages, moving it here. One that can't be sent is reported, and it and
// the rest are dropped. sendMu is held.
func (c *claudeChats) sendWaiting(id string) {
	for _, waiting := range c.waitingFor(id) {
		_, _, err := c.sendLocked(chatMessage{id: id, text: waiting.Text, files: waiting.Files, model: waiting.Model, takeOver: true})
		logEvent(fmt.Sprintf("claude chat waiting message sent id=%s error=%v", id, err))
		if err != nil {
			c.dropWaiting(id)
			failure := "Your waiting messages couldn't be sent: " + err.Error()
			var failed *requestError
			if errors.As(err, &failed) {
				failure = "Your waiting messages couldn't be sent: " + failed.message
			}
			c.mu.Lock()
			c.turns[id] = &chatTurn{id: newUUID(), ended: true, state: chatState{Status: "idle", Error: failure, Turn: "failed-" + newUUID()}}
			c.mu.Unlock()
			c.notify(id)
			return
		}
		if err := c.changeWaiting(id, func(list []claudeWaiting) []claudeWaiting {
			for i := range list {
				if list[i].ID == waiting.ID {
					return append(list[:i:i], list[i+1:]...)
				}
			}
			return list
		}); err != nil {
			logEvent("claude waiting not saved error=" + err.Error())
		}
	}
	c.notify(id)
}

// move closes the session wherever else it's open on this computer, stopping what Claude is doing there, and sends
// the messages waiting for it.
func (c *claudeChats) move(id string) error {
	if !transcriptIDPattern.MatchString(id) {
		return &requestError{http.StatusBadRequest, "Only a chat, not one of its agents, can be moved"}
	}
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	if c.transcript(id) == "" {
		return &requestError{http.StatusNotFound, "That chat no longer exists"}
	}
	if err := c.dropStale(id); err != nil {
		return err
	}
	err := c.moveHere(id, true)
	c.forgetAgents()
	logEvent(fmt.Sprintf("claude chat moved id=%s error=%v", id, err))
	if err != nil {
		return err
	}
	c.sendWaiting(id)
	return nil
}
