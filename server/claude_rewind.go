package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Editing and forking a Claude Code session work on its transcript, which Claude Code reads again when it resumes:
// editing cuts the file where the user's message starts, and forking copies what comes before it into a new
// session's file. Claude Code resumes either as if the later lines had never been written.

// claudeRowPattern is a transcript row's id: the offset of its line, and which of the line's rows it is.
var claudeRowPattern = regexp.MustCompile(`^l(\d+)-\d+$`)

// userMessage is a session's transcript and where the user's message with the row id starts in it.
func (c *claudeChats) userMessage(id, at string) (string, int64, error) {
	if !transcriptIDPattern.MatchString(id) {
		return "", 0, &requestError{http.StatusBadRequest, "Only a chat, not one of its agents, can be edited or forked"}
	}
	path := c.transcript(id)
	if path == "" {
		return "", 0, &requestError{http.StatusNotFound, "That chat no longer exists"}
	}
	notFound := &requestError{http.StatusConflict, "That message is still being sent. Try again once it shows."}
	match := claudeRowPattern.FindStringSubmatch(at)
	if match == nil {
		return "", 0, notFound
	}
	offset, err := strconv.ParseInt(match[1], 10, 64)
	if err != nil {
		return "", 0, notFound
	}
	file, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer file.Close()
	// The line, and the byte before it, which ends the line before.
	start := max(offset-1, 0)
	data, err := io.ReadAll(io.NewSectionReader(file, start, claudeReadLimit))
	if err != nil {
		return "", 0, err
	}
	if offset > 0 {
		if len(data) == 0 || data[0] != '\n' {
			return "", 0, notFound
		}
		data = data[1:]
	}
	if end := bytes.IndexByte(data, '\n'); end >= 0 {
		data = data[:end+1]
	}
	for _, entry := range claudeEntries(id, data, offset, &c.files) {
		if entry.ID == at && entry.Kind == "user" {
			return path, offset, nil
		}
	}
	return "", 0, &requestError{http.StatusBadRequest, "Only your messages can be edited or forked"}
}

// closeHere ends the session's Claude Code here, stopping what it's doing, and waits for it to exit.
func (c *claudeChats) closeHere(id string) error {
	c.processMu.Lock()
	process := c.processes[id]
	c.processMu.Unlock()
	if process == nil {
		return nil
	}
	c.mu.Lock()
	busy := process.turn != nil && !process.turn.ended
	if busy {
		process.stopping = true
		process.requests = nil
	}
	c.mu.Unlock()
	if busy {
		_ = process.write(map[string]any{"type": "control_request", "request_id": newUUID(), "request": map[string]any{"subtype": "interrupt"}})
	}
	c.forget(process)
	process.idle.Stop()
	_ = process.stdin.Close()
	select {
	case <-process.done:
		return nil
	case <-time.After(20 * time.Second):
	}
	logEvent("claude chat didn't close id=" + id)
	process.kill()
	select {
	case <-process.done:
		return nil
	case <-time.After(5 * time.Second):
		return &requestError{http.StatusConflict, "Claude didn't stop. Try again."}
	}
}

// edit cuts the session at the user's message and sends the new one in its place. Agents started in the part cut off
// stay in the session's list, and what Claude changed there isn't undone.
func (c *claudeChats) edit(at string, message chatMessage) (string, chatEntry, error) {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	path, offset, err := c.userMessage(message.id, at)
	if err != nil {
		return message.id, chatEntry{}, err
	}
	// Its own Claude Code here would count as open somewhere else.
	if err := c.closeHere(message.id); err != nil {
		return message.id, chatEntry{}, err
	}
	if err := c.moveHere(message.id, message.takeOver); err != nil {
		return message.id, chatEntry{}, err
	}
	if err := os.Truncate(path, offset); err != nil {
		return message.id, chatEntry{}, err
	}
	// They came after the message.
	c.dropWaiting(message.id)
	c.dropImages(message.id)
	return c.sendLocked(message)
}

