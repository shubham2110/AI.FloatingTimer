//go:build windows

package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const chatRetention = 24 * time.Hour
const chatFileLimit = 25 << 20

type chatAttachment struct {
	ID   string `json:"id"`
	Name string `json:"name"`
	Size int64  `json:"size"`
}

var chatBrowserID = regexp.MustCompile(`^[a-f0-9]{32}$`)

type chatMessage struct {
	BrowserID  string          `json:"browser_id"`
	Name       string          `json:"name"`
	Text       string          `json:"text"`
	Attachment *chatAttachment `json:"attachment,omitempty"`
	SentAt     time.Time       `json:"sent_at"`
}

type dashboardChat struct {
	mu       sync.Mutex
	path     string
	messages []chatMessage
	loaded   bool
}

func (c *dashboardChat) load(cutoff time.Time) error {
	file, err := os.Open(c.path)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	defer file.Close()
	var messages []chatMessage
	scanner := bufio.NewScanner(file)
	for scanner.Scan() {
		var message chatMessage
		if err := json.Unmarshal(scanner.Bytes(), &message); err != nil {
			logf("chat", "skipping invalid chat log entry: %v", err)
			continue
		}
		if message.SentAt.After(cutoff) {
			messages = append(messages, message)
		}
	}
	if err := scanner.Err(); err != nil {
		return err
	}
	c.messages = messages
	return nil
}

