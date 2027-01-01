package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"sync"
	"time"
)

// stupidAgentChats are chats with stupid agent, the iPhone app's agent, on this Mac: its host program
// (`stupid-agent-host`, from the stupid-agent repository) runs the sessions and answers these calls as JSON lines on
// stdin and stdout, in this API's own row, state and request shapes. One host serves every session; it starts when
// first needed and stays, since its runs go on only while it does.
type stupidAgentChats struct {
	chatHub // subscribers only: the host keeps the turns

	mu   sync.Mutex
	host *stupidAgentHost
	// onSessions is told when a run starts or ends, or a chat is deleted.
	onSessions func()
}

// stupidAgentHost is one run of the host program.
type stupidAgentHost struct {
	stdin   io.WriteCloser
	mu      sync.Mutex // guards writing, next and pending
	next    int
	pending map[int]chan stupidAgentLine
	done    chan struct{}
}

// stupidAgentLine is a line from the host: a reply, with an id, or an event.
type stupidAgentLine struct {
	ID      *int            `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *string         `json:"error"`
	Event   string          `json:"event"`
	Session string          `json:"session"`
}

func newStupidAgentChats() *stupidAgentChats {
	return &stupidAgentChats{chatHub: newChatHub()}
}

// stupidAgentHostPath is the host's executable: `STUPID_AGENT_HOST`, else the signed bundle in ~/Applications, where
// the stupid-agent repository's `scripts/build-host.sh ~/Applications` puts it.
func stupidAgentHostPath() string {
	if path := os.Getenv("STUPID_AGENT_HOST"); path != "" {
		return path
	}
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Applications", "stupid agent host.app", "Contents", "MacOS", "stupid-agent-host")
}

// available is whether the host is installed. Macs only: the agent needs Apple's frameworks and iCloud Keychain.
func (c *stupidAgentChats) available() bool {
	if c == nil || runtime.GOOS != "darwin" {
		return false
	}
	info, err := os.Stat(stupidAgentHostPath())
	return err == nil && !info.IsDir()
}

// hasChats is whether stupid agent has saved a chat on this Mac, so listing them is worth starting the host.
func hasStupidAgentChats() bool {
	home, _ := os.UserHomeDir()
	_, err := os.Stat(filepath.Join(home, "Library", "Application Support", "stupid agent", "Conversations", "index.json"))
	return err == nil
}

// running is the host when it is running, without starting it.
func (c *stupidAgentChats) running() *stupidAgentHost {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.host == nil {
		return nil
	}
	select {
	case <-c.host.done:
		return nil
	default:
		return c.host
	}
}

// ensure starts the host unless it is running.
func (c *stupidAgentChats) ensure() (*stupidAgentHost, error) {
	if host := c.running(); host != nil {
		return host, nil
	}
	if !c.available() {
		return nil, &requestError{http.StatusNotFound, "stupid agent isn't installed on this computer"}
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.host != nil {
		select {
		case <-c.host.done:
		default:
			return c.host, nil
		}
	}
	cmd := exec.Command(stupidAgentHostPath(), "serve")
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("couldn't start stupid agent: %w", err)
	}
	logEvent(fmt.Sprintf("stupid agent started pid=%d", cmd.Process.Pid))
	host := &stupidAgentHost{stdin: stdin, pending: map[int]chan stupidAgentLine{}, done: make(chan struct{})}
	c.host = host
	go func() {
		lines := bufio.NewScanner(stderr)
		for lines.Scan() {
			logEvent("stupid agent: " + lines.Text())
		}
	}()
	go c.read(host, stdout, cmd)
	return host, nil
}

// read hands replies to their calls and events to subscribers until the host exits, then fails what is waiting.
func (c *stupidAgentChats) read(host *stupidAgentHost, stdout io.Reader, cmd *exec.Cmd) {
	lines := bufio.NewScanner(stdout)
	lines.Buffer(make([]byte, 0, 1<<20), 64<<20)
	for lines.Scan() {
		var line stupidAgentLine
		if err := json.Unmarshal(lines.Bytes(), &line); err != nil {
			logEvent("stupid agent sent something unreadable error=" + err.Error())
			continue
		}
		switch {
		case line.ID != nil:
			host.mu.Lock()
			reply := host.pending[*line.ID]
			delete(host.pending, *line.ID)
			host.mu.Unlock()
			if reply != nil {
				reply <- line
			}
		case line.Event == "changed":
			c.notify(line.Session)
		case line.Event == "sessions":
			if c.onSessions != nil {
				c.onSessions()
			}
		}
	}
	err := cmd.Wait()
	logEvent(fmt.Sprintf("stupid agent stopped error=%v", err))
	close(host.done)
	host.mu.Lock()
	for id, reply := range host.pending {
		message := "stupid agent stopped"
		reply <- stupidAgentLine{ID: &id, Error: &message}
	}
	host.pending = map[int]chan stupidAgentLine{}
	host.mu.Unlock()
	c.notifyAll()
	if c.onSessions != nil {
		c.onSessions()
	}
}

// call sends a request to the host, starting it when needed, and decodes its result into `result`.
func (c *stupidAgentChats) call(method string, params map[string]any, result any, timeout time.Duration) error {
	host, err := c.ensure()
	if err != nil {
		return err
	}
	reply := make(chan stupidAgentLine, 1)
	host.mu.Lock()
	host.next++
	id := host.next
	host.pending[id] = reply
	request, _ := json.Marshal(map[string]any{"id": id, "method": method, "params": params})
	_, err = host.stdin.Write(append(request, '\n'))
	if err != nil {
		delete(host.pending, id)
	}
	host.mu.Unlock()
	if err != nil {
		return fmt.Errorf("couldn't reach stupid agent: %w", err)
	}
	select {
	case line := <-reply:
		if line.Error != nil {
			return stupidAgentFailure(*line.Error)
		}
		if result == nil {
			return nil
		}
		return json.Unmarshal(line.Result, result)
	case <-time.After(timeout):
		host.mu.Lock()
		delete(host.pending, id)
		host.mu.Unlock()
		return errors.New("stupid agent didn't answer in time")
	}
}

// stupidAgentFailure is an error the host reported, with the status its words call for.
func stupidAgentFailure(message string) error {
	switch message {
	case "No such chat":
		return &requestError{http.StatusNotFound, message}
	case "This chat is working. Stop it first.":
		return &requestError{http.StatusConflict, message}
	case "stupid agent stopped":
		return errors.New(message)
	}
	return &requestError{http.StatusBadRequest, message}
}

const stupidAgentTimeout = 30 * time.Second

// stupidAgentSession is a session as the host lists it.
type stupidAgentSession struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Preview   string `json:"preview"`
	Folder    string `json:"folder"`
	UpdatedAt int64  `json:"updatedAt"`
	Status    string `json:"status"`
}

func (c *stupidAgentChats) sessions() ([]stupidAgentSession, error) {
	var sessions []stupidAgentSession
	err := c.call("sessions", map[string]any{}, &sessions, stupidAgentTimeout)
	return sessions, err
}

// history is every saved chat, for `GET /api/sessions`. It starts the host only once a chat has been saved.
func (c *stupidAgentChats) history() ([]pastSession, error) {
	if !c.available() || c.running() == nil && !hasStupidAgentChats() {
		return nil, nil
	}
	sessions, err := c.sessions()
	if err != nil {
		return nil, err
	}
	found := make([]pastSession, 0, len(sessions))
	for _, session := range sessions {
		found = append(found, pastSession{
			Agent: "stupid", ID: session.ID, Title: session.Title, Preview: session.Preview, Path: session.Folder,
			UpdatedAt: session.UpdatedAt,
		})
	}
	return found, nil
}

// working lists the chats at work, without starting the host.
func (c *stupidAgentChats) working() []workingSession {
	if c == nil || c.running() == nil {
		return nil
	}
	sessions, err := c.sessions()
	if err != nil {
		return nil
	}
	found := []workingSession{}
	for _, session := range sessions {
		if session.Status != "running" && session.Status != "waiting" {
			continue
		}
		found = append(found, workingSession{ID: session.ID, Status: session.Status, Doing: doing(c.state(session.ID).Entries)})
	}
	sort.Slice(found, func(i, j int) bool { return found[i].ID < found[j].ID })
	return found
}

func (c *stupidAgentChats) messages(id, cursor string) ([]chatEntry, string, error) {
	params := map[string]any{"id": id}
	if cursor != "" {
		params["cursor"] = cursor
	}
	var page struct {
		Entries []chatEntry `json:"entries"`
		Next    *string     `json:"next"`
	}
	if err := c.call("messages", params, &page, stupidAgentTimeout); err != nil {
		return nil, "", err
	}
	next := ""
	if page.Next != nil {
		next = *page.Next
	}
	if page.Entries == nil {
		page.Entries = []chatEntry{}
	}
	return page.Entries, next, nil
}

func (c *stupidAgentChats) send(sent chatMessage) (string, chatEntry, error) {
	params := map[string]any{"text": sent.text}
	if sent.id != "" {
		params["id"] = sent.id
	} else {
		params["folder"] = sent.folder
	}
	if sent.model != "" {
		params["model"] = sent.model
	}
	files := []map[string]string{}
	for _, file := range sent.files {
		path, found := uploadPath(file.ID)
		if !found {
			return "", chatEntry{}, &requestError{http.StatusBadRequest, "A file is missing. Send it again."}
		}
		files = append(files, map[string]string{"path": path, "name": file.Name})
	}
	if len(files) > 0 {
		params["files"] = files
	}
	var reply struct {
		ID    string    `json:"id"`
		Entry chatEntry `json:"entry"`
	}
	// Choosing a model can list an account's models first.
	if err := c.call("send", params, &reply, 2*time.Minute); err != nil {
		return "", chatEntry{}, err
	}
	return reply.ID, reply.Entry, nil
}

func (c *stupidAgentChats) stop(id string) error {
	return c.call("stop", map[string]any{"id": id}, nil, stupidAgentTimeout)
}

func (c *stupidAgentChats) answer(id, request, choice string) error {
	return c.call("answer", map[string]any{"id": id, "request": request, "choice": choice}, nil, stupidAgentTimeout)
}

func (c *stupidAgentChats) delete(id string) error {
	return c.call("delete", map[string]any{"id": id}, nil, stupidAgentTimeout)
}

// state is the turn in progress. The host is asked each time: it's on this Mac, and answers from memory.
func (c *stupidAgentChats) state(id string) chatState {
	var state chatState
	if err := c.call("state", map[string]any{"id": id}, &state, stupidAgentTimeout); err != nil {
		return chatState{Status: "idle", Entries: []chatEntry{}, Error: err.Error()}
	}
	if state.Entries == nil {
		state.Entries = []chatEntry{}
	}
	return state
}

// models lists every account's models, which can take a while when a server doesn't answer.
func (c *stupidAgentChats) models(id string) (chatModels, error) {
	params := map[string]any{}
	if id != "" {
		params["id"] = id
	}
	var models chatModels
	err := c.call("models", params, &models, 2*time.Minute)
	return models, err
}
