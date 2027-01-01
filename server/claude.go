package main

import (
	"bufio"
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

// claudeChats runs Claude Code sessions for clients: `claude --print` with streaming JSON in and out, which is how
// the Agent SDK runs it. A session that isn't running here is read from its transcript.
type claudeChats struct {
	chatHub
	command func(args []string) (*exec.Cmd, error)
	// agents lists the sessions running on this computer, `claude agents --json`.
	agents    func() ([]claudeAgent, error)
	close     func(agent claudeAgent) error
	idleAfter time.Duration

	sendMu    sync.Mutex
	processMu sync.Mutex
	processes map[string]*claudeProcess
	paths     map[string]string // transcripts, by session

	imagesMu sync.Mutex
	images   map[string][]byte // of turns in progress, by file id
	files    diskFiles         // that replies send

	modelCache claudeModelCache
	contexts   claudeContexts
	makeTitle  func(chat string) (string, error)

	waiting     claudeWaitingList
	agentsCache claudeAgentsCache
}

type claudeAgent struct {
	ID        string `json:"id"`
	PID       int    `json:"pid"`
	Kind      string `json:"kind"`
	SessionID string `json:"sessionId"`
	Status    string `json:"status"`
}

// claudeProcess is a running `claude --print` of one session.
type claudeProcess struct {
	id      string
	stdin   io.WriteCloser
	writeMu sync.Mutex
	idle    *time.Timer
	errors  *tailBuffer

	// Guarded by the hub's lock.
	model     string // as chosen, empty for Claude Code's own choice
	turn      *chatTurn
	streaming bool // text is being added to the last agent row
	stopping  bool
	requests  []*claudeRequest

	remoteRequest string // the request that turns on Remote Control

	done chan struct{} // closed once it has exited
	kill func()
	pid  int // Claude Code's, as `claude agents` lists it: the shell that starts it becomes it
}

// claudeRequest is a tool Claude Code asks to use, or questions it asks.
type claudeRequest struct {
	id          string
	toolUseID   string
	input       json.RawMessage
	suggestions []map[string]any
	shown       chatRequest
	questions   []claudeQuestion
	answers     map[string]string
}

type claudeQuestion struct {
	Question string `json:"question"`
	Options  []struct {
		Label       string `json:"label"`
		Description string `json:"description"`
	} `json:"options"`
}

func newClaudeChats() *claudeChats {
	c := &claudeChats{
		chatHub:     newChatHub(),
		command:     claudeCommand,
		agents:      listClaudeAgents,
		idleAfter:   10 * time.Minute,
		processes:   map[string]*claudeProcess{},
		paths:       map[string]string{},
		images:      map[string][]byte{},
		contexts:    claudeContexts{usages: map[string]claudeSizedUsage{}, windows: map[string]claudeWindow{}},
		makeTitle:   makeClaudeTitle,
		waiting:     claudeWaitingList{watching: map[string]bool{}, every: 2 * time.Second, quit: make(chan struct{})},
		agentsCache: claudeAgentsCache{keep: 2 * time.Second},
	}
	c.close = closeClaudeAgent
	return c
}

func listClaudeAgents() ([]claudeAgent, error) {
	result := runClaude([]string{"agents", "--json"}, "")
	var agents []claudeAgent
	if result.status != 0 || json.Unmarshal([]byte(result.output), &agents) != nil {
		return nil, fmt.Errorf("%s", result.failure("claude agents --json"))
	}
	return agents, nil
}

func closeClaudeAgent(agent claudeAgent) error {
	if agent.Kind == "background" {
		if result := runClaude([]string{"stop", agent.ID}, ""); result.status != 0 {
			return fmt.Errorf("%s", result.failure("claude stop"))
		}
		return nil
	}
	return terminateProcess(agent.PID)
}

// running is how many sessions are working here.
func (c *claudeChats) running() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	count := 0
	for id, turn := range c.turns {
		if !turn.ended || c.hasWorkingAgents(id) {
			count++
		}
	}
	return count
}

// Sessions run here look like scripts' to the history, so it's told which they are.

var ownClaudeChatsMu sync.Mutex

func ownClaudeChatsFile() string { return filepath.Join(dataDirectory(), "claude-chats") }

func isOwnClaudeChat(id string) bool {
	ownClaudeChatsMu.Lock()
	defer ownClaudeChatsMu.Unlock()
	data, err := os.ReadFile(ownClaudeChatsFile())
	return err == nil && bytes.Contains(data, []byte(id+"\n"))
}

