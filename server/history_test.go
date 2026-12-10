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
			page, next, err := history(path, cursor, 3, nil)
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
	if _, _, err := history("", "../x", 3, nil); err == nil {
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
		if details.title != test.title || details.preview != test.preview || details.hidden {
			t.Errorf("%s: got %+v", name, details)
		}
	}
}
