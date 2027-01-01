package main

import (
	"bufio"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// The first stream to open doesn't get the state from before it, which may be old, but waits for the refresh's.
func TestFirstStreamWaitsForAFreshState(t *testing.T) {
	s := &server{streams: map[chan []byte]bool{}}
	s.lastState = []byte(`{"working":[{"id":"old","status":"running","doing":""}]}`)
	// A refresh already running: the stream's own only asks for another, and the test stands in for its result.
	s.refreshing = true
	httpServer := httptest.NewServer(http.HandlerFunc(s.eventStream))
	defer httpServer.Close()
	response, err := http.Get(httpServer.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	lines := make(chan string)
	go func() {
		scanner := bufio.NewScanner(response.Body)
		for scanner.Scan() {
			if line := scanner.Text(); strings.HasPrefix(line, "data: ") {
				lines <- line
			}
		}
	}()
	select {
	case line := <-lines:
		t.Fatalf("got the old state: %s", line)
	case <-time.After(200 * time.Millisecond):
	}
	s.broadcast(sseData([]byte(`{"working":[]}`)))
	select {
	case line := <-lines:
		if line != `data: {"working":[]}` {
			t.Fatalf("got %s", line)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("no state")
	}
}