func rememberClaudeChat(id string) error {
	if isOwnClaudeChat(id) {
		return nil
	}
	ownClaudeChatsMu.Lock()
	defer ownClaudeChatsMu.Unlock()
	if err := os.MkdirAll(dataDirectory(), 0o755); err != nil {
		return err
	}
	file, err := os.OpenFile(ownClaudeChatsFile(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = file.WriteString(id + "\n")
	if closed := file.Close(); err == nil {
		err = closed
	}
	return err
}

func newUUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	b[6], b[8] = b[6]&0x0f|0x40, b[8]&0x3f|0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[:4], b[4:6], b[6:8], b[8:10], b[10:])
}

// transcript is a session's file, or empty.
func (c *claudeChats) transcript(id string) string {
	if session, agent, isAgent := splitClaudeAgent(id); isAgent {
		return claudeAgentTranscript(c.transcript(session), agent)
	}
	if !transcriptIDPattern.MatchString(id) {
		return ""
	}
	c.processMu.Lock()
	defer c.processMu.Unlock()
	if path := c.paths[id]; path != "" {
		if _, err := os.Stat(path); err == nil {
			return path
		}
	}
	home, _ := os.UserHomeDir()
	found, _ := filepath.Glob(filepath.Join(home, ".claude", "projects", "*", id+".jsonl"))
	path, newest := "", time.Time{}
	for _, candidate := range found {
		if info, err := os.Stat(candidate); err == nil && info.ModTime().After(newest) {
			path, newest = candidate, info.ModTime()
		}
	}
	c.paths[id] = path
	return path
}

func (c *claudeChats) transcriptSize(id string) int64 {
	if path := c.transcript(id); path != "" {
		if info, err := os.Stat(path); err == nil {
			return info.Size()
		}
	}
	return 0
}

func (c *claudeChats) messages(id, cursor string) ([]chatEntry, string, error) {
	path := c.transcript(id)
	c.mu.Lock()
	turn := c.turns[id]
	end := int64(-1)
	if turn != nil && !turn.ended {
		end = turn.after
	}
	c.mu.Unlock()
	if path == "" {
		if turn != nil {
			return []chatEntry{}, "", nil
		}
		return nil, "", &requestError{http.StatusNotFound, "That chat no longer exists"}
	}
	entries, next, err := claudeTranscriptPage(path, cursor, end, &c.files)
	c.linkAgents(id, entries)
	if cursor == "" && c.agentWorking(id) {
		for e := range entries {
			for s := range entries[e].Steps {
				if entries[e].Steps[s].pending {
					entries[e].Steps[s].State = "running"
				}
			}
		}
	}
	return entries, next, err
}

// subscribe also signals when a session's transcript grows, since it may be running somewhere else, and when its
// agents start and finish.
func (c *claudeChats) subscribe(id string) (<-chan struct{}, func()) {
	channel, unsubscribe := c.chatHub.subscribe(id)
	done := make(chan struct{})
	go func() {
		ticker := time.NewTicker(2 * time.Second)
		defer ticker.Stop()
		size, working, elsewhere := c.transcriptSize(id), c.workingAgents(id), fmt.Sprint(c.elsewhere(id))
		for {
			select {
			case <-done:
				return
			case <-ticker.C:
				nowSize, nowWorking, nowElsewhere := c.transcriptSize(id), c.workingAgents(id), fmt.Sprint(c.elsewhere(id))
				if nowSize != size || nowWorking != working || nowElsewhere != elsewhere {
					size, working, elsewhere = nowSize, nowWorking, nowElsewhere
					c.notify(id)
				}
			}
		}
	}()
	return channel, func() {
		close(done)
		unsubscribe()
	}
}

func (c *claudeChats) state(id string) chatState {
	state := c.chatHub.state(id)
	if _, _, isAgent := splitClaudeAgent(id); isAgent {
		if c.agentWorking(id) {
			state.Status = "running"
		}
		state.Turn = fmt.Sprintf("read-%d", c.transcriptSize(id))
		return state
	}
	state.Agents = c.subagents(id)
	state.Context = c.context(id)
	c.linkAgents(id, state.Entries)
	state.Elsewhere = c.elsewhere(id)
	waiting := c.waitingEntries(id)
	state.Entries = append(state.Entries, waiting...)
	if state.Status == "idle" {
		// Changes whenever there is more to read.
		state.Turn = fmt.Sprintf("read-%d-%d", c.transcriptSize(id), len(waiting))
	}
	return state
}

func (c *claudeChats) send(message chatMessage) (string, chatEntry, error) {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	return c.sendLocked(message)
}

