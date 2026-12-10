package main

import (
	"os"
	"path/filepath"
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
