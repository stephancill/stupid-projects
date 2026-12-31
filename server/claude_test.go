package main

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestMain also serves as `claude --print` for the tests that run it.
func TestMain(m *testing.M) {
	if os.Getenv("FAKE_CLAUDE") == "1" {
		fakeClaude()
		return
	}
	os.Exit(m.Run())
}

func fakeClaude() {
	say := func(line string) { fmt.Println(line) }
	say("a login shell's greeting")
	input := bufio.NewScanner(os.Stdin)
	for input.Scan() {
		line := input.Text()
		switch {
		case strings.Contains(line, `"subtype":"initialize"`):
			var request struct {
				ID string `json:"request_id"`
			}
			_ = json.Unmarshal([]byte(line), &request)
			say(`{"type":"control_response","response":{"subtype":"success","request_id":"` + request.ID + `","response":{"models":[{"value":"default","resolvedModel":"claude-opus-5-5","displayName":"Default (recommended)","description":"Opus 5.5"},{"value":"opus","resolvedModel":"claude-opus-5-5","displayName":"Opus 5.5"},{"value":"haiku","resolvedModel":"claude-haiku-5-5","displayName":"Haiku 5.5"}]}}}`)
		case strings.Contains(line, `"subtype":"get_context_usage"`):
			say(`{"type":"control_response","response":{"subtype":"success","request_id":"ask","response":{"totalTokens":9,"maxTokens":200000}}}`)
		case strings.Contains(line, `"subtype":"remote_control"`):
			var request struct {
				ID string `json:"request_id"`
			}
			_ = json.Unmarshal([]byte(line), &request)
			say(`{"type":"control_response","response":{"subtype":"success","request_id":"` + request.ID + `","response":{"session_url":"https://claude.ai/code/session_new","keeps_session_on_exit":true}}}`)
		case strings.Contains(line, `"subtype":"set_model"`):
			var request struct {
				Request struct {
					Model string `json:"model"`
				} `json:"request"`
			}
			_ = json.Unmarshal([]byte(line), &request)
			say(`{"type":"assistant","message":{"content":[{"type":"text","text":"now ` + request.Request.Model + `"}]}}`)
		case strings.Contains(line, `"interrupt"`):
			say(`{"type":"result","subtype":"error_during_execution","is_error":true}`)
		case strings.Contains(line, "please crash"):
			fmt.Fprintln(os.Stderr, "it broke")
			os.Exit(3)
		case strings.Contains(line, "please fail"):
			say(`{"type":"result","subtype":"success","is_error":true,"result":"no credit"}`)
		case strings.Contains(line, "please attach "):
			_, path, _ := strings.Cut(line, "please attach ")
			path, _, _ = strings.Cut(path, `"`)
			say(`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"Here"}}}`)
			say(`{"type":"assistant","message":{"content":[{"type":"text","text":"Here.\nMEDIA:` + path + `"}]}}`)
			say(`{"type":"assistant","message":{"content":[{"type":"text","text":"MEDIA:` + path + `"}]}}`)
		case strings.Contains(line, "please wait"):
			say(`{"type":"assistant","message":{"content":[{"type":"text","text":"waiting"}]}}`)
		case strings.Contains(line, `"type":"user"`):
			say(`{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"Let me"}}}`)
			say(`{"type":"assistant","message":{"content":[{"type":"text","text":"Let me look."}]}}`)
			say(`{"type":"stream_event","parent_tool_use_id":"x","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"a subagent"}}}`)
			say(`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"Bash","input":{"command":"rm x"}}]}}`)
			say(`{"type":"control_request","request_id":"r1","request":{"subtype":"can_use_tool","tool_name":"Bash","input":{"command":"rm x"},"tool_use_id":"t1","permission_suggestions":[{"type":"addRules","rules":[],"destination":"localSettings"},{"type":"setMode","mode":"acceptEdits"}]}}`)
		case strings.Contains(line, `"request_id":"r1"`):
			say(`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"text","text":"gone"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"cG5n"}}],"is_error":false}]}}`)
			say(`{"type":"control_request","request_id":"r2","request":{"subtype":"can_use_tool","tool_name":"AskUserQuestion","input":{"questions":[{"question":"Color?","options":[{"label":"Red"},{"label":"Blue"}]},{"question":"Size?","options":[{"label":"Big"}]}]}}}`)
		case strings.Contains(line, `"request_id":"r2"`):
			answer, _ := json.Marshal(line)
			say(`{"type":"assistant","message":{"content":[{"type":"text","text":` + string(answer) + `}]}}`)
			say(`{"type":"result","subtype":"success","is_error":false}`)
		}
	}
}

