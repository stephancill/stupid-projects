package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
)

// Claude Code keeps each agent a session starts in `<session>/subagents`, next to the session's transcript: a
// transcript of its own, and a description with `finished` once it's done. An agent's chat id here is
// `<session>:<agent>`.

// chatAgent is an agent that a session started.
type chatAgent struct {
	ID        string `json:"id"` // of its chat
	Title     string `json:"title"`
	Working   bool   `json:"working"`
	UpdatedAt int64  `json:"updatedAt"` // Unix milliseconds

	tool string // the call that started it
}

var claudeAgentPattern = regexp.MustCompile(`^[A-Za-z0-9_-]+$`)

// claudeAgentSilence is how long an agent may write nothing and still count as working.
const claudeAgentSilence = time.Hour

func splitClaudeAgent(id string) (session, agent string, isAgent bool) {
	return strings.Cut(id, ":")
}

// claudeAgentTranscript is the file of one of a session's agents, or empty.
func claudeAgentTranscript(transcript, agent string) string {
	if transcript == "" || !claudeAgentPattern.MatchString(agent) {
		return ""
	}
	path := filepath.Join(strings.TrimSuffix(transcript, ".jsonl"), "subagents", "agent-"+agent+".jsonl")
	if _, err := os.Stat(path); err != nil {
		return ""
	}
	return path
}

// subagents are the agents a session started, the working ones first, then the newest.
func (c *claudeChats) subagents(id string) []chatAgent {
	transcript := c.transcript(id)
	if _, _, isAgent := splitClaudeAgent(id); transcript == "" || isAgent {
		return nil
	}
	found, _ := filepath.Glob(filepath.Join(strings.TrimSuffix(transcript, ".jsonl"), "subagents", "agent-*.meta.json"))
	if len(found) == 0 {
		return nil
	}
	started := claudeSessionStarted(id)
	agents := []chatAgent{}
	for _, path := range found {
		data, err := os.ReadFile(path)
		var meta struct {
			Description string `json:"description"`
			AgentType   string `json:"agentType"`
			ToolUseID   string `json:"toolUseId"`
			Finished    bool   `json:"finished"`
			Stopped     bool   `json:"stoppedByUser"`
		}
		agent := strings.TrimSuffix(strings.TrimPrefix(filepath.Base(path), "agent-"), ".meta.json")
		if err != nil || json.Unmarshal(data, &meta) != nil || !claudeAgentPattern.MatchString(agent) {
			continue
		}
		info, err := os.Stat(strings.TrimSuffix(path, ".meta.json") + ".jsonl")
		if err != nil {
			continue
		}
		updated := info.ModTime()
		agents = append(agents, chatAgent{
			ID:    id + ":" + agent,
			Title: oneLine(firstNonEmpty(meta.Description, meta.AgentType), 100),
			// One cut off when its session ended never finishes.
			Working:   !meta.Finished && !meta.Stopped && !started.IsZero() && updated.After(started) && time.Since(updated) < claudeAgentSilence,
			UpdatedAt: updated.UnixMilli(),
			tool:      meta.ToolUseID,
		})
	}
	sort.SliceStable(agents, func(i, j int) bool {
		if agents[i].Working != agents[j].Working {
			return agents[i].Working
		}
		// Working ones write all the time, so their order stays as it is.
		return !agents[i].Working && agents[i].UpdatedAt > agents[j].UpdatedAt
	})
	return agents
}

// claudeSessionStarted is when the program that has a session open started, or zero. Every running Claude Code has
// a file in `~/.claude/sessions`.
func claudeSessionStarted(id string) time.Time {
	home, _ := os.UserHomeDir()
	found, _ := filepath.Glob(filepath.Join(home, ".claude", "sessions", "*.json"))
	started := time.Time{}
	for _, path := range found {
		var session struct {
			SessionID string `json:"sessionId"`
			StartedAt int64  `json:"startedAt"`
		}
		data, err := os.ReadFile(path)
		if err == nil && json.Unmarshal(data, &session) == nil && session.SessionID == id {
			if at := time.UnixMilli(session.StartedAt); at.After(started) {
				started = at
			}
		}
	}
	return started
}

// agentWorking is whether the agent with this chat id is working.
func (c *claudeChats) agentWorking(id string) bool {
	session, _, isAgent := splitClaudeAgent(id)
	if !isAgent {
		return false
	}
	for _, agent := range c.subagents(session) {
		if agent.ID == id {
			return agent.Working
		}
	}
	return false
}

// workingAgents tells when agents start and finish.
func (c *claudeChats) workingAgents(id string) string {
	if _, _, isAgent := splitClaudeAgent(id); isAgent {
		return fmt.Sprint(c.agentWorking(id))
	}
	working := ""
	for _, agent := range c.subagents(id) {
		working += fmt.Sprint(agent.ID, agent.Working)
	}
	return working
}

func (c *claudeChats) hasWorkingAgents(id string) bool {
	agents := c.subagents(id)
	return len(agents) > 0 && agents[0].Working
}

// linkAgents points the steps that started agents to the agents' chats.
func (c *claudeChats) linkAgents(id string, entries []chatEntry) {
	chats := map[string]string{}
	for _, agent := range c.subagents(id) {
		if agent.tool != "" {
			chats[agent.tool] = agent.ID
		}
	}
	for e := range entries {
		for s := range entries[e].Steps {
			step := &entries[e].Steps[s]
			if chat := chats[step.tool]; chat != "" {
				// The result of starting one is a note to Claude.
				step.Agent, step.Detail = chat, ""
			}
		}
	}
}