// fork copies the session up to the user's message, with the agents started by then, into a new session in the
// same folder, and sends it the new message. With nothing before the message, the new session starts empty.
func (c *claudeChats) fork(at string, message chatMessage) (string, chatEntry, error) {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	original := message.id
	path, offset, err := c.userMessage(original, at)
	if err != nil {
		return original, chatEntry{}, err
	}
	folder := claudeFolderOf(path)
	if info, err := os.Stat(folder); folder == "" || err != nil || !info.IsDir() {
		return original, chatEntry{}, &requestError{http.StatusConflict, "The folder this chat works in no longer exists."}
	}
	file, err := os.Open(path)
	if err != nil {
		return original, chatEntry{}, err
	}
	kept := make([]byte, offset)
	_, err = io.ReadFull(file, kept)
	file.Close()
	if err != nil {
		return original, chatEntry{}, err
	}
	message.id, message.folder = "", folder
	if len(claudeEntries(original, kept, 0, &c.files)) == 0 {
		return c.sendLocked(message)
	}

	forked := newUUID()
	copied := bytes.Buffer{}
	for _, line := range bytes.SplitAfter(kept, []byte("\n")) {
		// The fork is titled below; a title given in Claude Code would win.
		if !bytes.Contains(line, []byte(`"type":"custom-title"`)) {
			copied.Write(line)
		}
	}
	target := filepath.Join(filepath.Dir(path), forked+".jsonl")
	if err := writeNewFile(target, renameClaudeSession(copied.Bytes(), original, forked)); err != nil {
		return original, chatEntry{}, err
	}
	if err := copyClaudeAgents(path, target, kept, original, forked); err != nil {
		return original, chatEntry{}, err
	}
	details := parseTranscript(path)
	if title := firstNonEmpty(details.custom, claudeTitles()[original], details.title); title != "" {
		if err := saveClaudeTitle(forked, oneLine("Fork of "+title, 100)); err != nil {
			logEvent(fmt.Sprintf("claude fork title not saved id=%s error=%s", forked, err.Error()))
		}
	}
	c.processMu.Lock()
	c.paths[forked] = target
	c.processMu.Unlock()
	message.id = forked
	return c.sendLocked(message)
}

// renameClaudeSession gives a transcript's lines another session's id.
func renameClaudeSession(data []byte, from, to string) []byte {
	return bytes.ReplaceAll(data, []byte(`"sessionId":"`+from+`"`), []byte(`"sessionId":"`+to+`"`))
}

// copyClaudeAgents copies the agents started in the kept part of a session's transcript to the fork's.
func copyClaudeAgents(from, to string, kept []byte, original, forked string) error {
	agents := filepath.Join(strings.TrimSuffix(from, ".jsonl"), "subagents")
	found, _ := filepath.Glob(filepath.Join(agents, "agent-*.meta.json"))
	for _, meta := range found {
		data, err := os.ReadFile(meta)
		if err != nil {
			return err
		}
		var started struct {
			ToolUseID string `json:"toolUseId"`
		}
		if json.Unmarshal(data, &started) != nil || started.ToolUseID == "" || !bytes.Contains(kept, []byte(`"id":"`+started.ToolUseID+`"`)) {
			continue
		}
		copies := filepath.Join(strings.TrimSuffix(to, ".jsonl"), "subagents")
		if err := os.MkdirAll(copies, 0o700); err != nil {
			return err
		}
		transcript := strings.TrimSuffix(meta, ".meta.json") + ".jsonl"
		for _, source := range []string{meta, transcript} {
			content, err := os.ReadFile(source)
			if err != nil {
				return err
			}
			if err := writeNewFile(filepath.Join(copies, filepath.Base(source)), renameClaudeSession(content, original, forked)); err != nil {
				return err
			}
		}
	}
	return nil
}

func writeNewFile(path string, data []byte) error {
	file, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = file.Write(data)
	if closed := file.Close(); err == nil {
		err = closed
	}
	return err
}