func testClaude(t *testing.T) (*claudeChats, string) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("APPDATA", home)
	t.Setenv("STUPID_PROJECTS_UPLOADS", filepath.Join(home, "uploads"))
	c := newClaudeChats()
	c.agents = func() ([]claudeAgent, error) { return nil, nil }
	c.command = func([]string) (*exec.Cmd, error) {
		command := exec.Command(os.Args[0])
		command.Env = append(os.Environ(), "FAKE_CLAUDE=1")
		return command, nil
	}
	t.Cleanup(func() {
		for _, process := range c.processes {
			_ = process.stdin.Close()
		}
		waitFor(t, "Claude to end", func() bool {
			c.processMu.Lock()
			defer c.processMu.Unlock()
			return len(c.processes) == 0
		})
	})
	return c, home
}

func TestClaudeTurn(t *testing.T) {
	c, home := testClaude(t)
	id, entry, err := c.send(chatMessage{text: "hi", folder: home})
	if err != nil || !transcriptIDPattern.MatchString(id) || entry.Text != "hi" || !isOwnClaudeChat(id) {
		t.Fatal(id, entry, err)
	}
	if entries, _, err := c.messages(id, ""); err != nil || len(entries) != 0 {
		t.Error("before its transcript is written", entries, err)
	}
	waitFor(t, "the command", func() bool { return c.state(id).Status == "waiting" })
	state := c.state(id)
	if len(state.Entries) != 3 || state.Entries[1].Text != "Let me look." || state.Entries[2].Steps[0].Title != "Run rm x" {
		t.Errorf("rows %+v", state.Entries)
	}
	if state.Request.Title != "Run this command?" || state.Request.Detail != "rm x" || strings.Join(state.Request.Choices, " ") != "once session deny" {
		t.Errorf("request %+v", state.Request)
	}
	if c.answer(id, "r1", "always") == nil || c.answer(id, "other", "once") == nil {
		t.Error("a wrong answer was accepted")
	}
	if err := c.answer(id, "r1", "session"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "a question", func() bool { r := c.state(id).Request; return r != nil && r.Title == "Color?" })
	if step := c.state(id).Entries[2].Steps[0]; step.State != "done" || step.Detail != "gone" {
		t.Errorf("step %+v", step)
	}
	shown := c.state(id).Entries[3]
	if shown.Kind != "agent" || len(shown.Files) != 1 {
		t.Fatalf("image %+v", shown)
	}
	if data, err := c.file(shown.Files[0].ID); err != nil || string(data) != "png" {
		t.Error(string(data), err)
	}
	if err := c.answer(id, c.state(id).Request.ID, "Blue"); err != nil {
		t.Fatal(err)
	}
	if request := c.state(id).Request; request == nil || request.Title != "Size?" {
		t.Fatalf("second question %+v", request)
	}
	if err := c.answer(id, c.state(id).Request.ID, "Big"); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the end", func() bool { return c.state(id).Status == "idle" })
	if state := c.state(id); state.Error != "" || len(state.Entries) != 0 {
		t.Errorf("after the end %+v", state)
	}
}

