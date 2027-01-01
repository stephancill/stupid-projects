package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// pastSession is a session on disk, running or not, as `GET /api/sessions` lists it.
type pastSession struct {
	Agent     string `json:"agent"`
	ID        string `json:"id"`
	Title     string `json:"title"`
	Preview   string `json:"preview"` // the last thing said, or empty
	Path      string `json:"path"`
	Project   string `json:"project"`
	UpdatedAt int64  `json:"updatedAt"` // Unix milliseconds

	transcript string // Claude Code's file
	modified   int64  // its modification time, Unix milliseconds
}

const (
	defaultHistoryPage = 30
	maxHistoryPage     = 100
)

var historyCursorPattern = regexp.MustCompile(`^(\d{1,15})_([A-Za-z0-9_.:-]{1,128})$`)

// before orders sessions newest first, by id when they are equally old, so a cursor has one place in the list.
func (s pastSession) before(updatedAt int64, id string) bool {
	if s.UpdatedAt != updatedAt {
		return s.UpdatedAt > updatedAt
	}
	return s.ID > id
}

// history is a page of sessions, newest first, of one project or of all with an empty path. The next cursor is
// empty on the last page.
func history(path, cursor string, limit int, hermes *hermesChats, stupid *stupidAgentChats) ([]pastSession, string, error) {
	var afterTime int64
	afterID := ""
	if cursor != "" {
		match := historyCursorPattern.FindStringSubmatch(cursor)
		if match == nil {
			return nil, "", errors.New("invalid cursor")
		}
		afterTime, _ = strconv.ParseInt(match[1], 10, 64)
		afterID = match[2]
	}
	names := map[string]string{}
	var all []pastSession
	seen := map[string]bool{}
	for _, folder := range claudeFolders() {
		for _, t := range folder.transcripts {
			id := strings.TrimSuffix(filepath.Base(t.path), ".jsonl")
			if transcriptIDPattern.MatchString(id) {
				modified := t.modified.UnixMilli()
				// An open session writes to its transcript without anything being said, so a session is as old as its
				// last message. The file's time is used only when its start and end have no message.
				updated := modified
				if said := readTranscript(t.path, modified).said; said > 0 {
					updated = said
				}
				all = append(all, pastSession{Agent: "claude", ID: id, Path: folder.path, UpdatedAt: updated, transcript: t.path, modified: modified})
			}
		}
	}
	openCode, err := openCodeHistory()
	if err != nil {
		// Claude Code's sessions are still worth listing.
		logEvent("opencode history failed error=" + err.Error())
	}
	all = append(all, openCode...)
	if hermes != nil && hermes.available() {
		chats, err := hermes.history()
		if err != nil {
			logEvent("hermes history failed error=" + err.Error())
		}
		all = append(all, chats...)
	}
	if stupid != nil {
		chats, err := stupid.history()
		if err != nil {
			logEvent("stupid agent history failed error=" + err.Error())
		}
		all = append(all, chats...)
	}
	for _, p := range loadProjects(0) {
		names[pathKey(p.Path)] = p.displayName()
	}
	sort.Slice(all, func(i, j int) bool { return all[i].before(all[j].UpdatedAt, all[j].ID) })
	made := claudeTitles()
	page := []pastSession{}
	for _, session := range all {
		if path != "" && pathKey(session.Path) != pathKey(path) {
			continue
		}
		// A session that moved folders has a transcript in each; the newest counts.
		if seen[session.ID] {
			continue
		}
		seen[session.ID] = true
		if cursor != "" && (session.before(afterTime, afterID) || session.UpdatedAt == afterTime && session.ID == afterID) {
			continue
		}
		unnamed := ""
		if session.Agent == "claude" {
			details := readTranscript(session.transcript, session.modified)
			if details.title == "" || details.script && !isOwnClaudeChat(session.ID) {
				continue
			}
			session.Title, session.Preview, unnamed = details.title, details.preview, details.unnamed
			// Claude Code doesn't title the chats run here, so they're given one (see claude_titles.go).
			if made := made[session.ID]; made != "" && details.custom == "" {
				session.Title, unnamed = made, made
			}
		}
		if len(page) == limit {
			last := page[len(page)-1]
			if hermes != nil {
				hermes.previews(page)
			}
			return page, fmt.Sprintf("%d_%s", last.UpdatedAt, last.ID), nil
		}
		if session.Project == "" {
			session.Project = names[pathKey(session.Path)]
		}
		if session.Project == "" {
			session.Project = project{Path: session.Path}.displayName()
		}
		// Sessions started without a message used to be named after their project, which hid Claude Code's title.
		if session.Title == session.Project && unnamed != "" {
			session.Title = unnamed
		}
		if session.Title == "" {
			session.Title = session.Project
		}
		page = append(page, session)
	}
	if hermes != nil {
		hermes.previews(page)
	}
	return page, "", nil
}

