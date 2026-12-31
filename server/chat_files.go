package main

import (
	"crypto/sha256"
	"encoding/hex"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
)

// fileAdapter is a chatAdapter whose rows have files other than uploads, such as images the agent looked at. Such a
// file's id is `<letters, digits, dots and dashes>/<name>`, like an upload's.
type fileAdapter interface {
	file(id string) ([]byte, error)
}

var errNoFile = &requestError{http.StatusNotFound, "That file no longer exists"}

// imageName names an image without a name of its own, by its type.
func imageName(kind string) string {
	switch strings.ToLower(kind) {
	case "image/jpeg", "image/jpg":
		return "image.jpg"
	case "image/gif":
		return "image.gif"
	case "image/webp":
		return "image.webp"
	}
	return "image.png"
}

// addFiles adds files to the row of files that ends the rows, or starts one.
func addFiles(entries []chatEntry, row chatEntry, files ...chatFile) []chatEntry {
	if n := len(entries); n > 0 && entries[n-1].Kind == "agent" && entries[n-1].Text == "" && len(entries[n-1].Files) > 0 {
		entries[n-1].Files = append(entries[n-1].Files, files...)
		return entries
	}
	row.Kind, row.Text, row.Files = "agent", "", files
	return append(entries, row)
}

// diskFiles are files on this computer that rows name. A client can only ask for ones that were in a row, by ids
// that don't say where they are.
type diskFiles struct {
	mu    sync.Mutex
	paths map[string]string
}

// add is the file at the path, if there is one a client can have.
func (d *diskFiles) add(path string) (chatFile, bool) {
	if !filepath.IsAbs(path) {
		return chatFile{}, false
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxUpload {
		return chatFile{}, false
	}
	sum := sha256.Sum256([]byte(path))
	name := uploadName(filepath.Base(path))
	id := "disk-" + hex.EncodeToString(sum[:16]) + "/" + name
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.paths == nil {
		d.paths = map[string]string{}
	}
	d.paths[id] = path
	return chatFile{ID: id, Name: name}, true
}

func (d *diskFiles) read(id string) ([]byte, error) {
	d.mu.Lock()
	path, found := d.paths[id]
	d.mu.Unlock()
	if !found {
		return nil, errNoFile
	}
	info, err := os.Stat(path)
	if err != nil || !info.Mode().IsRegular() || info.Size() > maxUpload {
		return nil, errNoFile
	}
	return os.ReadFile(path)
}

// mediaPattern is how an agent sends a file with a reply: `MEDIA:<absolute path>`, which Hermes does on its own and
// Claude Code and OpenCode are told to do in chats run here.
var mediaPattern = regexp.MustCompile("[`\"']?MEDIA:\\s*((?:/|[A-Za-z]:[\\\\/])[^\\s`\"']+)[`\"']?")

// mediaNote tells an agent how to send a file with a reply.
const mediaNote = "To send the user a file with your reply, write MEDIA:<absolute path> on a line of its own. That line is taken out of your message and the file is attached to it."

// mediaFiles takes the files a reply sends out of it. A path that isn't a file a client can have stays in the text.
func mediaFiles(said string, files *diskFiles) (string, []chatFile) {
	var found []chatFile
	said = mediaPattern.ReplaceAllStringFunc(said, func(media string) string {
		file, ok := files.add(mediaPattern.FindStringSubmatch(media)[1])
		if !ok {
			return media
		}
		found = append(found, file)
		return ""
	})
	return strings.TrimSpace(said), found
}
