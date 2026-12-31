package main

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestClaudeImages(t *testing.T) {
	c, home := testClaude(t)
	folder := filepath.Join(home, ".claude", "projects", "-p")
	_ = os.MkdirAll(folder, 0o700)
	session := "11111111-2222-3333-4444-555555555555"
	lines := `{"type":"user","message":{"content":[{"type":"text","text":"see [Image #1]"},{"type":"image","source":{"type":"base64","media_type":"image/jpeg","data":"anBlZw=="}}]}}
{"type":"assistant","message":{"content":[{"type":"tool_use","id":"t1","name":"Read","input":{"file_path":"/a/b.png"}},{"type":"tool_use","id":"t2","name":"Read","input":{"file_path":"/a/c.png"}}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t1","content":[{"type":"text","text":"x"},{"type":"image","source":{"type":"base64","media_type":"image/png","data":"cG5n"}}]}]}}
{"type":"user","message":{"content":[{"type":"tool_result","tool_use_id":"t2","content":[{"type":"image","source":{"type":"base64","media_type":"image/gif","data":"Z2lm"}}]}]}}
`
	_ = os.WriteFile(filepath.Join(folder, session+".jsonl"), []byte(lines), 0o600)
	entries, _, err := c.messages(session, "")
	if err != nil || len(entries) != 3 || entries[0].Text != "see" || len(entries[0].Files) != 1 || entries[1].Kind != "steps" || len(entries[2].Files) != 2 {
		t.Fatalf("%+v %v", entries, err)
	}
	var got []string
	for _, file := range append(entries[0].Files, entries[2].Files...) {
		data, err := c.file(file.ID)
		got = append(got, file.Name+" "+string(data))
		if err != nil {
			t.Error(err)
		}
	}
	if want := []string{"image.jpg jpeg", "image.png png", "image.gif gif"}; len(got) != 3 || got[0] != want[0] || got[1] != want[1] || got[2] != want[2] {
		t.Error(got)
	}
	for _, bad := range []string{"", "cl-x/image.png", "cl-11111111_2222_3333_4444_555555555555-0-9-0/image.png", "cl-11111111_2222_3333_4444_555555555555-99999-0-0/image.png"} {
		if _, err := c.file(bad); err == nil {
			t.Error("found", bad)
		}
	}
}

func TestHermesFiles(t *testing.T) {
	folder := t.TempDir()
	picture, report, secret := filepath.Join(folder, "a.png"), filepath.Join(folder, "r.pdf"), filepath.Join(folder, "s.txt")
	for _, path := range []string{picture, report, secret} {
		_ = os.WriteFile(path, []byte(filepath.Base(path)), 0o600)
	}
	h := &hermesChats{}
	entries := h.entries([]hermesMessage{
		{ID: 1, Role: "assistant", ToolCalls: []byte(`[{"id":"c","function":{"name":"vision_analyze","arguments":"{\"image_url\":\"` + picture + `\"}"}},{"id":"d","function":{"name":"read_file","arguments":"{\"path\":\"` + secret + `\"}"}}]`)},
		{ID: 2, Role: "assistant", Content: []byte(`"Here it is. MEDIA:` + report + `"`)},
		{ID: 3, Role: "assistant", Content: []byte(`"Gone: MEDIA:/no/such.pdf"`)},
	})
	var files []chatFile
	for _, entry := range entries {
		files = append(files, entry.Files...)
		if entry.Kind == "agent" && entry.Text == "" && len(entry.Files) == 0 {
			t.Error("an empty row")
		}
	}
	if len(files) != 2 || files[0].Name != "a.png" || files[1].Name != "r.pdf" {
		t.Fatalf("%+v", entries)
	}
	if data, err := h.file(files[1].ID); err != nil || string(data) != "r.pdf" {
		t.Error(string(data), err)
	}
	if _, err := h.file(secret); err == nil {
		t.Error("a path was read")
	}
}