func (c *dashboardChat) append(message chatMessage) error {
	record, err := json.Marshal(message)
	if err != nil {
		return err
	}
	file, err := os.OpenFile(c.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	_, writeErr := file.Write(append(record, '\n'))
	return errors.Join(writeErr, file.Close())
}

func (c *dashboardChat) serveHTTP(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	fail := func(status int, message string) {
		writeJSON(w, status, map[string]string{"error": message})
	}
	crossOrigin := (r.Header.Get("Origin") != "" && !proxyOrigin(r)) ||
		r.Header.Get("Sec-Fetch-Site") == "cross-site" || r.Header.Get("Sec-Fetch-Site") == "same-site"
	if crossOrigin && !(proxyLAN(r) && localProxyHost(r.Host) && r.Header.Get("X-Floating-Timer-Chat") == "lan") {
		fail(http.StatusForbidden, "Use chat from this dashboard.")
		return
	}

	fileID, download := strings.CutPrefix(r.URL.Path, "/api/chat/files/")
	var message chatMessage
	var upload multipart.File
	var header *multipart.FileHeader
	switch {
	case r.Method == http.MethodGet:
	case r.Method == http.MethodPost && !download:
		switch kind, _, _ := mime.ParseMediaType(r.Header.Get("Content-Type")); kind {
		case "multipart/form-data":
			r.Body = http.MaxBytesReader(w, r.Body, chatFileLimit+(64<<10))
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				var tooLarge *http.MaxBytesError
				if errors.As(err, &tooLarge) {
					fail(http.StatusRequestEntityTooLarge, "Attachments must be 25 MiB or smaller.")
				} else {
					fail(http.StatusBadRequest, "Invalid chat upload.")
				}
				return
			}
			defer r.MultipartForm.RemoveAll()
			message.BrowserID, message.Name, message.Text = r.FormValue("browser_id"), r.FormValue("name"), r.FormValue("text")
			var err error
			upload, header, err = r.FormFile("attachment")
			if err != nil {
				fail(http.StatusBadRequest, "Select a file to attach.")
				return
			}
			defer upload.Close()
			if header.Size > chatFileLimit {
				fail(http.StatusRequestEntityTooLarge, "Attachments must be 25 MiB or smaller.")
				return
			}
		case "application/json":
			decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
			if decoder.Decode(&message) != nil || decoder.Decode(new(any)) != io.EOF {
				fail(http.StatusBadRequest, "Invalid chat message.")
				return
			}
			message.Attachment = nil
		default:
			fail(http.StatusUnsupportedMediaType, "Unsupported chat request.")
			return
		}
		message.Name = strings.TrimSpace(message.Name)
		message.Text = strings.TrimSpace(message.Text)
		if !chatBrowserID.MatchString(message.BrowserID) || (message.Text == "" && upload == nil) || utf8.RuneCountInString(message.Text) > 500 || utf8.RuneCountInString(message.Name) > 32 {
			fail(http.StatusBadRequest, "Enter up to 500 characters for the message and 32 for the display name.")
			return
		}
		if message.Name == "" {
			message.Name = "Guest " + strings.ToUpper(message.BrowserID[:6])
		}
	default:
		w.Header().Set("Allow", "GET, POST")
		fail(http.StatusMethodNotAllowed, "Use GET or POST for chat.")
		return
	}

	if upload != nil {
		attachment, err := c.saveAttachment(upload, header.Filename)
		if err != nil {
			logf("chat", "could not save attachment: %v", err)
			fail(http.StatusInternalServerError, "Could not save the attachment.")
			return
		}
		message.Attachment = attachment
	}
	committed := false
	if message.Attachment != nil {
		defer func() {
			if !committed {
				_ = os.Remove(c.attachmentPath(message.Attachment.ID))
			}
		}()
	}

	c.mu.Lock()
	locked := true
	defer func() {
		if locked {
			c.mu.Unlock()
		}
	}()
	now := time.Now()
	cutoff := now.Add(-chatRetention)
	if !c.loaded {
		if err := c.load(cutoff); err != nil {
			logf("chat", "could not load chat log: %v", err)
			fail(http.StatusInternalServerError, "Could not load the dashboard chat log.")
			return
		}
		c.loaded = true
	}
	c.messages = slices.DeleteFunc(c.messages, func(message chatMessage) bool {
		return !message.SentAt.After(cutoff)
	})
	if r.Method == http.MethodPost {
		message.SentAt = now.UTC()
		if err := c.append(message); err != nil {
			logf("chat", "could not save chat message: %v", err)
			fail(http.StatusInternalServerError, "Could not save the message.")
			return
		}
		committed = true
		c.messages = append(c.messages, message)
		writeJSON(w, http.StatusCreated, message)
		return
	}

	if download {
		for _, item := range c.messages {
			if item.Attachment != nil && item.Attachment.ID == fileID {
				c.mu.Unlock()
				locked = false
				file, err := os.Open(c.attachmentPath(fileID))
				if err != nil {
					fail(http.StatusNotFound, "Attachment unavailable.")
					return
				}
				defer file.Close()
				w.Header().Set("Content-Disposition", mime.FormatMediaType("attachment", map[string]string{"filename": item.Attachment.Name}))
				w.Header().Set("Content-Type", "application/octet-stream")
				w.Header().Set("X-Content-Type-Options", "nosniff")
				http.ServeContent(w, r, item.Attachment.Name, item.SentAt, file)
				return
			}
		}
		fail(http.StatusNotFound, "Attachment unavailable.")
		return
	}
	if id := r.URL.Query().Get("unread"); chatBrowserID.MatchString(id) {
		cursor := r.URL.Query().Get("since")
		since, err := time.Parse(time.RFC3339Nano, cursor)
		count := 0
		if err == nil {
			for _, item := range c.messages {
				if item.BrowserID != id && item.SentAt.After(since) {
					count++
				}
			}
		}
		writeJSON(w, http.StatusOK, map[string]any{"count": count, "now": now.UTC()})
		return
	}
	w.Header().Set("Access-Control-Expose-Headers", "X-Chat-Read-Through")
	w.Header().Set("X-Chat-Read-Through", now.UTC().Format(time.RFC3339Nano))
	writeJSON(w, http.StatusOK, append([]chatMessage{}, c.messages...))
}

func (c *dashboardChat) attachmentPath(id string) string {
	return filepath.Join(filepath.Dir(c.path), "chat-attachments", id)
}

func (c *dashboardChat) saveAttachment(upload io.Reader, name string) (*chatAttachment, error) {
	dir := filepath.Dir(c.attachmentPath("file"))
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	file, err := os.CreateTemp(dir, "file-")
	if err != nil {
		return nil, err
	}
	size, copyErr := io.Copy(file, io.LimitReader(upload, chatFileLimit+1))
	if err := errors.Join(copyErr, file.Close()); err != nil || size > chatFileLimit {
		_ = os.Remove(file.Name())
		if err == nil {
			err = errors.New("attachment exceeds size limit")
		}
		return nil, err
	}
	name = filepath.Base(strings.ReplaceAll(name, "\\", "/"))
	if name == "." || name == ".." || name == "" {
		name = "attachment"
	}
	runes := []rune(name)
	if len(runes) > 240 {
		name = string(runes[:240])
	}
	return &chatAttachment{ID: filepath.Base(file.Name()), Name: name, Size: size}, nil
}
