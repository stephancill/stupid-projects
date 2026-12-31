package main

import (
	"encoding/json"
	"errors"
	"strings"
	"testing"
)

func TestOpenCodeChat(t *testing.T) {
	c := newOpenCodeChats()
	answers := map[string]string{}
	var calls []string
	c.call = func(method, path string, body, value any) error {
		data, _ := json.Marshal(body)
		calls = append(calls, method+" "+path+" "+string(data))
		answer, found := answers[method+" "+strings.SplitN(path, "?", 2)[0]]
		if !found {
			return errors.New("unexpected " + method + " " + path)
		}
		return json.Unmarshal([]byte(answer), value)
	}
	answers["GET /api/session/active"] = `{"data":{"ses_1":{}}}`
	answers["GET /api/session/ses_1/message"] = `{"data":[
		{"id":"msg_5","type":"assistant","time":{"created":50},"content":[{"type":"text","text":"Working"}]},
		{"id":"msg_4","type":"user","time":{"created":40},"text":"more"},
		{"id":"msg_3","type":"idle","time":{"created":30},"outcome":"interrupted"},
		{"id":"msg_2b","type":"assistant","time":{"created":25},"error":{"message":"Step interrupted"}},
		{"id":"msg_2","type":"assistant","time":{"created":20},"content":[{"type":"reasoning","text":"hm"},{"type":"tool","name":"read","state":{"status":"completed","input":{"filePath":"/a/b.png"},"content":[{"type":"text","text":"ok"},{"type":"file","uri":"data:image/png;base64,cG5n","mime":"image/png","name":"/a/b.png"}]}}]},
		{"id":"msg_1","type":"user","time":{"created":10},"text":"hi"}],"cursor":{"next":"older"}}`
	answers["GET /api/session/ses_1/permission"] = `{"data":[{"id":"per_1","action":"bash","resources":["ls"]}]}`
	answers["GET /api/session/ses_1/form"] = `{"data":[{"id":"frm_1","title":"Questions","fields":[{"key":"q","title":"Color?","options":[{"value":"r","label":"Red"}]}]}]}`
	answers["GET /api/session/ses_1/message/msg_2"] = `{"data":{"id":"msg_2","type":"assistant","content":[{"type":"reasoning"},{"type":"tool","state":{"content":[{"type":"text"},{"type":"file","uri":"data:image/png;base64,cG5n","mime":"image/png"}]}}]}}`
	answers["POST /api/session/ses_1/permission/per_1/reply"] = `{}`
	answers["POST /api/session/ses_1/form/frm_1/reply"] = `{}`

	entries, next, err := c.messages("ses_1", "")
	if err != nil || next != "" || len(entries) != 4 {
		t.Fatalf("%+v %q %v", entries, next, err)
	}
	if entries[1].Steps[0] != (chatStep{Title: "Read b.png", Detail: "ok", State: "done"}) || entries[2].Files[0].Name != "b.png" || entries[3].Text != "Stopped" {
		t.Errorf("%+v", entries)
	}
	if data, err := c.file(entries[2].Files[0].ID); err != nil || string(data) != "png" {
		t.Error(string(data), err)
	}
	for _, bad := range []string{"", "oc-ses_1-msg_2-c-9-0/b.png", "oc-ses_1-msg_2-c--1-0/b.png", "oc-../x-msg_2-c-0-0/b.png"} {
		if _, err := c.file(bad); err == nil {
			t.Error("found", bad)
		}
	}

	if !c.refresh("ses_1") || c.refresh("ses_1") {
		t.Error("changes")
	}
	state := c.state("ses_1")
	if state.Status != "waiting" || len(state.Entries) != 2 || state.Entries[0].ID != "msg_4-0" || state.Entries[0].Order != 40*64 || state.Request.Title != "Run this command?" {
		t.Errorf("%+v %+v", state, state.Request)
	}
	if c.answer("ses_1", "per_1", "maybe") == nil {
		t.Error("a wrong answer was accepted")
	}
	if err := c.answer("ses_1", "per_1", "once"); err != nil || !strings.HasSuffix(calls[len(calls)-1], `{"decision":"once"}`) {
		t.Error(err, calls[len(calls)-1])
	}
	c.refresh("ses_1")
	if request := c.state("ses_1").Request; request == nil || strings.Join(request.Choices, " ") != "Red deny" {
		t.Errorf("%+v", request)
	}
	if err := c.answer("ses_1", "frm_1", "Red"); err != nil || !strings.HasSuffix(calls[len(calls)-1], `{"answer":{"q":"r"}}`) {
		t.Error(err, calls[len(calls)-1])
	}

	answers["GET /api/session/active"] = `{"data":{}}`
	c.refresh("ses_1")
	if state := c.state("ses_1"); state.Status != "idle" || len(state.Entries) != 0 || state.Turn == "" {
		t.Errorf("%+v", state)
	}

	answers["POST /api/session"] = `{"data":{"id":"ses_2"}}`
	answers["POST /api/session/ses_2/prompt"] = `{"data":{"id":"msg_9"}}`
	answers["PUT /api/experimental/session/ses_2/instructions/entries/sending-files"] = `{}`
	id, entry, err := c.send(chatMessage{text: "hello", folder: "/p"})
	if err != nil || id != "ses_2" || entry.ID != "msg_9-0" || c.state(id).Status != "running" {
		t.Error(id, entry, err)
	}
	if _, _, err := c.messages("../x", ""); err == nil {
		t.Error("a bad id was accepted")
	}
}