func TestMediaFiles(t *testing.T) {
	folder := t.TempDir()
	report := filepath.Join(folder, "r.pdf")
	_ = os.WriteFile(report, []byte("pdf"), 0o600)
	files := &diskFiles{}
	said, found := mediaFiles("Here it is.\nMEDIA:"+report+"\n`MEDIA:"+report+"`\nGone: MEDIA:/no/such.pdf\nMEDIA:"+folder+"\nMEDIA:r.pdf", files)
	if said != "Here it is.\n\n\nGone: MEDIA:/no/such.pdf\nMEDIA:"+folder+"\nMEDIA:r.pdf" || len(found) != 2 || found[0].Name != "r.pdf" {
		t.Fatalf("%q %+v", said, found)
	}
	if data, err := files.read(found[0].ID); err != nil || string(data) != "pdf" {
		t.Error(string(data), err)
	}
	if said, found := mediaFiles("MEDIA:"+report, files); said != "" || len(found) != 1 {
		t.Errorf("%q %+v", said, found)
	}
}

func TestClaudeTranscriptFiles(t *testing.T) {
	c, home := testClaude(t)
	report := filepath.Join(home, "r.pdf")
	_ = os.WriteFile(report, []byte("pdf"), 0o600)
	folder := filepath.Join(home, ".claude", "projects", "-p")
	_ = os.MkdirAll(folder, 0o700)
	session := "11111111-2222-3333-4444-555555555555"
	said := func(text string) string {
		data, _ := json.Marshal(map[string]any{"type": "assistant", "message": map[string]any{"content": []any{map[string]any{"type": "text", "text": text}}}})
		return string(data) + "\n"
	}
	lines := `{"type":"user","message":{"content":"send it"}}` + "\n" + said("Here.\nMEDIA:"+report) + said("MEDIA:"+report) + said("Gone: MEDIA:/no/such.pdf")
	_ = os.WriteFile(filepath.Join(folder, session+".jsonl"), []byte(lines), 0o600)
	entries, _, err := c.messages(session, "")
	if err != nil || len(entries) != 4 {
		t.Fatalf("%+v %v", entries, err)
	}
	if entries[1].Text != "Here." || len(entries[1].Files) != 1 || entries[2].Text != "" || len(entries[2].Files) != 1 || entries[3].Text != "Gone: MEDIA:/no/such.pdf" || len(entries[3].Files) != 0 {
		t.Errorf("%+v", entries)
	}
	if data, err := c.file(entries[1].Files[0].ID); err != nil || string(data) != "pdf" {
		t.Error(string(data), err)
	}
	if _, err := c.file("disk-00/r.pdf"); err == nil {
		t.Error("an unknown file was read")
	}
}

func TestOpenCodeFiles(t *testing.T) {
	report := filepath.Join(t.TempDir(), "r.pdf")
	_ = os.WriteFile(report, []byte("pdf"), 0o600)
	c := newOpenCodeChats()
	var calls []string
	c.call = func(method, path string, body, value any) error {
		data, _ := json.Marshal(body)
		calls = append(calls, method+" "+path+" "+string(data))
		answer := `{"data":{"id":"msg_9"}}`
		switch method + " " + strings.SplitN(path, "?", 2)[0] {
		case "GET /api/session/active":
			answer = `{"data":{}}`
		case "GET /api/session/ses_1/message":
			text, _ := json.Marshal("Here.\nMEDIA:" + report)
			only, _ := json.Marshal("MEDIA:" + report)
			answer = `{"data":[{"id":"msg_2","type":"assistant","time":{"created":20},"content":[{"type":"text","text":` + string(text) + `},{"type":"text","text":` + string(only) + `}]},{"id":"msg_1","type":"user","time":{"created":10},"text":"send it"}]}`
		}
		return json.Unmarshal([]byte(answer), value)
	}
	entries, _, err := c.messages("ses_1", "")
	if err != nil || len(entries) != 3 || entries[1].Text != "Here." || len(entries[1].Files) != 1 || entries[2].Text != "" || len(entries[2].Files) != 1 {
		t.Fatalf("%+v %v", entries, err)
	}
	if data, err := c.file(entries[1].Files[0].ID); err != nil || string(data) != "pdf" {
		t.Error(string(data), err)
	}

	calls = nil
	if _, _, err := c.send(chatMessage{id: "ses_1", text: "hi"}); err != nil {
		t.Fatal(err)
	}
	note, _ := json.Marshal(map[string]any{"value": mediaNote})
	if len(calls) != 2 || calls[0] != "PUT /api/experimental/session/ses_1/instructions/entries/sending-files "+string(note) || !strings.HasPrefix(calls[1], "POST /api/session/ses_1/prompt ") {
		t.Errorf("%q", calls)
	}
}
