package main

import (
	"bufio"
	"bytes"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// Claude Code's transcripts are JSON lines, only ever added to, so a line's place in the file orders its rows.

type claudeBlock struct {
	Type      string          `json:"type"`
	Text      string          `json:"text"`
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
	ToolUseID string          `json:"tool_use_id"`
	Content   json.RawMessage `json:"content"`
	IsError   bool            `json:"is_error"`
	Source    struct {
		Type string `json:"type"`
		Kind string `json:"media_type"`
		Data string `json:"data"`
	} `json:"source"`
}

// claudeBlocks is a message's content, which is a string when it's only text.
func claudeBlocks(content json.RawMessage) []claudeBlock {
	var plain string
	if json.Unmarshal(content, &plain) == nil {
		return []claudeBlock{{Type: "text", Text: plain}}
	}
	var blocks []claudeBlock
	_ = json.Unmarshal(content, &blocks)
	return blocks
}

type claudeLine struct {
	Type        string `json:"type"`
	Subtype     string `json:"subtype"`
	Timestamp   string `json:"timestamp"`
	IsMeta      bool   `json:"isMeta"`
	IsSidechain bool   `json:"isSidechain"`
	IsSummary   bool   `json:"isCompactSummary"`
	IsAPIError  bool   `json:"isApiErrorMessage"`
	Origin      struct {
		Kind string `json:"kind"`
	} `json:"origin"`
	Message struct {
		Model   string          `json:"model"`
		Content json.RawMessage `json:"content"`
		Usage   claudeTokens    `json:"usage"`
	} `json:"message"`
	// Set where earlier messages were summarized.
	Compacted struct {
		PostTokens int64 `json:"postTokens"`
	} `json:"compactMetadata"`
	// A message sent while Claude worked, which it took in without a turn of its own, is an attachment.
	Attachment struct {
		Type   string          `json:"type"`
		Prompt json.RawMessage `json:"prompt"`
		Mode   string          `json:"commandMode"`
		Origin *struct {
			Kind string `json:"kind"`
		} `json:"origin"`
	} `json:"attachment"`
}

// claudeTokens is what an answer took in and wrote.
type claudeTokens struct {
	Input        int64 `json:"input_tokens"`
	CacheCreated int64 `json:"cache_creation_input_tokens"`
	CacheRead    int64 `json:"cache_read_input_tokens"`
	Output       int64 `json:"output_tokens"`
}

func (t claudeTokens) total() int64 { return t.Input + t.CacheCreated + t.CacheRead + t.Output }

// asMessage turns a message sent while Claude worked into the user's.
func (l *claudeLine) asMessage() {
	sent := l.Attachment
	if l.Type == "attachment" && sent.Type == "queued_command" && sent.Mode == "prompt" && (sent.Origin == nil || sent.Origin.Kind == "human") {
		l.Type, l.Message.Content = "user", sent.Prompt
	}
}

const (
	claudePageRows  = 40
	claudeReadChunk = 512 << 10
	claudeReadLimit = 32 << 20
)

// claudeTranscriptPage is the rows before the cursor (or before end, where it isn't negative), and the cursor of the
// page before them. Files the agent sends are added to files.
func claudeTranscriptPage(path, cursor string, end int64, files *diskFiles) ([]chatEntry, string, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, "", err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, "", err
	}
	if end < 0 || end > info.Size() {
		end = info.Size()
	}
	if cursor != "" {
		before, err := strconv.ParseInt(cursor, 10, 64)
		if err != nil || before < 0 || before > info.Size() {
			return nil, "", &requestError{http.StatusBadRequest, "Invalid cursor"}
		}
		end = min(end, before)
	}
	session := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	if folder := filepath.Dir(path); filepath.Base(folder) == "subagents" {
		session = filepath.Base(filepath.Dir(folder)) + ":" + strings.TrimPrefix(session, "agent-")
	}
	var data []byte
	start := end
	// Twice as much each time, since all of it is read again.
	for read := int64(claudeReadChunk); ; read *= 2 {
		size := min(read, start)
		chunk := make([]byte, size)
		if _, err := file.ReadAt(chunk, start-size); err != nil && size > 0 {
			return nil, "", err
		}
		start -= size
		data = append(chunk, data...)
		first := 0
		if start > 0 {
			// The first line may have been cut.
			first = bytes.IndexByte(data, '\n') + 1
			if first == 0 && len(data) < claudeReadLimit {
				continue
			}
		}
		entries := claudeEntries(session, data[first:], start+int64(first), files)
		if start == 0 {
			return entries, "", nil
		}
		if len(entries) >= claudePageRows || len(data) >= claudeReadLimit {
			return entries, strconv.FormatInt(start+int64(first), 10), nil
		}
	}
}

