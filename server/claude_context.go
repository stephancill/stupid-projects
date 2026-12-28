package main

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"sync"
	"time"
)

// chatContext is how much of what its model can take in a session fills, in tokens.
type chatContext struct {
	Used int64 `json:"used"`
	// Window is how much the model takes in, once known.
	Window int64 `json:"window,omitempty"`
}

// claudeUsage is what a session's transcript says it fills, and the model that answered last.
type claudeUsage struct {
	model string
	used  int64
}

// claudeContexts keeps what sessions fill until their transcripts grow, and the models' windows, since reading one
// starts Claude Code.
type claudeContexts struct {
	mu      sync.Mutex
	usages  map[string]claudeSizedUsage // by session
	windows map[string]claudeWindow     // by model
}

type claudeSizedUsage struct {
	claudeUsage
	size int64
}

type claudeWindow struct {
	tokens int64 // 0 when it couldn't be read, or hasn't been yet
	asked  time.Time
}

// claudeWindowsFor is how long a window is kept, or a failure to read one.
const claudeWindowsFor = time.Hour

// context is what a session fills, or nil before its first answer. It doesn't wait for a window that isn't known
// yet: the session changes once it is.
func (c *claudeChats) context(id string) *chatContext {
	path := c.transcript(id)
	if path == "" {
		return nil
	}
	info, err := os.Stat(path)
	if err != nil {
		return nil
	}
	c.contexts.mu.Lock()
	usage, found := c.contexts.usages[id]
	c.contexts.mu.Unlock()
	if !found || usage.size != info.Size() {
		// Where the end has neither an answer nor a summary, such as after a large result, the last figure stands.
		if read := claudeLastUsage(path); read.used > 0 {
			usage.claudeUsage = read
		}
		usage.size = info.Size()
		c.contexts.mu.Lock()
		c.contexts.usages[id] = usage
		c.contexts.mu.Unlock()
	}
	if usage.used == 0 {
		return nil
	}
	context := &chatContext{Used: usage.used}
	// A session in a terminal may use a larger variant of the model, which its transcript doesn't tell.
	if window := c.window(firstNonEmpty(c.runningModel(id), usage.model)); window >= usage.used {
		context.Window = window
	}
	return context
}

// window is how much a model takes in, or 0 while that isn't known. Watched sessions are told when it is.
func (c *claudeChats) window(model string) int64 {
	if model == "" {
		return 0
	}
	c.contexts.mu.Lock()
	defer c.contexts.mu.Unlock()
	known := c.contexts.windows[model]
	if time.Since(known.asked) < claudeWindowsFor {
		return known.tokens
	}
	// The old one stands until there's a new one.
	c.contexts.windows[model] = claudeWindow{tokens: known.tokens, asked: time.Now()}
	go func() {
		var usage struct {
			MaxTokens int64 `json:"maxTokens"`
		}
		err := c.askClaude([]string{"--model", model}, map[string]any{"subtype": "get_context_usage"}, &usage)
		if err != nil || usage.MaxTokens <= 0 {
			// Versions of Claude Code without the request answer with an error.
			message := "no window"
			if err != nil {
				message = err.Error()
			}
			logEvent("claude context window not read model=" + model + " error=" + oneLine(message, 300))
			return
		}
		c.contexts.mu.Lock()
		c.contexts.windows[model] = claudeWindow{tokens: usage.MaxTokens, asked: time.Now()}
		c.contexts.mu.Unlock()
		// Every watched session, since others may work with the model too.
		c.notifyAll()
	}()
	return known.tokens
}

// claudeLastUsage is what a transcript's last answer or summary leaves in the model's context, and the model of its
// last answer, read from its end.
func claudeLastUsage(path string) claudeUsage {
	usage := claudeUsage{}
	file, err := os.Open(path)
	if err != nil {
		return usage
	}
	defer file.Close()
	const tail = 1 << 20
	if info, err := file.Stat(); err == nil && info.Size() > tail {
		_, _ = file.Seek(info.Size()-tail, io.SeekStart)
	}
	data, _ := io.ReadAll(file)
	lines := bytes.Split(data, []byte("\n"))
	for i := len(lines) - 1; i >= 0; i-- {
		if !bytes.Contains(lines[i], []byte(`"model"`)) && !bytes.Contains(lines[i], []byte(`"compact_boundary"`)) {
			continue
		}
		var line claudeLine
		if json.Unmarshal(lines[i], &line) != nil || line.IsSidechain {
			continue
		}
		if line.Type == "system" && line.Subtype == "compact_boundary" && usage.used == 0 {
			usage.used = line.Compacted.PostTokens
			continue
		}
		if model := line.Message.Model; line.Type == "assistant" && model != "" && model != "<synthetic>" {
			usage.model = model
			if usage.used == 0 {
				usage.used = line.Message.Usage.total()
			}
			return usage
		}
	}
	return usage
}
