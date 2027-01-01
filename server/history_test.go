package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func writeTranscript(t *testing.T, home, cwd, id string, age time.Duration, lines ...string) {
	t.Helper()
	folder := filepath.Join(home, ".claude", "projects", encodeClaudeProjectName(cwd))
	if err := os.MkdirAll(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(folder, id+".jsonl")
	content := fmt.Sprintf(`{"type":"user","entrypoint":"cli","cwd":%q,"message":{"content":"first prompt"}}`, cwd) + "\n" + strings.Join(lines, "\n") + "\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	modified := time.Now().Add(-age).Truncate(time.Second)
	if err := os.Chtimes(path, modified, modified); err != nil {
		t.Fatal(err)
	}
}

func sessionID(n int) string { return fmt.Sprintf("00000000-0000-4000-8000-%012d", n) }

func TestHistoryPages(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for n := 0; n < 7; n++ {
		// Several share a time.
		writeTranscript(t, home, "/code/app", sessionID(n), time.Duration(n/3)*time.Hour)
	}
	writeTranscript(t, home, "/code/other", sessionID(90), 30*time.Minute)
	writeTranscript(t, home, "/code/app", sessionID(91), 0, `{"type":"assistant","entrypoint":"sdk-cli","message":{"content":"script"}}`)
	writeTranscript(t, home, "/code/app", "agent-123", 0)

	for path, want := range map[string]int{"/code/app": 7, "/code/other": 1, "": 8, "/none": 0} {
		seen := map[string]bool{}
		cursor, last := "", int64(1<<62)
		for pages := 0; ; pages++ {
			page, next, err := history(path, cursor, 3, nil, nil)
			if err != nil || pages > 5 {
				t.Fatalf("path %q: error %v after %d pages", path, err, pages)
			}
			for _, session := range page {
				if seen[session.ID] || session.UpdatedAt > last {
					t.Errorf("path %q: %s repeated or out of order", path, session.ID)
				}
				seen[session.ID], last = true, session.UpdatedAt
			}
			if next == "" {
				break
			}
			cursor = next
		}
		if len(seen) != want {
			t.Errorf("path %q: %d sessions, want %d", path, len(seen), want)
		}
	}
	if _, _, err := history("", "../x", 3, nil, nil); err == nil {
		t.Error("an invalid cursor was accepted")
	}
}

func TestTranscriptDetails(t *testing.T) {
	home := t.TempDir()
	padding := `{"type":"api-request","params":"` + strings.Repeat("x", transcriptHead+transcriptTail) + `"}`
	for name, test := range map[string]struct {
		lines          []string
		title, preview string
	}{
		"prompt only":  {nil, "first prompt", "first prompt"},
		"titles":       {[]string{`{"type":"ai-title","aiTitle":"generated"}`, `{"type":"custom-title","customTitle":"chosen"}`}, "chosen", "first prompt"},
		"reply":        {[]string{`{"type":"assistant","message":{"content":[{"type":"text","text":"all\ndone"},{"type":"tool_use"}]}}`}, "first prompt", "all done"},
		"long":         {[]string{padding, `{"type":"ai-title","aiTitle":"generated"}`, `{"type":"last-prompt","lastPrompt":"latest"}`}, "generated", "latest"},
		"own messages": {[]string{`{"type":"user","message":{"content":"<command-name>/x</command-name>"}}`, `{"type":"user","isMeta":true,"message":{"content":"meta"}}`}, "first prompt", "first prompt"},
	} {
		writeTranscript(t, home, "/code/app", sessionID(1), 0, test.lines...)
		details := parseTranscript(filepath.Join(home, ".claude", "projects", "-code-app", sessionID(1)+".jsonl"))
		if details.title != test.title || details.preview != test.preview || details.script {
			t.Errorf("%s: got %+v", name, details)
		}
	}
}

// An open session keeps writing to its transcript, so a session is ordered by its last message, not the file's time.
func TestHistoryOrdersByLastMessage(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	hourAgo := time.Now().Add(-time.Hour).UTC().Format(time.RFC3339Nano)
	writeTranscript(t, home, "/code/app", sessionID(1), 0,
		`{"type":"assistant","timestamp":"`+hourAgo+`","message":{"content":"done"}}`,
		`{"type":"system","subtype":"away_summary","timestamp":"`+time.Now().UTC().Format(time.RFC3339Nano)+`"}`,
		`{"type":"last-prompt","lastPrompt":"first prompt"}`)
	writeTranscript(t, home, "/code/app", sessionID(2), 30*time.Minute)
	page, _, err := history("", "", 10, nil, nil)
	if err != nil || len(page) != 2 {
		t.Fatalf("got %+v, %v", page, err)
	}
	if page[0].ID != sessionID(2) || page[1].ID != sessionID(1) {
		t.Errorf("order %s, %s", page[0].ID, page[1].ID)
	}
	if want := time.Now().Add(-time.Hour).UnixMilli(); page[1].UpdatedAt < want-1000 || page[1].UpdatedAt > want+1000 {
		t.Errorf("updatedAt %d, want about %d", page[1].UpdatedAt, want)
	}
}

// A session started without a message was named after its project; Claude Code's own title shows instead.
func TestHistoryPassesOverProjectName(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	writeTranscript(t, home, "/code/app", sessionID(1), 0, `{"type":"custom-title","customTitle":"app"}`, `{"type":"ai-title","aiTitle":"generated"}`)
	writeTranscript(t, home, "/code/app", sessionID(2), time.Minute, `{"type":"custom-title","customTitle":"chosen"}`, `{"type":"ai-title","aiTitle":"generated"}`)
	page, _, err := history("", "", 10, nil, nil)
	if err != nil || len(page) != 2 {
		t.Fatalf("got %+v, %v", page, err)
	}
	if page[0].Title != "generated" || page[1].Title != "chosen" {
		t.Errorf("titles %q, %q", page[0].Title, page[1].Title)
	}
}

func TestHistoryUsesMadeTitles(t *testing.T) {
	c, home := testClaude(t)
	writeTranscript(t, home, "/code/app", sessionID(1), 0, `{"type":"ai-title","aiTitle":"app"}`, `{"type":"assistant","message":{"content":[{"type":"text","text":"an answer"}]}}`)
	writeTranscript(t, home, "/code/app", sessionID(2), time.Minute, `{"type":"custom-title","customTitle":"chosen"}`, `{"type":"assistant","message":{"content":[{"type":"text","text":"an answer"}]}}`)
	writeTranscript(t, home, "/code/app", sessionID(3), 2*time.Minute)
	var asked []string
	c.makeTitle = func(chat string) (string, error) {
		asked = append(asked, chat)
		return "Made title", nil
	}
	for n := 1; n <= 3; n++ {
		c.titleLater(sessionID(n))
	}
	waitFor(t, "the title", func() bool { return claudeTitles()[sessionID(1)] != "" })
	if len(asked) != 1 || asked[0] != "User: first prompt\n\nAssistant: an answer" {
		t.Errorf("asked %q", asked)
	}
	if titles := claudeTitles(); len(titles) != 1 {
		t.Errorf("titled %v", titles)
	}
	page, _, err := history("", "", 10, nil, nil)
	if err != nil || len(page) != 3 {
		t.Fatalf("got %+v, %v", page, err)
	}
	if page[0].Title != "Made title" || page[1].Title != "chosen" || page[2].Title != "first prompt" {
		t.Errorf("titles %q, %q, %q", page[0].Title, page[1].Title, page[2].Title)
	}
}
