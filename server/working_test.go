package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestWorking(t *testing.T) {
	c, home := testClaude(t)
	id := "11111111-1111-4111-8111-111111111111"
	folder := filepath.Join(home, ".claude", "projects", "-x")
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	transcript := `{"type":"assistant","message":{"content":[{"type":"text","text":"An earlier reply"}]}}
{"type":"user","message":{"content":"go"}}
`
	path := filepath.Join(folder, id+".jsonl")
	write := func(text string) {
		if err := os.WriteFile(path, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(transcript)
	s := &server{claude: c, hermes: newHermesChats(func() (string, string) { return "", "" })}
	rows := []map[string]any{
		{"kind": "interactive", "sessionId": id, "status": "busy"},
		{"kind": "background", "id": "ab", "sessionId": "idle", "status": "idle", "state": "blocked"},
		{"kind": "opencode", "id": "ses_1", "status": "running"},
	}
	got := s.working(rows)
	if len(got) != 2 || got[0] != (workingSession{id, "running", ""}) || got[1] != (workingSession{"ses_1", "running", ""}) {
		t.Errorf("working %+v", got)
	}
	write(transcript + `{"type":"assistant","message":{"content":[{"type":"text","text":"Looking."},{"type":"tool_use","id":"t","name":"Read","input":{"file_path":"/a/b.txt"}}]}}
`)
	if got := s.working(rows); got[0].Doing != "Read b.txt" {
		t.Errorf("working %+v", got)
	}

	// A chat running here says more than its row.
	chat, _, err := c.send(chatMessage{text: "hi", folder: home})
	if err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the request", func() bool { return c.state(chat).Status == "waiting" })
	got = s.working([]map[string]any{{"kind": "interactive", "sessionId": chat, "status": "busy"}})
	if len(got) != 1 || got[0] != (workingSession{chat, "waiting", "Run rm x"}) {
		t.Errorf("working %+v", got)
	}
}