type transcriptDetails struct {
	title, preview string
	custom         string // the title given in Claude Code
	first          string // the first message
	firstReply     string // the first answer to it
	// The title without the one it was given, for when it was given the project's name.
	unnamed  string
	script   bool  // a script ran it, or this server did
	said     int64 // when the last message was written, Unix milliseconds, or zero
	modified int64
}

var (
	transcriptDetailsMu    sync.Mutex
	transcriptDetailsCache = map[string]transcriptDetails{}
)

// readTranscript finds a session's title and last message, and when that was. Claude Code rewrites the title and last prompt at the
// end of the file as it goes, so the start and end are enough of a file that can reach tens of MB.
func readTranscript(path string, modified int64) transcriptDetails {
	transcriptDetailsMu.Lock()
	cached, found := transcriptDetailsCache[path]
	transcriptDetailsMu.Unlock()
	if found && cached.modified == modified {
		return cached
	}
	details := parseTranscript(path)
	details.modified = modified
	transcriptDetailsMu.Lock()
	transcriptDetailsCache[path] = details
	transcriptDetailsMu.Unlock()
	return details
}

const (
	transcriptHead = 128 << 10
	transcriptTail = 256 << 10
)

func parseTranscript(path string) transcriptDetails {
	file, err := os.Open(path)
	if err != nil {
		return transcriptDetails{}
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return transcriptDetails{}
	}
	var head, tail []byte
	if info.Size() <= transcriptHead+transcriptTail {
		head, _ = io.ReadAll(file)
	} else {
		head = make([]byte, transcriptHead)
		n, _ := file.ReadAt(head, 0)
		head = head[:n]
		tail = make([]byte, transcriptTail)
		n, _ = file.ReadAt(tail, info.Size()-transcriptTail)
		tail = tail[:n]
	}
	// Lines cut off where a part starts or ends don't parse and are skipped.
	var custom, generated, first, firstReply, lastPrompt, reply, entrypoint string
	var lastAt int64
	for _, part := range [][]byte{head, tail} {
		for _, line := range bytes.Split(part, []byte("\n")) {
			if !bytes.Contains(line, []byte(`-title"`)) && !bytes.Contains(line, []byte(`"last-prompt"`)) &&
				!bytes.Contains(line, []byte(`"user"`)) && !bytes.Contains(line, []byte(`"assistant"`)) {
				continue
			}
			var entry struct {
				Type        string `json:"type"`
				CustomTitle string `json:"customTitle"`
				AITitle     string `json:"aiTitle"`
				LastPrompt  string `json:"lastPrompt"`
				Entrypoint  string `json:"entrypoint"`
				IsMeta      bool   `json:"isMeta"`
				IsSidechain bool   `json:"isSidechain"`
				Timestamp   string `json:"timestamp"`
				Message     struct {
					Content json.RawMessage `json:"content"`
				} `json:"message"`
			}
			if json.Unmarshal(line, &entry) != nil || entry.IsMeta || entry.IsSidechain {
				continue
			}
			if entry.Entrypoint != "" {
				entrypoint = entry.Entrypoint
			}
			if entry.Type == "user" || entry.Type == "assistant" {
				if at, err := time.Parse(time.RFC3339Nano, entry.Timestamp); err == nil && at.UnixMilli() > lastAt {
					lastAt = at.UnixMilli()
				}
			}
			switch entry.Type {
			case "custom-title":
				custom = entry.CustomTitle
			case "ai-title":
				generated = entry.AITitle
			case "last-prompt":
				lastPrompt = entry.LastPrompt
			case "user":
				// Text starting with a tag is Claude Code's own, such as a command's output.
				if said := messageText(entry.Message.Content); said != "" && !strings.HasPrefix(said, "<") {
					if first == "" {
						first = said
					}
					reply = ""
				}
			case "assistant":
				// Without the files it sends.
				if said := strings.TrimSpace(mediaPattern.ReplaceAllString(messageText(entry.Message.Content), "")); said != "" {
					reply = said
					if firstReply == "" && first != "" {
						firstReply = said
					}
				}
			}
		}
	}
	details := transcriptDetails{
		title:   firstNonEmpty(oneLine(custom, 100), oneLine(generated, 100), oneLine(first, 100), oneLine(lastPrompt, 100)),
		unnamed: firstNonEmpty(oneLine(generated, 100), oneLine(first, 100), oneLine(lastPrompt, 100)),
		preview: firstNonEmpty(oneLine(reply, 200), oneLine(lastPrompt, 200), oneLine(first, 200)),
	}
	details.custom, details.first, details.firstReply = custom, first, firstReply
	details.script = strings.HasPrefix(entrypoint, "sdk")
	details.said = lastAt
	return details
}