// sendLocked is send, with sendMu held.
func (c *claudeChats) sendLocked(message chatMessage) (string, chatEntry, error) {
	id := message.id
	if _, _, isAgent := splitClaudeAgent(id); isAgent {
		return id, chatEntry{}, &requestError{http.StatusConflict, "Only Claude can message its agents."}
	}
	content := claudeContent(message)
	model := message.model
	if err := c.dropStale(id); err != nil {
		return id, chatEntry{}, err
	}

	c.processMu.Lock()
	process := c.processes[id]
	c.processMu.Unlock()
	if process == nil {
		folder := message.folder
		args := []string{"--print", "--verbose", "--input-format", "stream-json", "--output-format", "stream-json",
			"--include-partial-messages", "--permission-prompt-tool", "stdio", "--add-dir", uploadsFolder(),
			"--append-system-prompt", mediaNote}
		if id == "" {
			id = newUUID()
			args = append(args, "--session-id", id)
		} else {
			path := c.transcript(id)
			if path == "" {
				return id, chatEntry{}, &requestError{http.StatusNotFound, "That chat no longer exists"}
			}
			folder = claudeFolderOf(path)
			if info, err := os.Stat(folder); folder == "" || err != nil || !info.IsDir() {
				return id, chatEntry{}, &requestError{http.StatusConflict, "The folder this chat works in no longer exists."}
			}
			// Claude Code here can't take the message while it works on the chat elsewhere.
			if !message.takeOver {
				if wait, err := c.shouldWait(id); err != nil {
					return id, chatEntry{}, err
				} else if wait {
					return c.wait(message)
				}
			}
			if err := c.moveHere(id, message.takeOver); err != nil {
				return id, chatEntry{}, err
			}
			args = append(args, "--resume", id)
			// Resumed, it goes on with the model it last answered with.
			if model == "" {
				model = claudeLastUsage(path).model
			}
		}
		if model != "" {
			args = append(args, "--model", model)
		}
		var err error
		if process, err = c.start(id, args, folder); err != nil {
			return id, chatEntry{}, err
		}
		c.mu.Lock()
		process.model = model
		c.mu.Unlock()
	} else if model != "" {
		c.mu.Lock()
		changed := process.model != model
		process.model = model
		c.mu.Unlock()
		if changed {
			if err := process.write(map[string]any{"type": "control_request", "request_id": newUUID(), "request": map[string]any{"subtype": "set_model", "model": model}}); err != nil {
				return id, chatEntry{}, &requestError{http.StatusBadGateway, "Claude stopped. Try again."}
			}
		}
	}

	var entry chatEntry
	c.mu.Lock()
	// Text being streamed goes on in its own row, above the message.
	c.beginTurn(process)
	entry = process.turn.addMessage(message.text, message.files)
	c.mu.Unlock()
	c.notify(id)
	process.idle.Stop()
	if err := process.write(map[string]any{"type": "user", "message": map[string]any{"role": "user", "content": content}, "parent_tool_use_id": nil, "session_id": id}); err != nil {
		return id, chatEntry{}, &requestError{http.StatusBadGateway, "Claude stopped. Try again."}
	}
	return id, entry, nil
}

// moveHere closes a session that is open somewhere else, since two programs writing to one lose messages.
func (c *claudeChats) moveHere(id string, takeOver bool) error {
	for deadline := time.Now().Add(20 * time.Second); ; time.Sleep(time.Second) {
		agents, err := c.agents()
		if err != nil {
			return err
		}
		c.processMu.Lock()
		own := 0
		if process := c.processes[id]; process != nil {
			own = process.pid
		}
		c.processMu.Unlock()
		var open *claudeAgent
		for i := range agents {
			if agents[i].SessionID == id && agents[i].PID != 0 && agents[i].PID != own {
				open = &agents[i]
			}
		}
		if open == nil {
			return nil
		}
		if open.Status == "busy" && !takeOver {
			return &requestError{http.StatusPreconditionRequired, "Claude is working on this on " + hostName() + ". Moving it here stops what it's doing."}
		}
		if time.Now().After(deadline) {
			return &requestError{http.StatusConflict, "This chat couldn't be closed on " + hostName() + "."}
		}
		takeOver = true
		logEvent(fmt.Sprintf("claude chat moving id=%s kind=%s pid=%d", id, open.Kind, open.PID))
		if err := c.close(*open); err != nil {
			logEvent("claude chat close failed error=" + err.Error())
		}
	}
}

