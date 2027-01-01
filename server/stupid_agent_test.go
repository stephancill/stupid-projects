package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"os"
	"runtime"
	"strings"
	"testing"
	"time"
)

// fakeStupidAgent answers like stupid-agent-host, with one chat at work.
func fakeStupidAgent() {
	input := bufio.NewScanner(os.Stdin)
	for input.Scan() {
		var request struct {
			ID     int             `json:"id"`
			Method string          `json:"method"`
			Params json.RawMessage `json:"params"`
		}
		_ = json.Unmarshal(input.Bytes(), &request)
		reply := func(result string) { fmt.Printf(`{"id":%d,"result":%s}`+"\n", request.ID, result) }
		switch request.Method {
		case "sessions":
			reply(`[{"id":"A","title":"Fix the bug","preview":"Done","folder":"/tmp/project","updatedAt":5,"status":"running"}]`)
		case "state":
			fmt.Println(`{"event":"changed","session":"A"}`)
			reply(`{"status":"running","entries":[{"id":"s","order":1,"kind":"steps","steps":[{"title":"Run git status","state":"running"}],"at":1}],"request":null,"turn":"0","context":{"used":10,"window":100}}`)
		case "messages":
			reply(`{"entries":[{"id":"u","order":0,"kind":"user","text":"hi","at":1}],"next":"1"}`)
		case "send":
			// The message's row says what was sent, for the test to check.
			text, _ := json.Marshal(string(request.Params))
			reply(`{"id":"B","entry":{"id":"q","order":0,"kind":"user","text":` + string(text) + `,"at":1}}`)
		case "models":
			reply(`{"models":[{"id":"openRouter/openai/gpt-5-mini","name":"gpt-5-mini","detail":"openai/gpt-5-mini","group":"OpenRouter","reasoning":true,"images":false}],"current":"openRouter/openai/gpt-5-mini"}`)
		case "delete":
			fmt.Printf(`{"id":%d,"error":"This chat is working. Stop it first."}`+"\n", request.ID)
		default:
			reply("true")
		}
	}
}

func TestStupidAgentChats(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("stupid agent runs on Macs")
	}
	t.Setenv("FAKE_STUPID_AGENT", "1")
	t.Setenv("STUPID_AGENT_HOST", os.Args[0])
	chats := newStupidAgentChats()
	sessions := make(chan struct{}, 10)
	chats.onSessions = func() { sessions <- struct{}{} }
	if !chats.available() || chats.running() != nil {
		t.Fatal("expected the host to be available and not yet running")
	}
	// Nothing at work is known before the host runs, and listing work doesn't start it.
	if working := chats.working(); len(working) != 0 || chats.running() != nil {
		t.Fatalf("working = %v", working)
	}

	// A new chat takes its folder and model.
	id, entry, err := chats.send(chatMessage{text: "hi", folder: "/tmp/project", model: "openRouter/openai/gpt-5-mini"})
	if err != nil || id != "B" {
		t.Fatalf("send = %q, %v", id, err)
	}
	for _, want := range []string{`"folder":"/tmp/project"`, `"model":"openRouter/openai/gpt-5-mini"`, `"text":"hi"`} {
		if !strings.Contains(entry.Text, want) {
			t.Errorf("sent %s, want %s", entry.Text, want)
		}
	}
	if strings.Contains(entry.Text, `"id"`) {
		t.Errorf("a new chat was sent an id: %s", entry.Text)
	}

	// Its events reach those watching the chat.
	changes, unsubscribe := chats.subscribe("A")
	defer unsubscribe()
	state := chats.state("A")
	if state.Status != "running" || len(state.Entries) != 1 || state.Context == nil || state.Context.Window != 100 {
		t.Fatalf("state = %+v", state)
	}
	select {
	case <-changes:
	case <-time.After(5 * time.Second):
		t.Fatal("no change announced")
	}

	entries, next, err := chats.messages("A", "")
	if err != nil || len(entries) != 1 || entries[0].Text != "hi" || next != "1" {
		t.Fatalf("messages = %+v, %q, %v", entries, next, err)
	}
	past, err := chats.history()
	if err != nil || len(past) != 1 || past[0].Agent != "stupid" || past[0].Path != "/tmp/project" || past[0].Title != "Fix the bug" {
		t.Fatalf("history = %+v, %v", past, err)
	}
	working := chats.working()
	if len(working) != 1 || working[0].ID != "A" || working[0].Status != "running" || working[0].Doing == "" {
		t.Fatalf("working = %+v", working)
	}
	models, err := chats.models("")
	if err != nil || len(models.Models) != 1 || models.Current != "openRouter/openai/gpt-5-mini" || models.Models[0].Group != "OpenRouter" {
		t.Fatalf("models = %+v, %v", models, err)
	}
	// What a model supports is passed on, including that it doesn't take images.
	if encoded, _ := json.Marshal(models.Models[0]); !strings.Contains(string(encoded), `"reasoning":true,"images":false`) {
		t.Fatalf("model = %s", encoded)
	}
	var failed *requestError
	if err := chats.delete("A"); !errors.As(err, &failed) || failed.status != http.StatusConflict {
		t.Fatalf("delete = %v", err)
	}

	// When the host exits, what it ran is gone and the next call starts it again.
	host := chats.running()
	_ = host.stdin.Close()
	select {
	case <-host.done:
	case <-time.After(5 * time.Second):
		t.Fatal("the host didn't stop")
	}
	select {
	case <-sessions:
	case <-time.After(5 * time.Second):
		t.Fatal("the list wasn't refreshed")
	}
	if err := chats.stop("A"); err != nil || chats.running() == nil || chats.running() == host {
		t.Fatalf("stop after a restart = %v", err)
	}
}

func TestStupidAgentIsMissingWithoutItsHost(t *testing.T) {
	t.Setenv("STUPID_AGENT_HOST", t.TempDir()+"/missing")
	chats := newStupidAgentChats()
	if chats.available() {
		t.Fatal("available without a host")
	}
	var failed *requestError
	if _, _, err := chats.send(chatMessage{text: "hi", folder: "/tmp"}); !errors.As(err, &failed) || failed.status != http.StatusNotFound {
		t.Fatalf("send = %v", err)
	}
	if past, err := chats.history(); err != nil || past != nil {
		t.Fatalf("history = %v, %v", past, err)
	}
}
