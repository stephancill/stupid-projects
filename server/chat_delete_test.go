package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

func TestHermesHistoryPagesSourcesAndLastSaid(t *testing.T) {
	var mu sync.Mutex
	asked := map[string]bool{}
	deleted := ""
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		query := r.URL.Query()
		switch {
		case r.Method == http.MethodDelete:
			deleted = r.URL.Path
			fmt.Fprint(w, `{"deleted":true}`)
		case r.URL.Path == "/api/sessions":
			source, offset := query.Get("source"), query.Get("offset")
			asked[source+"@"+offset] = true
			rows := []string{}
			switch {
			case source == "telegram" && offset == "0":
				// A full page, and a pinned session after it; Hermes says there is no more.
				for i := range hermesListPage {
					rows = append(rows, fmt.Sprintf(`{"id":"t%d","title":"T%d","preview":"first","started_at":%d,"message_count":2}`, i, i, 1000+i))
				}
				rows = append(rows, `{"id":"pin","title":"Pinned","started_at":1,"message_count":2,"pinned":true}`)
			case source == "telegram":
				rows = append(rows, `{"id":"old","title":"Old","started_at":1,"message_count":2}`, `{"id":"pin","title":"Pinned","started_at":1,"message_count":2,"pinned":true}`)
			case source == "discord":
				rows = append(rows, `{"id":"d","title":null,"preview":"hi","started_at":5000,"last_active":6000,"message_count":3}`)
			}
			fmt.Fprintf(w, `{"data":[%s],"has_more":false}`, strings.Join(rows, ","))
		case strings.HasSuffix(r.URL.Path, "/messages"):
			fmt.Fprint(w, `{"data":[
				{"id":9,"role":"assistant","content":"","tool_calls":[{"id":"c","function":{"name":"x","arguments":"{}"}}]},
				{"id":8,"role":"assistant","content":"the answer\nMEDIA:/tmp/a.png"},
				{"id":7,"role":"user","content":"the question"}]}`)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)
	t.Setenv("HOME", t.TempDir())
	h := newHermesChats(func() (string, string) { return server.URL, "key" })

	page, _, err := history("", "", 5, h, nil)
	if err != nil {
		t.Fatal(err)
	}
	if page[0].ID != "d" || page[0].Title != "hi" || page[0].Preview != "the answer" {
		t.Errorf("first row %+v", page[0])
	}
	all, _, _ := history("", "", maxHistoryPage*3, h, nil)
	ids := map[string]int{}
	for _, s := range all {
		ids[s.ID]++
	}
	if len(all) != hermesListPage+3 || ids["old"] != 1 || ids["pin"] != 1 {
		t.Errorf("listed %d sessions, old %d, pinned %d", len(all), ids["old"], ids["pin"])
	}
	mu.Lock()
	if !asked["telegram@200"] || asked["discord@200"] || asked["cron@0"] || asked["oneshot@0"] {
		t.Errorf("asked %v", asked)
	}
	mu.Unlock()

	if err := h.delete("d"); err != nil {
		t.Fatal(err)
	}
	if deleted != "/api/sessions/d" {
		t.Errorf("deleted %q", deleted)
	}
}

func TestClaudeDelete(t *testing.T) {
	c, home := testClaude(t)
	id := "0123abcd-0000-4000-8000-000000000001"
	var paths []string
	for _, folder := range []string{"-a", "-b"} {
		directory := filepath.Join(home, ".claude", "projects", folder)
		if err := os.MkdirAll(filepath.Join(directory, id, "subagents"), 0o755); err != nil {
			t.Fatal(err)
		}
		path := filepath.Join(directory, id+".jsonl")
		if err := os.WriteFile(path, []byte("{}\n"), 0o644); err != nil {
			t.Fatal(err)
		}
		paths = append(paths, path, filepath.Join(directory, id))
	}
	other := filepath.Join(home, ".claude", "projects", "-a", "0123abcd-0000-4000-8000-000000000002.jsonl")
	_ = os.WriteFile(other, []byte("{}\n"), 0o644)

	c.agents = func() ([]claudeAgent, error) { return []claudeAgent{{SessionID: id, PID: 42}}, nil }
	if err := c.delete(id); err == nil || !strings.Contains(err.Error(), "Close it there first") {
		t.Fatalf("deleting an open session: %v", err)
	}
	c.agents = func() ([]claudeAgent, error) { return nil, nil }
	if err := c.delete(id); err != nil {
		t.Fatal(err)
	}
	for _, path := range paths {
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Errorf("%s is still there", path)
		}
	}
	if _, err := os.Stat(other); err != nil {
		t.Errorf("another session went too: %v", err)
	}
	var missing *requestError
	if err := c.delete(id); err == nil || !asRequestError(err, &missing) || missing.status != http.StatusNotFound {
		t.Errorf("deleting it again: %v", err)
	}
	if err := c.delete(id + "@agent"); err == nil {
		t.Error("deleted an agent's chat")
	}
}

func asRequestError(err error, target **requestError) bool {
	failed, ok := err.(*requestError)
	*target = failed
	return ok
}
