package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// A first message with screenshots makes a line of megabytes, which mustn't hide the working directory after it.
func TestClaudeWorkingDirectoryAfterLongLine(t *testing.T) {
	cwd := "/code/app"
	path := filepath.Join(t.TempDir(), "session.jsonl")
	content := `{"type":"user","message":{"content":"` + strings.Repeat("x", 2<<20) + `"}}` + "\n" +
		`{"type":"assistant","cwd":"` + cwd + `","message":{"content":"done"}}` + "\n"
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := claudeWorkingDirectory(path, encodeClaudeProjectName(cwd)); got != cwd {
		t.Errorf("got %q, want %q", got, cwd)
	}
}
