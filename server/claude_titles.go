package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
)

// Claude Code doesn't title sessions run with `--print`, so the chats run here would be named after their first
// message. After a chat's first turn the server asks Haiku for a title and keeps it in claude-titles, by session.

const claudeTitlePrompt = "Write a short title, 2 to 6 words, for the chat below. Sentence case, no quotes, no ending punctuation. Answer with the title only."

var (
	claudeTitlesMu sync.Mutex
	claudeTitling  = map[string]bool{}
)

func claudeTitleFile() string { return filepath.Join(dataDirectory(), "claude-titles") }

func loadClaudeTitles() (map[string]string, error) {
	titles := map[string]string{}
	data, err := os.ReadFile(claudeTitleFile())
	if errors.Is(err, os.ErrNotExist) {
		return titles, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(data, &titles); err != nil {
		return nil, fmt.Errorf("%s: %w", claudeTitleFile(), err)
	}
	return titles, nil
}

// claudeTitles are the titles made, by session.
func claudeTitles() map[string]string {
	claudeTitlesMu.Lock()
	defer claudeTitlesMu.Unlock()
	titles, err := loadClaudeTitles()
	if err != nil {
		logEvent("claude titles not read error=" + err.Error())
		return map[string]string{}
	}
	return titles
}

func saveClaudeTitle(id, title string) error {
	claudeTitlesMu.Lock()
	defer claudeTitlesMu.Unlock()
	titles, err := loadClaudeTitles()
	if err != nil {
		return err
	}
	titles[id] = title
	data, err := json.Marshal(titles)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(dataDirectory(), 0o755); err != nil {
		return err
	}
	temporary := claudeTitleFile() + ".new"
	if err := os.WriteFile(temporary, data, 0o600); err != nil {
		return err
	}
	return os.Rename(temporary, claudeTitleFile())
}

// makeClaudeTitle asks Haiku for a title, without tools, settings or a transcript of its own.
func makeClaudeTitle(chat string) (string, error) {
	result := runClaude([]string{"--print", "--model", "haiku", "--no-session-persistence", "--tools", "",
		"--setting-sources", "", "--system-prompt", claudeTitlePrompt, chat}, os.TempDir())
	if result.status != 0 {
		return "", errors.New(result.failure("claude title"))
	}
	// A login shell can print before the command does, so the title is the last line.
	lines := strings.Split(strings.TrimSpace(result.output), "\n")
	title := strings.Trim(strings.TrimSpace(lines[len(lines)-1]), `"'`)
	if title == "" {
		return "", errors.New("claude title: no title")
	}
	return oneLine(title, 100), nil
}

// titleLater titles a chat in the background, once it has said something and has no title yet.
func (c *claudeChats) titleLater(id string) {
	if _, _, isAgent := splitClaudeAgent(id); isAgent || claudeTitles()[id] != "" {
		return
	}
	claudeTitlesMu.Lock()
	if claudeTitling[id] {
		claudeTitlesMu.Unlock()
		return
	}
	claudeTitling[id] = true
	claudeTitlesMu.Unlock()
	go func() {
		defer func() {
			claudeTitlesMu.Lock()
			delete(claudeTitling, id)
			claudeTitlesMu.Unlock()
		}()
		path := c.transcript(id)
		if path == "" {
			return
		}
		details := parseTranscript(path)
		if details.custom != "" || details.first == "" || details.firstReply == "" {
			return
		}
		chat := "User: " + oneLine(details.first, 1500) + "\n\nAssistant: " + oneLine(details.firstReply, 1500)
		title, err := c.makeTitle(chat)
		if err != nil {
			logEvent(fmt.Sprintf("claude chat title failed id=%s error=%s", id, oneLine(err.Error(), 300)))
			return
		}
		if err := saveClaudeTitle(id, title); err != nil {
			logEvent(fmt.Sprintf("claude chat title not saved id=%s error=%s", id, err.Error()))
		}
	}()
}
