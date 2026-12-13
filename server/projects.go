package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
)

type project struct {
	Path         string
	Name         string // OpenCode's project name, or empty
	LastOpenedAt time.Time
}

// displayName is the OpenCode name, else the last path component, else the whole path (for `/`).
func (p project) displayName() string {
	if p.Name != "" {
		return p.Name
	}
	base := filepath.Base(p.Path)
	if base == "." || base == string(filepath.Separator) || base == "" {
		return p.Path
	}
	return base
}

func (p project) jsonRow() map[string]any {
	row := map[string]any{"path": p.Path, "name": p.displayName()}
	if !p.LastOpenedAt.IsZero() {
		row["lastOpenedAt"] = p.LastOpenedAt.UnixMilli()
	}
	return row
}

const projectNameRule = "Project names may only contain letters, digits, '.', '_' and '-', and must start with a letter or digit"

var projectNamePattern = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,99}$`)

// isValidProjectName rejects `/`, `\` and a leading `.`, so a name can't escape the projects folder.
func isValidProjectName(name string) bool { return projectNamePattern.MatchString(name) }

// loadProjects merges OpenCode and Claude Code projects by path (keeping the most recent time and any OpenCode
// name), newest first. A limit of 0 returns all of them.
func loadProjects(limit int) []project {
	byPath := map[string]project{}
	for _, p := range append(loadOpenCodeProjects(), loadClaudeProjects()...) {
		key := pathKey(p.Path)
		existing, ok := byPath[key]
		if !ok {
			byPath[key] = p
			continue
		}
		if existing.Name == "" {
			existing.Name = p.Name
		}
		if p.LastOpenedAt.After(existing.LastOpenedAt) {
			existing.LastOpenedAt = p.LastOpenedAt
		}
		byPath[key] = existing
	}
	projects := make([]project, 0, len(byPath))
	for _, p := range byPath {
		projects = append(projects, p)
	}
	sort.SliceStable(projects, func(i, j int) bool {
		if projects[i].LastOpenedAt.Equal(projects[j].LastOpenedAt) {
			return projects[i].Path < projects[j].Path
		}
		return projects[i].LastOpenedAt.After(projects[j].LastOpenedAt)
	})
	if limit > 0 && len(projects) > limit {
		projects = projects[:limit]
	}
	return projects
}

func findProject(path string) (project, bool) {
	for _, p := range loadProjects(0) {
		if pathKey(p.Path) == pathKey(path) {
			return p, true
		}
	}
	return project{}, false
}

// isNewProjectFolder: an existing folder directly inside newProjectsRoot. A project created from the web app is
// not listed until Claude Code writes its first transcript.
func isNewProjectFolder(path string) bool {
	if !filepath.IsAbs(path) {
		return false
	}
	clean := filepath.Clean(path)
	info, err := os.Stat(clean)
	return err == nil && info.IsDir() && pathKey(filepath.Dir(clean)) == pathKey(filepath.Clean(newProjectsRoot()))
}

var (
	skippedClaudeFolders   = map[string]bool{}
	skippedClaudeFoldersMu sync.Mutex
)

// loadClaudeProjects reads `~/.claude/projects/<encoded cwd>/<session>.jsonl`. The folder name replaces every
// non-alphanumeric character of the cwd with `-`, which is lossy, so the real path comes from a `cwd` field in a
// transcript that encodes to the folder name. A project's time is its newest transcript's modification time.
func loadClaudeProjects() []project {
	var projects []project
	for _, folder := range claudeFolders() {
		projects = append(projects, project{Path: folder.path, LastOpenedAt: folder.transcripts[0].modified})
	}
	return projects
}

// claudeFolder is a project's transcripts, newest first. There is at least one.
type claudeFolder struct {
	path        string
	transcripts []transcript
}

type transcript struct {
	path     string
	modified time.Time
}

func claudeFolders() []claudeFolder {
	home, _ := os.UserHomeDir()
	root := filepath.Join(home, ".claude", "projects")
	folders, err := os.ReadDir(root)
	if err != nil {
		return nil
	}
	var found []claudeFolder
	for _, folder := range folders {
		if !folder.IsDir() || strings.HasPrefix(folder.Name(), ".") {
			continue
		}
		directory := filepath.Join(root, folder.Name())
		entries, err := os.ReadDir(directory)
		if err != nil {
			continue
		}
		var transcripts []transcript
		for _, entry := range entries {
			if entry.IsDir() || filepath.Ext(entry.Name()) != ".jsonl" {
				continue
			}
			if info, err := entry.Info(); err == nil {
				transcripts = append(transcripts, transcript{filepath.Join(directory, entry.Name()), info.ModTime()})
			}
		}
		if len(transcripts) == 0 {
			continue
		}
		sort.Slice(transcripts, func(i, j int) bool { return transcripts[i].modified.After(transcripts[j].modified) })
		path := ""
		for _, t := range transcripts {
			if path = claudeWorkingDirectory(t.path, folder.Name()); path != "" {
				break
			}
		}
		if path == "" {
			// Logged once per folder, since this runs every few seconds while a page is open.
			skippedClaudeFoldersMu.Lock()
			if !skippedClaudeFolders[folder.Name()] {
				skippedClaudeFolders[folder.Name()] = true
				logEvent("claude project skipped: no matching cwd for " + folder.Name())
			}
			skippedClaudeFoldersMu.Unlock()
			continue
		}
		found = append(found, claudeFolder{path, transcripts})
	}
	return found
}

// claudeWorkingDirectory searches the start of a transcript for a `cwd` that encodes to the folder name.
func claudeWorkingDirectory(path, encodedName string) string {
	file, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer file.Close()
	// A line can hold images and be megabytes long, as the first one is when the first message has screenshots, so
	// lines too long for the buffer are skipped rather than ending the search.
	reader := bufio.NewReaderSize(io.LimitReader(file, claudeCwdSearch), 64*1024)
	for {
		line, err := reader.ReadSlice('\n')
		if err == bufio.ErrBufferFull {
			for err == bufio.ErrBufferFull {
				_, err = reader.ReadSlice('\n')
			}
			if err != nil {
				return ""
			}
			continue
		}
		if bytes.Contains(line, []byte(`"cwd"`)) {
			var object struct {
				Cwd string `json:"cwd"`
			}
			// A line cut off at the read limit fails to parse and is skipped.
			if json.Unmarshal(line, &object) == nil && object.Cwd != "" && filepath.IsAbs(object.Cwd) && encodeClaudeProjectName(object.Cwd) == encodedName {
				return object.Cwd
			}
		}
		if err != nil {
			return ""
		}
	}
}

// claudeCwdSearch is how much of a transcript is searched for its working directory.
const claudeCwdSearch = 16 << 20

// encodeClaudeProjectName matches Claude Code's encoding, which replaces each UTF-16 code unit that is not an
// ASCII letter or digit with `-` (`C:\Users\me` becomes `C--Users-me`).
func encodeClaudeProjectName(path string) string {
	var builder strings.Builder
	for _, r := range path {
		switch {
		case r < 128 && (r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9'):
			builder.WriteRune(r)
		case utf16.IsSurrogate(r) || r > 0xFFFF:
			builder.WriteString("--")
		default:
			builder.WriteByte('-')
		}
	}
	return builder.String()
}

// openCodeQuery lists OpenCode's `session_v2` directories with their newest session time and the name of the
// project that owns that session.
const openCodeQuery = `SELECT s.directory, p.name, s.time_updated
FROM (
  SELECT directory, time_updated,
    ROW_NUMBER() OVER (PARTITION BY directory ORDER BY time_updated DESC) AS row_number
  FROM session_v2
  WHERE directory IS NOT NULL AND directory != ''
) s
LEFT JOIN project p ON p.id = (
  SELECT project_id FROM session_v2 WHERE directory = s.directory ORDER BY time_updated DESC LIMIT 1
)
WHERE s.row_number = 1
ORDER BY s.time_updated DESC`

func openCodeDatabasePath() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, ".local", "share", "opencode", "opencode.db")
}

// openCodeProject turns a query row into a project, skipping relative or empty paths.
func openCodeProject(directory, name string, updatedMillis int64, hasTime bool) (project, bool) {
	directory = strings.TrimSpace(directory)
	if directory == "" || !filepath.IsAbs(directory) {
		return project{}, false
	}
	// OpenCode stores `C:/...` on Windows; Clean turns it into `C:\...` like Claude Code's paths.
	p := project{Path: filepath.Clean(directory), Name: strings.TrimSpace(name)}
	if hasTime {
		p.LastOpenedAt = time.UnixMilli(updatedMillis)
	}
	return p, true
}

var transcriptIDPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// transcriptRemoteURL is the last Remote Control URL in a session's transcript,
// `~/.claude/projects/<any folder>/<sessionId>.jsonl`. Claude Code records it as a `system` `bridge_status` entry,
// or, in a forked session, as a `remote_session_change` attachment. Only lines naming one of them are parsed. A
// session that ran here last has its link saved instead.
func transcriptRemoteURL(sessionID string) string {
	if link := savedClaudeLinks()[sessionID]; link != "" {
		return link
	}
	if !transcriptIDPattern.MatchString(sessionID) {
		return ""
	}
	home, _ := os.UserHomeDir()
	paths, _ := filepath.Glob(filepath.Join(home, ".claude", "projects", "*", sessionID+".jsonl"))
	remote := ""
	for _, path := range paths {
		file, err := os.Open(path)
		if err != nil {
			continue
		}
		reader := bufio.NewReaderSize(file, 1<<20)
		for {
			line, err := reader.ReadBytes('\n')
			if bytes.Contains(line, []byte(`"bridge_status"`)) || bytes.Contains(line, []byte(`"remote_session_change"`)) {
				var entry struct {
					Subtype    string `json:"subtype"`
					URL        string `json:"url"`
					Attachment struct {
						Type string `json:"type"`
						URL  string `json:"url"`
					} `json:"attachment"`
				}
				if json.Unmarshal(line, &entry) == nil {
					if entry.Subtype == "bridge_status" && remoteURLPattern.MatchString(entry.URL) {
						remote = entry.URL
					} else if entry.Attachment.Type == "remote_session_change" && remoteURLPattern.MatchString(entry.Attachment.URL) {
						remote = entry.Attachment.URL
					}
				}
			}
			if err != nil {
				break
			}
		}
		file.Close()
	}
	return remote
}
