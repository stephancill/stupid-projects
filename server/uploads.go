package main

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"unicode"
)

// chatFile is a file sent with a chat message. Its id is its place in the uploads folder: `<random>/<name>`.
type chatFile struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

const (
	maxUpload = 25 << 20
	// Hermes takes requests up to 10 MB, and base64 adds a third.
	maxInlineImages = 6 << 20
	maxChatFiles    = 20
)

var uploadIDPattern = regexp.MustCompile(`^([0-9a-f]{16})/([^/\\]+)$`)

// uploadsFolder can be moved with STUPID_PROJECTS_UPLOADS, such as to a bigger disk.
func uploadsFolder() string {
	if folder := os.Getenv("STUPID_PROJECTS_UPLOADS"); folder != "" {
		return folder
	}
	return filepath.Join(dataDirectory(), "uploads")
}

// uploadName keeps a name to letters, digits and a few safe marks, so it can't leave its folder or break the note an
// agent reads.
func uploadName(name string) string {
	name = strings.Map(func(r rune) rune {
		if unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune(" ._-()", r) {
			return r
		}
		return '-'
	}, name)
	name = strings.Trim(strings.TrimLeft(strings.TrimSpace(name), ". "), " .")
	if runes := []rune(name); len(runes) > 100 {
		extension := []rune(filepath.Ext(name))
		if len(extension) > 10 {
			extension = nil
		}
		name = string(runes[:100-len(extension)]) + string(extension)
	}
	if name == "" {
		return "file"
	}
	return name
}

var errUploadTooLarge = errors.New("too large")

func saveUpload(name string, data io.Reader) (chatFile, error) {
	random := make([]byte, 8)
	if _, err := rand.Read(random); err != nil {
		return chatFile{}, err
	}
	name = uploadName(name)
	id := hex.EncodeToString(random)
	folder := filepath.Join(uploadsFolder(), id)
	if err := os.MkdirAll(folder, 0o700); err != nil {
		return chatFile{}, err
	}
	path := filepath.Join(folder, name)
	file, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return chatFile{}, err
	}
	written, err := io.Copy(file, io.LimitReader(data, maxUpload+1))
	if closed := file.Close(); err == nil {
		err = closed
	}
	if err == nil && written > maxUpload {
		err = errUploadTooLarge
	}
	if err != nil {
		_ = os.Remove(path)
		_ = os.Remove(folder)
		return chatFile{}, err
	}
	return chatFile{ID: id + "/" + name, Name: name}, nil
}

// uploadPath is where an upload is, if it's there.
func uploadPath(id string) (string, bool) {
	match := uploadIDPattern.FindStringSubmatch(id)
	if match == nil || uploadName(match[2]) != match[2] {
		return "", false
	}
	path := filepath.Join(uploadsFolder(), match[1], match[2])
	info, err := os.Lstat(path)
	return path, err == nil && info.Mode().IsRegular()
}

func receiveUpload(w http.ResponseWriter, r *http.Request) {
	file, err := saveUpload(r.URL.Query().Get("name"), r.Body)
	if errors.Is(err, errUploadTooLarge) {
		text(w, http.StatusRequestEntityTooLarge, fmt.Sprintf("Files can be up to %d MB", maxUpload>>20))
		return
	}
	if err != nil {
		logEvent("upload failed error=" + err.Error())
		text(w, http.StatusInternalServerError, "The file couldn't be saved. The computer's disk may be full.")
		return
	}
	writeJSON(w, http.StatusOK, file)
}

func sendChatFile(w http.ResponseWriter, r *http.Request, adapter chatAdapter) {
	id := r.URL.Query().Get("file")
	path, found := uploadPath(id)
	var data []byte
	if !found {
		err := error(errNoFile)
		if files, ok := adapter.(fileAdapter); ok {
			data, err = files.file(id)
		}
		if err != nil {
			chatFailure(w, err)
			return
		}
	}
	// Only ever data, never something a browser would open as a page of this site.
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Disposition", "attachment")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	if !found {
		_, _ = w.Write(data)
		return
	}
	http.ServeFile(w, r, path)
}

// Images agents take as images.
var uploadImageTypes = map[string]string{".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".png": "image/png", ".gif": "image/gif", ".webp": "image/webp"}

func uploadImageType(name string) string {
	return uploadImageTypes[strings.ToLower(filepath.Ext(name))]
}

// uploadNote tells an agent about a file, in the words Hermes uses for files from its other platforms.
func uploadNote(file chatFile, path string) string {
	kind := "a file"
	if uploadImageType(file.Name) != "" {
		kind = "an image"
	}
	return fmt.Sprintf("[The user sent %s: '%s'. It is saved at: %s]", kind, file.Name, path)
}

var uploadNotePattern = regexp.MustCompile(`\s*\[The user sent (?:an image|a file): '[^'\n]*'\. It is saved at: ([^\]\n]+)\]`)

// imagePlaceholderPattern is what Hermes stores where images were.
var imagePlaceholderPattern = regexp.MustCompile(`(\s*\[(image|screenshot)\])+\s*$`)

// splitUploads takes the notes of uploads out of a message, and returns the files.
func splitUploads(message string) (string, []chatFile) {
	var files []chatFile
	message = uploadNotePattern.ReplaceAllStringFunc(message, func(note string) string {
		path := uploadNotePattern.FindStringSubmatch(note)[1]
		relative, err := filepath.Rel(uploadsFolder(), path)
		id := filepath.ToSlash(relative)
		match := uploadIDPattern.FindStringSubmatch(id)
		if err != nil || match == nil {
			return note
		}
		files = append(files, chatFile{ID: id, Name: match[2]})
		return ""
	})
	for _, file := range files {
		if uploadImageType(file.Name) != "" {
			message = imagePlaceholderPattern.ReplaceAllString(message, "")
			break
		}
	}
	return strings.TrimSpace(message), files
}

type uploadedImage struct {
	kind string
	data []byte
}

// uploadedImages are the images among the files, as far as they fit in a request.
func uploadedImages(files []chatFile) []uploadedImage {
	var images []uploadedImage
	total := int64(0)
	for _, file := range files {
		kind := uploadImageType(file.Name)
		path, found := uploadPath(file.ID)
		if kind == "" || !found {
			continue
		}
		info, err := os.Stat(path)
		if err != nil || total+info.Size() > maxInlineImages {
			continue
		}
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		total += info.Size()
		images = append(images, uploadedImage{kind, data})
	}
	return images
}
