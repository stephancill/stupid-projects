package main

import (
	"os"
	"os/exec"
	"slices"
	"sync/atomic"
	"testing"
)

func TestClaudeContext(t *testing.T) {
	c, home := testClaude(t)
	var asked atomic.Int32
	command := c.command
	c.command = func(args []string) (*exec.Cmd, error) {
		if args[slices.Index(args, "--model")+1] != "claude-haiku-5-5" {
			t.Error(args)
		}
		asked.Add(1)
		return command(args)
	}
	id := sessionID(1)
	answer := `{"type":"assistant","message":{"model":"claude-haiku-5-5","content":[],"usage":{"input_tokens":2,"cache_creation_input_tokens":1000,"cache_read_input_tokens":50000,"output_tokens":300}}}`
	writeTranscript(t, home, home, id, 0,
		`{"type":"user","message":{"content":"hi"}}`, answer,
		`{"type":"assistant","isSidechain":true,"message":{"model":"claude-opus-5-5","content":"an agent","usage":{"input_tokens":7}}}`,
		`{"type":"assistant","message":{"model":"<synthetic>","content":"No response requested.","usage":{"input_tokens":0}}}`)
	changes, unsubscribe := c.subscribe(id)
	defer unsubscribe()
	if context := c.state(id).Context; context == nil || context.Used != 51302 || context.Window != 0 {
		t.Fatalf("%+v", context)
	}
	// The window follows, and watching clients are told.
	<-changes
	if context := c.state(id).Context; context == nil || *context != (chatContext{Used: 51302, Window: 200000}) {
		t.Errorf("%+v", context)
	}
	if asked.Load() != 1 {
		t.Error("asked", asked.Load(), "times")
	}

	grow := func(line string) {
		file, err := os.OpenFile(c.transcript(id), os.O_APPEND|os.O_WRONLY, 0)
		if err != nil {
			t.Fatal(err)
		}
		defer file.Close()
		if _, err := file.WriteString(line + "\n"); err != nil {
			t.Fatal(err)
		}
	}
	grow(`{"type":"system","subtype":"compact_boundary","compactMetadata":{"preTokens":51302,"postTokens":6853}}`)
	if context := c.state(id).Context; context == nil || context.Used != 6853 {
		t.Errorf("after a summary %+v", context)
	}
	grow(answer)
	if context := c.state(id).Context; context == nil || context.Used != 51302 {
		t.Errorf("after another answer %+v", context)
	}
	// More than the window known for the model: a larger variant.
	grow(`{"type":"assistant","message":{"model":"claude-haiku-5-5","content":[],"usage":{"input_tokens":300000}}}`)
	if context := c.state(id).Context; context == nil || *context != (chatContext{Used: 300000}) {
		t.Errorf("past the window %+v", context)
	}

	fresh := sessionID(2)
	writeTranscript(t, home, home, fresh, 0, `{"type":"user","message":{"content":"hi"}}`)
	if context := c.state(fresh).Context; context != nil {
		t.Errorf("before an answer %+v", context)
	}
}