// claudeTags are messages Claude Code writes itself as the user's.
var claudeTags = regexp.MustCompile(`^<(command-|local-command|task-notification|system-reminder|bash-|teammate-message|cross-session|user-memory|ide_)`)

// claudeAdded is what Claude Code adds inside the user's own messages.
var claudeAdded = regexp.MustCompile(`(?s)<system-reminder>.*?</system-reminder>|</?pasted_content[^>]*>|\[Image: source: [^\]\n]*\]|\[Image #\d+\]`)

// claudeEntries turns transcript lines into rows. Offset is where the data is in the file, which is a session's, or
// one of its agents', by chat id. Files the agent sends with what it says (mediaFiles) are added to files.
func claudeEntries(session string, data []byte, offset int64, files *diskFiles) []chatEntry {
	_, _, isAgent := splitClaudeAgent(session)
	type result struct {
		text   string
		failed bool
	}
	results := map[string]result{}
	entries := []chatEntry{}
	places := map[string][2]int{} // each tool call's row and step
	for len(data) > 0 {
		line := data
		next := bytes.IndexByte(data, '\n') + 1
		if next > 0 {
			line = data[:next]
		}
		at := offset
		offset += int64(len(line))
		data = data[len(line):]
		if !bytes.Contains(line, []byte(`"user"`)) && !bytes.Contains(line, []byte(`"assistant"`)) && !bytes.Contains(line, []byte(`"queued_command"`)) {
			continue
		}
		var entry claudeLine
		if json.Unmarshal(line, &entry) != nil || entry.IsSidechain != isAgent {
			continue
		}
		entry.asMessage()
		if entry.Type != "user" && entry.Type != "assistant" {
			continue
		}
		// Claude Code fills in a reply where a turn was cut off.
		if entry.Message.Model == "<synthetic>" && !entry.IsAPIError {
			continue
		}
		written, _ := time.Parse(time.RFC3339, entry.Timestamp)
		part := int64(0)
		add := func(kind, text string) *chatEntry {
			entries = append(entries, chatEntry{ID: fmt.Sprintf("l%d-%d", at, part), Order: at*8 + min(part, 7), Kind: kind, Text: text, At: written.UnixMilli()})
			part++
			return &entries[len(entries)-1]
		}
		if entry.IsSummary {
			add("notice", "Earlier messages summarized")
			continue
		}
		var said []string
		var images []chatFile
		for i, block := range claudeBlocks(entry.Message.Content) {
			switch {
			case block.Type == "tool_result":
				results[block.ToolUseID] = result{limitRunes(messageText(block.Content), 2000), block.IsError}
				for j, shown := range claudeBlocks(block.Content) {
					if shown.Type == "image" && shown.Source.Type == "base64" {
						file := claudeImage(session, at, i, j, shown)
						before := len(entries)
						row := chatEntry{ID: fmt.Sprintf("l%d-%d", at, part), Order: at*8 + min(part, 7), At: written.UnixMilli()}
						if entries = addFiles(entries, row, file); len(entries) > before {
							part++
						}
					}
				}
			case entry.Type == "assistant" && block.Type == "text" && strings.TrimSpace(block.Text) != "":
				if entry.IsAPIError {
					add("notice", strings.TrimSpace(block.Text))
				} else if text, sent := mediaFiles(block.Text, files); text != "" || len(sent) > 0 {
					add("agent", text).Files = sent
				}
			case entry.Type == "assistant" && block.Type == "tool_use" && block.Name == "SubagentHandback":
				// An agent's last word is a call.
				var report struct {
					Message string `json:"message"`
				}
				if json.Unmarshal(block.Input, &report) == nil && strings.TrimSpace(report.Message) != "" {
					add("agent", strings.TrimSpace(report.Message))
				}
			case entry.Type == "assistant" && block.Type == "tool_use":
				if n := len(entries); n == 0 || entries[n-1].Kind != "steps" {
					add("steps", "")
				}
				row := &entries[len(entries)-1]
				row.Steps = append(row.Steps, chatStep{Title: claudeToolTitle(block.Name, block.Input), State: "done", tool: block.ID, pending: true})
				places[block.ID] = [2]int{len(entries) - 1, len(row.Steps) - 1}
			case isAgent && entry.Origin.Kind == "coordinator" && block.Type == "text":
				// Between what Claude Code says about it.
				_, message, _ := strings.Cut(block.Text, "\n")
				message, _, _ = strings.Cut(message, "\n\nThis is how Claude Code")
				said = append(said, message)
			case entry.Type == "user" && !entry.IsMeta && block.Type == "text":
				said = append(said, block.Text)
			case entry.Type == "user" && !entry.IsMeta && block.Type == "image":
				if block.Source.Type == "base64" {
					images = append(images, claudeImage(session, at, i, -1, block))
				}
			}
		}
		if len(said) == 0 && len(images) == 0 {
			continue
		}
		text := strings.TrimSpace(claudeAdded.ReplaceAllString(strings.Join(said, "\n"), ""))
		if strings.HasPrefix(text, "[Request interrupted by user") {
			add("notice", "Stopped")
			continue
		}
		if claudeTags.MatchString(text) {
			continue
		}
		text, files := splitUploads(text)
		// An upload is also in the message as an image.
		if len(files) == 0 {
			files = images
		}
		if text == "" && len(files) == 0 {
			continue
		}
		add("user", text).Files = files
	}
	for id, place := range places {
		if result, found := results[id]; found {
			step := &entries[place[0]].Steps[place[1]]
			step.Detail, step.pending = result.text, false
			if result.failed {
				step.State = "failed"
			}
		}
	}
	return entries
}