// messageText is the text of a message's content: a string, or a list with text parts.
func messageText(content json.RawMessage) string {
	var plain string
	if json.Unmarshal(content, &plain) == nil {
		return strings.TrimSpace(plain)
	}
	var parts []struct {
		Type string `json:"type"`
		Text string `json:"text"`
	}
	if json.Unmarshal(content, &parts) != nil {
		return ""
	}
	var texts []string
	for _, part := range parts {
		if part.Type == "text" && part.Text != "" {
			texts = append(texts, part.Text)
		}
	}
	return strings.TrimSpace(strings.Join(texts, " "))
}

func oneLine(value string, limit int) string {
	runes := []rune(strings.Join(strings.Fields(value), " "))
	if len(runes) > limit {
		return string(runes[:limit]) + "…"
	}
	return string(runes)
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if value != "" {
			return value
		}
	}
	return ""
}

func (s *server) listHistory(w http.ResponseWriter, query url.Values) {
	limit := defaultHistoryPage
	if value := query.Get("limit"); value != "" {
		parsed, err := strconv.Atoi(value)
		if err != nil || parsed < 1 || parsed > maxHistoryPage {
			text(w, http.StatusBadRequest, fmt.Sprintf("limit must be 1 to %d", maxHistoryPage))
			return
		}
		limit = parsed
	}
	sessions, next, err := history(query.Get("path"), query.Get("cursor"), limit, s.hermes, s.stupid)
	if err != nil {
		text(w, http.StatusBadRequest, err.Error())
		return
	}
	answer := map[string]any{"sessions": sessions, "next": nil}
	if next != "" {
		answer["next"] = next
	}
	writeJSON(w, http.StatusOK, answer)
}

// resumeSession continues a session in the background and answers with a link to it, or null when it has none.
func (s *server) resumeSession(w http.ResponseWriter, id, agent string) {
	var path, link string
	var err error
	if agent == "opencode" {
		// OpenCode's sessions don't stop, so opening one is enough.
		path, link, err = openOpenCodeSession(id)
	} else {
		path, link, err = s.resumeClaudeSession(id)
	}
	logEvent(fmt.Sprintf("web resume agent=%s id=%s error=%v", agent, id, err))
	if err != nil {
		var failed *requestError
		if errors.As(err, &failed) {
			text(w, failed.status, failed.message)
		} else {
			text(w, http.StatusInternalServerError, err.Error())
		}
		return
	}
	answer := map[string]any{"id": id, "path": path, "url": nil}
	if link != "" {
		answer["url"] = link
	}
	writeJSON(w, http.StatusOK, answer)
	go s.refresh()
}