// delete removes a session's transcripts, from every folder it worked in, and what Claude Code keeps beside them
// (its agents' transcripts and large tool results). A session working here or open elsewhere is refused.
func (c *claudeChats) delete(id string) error {
	if !transcriptIDPattern.MatchString(id) {
		return &requestError{http.StatusBadRequest, "Only a chat, not one of its agents, can be deleted"}
	}
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	c.processMu.Lock()
	process := c.processes[id]
	c.processMu.Unlock()
	if process != nil {
		c.mu.Lock()
		busy := process.turn != nil && !process.turn.ended
		c.mu.Unlock()
		if busy || c.hasWorkingAgents(id) {
			return &requestError{http.StatusConflict, "Claude is working in this chat. Stop it first."}
		}
		c.forget(process)
		process.idle.Stop()
		_ = process.stdin.Close()
	}
	agents, err := c.agents()
	if err != nil {
		return err
	}
	for _, agent := range agents {
		if agent.SessionID == id && agent.PID != 0 {
			return &requestError{http.StatusConflict, "This chat is open in Claude Code on " + hostName() + ". Close it there first."}
		}
	}
	home, _ := os.UserHomeDir()
	transcripts, _ := filepath.Glob(filepath.Join(home, ".claude", "projects", "*", id+".jsonl"))
	if len(transcripts) == 0 {
		return &requestError{http.StatusNotFound, "That chat no longer exists"}
	}
	for _, transcript := range transcripts {
		if err := os.Remove(transcript); err != nil {
			return err
		}
		if err := os.RemoveAll(strings.TrimSuffix(transcript, ".jsonl")); err != nil {
			return err
		}
	}
	c.processMu.Lock()
	delete(c.paths, id)
	c.processMu.Unlock()
	c.mu.Lock()
	delete(c.turns, id)
	c.mu.Unlock()
	c.dropImages(id)
	c.dropWaiting(id)
	c.contexts.mu.Lock()
	delete(c.contexts.usages, id)
	c.contexts.mu.Unlock()
	return nil
}

// claudeFolderOf is the folder a transcript's session works in, which Claude Code must be resumed from.
func claudeFolderOf(transcript string) string {
	return claudeWorkingDirectory(transcript, filepath.Base(filepath.Dir(transcript)))
}

// claudeContent is a message as Claude Code takes it: its files by path, and images as images too.
func claudeContent(message chatMessage) any {
	said := message.text
	for _, file := range message.files {
		if path, found := uploadPath(file.ID); found {
			said += "\n\n" + uploadNote(file, path)
		}
	}
	said = strings.TrimSpace(said)
	images := uploadedImages(message.files)
	if len(images) == 0 {
		return said
	}
	content := []any{map[string]any{"type": "text", "text": said}}
	for _, image := range images {
		content = append(content, map[string]any{"type": "image", "source": map[string]any{"type": "base64", "media_type": image.kind, "data": base64.StdEncoding.EncodeToString(image.data)}})
	}
	return content
}

// tailBuffer keeps the end of what's written to it.
type tailBuffer struct {
	mu   sync.Mutex
	data []byte
}

func (b *tailBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.data = append(b.data, p...)
	if len(b.data) > 4096 {
		b.data = b.data[len(b.data)-4096:]
	}
	return len(p), nil
}

func (b *tailBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.TrimSpace(string(b.data))
}

func (c *claudeChats) start(id string, args []string, folder string) (*claudeProcess, error) {
	if err := os.MkdirAll(uploadsFolder(), 0o700); err != nil {
		return nil, err
	}
	command, err := c.command(args)
	if err != nil {
		return nil, err
	}
	command.Dir = folder
	if command.Env == nil {
		command.Env = claudeEnvironment()
	}
	hideWindow(command)
	stdin, err := command.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		return nil, err
	}
	process := &claudeProcess{id: id, stdin: stdin, errors: &tailBuffer{}, done: make(chan struct{})}
	command.Stderr = process.errors
	if err := command.Start(); err != nil {
		return nil, &requestError{http.StatusInternalServerError, "Claude Code couldn't be started: " + err.Error()}
	}
	if err := rememberClaudeChat(id); err != nil {
		logEvent("claude chat not remembered error=" + err.Error())
	}
	logEvent(fmt.Sprintf("claude chat started id=%s path=%s", id, folder))
	process.idle = time.AfterFunc(time.Hour, func() { c.closeIdle(process) })
	process.idle.Stop()
	c.processMu.Lock()
	c.processes[id] = process
	c.processMu.Unlock()
	_ = process.write(map[string]any{"type": "control_request", "request_id": newUUID(), "request": map[string]any{"subtype": "initialize"}})
	c.connectRemote(process, folder)
	process.kill = func() { _ = command.Process.Kill() }
	process.pid = command.Process.Pid
	go func() {
		c.read(process, stdout)
		err := command.Wait()
		c.ended(process, err)
		close(process.done)
	}()
	return process, nil
}