// claudeImage is an image in a transcript: in the line at the offset, the jth of its ith block, or that block itself
// when j is negative.
func claudeImage(session string, offset int64, i, j int, block claudeBlock) chatFile {
	name := imageName(block.Source.Kind)
	return chatFile{ID: fmt.Sprintf("cl-%s-%d-%d-%d/%s", strings.NewReplacer("-", "_", ":", ".").Replace(session), offset, i, j+1, name), Name: name}
}

// readClaudeImage reads an image claudeImage named.
func readClaudeImage(path string, offset int64, i, j int) ([]byte, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, errNoFile
	}
	defer file.Close()
	if _, err := file.Seek(offset, io.SeekStart); err != nil {
		return nil, errNoFile
	}
	line, err := bufio.NewReaderSize(io.LimitReader(file, 2*maxUpload), 1<<20).ReadBytes('\n')
	var entry claudeLine
	if err != nil && err != io.EOF || json.Unmarshal(line, &entry) != nil {
		return nil, errNoFile
	}
	blocks := claudeBlocks(entry.Message.Content)
	if i < 0 || i >= len(blocks) {
		return nil, errNoFile
	}
	block := blocks[i]
	if j > 0 {
		inner := claudeBlocks(block.Content)
		if j > len(inner) {
			return nil, errNoFile
		}
		block = inner[j-1]
	}
	data, err := base64.StdEncoding.DecodeString(block.Source.Data)
	if err != nil || len(data) == 0 {
		return nil, errNoFile
	}
	return data, nil
}

// claudeToolTitle says what a tool call does.
func claudeToolTitle(tool string, input json.RawMessage) string {
	arguments := map[string]any{}
	_ = json.Unmarshal(input, &arguments)
	value := func(names ...string) string {
		for _, name := range names {
			if text, ok := arguments[name].(string); ok && text != "" {
				return text
			}
		}
		return ""
	}
	file := value("file_path", "notebook_path", "path")
	if i := strings.LastIndexAny(file, `/\`); i >= 0 && i < len(file)-1 {
		file = file[i+1:]
	}
	verb, subject := "", ""
	switch tool {
	case "Bash", "PowerShell":
		// The description reads better than the command.
		if description := value("description"); description != "" {
			return oneLine(description, 100)
		}
		verb, subject = "Run", value("command")
	case "Read":
		verb, subject = "Read", file
	case "Write":
		verb, subject = "Write", file
	case "Edit", "MultiEdit", "NotebookEdit":
		verb, subject = "Edit", file
	case "Glob", "Grep":
		verb, subject = "Search for", value("pattern")
	case "WebSearch":
		verb, subject = "Search the web for", value("query")
	case "WebFetch":
		verb, subject = "Read", value("url")
	case "Task", "Agent":
		verb, subject = "Start agent:", value("description")
	case "Skill":
		verb, subject = "Use skill", value("skill")
	case "TodoWrite", "TaskCreate", "TaskUpdate":
		return "Update to-do list"
	case "AskUserQuestion":
		return "Ask you"
	case "ExitPlanMode":
		return "Plan"
	default:
		name := tool
		if parts := strings.Split(tool, "__"); len(parts) == 3 {
			name = parts[2]
		}
		verb, subject = strings.ReplaceAll(name, "_", " "), value("query", "name", "title", "description")
	}
	return oneLine(strings.TrimSpace(verb+" "+subject), 100)
}
