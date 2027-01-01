package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

// chatModelChooser is a chatAdapter whose agent can work with different models.
type chatModelChooser interface {
	// models lists the models and the one a session works with; an empty id is a new session.
	models(id string) (chatModels, error)
}

type chatModel struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Detail string `json:"detail,omitempty"`
	// Group is the provider, for agents that offer several.
	Group string `json:"group,omitempty"`
	// Reasoning and Images say whether it thinks and takes images, for agents that tell (stupid agent).
	Reasoning *bool `json:"reasoning,omitempty"`
	Images    *bool `json:"images,omitempty"`
}

type chatModels struct {
	Models  []chatModel `json:"models"`
	Current string      `json:"current,omitempty"`
}

// MARK: Claude Code

// claudeModel is a model as Claude Code's initialize response lists it.
type claudeModel struct {
	Value       string `json:"value"`
	Resolved    string `json:"resolvedModel"`
	DisplayName string `json:"displayName"`
	Description string `json:"description"`
}

// claudeModelCache keeps Claude Code's list for a while, since reading it starts Claude Code.
type claudeModelCache struct {
	mu     sync.Mutex
	list   []claudeModel
	listed time.Time
}

const claudeModelsFor = 10 * time.Minute

func (c *claudeChats) claudeModels() ([]claudeModel, error) {
	c.modelCache.mu.Lock()
	defer c.modelCache.mu.Unlock()
	if c.modelCache.list != nil && time.Since(c.modelCache.listed) < claudeModelsFor {
		return c.modelCache.list, nil
	}
	list, err := c.listModels()
	if err != nil {
		return nil, err
	}
	c.modelCache.list, c.modelCache.listed = list, time.Now()
	return list, nil
}

// listModels starts Claude Code only to ask it what it can use.
func (c *claudeChats) listModels() ([]claudeModel, error) {
	var answer struct {
		Models []claudeModel `json:"models"`
	}
	if err := c.askClaude(nil, map[string]any{"subtype": "initialize"}, &answer); err != nil {
		return nil, err
	}
	if len(answer.Models) == 0 {
		return nil, &requestError{http.StatusBadGateway, "Claude Code didn't list its models."}
	}
	return answer.Models, nil
}

// askClaude starts Claude Code, with the arguments added, only to have it answer a control request.
func (c *claudeChats) askClaude(args []string, request map[string]any, answer any) error {
	command, err := c.command(append([]string{"--print", "--verbose", "--input-format", "stream-json", "--output-format", "stream-json"}, args...))
	if err != nil {
		return err
	}
	command.Dir = os.TempDir()
	if command.Env == nil {
		command.Env = claudeEnvironment()
	}
	hideWindow(command)
	stdin, err := command.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := command.StdoutPipe()
	if err != nil {
		return err
	}
	errorOutput := &tailBuffer{}
	command.Stderr = errorOutput
	if err := command.Start(); err != nil {
		return &requestError{http.StatusInternalServerError, "Claude Code couldn't be started: " + err.Error()}
	}
	defer func() {
		_ = stdin.Close()
		_ = command.Process.Kill()
		_ = command.Wait()
	}()
	const id = "ask"
	data, _ := json.Marshal(map[string]any{"type": "control_request", "request_id": id, "request": request})
	if _, err := stdin.Write(append(data, '\n')); err != nil {
		return err
	}
	type response struct {
		Subtype   string          `json:"subtype"`
		RequestID string          `json:"request_id"`
		Error     string          `json:"error"`
		Response  json.RawMessage `json:"response"`
	}
	found := make(chan *response, 1)
	go func() {
		reader := bufio.NewReaderSize(stdout, 1<<20)
		for {
			line, err := reader.ReadBytes('\n')
			var message struct {
				Type     string   `json:"type"`
				Response response `json:"response"`
			}
			if json.Unmarshal(bytes.TrimSpace(line), &message) == nil && message.Type == "control_response" && message.Response.RequestID == id {
				found <- &message.Response
				return
			}
			if err != nil {
				found <- nil
				return
			}
		}
	}()
	select {
	case response := <-found:
		if response == nil {
			return &requestError{http.StatusBadGateway, "Claude Code didn't answer. " + oneLine(errorOutput.String(), 300)}
		}
		if response.Subtype != "success" {
			return &requestError{http.StatusBadGateway, "Claude Code couldn't answer. " + oneLine(response.Error, 300)}
		}
		return json.Unmarshal(response.Response, answer)
	case <-time.After(30 * time.Second):
		return &requestError{http.StatusGatewayTimeout, "Claude Code took too long to answer."}
	}
}

func (c *claudeChats) models(id string) (chatModels, error) {
	if _, _, isAgent := splitClaudeAgent(id); isAgent {
		return chatModels{}, &requestError{http.StatusConflict, "Only Claude can choose its agents' models."}
	}
	list, err := c.claudeModels()
	if err != nil {
		return chatModels{}, err
	}
	answer := chatModels{Models: []chatModel{}, Current: "default"}
	for _, model := range list {
		answer.Models = append(answer.Models, chatModel{ID: model.Value, Name: model.DisplayName, Detail: model.Description})
	}
	if id != "" {
		if current := c.sessionModel(id); current != "" {
			answer.Current = claudeModelValue(list, current)
		}
	}
	return answer, nil
}

