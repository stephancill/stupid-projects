package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestClaudeAgents(t *testing.T) {
	c, home := testClaude(t)
	id := sessionID(1)
	writeTranscript(t, home, home, id, 0)
	transcript := c.transcript(id)
	write := func(path, data string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		file, err := os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if _, err := file.WriteString(data); err != nil {
			t.Fatal(err)
		}
	}
	if c.state(id).Agents != nil {
		t.Error("agents of a session without any")
	}
	write(transcript, `{"type":"assistant","message":{"content":[{"type":"tool_use","id":"call","name":"Agent","input":{"description":"Look around"}}]}}`+"\n"+
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"call","content":"Async agent launched"}]}}`+"\n")
	folder := filepath.Join(strings.TrimSuffix(transcript, ".jsonl"), "subagents")
	write(filepath.Join(folder, "agent-a1.meta.json"), `{"description":"Look around","toolUseId":"call"}`)
	write(filepath.Join(folder, "agent-a1.jsonl"),
		`{"type":"user","isSidechain":true,"message":{"content":"Look in x."}}`+"\n"+
			`{"type":"user","isSidechain":true,"isMeta":true,"origin":{"kind":"coordinator"},"message":{"content":"The coordinator sent a message:\nAnd y.\n\nThis is how Claude Code surfaces it."}}`+"\n"+
			`{"type":"assistant","isSidechain":true,"message":{"content":[{"type":"tool_use","id":"c","name":"Read","input":{}}]}}`+"\n"+
			`{"type":"assistant","isSidechain":true,"message":{"content":[{"type":"tool_use","id":"b","name":"SubagentHandback","input":{"message":"Nothing there."}}]}}`+"\n")
	write(filepath.Join(folder, "agent-a0.meta.json"), `{"description":"Earlier","finished":true}`)
	write(filepath.Join(folder, "agent-a0.jsonl"), "")

	agents := c.state(id).Agents
	if len(agents) != 2 || agents[0].Working || agents[1].Working {
		t.Fatalf("in a session that isn't open: %+v", agents)
	}
	session := filepath.Join(home, ".claude", "sessions", "1.json")
	write(session, fmt.Sprintf(`{"sessionId":%q,"startedAt":%d}`, id, time.Now().Add(time.Minute).UnixMilli()))
	if c.hasWorkingAgents(id) {
		t.Error("an agent cut off before the session was opened again counts as working")
	}
	_ = os.Remove(session)
	write(session, fmt.Sprintf(`{"sessionId":%q,"startedAt":%d}`, id, time.Now().Add(-time.Minute).UnixMilli()))
	agents = c.state(id).Agents
	if len(agents) != 2 || agents[0].Title != "Look around" || !agents[0].Working || agents[1].Working {
		t.Fatalf("agents %+v", agents)
	}

	entries, _, err := c.messages(id, "")
	if err != nil {
		t.Fatal(err)
	}
	step := entries[len(entries)-1].Steps[0]
	if step.Agent != agents[0].ID || step.Detail != "" {
		t.Errorf("step %+v", step)
	}

	chat := agents[0].ID
	if !chatIDPattern.MatchString(chat) {
		t.Error("not a chat id", chat)
	}
	if state := c.state(chat); state.Status != "running" || state.Agents != nil {
		t.Errorf("agent's state %+v", state)
	}
	entries, _, err = c.messages(chat, "")
	got := ""
	for _, entry := range entries {
		got += entry.Kind + ":" + entry.Text
		for _, step := range entry.Steps {
			got += step.State
		}
		got += "\n"
	}
	if want := "user:Look in x.\nuser:And y.\nsteps:running\nagent:Nothing there.\n"; err != nil || got != want {
		t.Errorf("got\n%s%v", got, err)
	}
	write(filepath.Join(folder, "agent-a1.jsonl"), `{"type":"user","isSidechain":true,"message":{"content":[{"type":"tool_result","tool_use_id":"c","content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"aGk="}}]}]}}`+"\n")
	entries, _, _ = c.messages(chat, "")
	var image []byte
	for _, entry := range entries {
		for _, file := range entry.Files {
			image, err = c.file(file.ID)
		}
	}
	if string(image) != "hi" || err != nil {
		t.Errorf("image %q %v in %+v", image, err, entries)
	}
	if _, _, err := c.send(chatMessage{id: chat, text: "hi"}); err == nil {
		t.Error("an agent was messaged")
	}
	for _, missing := range []string{id + ":a2", id + ":../a1", sessionID(2) + ":a1", id + ":"} {
		if _, _, err := c.messages(missing, ""); err == nil {
			t.Error("found", missing)
		}
	}

	// A session with working agents isn't closed.
	process := &claudeProcess{id: id, idle: time.AfterFunc(time.Hour, func() {})}
	c.processes[id] = process
	c.closeIdle(process)
	if c.processes[id] != process {
		t.Error("closed with an agent working")
	}
	delete(c.processes, id)
}
