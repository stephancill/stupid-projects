package main

import (
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"slices"
	"strings"
	"testing"
)

func TestClaudeModels(t *testing.T) {
	c, home := testClaude(t)
	var started [][]string
	c.command = func(args []string) (*exec.Cmd, error) {
		started = append(started, args)
		command := exec.Command(os.Args[0])
		command.Env = append(os.Environ(), "FAKE_CLAUDE=1")
		return command, nil
	}
	models, err := c.models("")
	if err != nil || len(models.Models) != 3 || models.Models[2] != (chatModel{ID: "haiku", Name: "Haiku 5.5"}) || models.Current != "default" {
		t.Fatalf("%+v %v", models, err)
	}
	if _, err := c.models(""); err != nil || len(started) != 1 {
		t.Error("not kept", len(started), err)
	}

	// A session goes on with the model it last answered with.
	id := sessionID(1)
	writeTranscript(t, home, home, id, 0,
		`{"type":"assistant","message":{"model":"claude-haiku-5-5","content":[{"type":"text","text":"hi"}]}}`,
		`{"type":"assistant","isSidechain":true,"message":{"model":"claude-opus-5-5","content":"an agent"}}`,
		`{"type":"assistant","message":{"model":"<synthetic>","content":"No response requested."}}`)
	if models, err := c.models(id); err != nil || models.Current != "haiku" {
		t.Fatalf("%+v %v", models, err)
	}
	if _, _, err := c.send(chatMessage{id: id, text: "please wait"}); err != nil {
		t.Fatal(err)
	}
	if args := started[len(started)-1]; !slices.Contains(args, "--resume") || args[slices.Index(args, "--model")+1] != "claude-haiku-5-5" {
		t.Error(args)
	}

	// Choosing another while it runs switches it.
	waitFor(t, "work", func() bool { return len(c.state(id).Entries) == 2 })
	if _, _, err := c.send(chatMessage{id: id, text: "please wait", model: "opus"}); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "the switch", func() bool {
		for _, entry := range c.state(id).Entries {
			if entry.Text == "now opus" {
				return true
			}
		}
		return false
	})
	if models, err := c.models(id); err != nil || models.Current != "opus" {
		t.Errorf("%+v %v", models, err)
	}

	// A new chat starts on the one chosen.
	if _, _, err := c.send(chatMessage{text: "please wait", folder: home, model: "haiku"}); err != nil {
		t.Fatal(err)
	}
	if args := started[len(started)-1]; !slices.Contains(args, "--session-id") || args[slices.Index(args, "--model")+1] != "haiku" {
		t.Error(args)
	}
}

func TestOpenCodeModels(t *testing.T) {
	c := newOpenCodeChats()
	answers := map[string]string{
		"GET /api/provider":             `{"data":[{"id":"openai","name":"OpenAI"}]}`,
		"GET /api/model":                `{"data":[{"id":"gpt-6","providerID":"openai","name":"GPT-6","enabled":true,"status":"active"},{"id":"old","providerID":"openai","name":"Old","enabled":true,"status":"deprecated"},{"id":"x/y","providerID":"openrouter","name":"Y","enabled":true,"status":"beta"},{"id":"off","providerID":"openai","name":"Off","enabled":false}]}`,
		"GET /api/model/default":        `{"data":{"id":"gpt-6","providerID":"openai"}}`,
		"GET /api/session/ses_1":        `{"data":{"id":"ses_1","model":{"id":"x/y","providerID":"openrouter"}}}`,
		"GET /api/session/ses_2":        `{"data":{"id":"ses_2"}}`,
		"POST /api/session/ses_2/model": ``,
		"PUT /api/experimental/session/ses_1/instructions/entries/sending-files": "",
		"POST /api/session/ses_1/prompt":                                         `{"data":{"id":"msg_1"}}`,
		"PUT /api/experimental/session/ses_2/instructions/entries/sending-files": "",
		"POST /api/session/ses_2/prompt":                                         `{"data":{"id":"msg_2"}}`,
		"POST /api/session":                                                      `{"data":{"id":"ses_3"}}`,
		"PUT /api/experimental/session/ses_3/instructions/entries/sending-files": "",
		"POST /api/session/ses_3/prompt":                                         `{"data":{"id":"msg_3"}}`,
	}
	var calls []string
	c.call = func(method, path string, body, value any) error {
		data, _ := json.Marshal(body)
		calls = append(calls, method+" "+path+" "+string(data))
		answer, found := answers[method+" "+path]
		if !found {
			return errors.New("unexpected " + method + " " + path)
		}
		if answer == "" {
			return nil
		}
		return json.Unmarshal([]byte(answer), value)
	}
	models, err := c.models("")
	if err != nil || len(models.Models) != 2 || models.Models[0] != (chatModel{ID: "openai/gpt-6", Name: "GPT-6", Group: "OpenAI"}) || models.Models[1].ID != "openrouter/x/y" || models.Models[1].Group != "openrouter" || models.Current != "openai/gpt-6" {
		t.Fatalf("%+v %v", models, err)
	}
	if models, err := c.models("ses_1"); err != nil || models.Current != "openrouter/x/y" {
		t.Errorf("%+v %v", models, err)
	}

	// Sending the model a session has already changes nothing.
	calls = nil
	if _, _, err := c.send(chatMessage{id: "ses_1", text: "hi", model: "openrouter/x/y"}); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(calls, "\n"), "/model") {
		t.Error(calls)
	}
	if _, _, err := c.send(chatMessage{id: "ses_2", text: "hi", model: "openrouter/x/y"}); err != nil {
		t.Fatal(err)
	}
	if !slices.Contains(calls, `POST /api/session/ses_2/model {"model":{"id":"x/y","providerID":"openrouter"}}`) {
		t.Error(calls)
	}
	if _, _, err := c.send(chatMessage{text: "hi", folder: "/tmp", model: "openai/gpt-6"}); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(calls, "\n"), `"model":{"id":"gpt-6","providerID":"openai"}`) {
		t.Error(calls)
	}
	if _, _, err := c.send(chatMessage{id: "ses_1", text: "hi", model: "gpt-6"}); err == nil {
		t.Error("a model without its provider was sent")
	}
}

func TestChatModelPattern(t *testing.T) {
	for _, id := range []string{"opus", "claude-opus-5-5[1m]", "openai/gpt-6", "openrouter/~openai/gpt-luna-latest", "openrouter/~z-ai/glm-flash-latest:tee"} {
		if !chatModelPattern.MatchString(id) {
			t.Error("refused", id)
		}
	}
	for _, id := range []string{"", "--model", "~/model", "a b", "a\nb"} {
		if chatModelPattern.MatchString(id) {
			t.Error("accepted", id)
		}
	}
}