func TestClaudeRemoteControl(t *testing.T) {
	c, home := testClaude(t)
	id, _, err := c.send(chatMessage{text: "please wait", folder: home})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "its link", func() bool { return transcriptRemoteURL(id) == "https://claude.ai/code/session_new" })

	// Run again, it goes on in the same claude.ai session.
	var written strings.Builder
	process := &claudeProcess{id: id, stdin: nopWriteCloser{&written}}
	c.connectRemote(process, home)
	var line struct {
		Request map[string]any `json:"request"`
	}
	if err := json.Unmarshal([]byte(written.String()), &line); err != nil {
		t.Fatal(err)
	}
	if line.Request["reattach_session_id"] != "session_new" || line.Request["keep_session_on_exit"] != true || line.Request["name"] != nil {
		t.Errorf("request %v", line.Request)
	}
}

type nopWriteCloser struct{ io.Writer }

func (nopWriteCloser) Close() error { return nil }

func TestClaudeEndings(t *testing.T) {
	c, home := testClaude(t)
	id, _, err := c.send(chatMessage{text: "please fail", folder: home})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the failure", func() bool { return c.state(id).Error == "no credit" })

	// The same process takes the next message.
	if _, _, err := c.send(chatMessage{id: id, text: "please wait"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "work", func() bool { return len(c.state(id).Entries) == 2 })
	if c.running() != 1 {
		t.Error("not counted as running")
	}
	if err := c.stop(id); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the stop", func() bool { return c.state(id).Status == "idle" })
	if state := c.state(id); state.Error != "" {
		t.Error("stopping is an error:", state.Error)
	}

	if _, _, err := c.send(chatMessage{id: id, text: "please crash"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the crash", func() bool { return c.state(id).Error == "it broke" })
	if c.stop(id) == nil {
		t.Error("stopped what isn't running")
	}
}

func TestClaudeMovesHere(t *testing.T) {
	c, home := testClaude(t)
	id := sessionID(1)
	writeTranscript(t, home, home, id, 0)
	closed := 0
	c.agents = func() ([]claudeAgent, error) {
		if closed > 0 {
			return nil, nil
		}
		return []claudeAgent{{PID: 1, Kind: "interactive", SessionID: "another", Status: "busy"}, {PID: 2, Kind: "interactive", SessionID: id, Status: "busy"}}, nil
	}
	c.close = func(agent claudeAgent) error {
		if agent.PID != 2 {
			t.Error("closed another session")
		}
		closed++
		return nil
	}
	_, _, err := c.send(chatMessage{id: id, text: "hi"})
	failed, _ := err.(*requestError)
	if failed == nil || failed.status != 428 || closed != 0 {
		t.Fatal("a busy session was closed without asking:", err)
	}
	if _, _, err := c.send(chatMessage{id: id, text: "hi", takeOver: true}); err != nil || closed != 1 {
		t.Fatal(err, closed)
	}
	if _, _, err := c.send(chatMessage{id: sessionID(2), text: "hi"}); err == nil {
		t.Error("a missing session was resumed")
	}
}

func TestClaudeTranscript(t *testing.T) {
	path := filepath.Join(t.TempDir(), "t.jsonl")
	lines := []string{
		`{"type":"user","timestamp":"2026-01-01T00:00:01Z","message":{"content":"hello <system-reminder>x</system-reminder>"}}`,
		`{"type":"user","isMeta":true,"message":{"content":"meta"}}`,
		`{"type":"user","message":{"content":"<command-name>/x</command-name>"}}`,
		`{"type":"assistant","message":{"content":[{"type":"thinking","thinking":"hm"},{"type":"text","text":"Looking."}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"a","name":"Read","input":{"file_path":"/x/notes.md"}}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"tool_use","id":"b","name":"Bash","input":{"command":"ls","description":"List files"}}]}}`,
		`{"type":"assistant","isSidechain":true,"message":{"content":"a subagent"}}`,
		`{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"b","content":[{"type":"text","text":"no such"}],"is_error":true}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"Done."}]}}`,
		`{"type":"user","message":{"content":[{"type":"text","text":"[Request interrupted by user]"}]}}`,
		`{"type":"assistant","message":{"model":"<synthetic>","content":[{"type":"text","text":"No response requested."}]}}`,
		`{"type":"attachment","attachment":{"type":"queued_command","prompt":"sent meanwhile","commandMode":"prompt"}}`,
		`{"type":"attachment","attachment":{"type":"queued_command","prompt":[{"type":"text","text":"typed meanwhile"}],"commandMode":"prompt","origin":{"kind":"human"}}}`,
		`{"type":"attachment","attachment":{"type":"queued_command","prompt":"a task","commandMode":"task-notification","origin":{"kind":"task-notification"}}}`,
		`{"type":"user","isCompactSummary":true,"message":{"content":"summary"}}`,
		`{"type":"user","message":{"content":[{"type":"text","text":"see [Image #1]"},{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"anBlZw=="}}]}}`,
		`{"type":"assistant","message":{"content":[{"type":"text","text":"cut o`,
	}
	if err := os.WriteFile(path, []byte(strings.Join(lines, "\n")), 0o600); err != nil {
		t.Fatal(err)
	}
	entries, next, err := claudeTranscriptPage(path, "", -1, &diskFiles{})
	if err != nil || next != "" {
		t.Fatal(err, next)
	}
	got := ""
	for _, entry := range entries {
		got += entry.Kind + ":" + entry.Text
		for _, step := range entry.Steps {
			got += "[" + step.Title + " " + step.State + " " + step.Detail + "]"
		}
		got += "\n"
	}
	want := "user:hello\nagent:Looking.\nsteps:[Read notes.md done ][List files failed no such]\nagent:Done.\nnotice:Stopped\nuser:sent meanwhile\nuser:typed meanwhile\nnotice:Earlier messages summarized\nuser:see\n"
	if got != want {
		t.Errorf("got\n%swant\n%s", got, want)
	}

	// Pages meet exactly, across lines longer than what's read at once.
	var long []string
	for i := 0; i < 150; i++ {
		long = append(long, fmt.Sprintf(`{"type":"assistant","message":{"content":[{"type":"text","text":"row %d"}]}}`, i))
		if i%40 == 0 {
			long = append(long, `{"type":"api-request","x":"`+strings.Repeat("y", claudeReadChunk+10)+`"}`)
		}
	}
	if err := os.WriteFile(path, []byte(strings.Join(long, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var all []chatEntry
	cursor := ""
	for pages := 0; ; pages++ {
		page, next, err := claudeTranscriptPage(path, cursor, -1, &diskFiles{})
		if err != nil || pages > 20 {
			t.Fatal(err, pages)
		}
		all = append(append([]chatEntry{}, page...), all...)
		if cursor = next; next == "" {
			break
		}
	}
	if len(all) != 150 {
		t.Fatalf("%d rows, want 150", len(all))
	}
	for i, entry := range all {
		if entry.Text != fmt.Sprintf("row %d", i) || i > 0 && entry.Order <= all[i-1].Order {
			t.Fatalf("row %d is %q", i, entry.Text)
		}
	}
	if _, _, err := claudeTranscriptPage(path, "-3", -1, &diskFiles{}); err == nil {
		t.Error("a bad cursor was accepted")
	}
}

func TestClaudeSendsFiles(t *testing.T) {
	c, home := testClaude(t)
	run := c.command
	var args []string
	c.command = func(given []string) (*exec.Cmd, error) {
		args = given
		return run(given)
	}
	report := filepath.Join(home, "r.pdf")
	_ = os.WriteFile(report, []byte("pdf"), 0o600)
	id, _, err := c.send(chatMessage{text: "please attach " + report, folder: home})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(args, "\n"), "--append-system-prompt\n"+mediaNote) {
		t.Error("not told how to send files", args)
	}
	waitFor(t, "the replies", func() bool { return len(c.state(id).Entries) == 3 })
	entries := c.state(id).Entries
	if entries[1].Text != "Here." || len(entries[1].Files) != 1 || entries[2].Text != "" || len(entries[2].Files) != 1 {
		t.Fatalf("%+v", entries)
	}
	if data, err := c.file(entries[1].Files[0].ID); err != nil || string(data) != "pdf" {
		t.Error(string(data), err)
	}
}
