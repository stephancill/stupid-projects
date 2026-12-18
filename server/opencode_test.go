package main

import (
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestOpenCodeSessionMessage(t *testing.T) {
	var calls []string
	fake := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		calls = append(calls, r.URL.Path+" "+string(body))
		fmt.Fprint(w, `{"data":{"id":"ses_1"}}`)
	}))
	defer fake.Close()
	openCodeCached = &openCodeConnection{local: fake.URL, tailnet: "http://100.64.0.1:1", token: "t"}
	defer func() { openCodeCached = nil }()

	for message, want := range map[string]int{"": 1, "hello": 2} {
		calls = nil
		id, link, err := openCodeSession("/code/app", "app", message)
		if err != nil || id != "ses_1" || !strings.Contains(link, "/session/ses_1?") {
			t.Fatal(id, link, err)
		}
		if len(calls) != want {
			t.Errorf("message %q: calls %q", message, calls)
		}
		if want == 2 && calls[1] != `/api/session/ses_1/prompt {"text":"hello"}` {
			t.Error(calls[1])
		}
	}
}

func TestOpenCodeTitle(t *testing.T) {
	for title, want := range map[string]string{"New session - 2026-12-18T04:43:00.123Z": "", "Child session - 2026-12-18T04:43:00.123Z": "", "Fix the list": "Fix the list"} {
		if got := openCodeTitle(title); got != want {
			t.Errorf("%q: got %q", title, got)
		}
	}
}