// claudeEnvironment is this program's, without what would make Claude Code take itself for part of a session
// that started this program, such as while developing.
func claudeEnvironment() []string {
	var environment []string
	for _, variable := range os.Environ() {
		if name, _, _ := strings.Cut(variable, "="); name != "CLAUDECODE" && (!strings.HasPrefix(name, "CLAUDE_") || name == "CLAUDE_CONFIG_DIR") {
			environment = append(environment, variable)
		}
	}
	return environment
}

func (p *claudeProcess) write(message any) error {
	data, err := json.Marshal(message)
	if err != nil {
		return err
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	_, err = p.stdin.Write(append(data, '\n'))
	return err
}

// connectRemote keeps the session on claude.ai while it runs here, in the Remote Control session it had if it had
// one, so its link stays the same. Without it, closing the session where it ran before leaves it archived there.
// The session isn't archived when this process ends.
func (c *claudeChats) connectRemote(process *claudeProcess, folder string) {
	request := map[string]any{"subtype": "remote_control", "enabled": true, "keep_session_on_exit": true}
	if link := transcriptRemoteURL(process.id); link != "" {
		request["reattach_session_id"] = strings.TrimPrefix(link, "https://claude.ai/code/")
	} else if name := filepath.Base(folder); name != "." && name != string(filepath.Separator) {
		request["name"] = name
	}
	process.remoteRequest = newUUID()
	_ = process.write(map[string]any{"type": "control_request", "request_id": process.remoteRequest, "request": request})
}

var claudeLinksMu sync.Mutex

func claudeLinksFile() string { return filepath.Join(dataDirectory(), "claude-links") }

// savedClaudeLinks are the claude.ai links of sessions run here, by session, since Claude Code doesn't write them
// to the transcript when it runs for a program. Each line is a session and its link,
// and the last line of a session wins.
func savedClaudeLinks() map[string]string {
	claudeLinksMu.Lock()
	defer claudeLinksMu.Unlock()
	links := map[string]string{}
	data, _ := os.ReadFile(claudeLinksFile())
	for _, line := range strings.Split(string(data), "\n") {
		if id, link, found := strings.Cut(line, " "); found && remoteURLPattern.MatchString(link) {
			links[id] = link
		}
	}
	return links
}

func saveClaudeLink(id, link string) error {
	if !remoteURLPattern.MatchString(link) || savedClaudeLinks()[id] == link {
		return nil
	}
	claudeLinksMu.Lock()
	defer claudeLinksMu.Unlock()
	if err := os.MkdirAll(dataDirectory(), 0o755); err != nil {
		return err
	}
	file, err := os.OpenFile(claudeLinksFile(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = file.WriteString(id + " " + link + "\n")
	if closed := file.Close(); err == nil {
		err = closed
	}
	return err
}

// closeIdle ends a session that has had nothing to do, so it can be opened in a terminal.
func (c *claudeChats) closeIdle(process *claudeProcess) {
	c.sendMu.Lock()
	defer c.sendMu.Unlock()
	c.mu.Lock()
	busy := process.turn != nil && !process.turn.ended
	c.mu.Unlock()
	if busy {
		return
	}
	// Its agents would stop with it.
	if c.hasWorkingAgents(process.id) {
		process.idle.Reset(c.idleAfter)
		return
	}
	c.forget(process)
	_ = process.stdin.Close()
}

func (c *claudeChats) forget(process *claudeProcess) {
	c.processMu.Lock()
	defer c.processMu.Unlock()
	if c.processes[process.id] == process {
		delete(c.processes, process.id)
	}
}

func (c *claudeChats) ended(process *claudeProcess, err error) {
	c.forget(process)
	process.idle.Stop()
	logEvent(fmt.Sprintf("claude chat ended id=%s error=%v %s", process.id, err, oneLine(process.errors.String(), 300)))
	c.mu.Lock()
	turn := process.turn
	running := turn != nil && !turn.ended
	stopping := process.stopping
	c.mu.Unlock()
	if !running {
		return
	}
	failure := ""
	if !stopping {
		failure = firstNonEmpty(oneLine(process.errors.String(), 300), "Claude stopped unexpectedly.")
	}
	c.finish(process.id, turn, failure)
}

// beginTurn makes sure a turn is running. The hub's lock is held.
func (c *claudeChats) beginTurn(process *claudeProcess) {
	if process.turn != nil && !process.turn.ended {
		return
	}
	turnID := newUUID()
	c.dropImages(process.id)
	process.turn = &chatTurn{id: turnID, after: c.transcriptSize(process.id), state: chatState{Status: "running", Turn: turnID}}
	process.streaming, process.stopping, process.requests = false, false, nil
	c.turns[process.id] = process.turn
}

// claudeOutput is a line of Claude Code's output.
type claudeOutput struct {
	Type      string  `json:"type"`
	Subtype   string  `json:"subtype"`
	Parent    *string `json:"parent_tool_use_id"` // set for a subagent's
	RequestID string  `json:"request_id"`
	Response  struct {
		Subtype   string `json:"subtype"`
		RequestID string `json:"request_id"`
		Error     string `json:"error"`
		Response  struct {
			SessionURL string `json:"session_url"`
		} `json:"response"`
	} `json:"response"`
	Request struct {
		Subtype     string           `json:"subtype"`
		Tool        string           `json:"tool_name"`
		DisplayName string           `json:"display_name"`
		Title       string           `json:"title"`
		Description string           `json:"description"`
		Input       json.RawMessage  `json:"input"`
		ToolUseID   string           `json:"tool_use_id"`
		Suggestions []map[string]any `json:"permission_suggestions"`
	} `json:"request"`
	Event struct {
		Type  string `json:"type"`
		Delta struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"delta"`
	} `json:"event"`
	Message struct {
		Content json.RawMessage `json:"content"`
	} `json:"message"`
	IsError bool     `json:"is_error"`
	Result  string   `json:"result"`
	Errors  []string `json:"errors"`
}

func (c *claudeChats) read(process *claudeProcess, output io.Reader) {
	reader := bufio.NewReaderSize(output, 256<<10)
	for {
		line, err := reader.ReadBytes('\n')
		var message claudeOutput
		// A login shell may print something of its own first.
		if json.Unmarshal(bytes.TrimSpace(line), &message) == nil {
			c.handle(process, message)
		}
		if err != nil {
			return
		}
	}
}

func (c *claudeChats) handle(process *claudeProcess, message claudeOutput) {
	switch message.Type {
	case "stream_event":
		if message.Parent == nil && message.Event.Delta.Type == "text_delta" {
			c.update(process, func(turn *chatTurn) {
				if !process.streaming {
					if strings.TrimSpace(message.Event.Delta.Text) == "" {
						return
					}
					turn.add("agent", "")
					process.streaming = true
				}
				turn.newest("agent").Text += message.Event.Delta.Text
			})
		}
	case "assistant":
		if message.Parent != nil {
			return
		}
		c.update(process, func(turn *chatTurn) {
			for _, block := range claudeBlocks(message.Message.Content) {
				switch block.Type {
				case "text":
					text, files := mediaFiles(block.Text, &c.files)
					if process.streaming {
						row := turn.newest("agent")
						row.Text, row.Files = text, files
						process.streaming = false
					} else if text != "" || len(files) > 0 {
						turn.add("agent", text)
						turn.newest("agent").Files = files
					}
				case "tool_use":
					if turn.last("steps") == nil {
						turn.add("steps", "")
					}
					steps := &turn.last("steps").Steps
					*steps = append(*steps, chatStep{Title: claudeToolTitle(block.Name, block.Input), State: "running", tool: block.ID})
				}
			}
		})
	case "user":
		if message.Parent != nil {
			return
		}
		c.mu.Lock()
		turn := process.turn
		c.mu.Unlock()
		if turn == nil {
			return
		}
		c.change(process.id, turn, func(turn *chatTurn) {
			for _, block := range claudeBlocks(message.Message.Content) {
				if block.Type != "tool_result" {
					continue
				}
				for e := range turn.state.Entries {
					for i := range turn.state.Entries[e].Steps {
						step := &turn.state.Entries[e].Steps[i]
						if step.tool == block.ToolUseID {
							step.State = "done"
							if block.IsError {
								step.State = "failed"
							}
							step.Detail = limitRunes(messageText(block.Content), 2000)
						}
					}
				}
				if files := c.keepImages(process.id, block); len(files) > 0 {
					n := len(turn.state.Entries)
					row := chatEntry{ID: fmt.Sprintf("live-%s-%d", turn.id, n), Order: liveOrder + int64(n), At: time.Now().UnixMilli()}
					turn.state.Entries = addFiles(turn.state.Entries, row, files...)
				}
			}
		})
	case "control_request":
		if message.Request.Subtype == "can_use_tool" {
			c.ask(process, message)
		} else {
			_ = process.write(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "error", "request_id": message.RequestID, "error": "Not supported"}})
		}
	case "control_response":
		if message.Response.RequestID != process.remoteRequest {
			return
		}
		if message.Response.Subtype != "success" {
			logEvent(fmt.Sprintf("claude chat remote control failed id=%s error=%s", process.id, oneLine(message.Response.Error, 300)))
		} else if err := saveClaudeLink(process.id, message.Response.Response.SessionURL); err != nil {
			logEvent("claude chat link not saved error=" + err.Error())
		}
	case "control_cancel_request":
		c.update(process, func(turn *chatTurn) { process.answered(message.RequestID) })
	case "result":
		c.mu.Lock()
		turn := process.turn
		stopping := process.stopping
		c.mu.Unlock()
		if turn == nil || turn.ended {
			return
		}
		failure := ""
		if message.IsError && !stopping {
			failure = firstNonEmpty(oneLine(message.Result, 500), oneLine(strings.Join(message.Errors, " "), 500), "Claude couldn't finish.")
		}
		// The transcript is written a moment later.
		time.Sleep(400 * time.Millisecond)
		c.finish(process.id, turn, failure)
		process.idle.Reset(c.idleAfter)
		if failure == "" {
			c.titleLater(process.id)
		}
	}
}

// keepImages keeps a tool's images until they can be read from the transcript.
func (c *claudeChats) keepImages(id string, result claudeBlock) []chatFile {
	var files []chatFile
	for _, block := range claudeBlocks(result.Content) {
		if block.Type != "image" || block.Source.Type != "base64" {
			continue
		}
		data, err := base64.StdEncoding.DecodeString(block.Source.Data)
		if err != nil || len(data) == 0 {
			continue
		}
		name := imageName(block.Source.Kind)
		file := chatFile{ID: "cv-" + id + "-" + newUUID() + "/" + name, Name: name}
		c.imagesMu.Lock()
		c.images[file.ID] = data
		c.imagesMu.Unlock()
		files = append(files, file)
	}
	return files
}

func (c *claudeChats) dropImages(id string) {
	c.imagesMu.Lock()
	defer c.imagesMu.Unlock()
	for file := range c.images {
		if strings.HasPrefix(file, "cv-"+id+"-") {
			delete(c.images, file)
		}
	}
}

var claudeImagePattern = regexp.MustCompile(`^cl-([0-9a-f_]{36}(?:\.[A-Za-z0-9_]+)?)-(\d{1,15})-(\d{1,4})-(\d{1,4})/[^/]+$`)

func (c *claudeChats) file(id string) ([]byte, error) {
	c.imagesMu.Lock()
	data, found := c.images[id]
	c.imagesMu.Unlock()
	if found {
		return data, nil
	}
	if strings.HasPrefix(id, "disk-") {
		return c.files.read(id)
	}
	match := claudeImagePattern.FindStringSubmatch(id)
	if match == nil {
		return nil, errNoFile
	}
	path := c.transcript(strings.NewReplacer("_", "-", ".", ":").Replace(match[1]))
	if path == "" {
		return nil, errNoFile
	}
	offset, _ := strconv.ParseInt(match[2], 10, 64)
	i, _ := strconv.Atoi(match[3])
	j, _ := strconv.Atoi(match[4])
	return readClaudeImage(path, offset, i, j)
}

// update changes the turn, starting one when Claude Code goes on by itself, such as when something it left running
// finishes.
func (c *claudeChats) update(process *claudeProcess, apply func(*chatTurn)) {
	c.mu.Lock()
	c.beginTurn(process)
	turn := process.turn
	apply(turn)
	if len(process.requests) > 0 {
		shown := process.requests[0].shown
		turn.state.Status, turn.state.Request = "waiting", &shown
	} else {
		turn.state.Status, turn.state.Request = "running", nil
	}
	c.mu.Unlock()
	process.idle.Stop()
	c.notify(process.id)
}

// Requests

const (
	claudeAllow   = "once"
	claudeSession = "session"
	claudeDeny    = "deny"
)

func (c *claudeChats) ask(process *claudeProcess, message claudeOutput) {
	request := &claudeRequest{id: message.RequestID, toolUseID: message.Request.ToolUseID, input: message.Request.Input}
	if message.Request.Tool == "AskUserQuestion" {
		var asked struct {
			Questions []claudeQuestion `json:"questions"`
		}
		if json.Unmarshal(message.Request.Input, &asked) == nil && len(asked.Questions) > 0 {
			request.questions, request.answers = asked.Questions, map[string]string{}
			request.showQuestion()
		}
	}
	if request.questions == nil {
		for _, suggestion := range message.Request.Suggestions {
			// Only for this chat: the others would be saved on the computer, or change how much it asks.
			if suggestion["type"] == "addRules" {
				suggestion["destination"] = "session"
				request.suggestions = append(request.suggestions, suggestion)
			}
		}
		choices := []string{claudeAllow}
		if len(request.suggestions) > 0 {
			choices = append(choices, claudeSession)
		}
		title, detail := claudeRequestText(message)
		request.shown = chatRequest{ID: request.id, Title: title, Detail: detail, Choices: append(choices, claudeDeny)}
	}
	c.update(process, func(*chatTurn) { process.requests = append(process.requests, request) })
}

func claudeRequestText(message claudeOutput) (string, string) {
	var input struct {
		Command string `json:"command"`
		Path    string `json:"file_path"`
		URL     string `json:"url"`
		Plan    string `json:"plan"`
	}
	_ = json.Unmarshal(message.Request.Input, &input)
	detail := firstNonEmpty(input.Command, input.Path, input.URL, input.Plan)
	if detail == "" {
		detail = string(message.Request.Input)
	}
	title := message.Request.Title
	switch message.Request.Tool {
	case "Bash", "PowerShell":
		title = "Run this command?"
	case "Write", "Edit", "MultiEdit", "NotebookEdit":
		title = "Change this file?"
	case "Read":
		title = "Read this file?"
	case "ExitPlanMode":
		title = "Start on this plan?"
	}
	if title == "" {
		title = "Allow " + firstNonEmpty(message.Request.DisplayName, message.Request.Tool) + "?"
	}
	return oneLine(title, 200), limitRunes(detail, 2000)
}

func (r *claudeRequest) showQuestion() {
	question := r.questions[len(r.answers)]
	var details, choices []string
	for _, option := range question.Options {
		choices = append(choices, option.Label)
		if option.Description != "" {
			details = append(details, option.Label+": "+option.Description)
		}
	}
	// Each question has an id of its own, so a client shows the next one.
	r.shown = chatRequest{ID: fmt.Sprintf("%s-%d", r.id, len(r.answers)), Title: question.Question, Detail: strings.Join(details, "\n\n"), Choices: append(choices, claudeDeny)}
}

// answered takes a request off the list. The hub's lock is held.
func (p *claudeProcess) answered(id string) {
	for i, request := range p.requests {
		if request.id == id {
			p.requests = append(p.requests[:i], p.requests[i+1:]...)
			return
		}
	}
}

func (c *claudeChats) answer(id, shownID, choice string) error {
	c.processMu.Lock()
	process := c.processes[id]
	c.processMu.Unlock()
	gone := &requestError{http.StatusConflict, "That was already answered"}
	if process == nil {
		return gone
	}
	c.mu.Lock()
	if len(process.requests) == 0 || process.requests[0].shown.ID != shownID {
		c.mu.Unlock()
		return gone
	}
	request := process.requests[0]
	allowed := false
	for _, offered := range request.shown.Choices {
		allowed = allowed || offered == choice
	}
	if !allowed {
		c.mu.Unlock()
		return &requestError{http.StatusBadRequest, "That isn't one of the choices"}
	}
	response := map[string]any{"behavior": "allow", "updatedInput": request.input, "toolUseID": request.toolUseID}
	finished := true
	switch {
	case choice == claudeDeny:
		response = map[string]any{"behavior": "deny", "message": "The user said no.", "toolUseID": request.toolUseID}
	case request.questions != nil:
		request.answers[request.questions[len(request.answers)].Question] = choice
		if finished = len(request.answers) >= len(request.questions); finished {
			response["updatedInput"] = map[string]any{"questions": json.RawMessage(claudeQuestions(request.input)), "answers": request.answers}
		} else {
			request.showQuestion()
		}
	case choice == claudeSession:
		response["updatedPermissions"] = request.suggestions
	}
	c.mu.Unlock()
	if finished {
		if err := process.write(map[string]any{"type": "control_response", "response": map[string]any{"subtype": "success", "request_id": request.id, "response": response}}); err != nil {
			return &requestError{http.StatusBadGateway, "Claude stopped. Try again."}
		}
	}
	c.update(process, func(*chatTurn) {
		if finished {
			process.answered(request.id)
		}
	})
	return nil
}

func claudeQuestions(input json.RawMessage) []byte {
	var asked struct {
		Questions json.RawMessage `json:"questions"`
	}
	_ = json.Unmarshal(input, &asked)
	return asked.Questions
}

func (c *claudeChats) stop(id string) error {
	c.processMu.Lock()
	process := c.processes[id]
	c.processMu.Unlock()
	if process == nil {
		// Stopping takes back the messages waiting for Claude elsewhere.
		if c.dropWaiting(id) {
			c.notify(id)
			return nil
		}
		return &requestError{http.StatusConflict, "Claude isn't working on anything here"}
	}
	c.mu.Lock()
	process.stopping = true
	process.requests = nil
	c.mu.Unlock()
	if err := process.write(map[string]any{"type": "control_request", "request_id": newUUID(), "request": map[string]any{"subtype": "interrupt"}}); err != nil {
		return &requestError{http.StatusBadGateway, "Claude already stopped"}
	}
	return nil
}
