package main

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestOpenCodeEditAndFork(t *testing.T) {
	c := newOpenCodeChats()
	answers := map[string]string{}
	var calls []string
	active := `{"data":{"ses_1":{}}}`
	c.call = func(method, path string, body, value any) error {
		data, _ := json.Marshal(body)
		calls = append(calls, method+" "+path+" "+string(data))
		key := method + " " + strings.SplitN(path, "?", 2)[0]
		if key == "GET /api/session/active" {
			return json.Unmarshal([]byte(active), value)
		}
		if key == "POST /api/session/ses_1/interrupt" {
			active = `{"data":{}}`
		}
		answer, found := answers[key]
		if !found {
			return &openCodeStatusError{404, "unexpected " + key}
		}
		return json.Unmarshal([]byte(answer), value)
	}
	answers["GET /api/session/ses_1/message/msg_1"] = `{"data":{"id":"msg_1","type":"user","text":"hi"}}`
	answers["GET /api/session/ses_1/message/msg_2"] = `{"data":{"id":"msg_2","type":"assistant"}}`
	for _, path := range []string{"/interrupt", "/revert/stage", "/revert/commit", "/prompt"} {
		answers["POST /api/session/ses_1"+path] = `{"data":{"id":"msg_9"}}`
	}
	answers["PUT /api/experimental/session/ses_1/instructions/entries/sending-files"] = `{}`

	for _, bad := range []string{"msg_2-0", "msg_1-1", "msg_x-0", "live-0"} {
		if _, _, err := c.edit(bad, chatMessage{id: "ses_1", text: "x"}); err == nil {
			t.Error("edited", bad)
		}
	}
	calls = nil
	id, entry, err := c.edit("msg_1-0", chatMessage{id: "ses_1", text: "hello"})
	if err != nil || id != "ses_1" || entry.ID != "msg_9-0" || entry.Text != "hello" {
		t.Fatal(id, entry, err)
	}
	var sent []string
	for _, call := range calls {
		if strings.HasPrefix(call, "POST") {
			sent = append(sent, call)
		}
	}
	want := []string{
		`POST /api/session/ses_1/interrupt {}`,
		`POST /api/session/ses_1/revert/stage {"files":false,"messageID":"msg_1"}`,
		`POST /api/session/ses_1/revert/commit {}`,
		`POST /api/session/ses_1/prompt {"text":"hello"}`,
	}
	if strings.Join(sent, "\n") != strings.Join(want, "\n") {
		t.Errorf("sent\n%s", strings.Join(sent, "\n"))
	}

	// OpenCode from before forking.
	if _, _, err := c.fork("msg_1-0", chatMessage{id: "ses_1", text: "x"}); err == nil || !strings.Contains(err.Error(), "Update OpenCode") {
		t.Error(err)
	}
	answers["POST /api/session/ses_1/fork"] = `{"data":{"id":"ses_3"}}`
	answers["POST /api/session/ses_3/prompt"] = `{"data":{"id":"msg_10"}}`
	answers["PUT /api/experimental/session/ses_3/instructions/entries/sending-files"] = `{}`
	calls = nil
	id, entry, err = c.fork("msg_1-0", chatMessage{id: "ses_1", text: "again"})
	if err != nil || id != "ses_3" || entry.Text != "again" {
		t.Fatal(id, entry, err)
	}
	if !strings.Contains(strings.Join(calls, "\n"), `POST /api/session/ses_1/fork {"before":"msg_1"}`) {
		t.Errorf("calls\n%s", strings.Join(calls, "\n"))
	}
}