// sessionModel is the model a session works with here, else the one it last answered with.
func (c *claudeChats) sessionModel(id string) string {
	return firstNonEmpty(c.runningModel(id), claudeLastUsage(c.transcript(id)).model)
}

// runningModel is the model chosen for a session that has a process here, or empty.
func (c *claudeChats) runningModel(id string) string {
	c.processMu.Lock()
	process := c.processes[id]
	c.processMu.Unlock()
	if process == nil {
		return ""
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	return process.model
}

// claudeModelValue is a model's name in the list rather than its full id, where the list has it.
func claudeModelValue(list []claudeModel, model string) string {
	for _, candidate := range list {
		if candidate.Value == model {
			return model
		}
	}
	for _, candidate := range list {
		if candidate.Resolved == model && candidate.Value != "default" {
			return candidate.Value
		}
	}
	return model
}

// MARK: OpenCode

type openCodeModelRef struct {
	ID         string `json:"id"`
	ProviderID string `json:"providerID"`
	Variant    string `json:"variant,omitempty"`
}

// openCodeModelID is a model's id for clients: its provider's, a slash, and its own, which may have slashes too.
func openCodeModelID(ref openCodeModelRef) string { return ref.ProviderID + "/" + ref.ID }

func parseOpenCodeModel(id string) (openCodeModelRef, error) {
	provider, model, found := strings.Cut(id, "/")
	if !found || provider == "" || model == "" {
		return openCodeModelRef{}, &requestError{http.StatusBadRequest, "Invalid model"}
	}
	return openCodeModelRef{ID: model, ProviderID: provider}, nil
}

func (c *openCodeChats) models(id string) (chatModels, error) {
	var providers struct {
		Data []struct {
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"data"`
	}
	if err := c.call(http.MethodGet, "/api/provider", nil, &providers); err != nil {
		return chatModels{}, c.fail(err)
	}
	names := map[string]string{}
	for _, provider := range providers.Data {
		names[provider.ID] = firstNonEmpty(provider.Name, provider.ID)
	}
	var list struct {
		Data []struct {
			openCodeModelRef
			Name    string `json:"name"`
			Enabled bool   `json:"enabled"`
			Status  string `json:"status"`
		} `json:"data"`
	}
	if err := c.call(http.MethodGet, "/api/model", nil, &list); err != nil {
		return chatModels{}, c.fail(err)
	}
	answer := chatModels{Models: []chatModel{}}
	for _, model := range list.Data {
		if !model.Enabled || model.Status == "deprecated" {
			continue
		}
		answer.Models = append(answer.Models, chatModel{ID: openCodeModelID(model.openCodeModelRef), Name: firstNonEmpty(model.Name, model.ID), Group: firstNonEmpty(names[model.ProviderID], model.ProviderID)})
	}
	current, err := c.sessionModel(id)
	if err != nil {
		return chatModels{}, err
	}
	if current != nil {
		answer.Current = openCodeModelID(*current)
	}
	return answer, nil
}

// sessionModel is the model a session works with, else the default one, or nil when there is none.
func (c *openCodeChats) sessionModel(id string) (*openCodeModelRef, error) {
	if id != "" {
		path, err := openCodeSessionPath(id)
		if err != nil {
			return nil, err
		}
		var session struct {
			Data struct {
				Model *openCodeModelRef `json:"model"`
			} `json:"data"`
		}
		if err := c.call(http.MethodGet, path, nil, &session); err != nil {
			return nil, c.fail(err)
		}
		if session.Data.Model != nil {
			return session.Data.Model, nil
		}
	}
	var fallback struct {
		Data *struct {
			openCodeModelRef
		} `json:"data"`
	}
	if err := c.call(http.MethodGet, "/api/model/default", nil, &fallback); err != nil {
		var status *openCodeStatusError
		if errors.As(err, &status) && status.status == http.StatusNotFound {
			return nil, nil
		}
		return nil, c.fail(err)
	}
	if fallback.Data == nil {
		return nil, nil
	}
	return &fallback.Data.openCodeModelRef, nil
}

// switchModel has a session use the model from its next turn on, unless it already does.
func (c *openCodeChats) switchModel(id string, model openCodeModelRef) error {
	path, err := openCodeSessionPath(id)
	if err != nil {
		return err
	}
	var session struct {
		Data struct {
			Model *openCodeModelRef `json:"model"`
		} `json:"data"`
	}
	if err := c.call(http.MethodGet, path, nil, &session); err != nil {
		return c.fail(err)
	}
	if current := session.Data.Model; current != nil && current.ID == model.ID && current.ProviderID == model.ProviderID {
		return nil
	}
	if err := c.call(http.MethodPost, path+"/model", map[string]any{"model": model}, nil); err != nil {
		return c.fail(err)
	}
	return nil
}
