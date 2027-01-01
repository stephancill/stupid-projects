package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
)

// rewindTranscript writes a session of two turns working in folder, and returns its path and the rows' ids of the
// user's messages and the first answer.
func rewindTranscript(t *testing.T, home, id, folder string) (string, []string) {
	t.Helper()
	path := filepath.Join(home, ".claude", "projects", encodeClaudeProjectName(folder), id+".jsonl")
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	head := `"sessionId":"` + id + `","cwd":` + strings.ReplaceAll(`"`+folder+`"`, `\`, `\\`) + `,"timestamp":"2026-12-01T10:00:00Z"`
	lines := []string{
		`{"type":"user",` + head + `,"message":{"role":"user","content":"one"}}`,
		`{"type":"assistant",` + head + `,"message":{"content":[{"type":"tool_use","id":"t1","name":"Agent","input":{}},{"type":"text","text":"1"}]}}`,
		`{"type":"custom-title","customTitle":"Named",` + head + `}`,
		`{"type":"user",` + head + `,"message":{"role":"user","content":"two"}}`,
		`{"type":"assistant",` + head + `,"message":{"content":[{"type":"tool_use","id":"t9","name":"Agent","input":{}},{"type":"text","text":"2"}]}}`,
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	agents := filepath.Join(strings.TrimSuffix(path, ".jsonl"), "subagents")
	if err := os.MkdirAll(agents, 0o755); err != nil {
		t.Fatal(err)
	}
	for agent, tool := range map[string]string{"a1": "t1", "a9": "t9"} {
		_ = os.WriteFile(filepath.Join(agents, "agent-"+agent+".meta.json"), []byte(`{"description":"look","toolUseId":"`+tool+`"}`), 0o600)
		_ = os.WriteFile(filepath.Join(agents, "agent-"+agent+".jsonl"), []byte(`{"type":"user","isSidechain":true,"sessionId":"`+id+`"}`+"\n"), 0o600)
	}
	return path, []string{"l0-0", "l" + strconv.FormatInt(int64(len(lines[0])+len(lines[1])+len(lines[2])+3), 10) + "-0", "l" + strconv.FormatInt(int64(len(lines[0])+1), 10) + "-0"}
}

// recordClaudeArgs keeps the arguments each Claude Code is started with.
func recordClaudeArgs(c *claudeChats) func() [][]string {
	var mu sync.Mutex
	var started [][]string
	run := c.command
	c.command = func(args []string) (*exec.Cmd, error) {
		mu.Lock()
		started = append(started, args)
		mu.Unlock()
		return run(args)
	}
	return func() [][]string {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(started)
	}
}

func TestClaudeEdit(t *testing.T) {
	c, home := testClaude(t)
	started := recordClaudeArgs(c)
	// `claude agents` lists the Claude Code this server runs too.
	c.agents = func() ([]claudeAgent, error) {
		c.processMu.Lock()
		defer c.processMu.Unlock()
		var agents []claudeAgent
		for id := range c.processes {
			agents = append(agents, claudeAgent{SessionID: id, PID: 1, Status: "busy"})
		}
		return agents, nil
	}
	id := "0123abcd-0000-4000-8000-00000000000e"
	path, rows := rewindTranscript(t, home, id, home)
	entries, _, err := c.messages(id, "")
	if err != nil || len(entries) != 6 || entries[3].ID != rows[1] || entries[3].Text != "two" {
		t.Fatalf("%+v %v", entries, err)
	}
	if _, _, err := c.edit(rows[2], chatMessage{id: id, text: "x"}); err == nil || !strings.Contains(err.Error(), "Only your messages") {
		t.Error("an answer was edited", err)
	}
	if _, _, err := c.edit("live-a-0", chatMessage{id: id, text: "x"}); err == nil {
		t.Error("a message not yet written was edited")
	}

	// While Claude works here, which is stopped first.
	if _, _, err := c.send(chatMessage{id: id, text: "hi"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the command", func() bool { return c.state(id).Status == "waiting" })
	edited, entry, err := c.edit(rows[1], chatMessage{id: id, text: "three"})
	if err != nil || edited != id || entry.Text != "three" {
		t.Fatal(edited, entry, err)
	}
	data, _ := os.ReadFile(path)
	if lines := strings.Split(strings.TrimSpace(string(data)), "\n"); len(lines) != 3 || !strings.Contains(lines[1], `"text":"1"`) {
		t.Errorf("transcript after editing:\n%s", data)
	}
	if runs := started(); len(runs) != 2 || !slices.Contains(runs[1], "--resume") || !slices.Contains(runs[1], id) {
		t.Errorf("started %v", runs)
	}
	if state := c.state(id); state.Status != "running" || state.Entries[len(state.Entries)-1].Text != "three" {
		t.Errorf("state %+v", state)
	}
	if _, err := os.Stat(filepath.Join(strings.TrimSuffix(path, ".jsonl"), "subagents", "agent-a9.jsonl")); err != nil {
		t.Error("an agent started in the part cut off was removed")
	}
}

func TestClaudeFork(t *testing.T) {
	c, home := testClaude(t)
	started := recordClaudeArgs(c)
	id := "0123abcd-0000-4000-8000-00000000000f"
	path, rows := rewindTranscript(t, home, id, home)
	before, _ := os.ReadFile(path)
	forked, entry, err := c.fork(rows[1], chatMessage{id: id, text: "three"})
	if err != nil || forked == id || !transcriptIDPattern.MatchString(forked) || entry.Text != "three" {
		t.Fatal(forked, entry, err)
	}
	if after, _ := os.ReadFile(path); string(after) != string(before) {
		t.Error("the original changed")
	}
	copied := c.transcript(forked)
	if filepath.Dir(copied) != filepath.Dir(path) {
		t.Fatal("fork's transcript", copied)
	}
	data, _ := os.ReadFile(copied)
	if text := string(data); strings.Count(text, "\n") != 2 || strings.Contains(text, id) || strings.Count(text, `"sessionId":"`+forked+`"`) != 2 || strings.Contains(text, "custom-title") {
		t.Errorf("fork's transcript:\n%s", data)
	}
	agents := filepath.Join(strings.TrimSuffix(copied, ".jsonl"), "subagents")
	if data, err := os.ReadFile(filepath.Join(agents, "agent-a1.jsonl")); err != nil || !strings.Contains(string(data), forked) {
		t.Error("the agent started before the message wasn't copied", err)
	}
	if _, err := os.Stat(filepath.Join(agents, "agent-a9.meta.json")); err == nil {
		t.Error("the agent started after the message was copied")
	}
	if title := claudeTitles()[forked]; title != "Fork of Named" {
		t.Errorf("title %q", title)
	}
	if runs := started(); len(runs) != 1 || !slices.Contains(runs[0], "--resume") || !slices.Contains(runs[0], forked) {
		t.Errorf("started %v", runs)
	}

	// With nothing before the message, a new session in the same folder.
	empty, _, err := c.fork(rows[0], chatMessage{id: id, text: "again"})
	if err != nil || empty == id || empty == forked {
		t.Fatal(empty, err)
	}
	if runs := started(); len(runs) != 2 || !slices.Contains(runs[1], "--session-id") || !slices.Contains(runs[1], empty) {
		t.Errorf("started %v", runs)
	}
}