type requestError struct {
	status  int
	message string
}

func (e *requestError) Error() string { return e.message }

// resumeMu: Claude Code copies a session that is resumed while it runs, so two requests must not race.
var resumeMu sync.Mutex

// resumeClaudeSession leaves a running session as it is. A background session that stopped is resumed without
// options, since it has its own saved and any option makes Claude Code copy it; a session that only ran in a
// terminal gets Remote Control.
func (s *server) resumeClaudeSession(sessionID string) (string, string, error) {
	resumeMu.Lock()
	defer resumeMu.Unlock()
	var path, transcriptPath string
	var newest time.Time
	for _, folder := range claudeFolders() {
		for _, t := range folder.transcripts {
			if filepath.Base(t.path) == sessionID+".jsonl" && t.modified.After(newest) {
				path, transcriptPath, newest = folder.path, t.path, t.modified
			}
		}
	}
	if path == "" {
		return "", "", &requestError{http.StatusNotFound, "That session no longer exists"}
	}
	if info, err := os.Stat(path); err != nil || !info.IsDir() {
		return "", "", &requestError{http.StatusConflict, path + " no longer exists"}
	}
	listed := runClaude([]string{"agents", "--json", "--all"}, "")
	var agents []struct {
		ID        string  `json:"id"`
		PID       int     `json:"pid"`
		Kind      string  `json:"kind"`
		SessionID string  `json:"sessionId"`
		StartedAt float64 `json:"startedAt"`
	}
	if listed.status != 0 || json.Unmarshal([]byte(listed.output), &agents) != nil {
		return "", "", errors.New(listed.failure("claude agents --json"))
	}
	background := ""
	for _, agent := range agents {
		if agent.SessionID != sessionID {
			continue
		}
		if agent.PID != 0 {
			if agent.Kind != "background" {
				return "", "", &requestError{http.StatusConflict, "This session is open in a terminal. Close it there first."}
			}
			return path, s.remoteURL(agent.ID, sessionID, agent.StartedAt), nil
		}
		if agent.Kind == "background" {
			background = agent.ID
		}
	}
	args := []string{"--bg", "--resume", sessionID}
	if background == "" {
		args = append(args, "--remote-control")
		// Without a name, Claude Code names it.
		if name := readTranscript(transcriptPath, newest.UnixMilli()).title; name != "" && !strings.HasPrefix(name, "-") {
			args = append(args, name)
		}
	}
	result := runClaude(args, path)
	if match := backgroundedPattern.FindStringSubmatch(result.output); match != nil {
		background = match[1]
	}
	if result.status != 0 || background == "" {
		return "", "", errors.New(result.failure("claude --resume"))
	}
	return path, s.waitForRemoteURL(background), nil
}

// waitForRemoteURL is the link of a background session that just started, or empty if it takes too long. Remote
// Control takes a few seconds. `claude logs` is asked directly, since a resumed session's transcript can still hold
// the link of an earlier run.
func (s *server) waitForRemoteURL(id string) string {
	for deadline := time.Now().Add(15 * time.Second); time.Now().Before(deadline); time.Sleep(time.Second) {
		matches := remoteURLPattern.FindAllString(runClaude([]string{"logs", id}, "").output, -1)
		if len(matches) > 0 {
			link := matches[len(matches)-1]
			s.remoteURLsMu.Lock()
			s.remoteURLs[id] = remoteURLLookup{link, time.Now()}
			s.remoteURLsMu.Unlock()
			return link
		}
	}
	return ""
}
