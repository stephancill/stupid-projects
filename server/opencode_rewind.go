package main

import (
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"
)

// OpenCode edits a session by reverting it to a message, which drops the message and everything after it, and forks
// one with the history before a message. Reverting here leaves files as they are.

var openCodeMessageIDPattern = regexp.MustCompile(`^msg_[A-Za-z0-9_]+$`)

// userMessage is the OpenCode message of the user's row.
func (c *openCodeChats) userMessage(path, at string) (string, error) {
	messageID, part, _ := strings.Cut(at, "-")
	if part != "0" || !openCodeMessageIDPattern.MatchString(messageID) {
		return "", &requestError{http.StatusBadRequest, "Only your messages can be edited or forked"}
	}
	var found struct {
		Data struct {
			Type string `json:"type"`
		} `json:"data"`
	}
	if err := c.call(http.MethodGet, path+"/message/"+messageID, nil, &found); err != nil {
		var status *openCodeStatusError
		if errors.As(err, &status) && status.status == http.StatusNotFound {
			return "", &requestError{http.StatusConflict, "That message is still being sent or no longer exists."}
		}
		return "", c.fail(err)
	}
	if found.Data.Type != "user" {
		return "", &requestError{http.StatusBadRequest, "Only your messages can be edited or forked"}
	}
	return messageID, nil
}

// edit drops the user's message and what came after it, stopping a turn in progress, and sends the new one.
func (c *openCodeChats) edit(at string, message chatMessage) (string, chatEntry, error) {
	path, err := openCodeSessionPath(message.id)
	if err != nil {
		return message.id, chatEntry{}, err
	}
	messageID, err := c.userMessage(path, at)
	if err != nil {
		return message.id, chatEntry{}, err
	}
	if err := c.stopAndWait(message.id); err != nil {
		return message.id, chatEntry{}, err
	}
	var staged any
	if err := c.call(http.MethodPost, path+"/revert/stage", map[string]any{"messageID": messageID, "files": false}, &staged); err != nil {
		return message.id, chatEntry{}, c.fail(err)
	}
	if err := c.call(http.MethodPost, path+"/revert/commit", map[string]any{}, &staged); err != nil {
		return message.id, chatEntry{}, c.fail(err)
	}
	c.mu.Lock()
	delete(c.sent, message.id)
	c.mu.Unlock()
	return c.send(message)
}

// stopAndWait interrupts a session that is working and waits until it has stopped.
func (c *openCodeChats) stopAndWait(id string) error {
	for deadline, stopped := time.Now().Add(20*time.Second), false; ; time.Sleep(200 * time.Millisecond) {
		var active struct {
			Data map[string]any `json:"data"`
		}
		if err := c.call(http.MethodGet, "/api/session/active", nil, &active); err != nil {
			return c.fail(err)
		}
		if _, running := active.Data[id]; !running {
			return nil
		}
		if time.Now().After(deadline) {
			return &requestError{http.StatusConflict, "OpenCode didn't stop. Try again."}
		}
		if !stopped {
			if err := c.stop(id); err != nil {
				return err
			}
			stopped = true
		}
	}
}

// fork starts a session with the history before the user's message and sends it the new one. The original isn't
// touched and keeps working.
func (c *openCodeChats) fork(at string, message chatMessage) (string, chatEntry, error) {
	path, err := openCodeSessionPath(message.id)
	if err != nil {
		return message.id, chatEntry{}, err
	}
	messageID, err := c.userMessage(path, at)
	if err != nil {
		return message.id, chatEntry{}, err
	}
	var forked struct {
		Data struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := c.call(http.MethodPost, path+"/fork", map[string]any{"before": messageID}, &forked); err != nil {
		var status *openCodeStatusError
		if errors.As(err, &status) && (status.status == http.StatusNotFound || status.status == http.StatusMethodNotAllowed) {
			return message.id, chatEntry{}, &requestError{http.StatusNotImplemented, "Update OpenCode to fork its chats from here."}
		}
		return message.id, chatEntry{}, c.fail(err)
	}
	if forked.Data.ID == "" {
		return message.id, chatEntry{}, &requestError{http.StatusBadGateway, "OpenCode didn't make the fork. Try again."}
	}
	message.id = forked.Data.ID
	return c.send(message)
}
