//go:build windows

package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const chatRetention = 24 * time.Hour

var chatBrowserID = regexp.MustCompile(`^[a-f0-9]{32}$`)

type chatMessage struct {
	BrowserID string    `json:"browser_id"`
	Name      string    `json:"name"`
	Text      string    `json:"text"`
	SentAt    time.Time `json:"sent_at"`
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

	var message chatMessage
	switch r.Method {
	case http.MethodGet:
	case http.MethodPost:
		if !strings.HasPrefix(r.Header.Get("Content-Type"), "application/json") {
			fail(http.StatusUnsupportedMediaType, "Send a JSON chat message.")
			return
		}
		decoder := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192))
		if decoder.Decode(&message) != nil || decoder.Decode(new(any)) != io.EOF {
			fail(http.StatusBadRequest, "Invalid chat message.")
			return
		}
		message.Name = strings.TrimSpace(message.Name)
		message.Text = strings.TrimSpace(message.Text)
		if !chatBrowserID.MatchString(message.BrowserID) || message.Text == "" || utf8.RuneCountInString(message.Text) > 500 || utf8.RuneCountInString(message.Name) > 32 {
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

	c.mu.Lock()
	defer c.mu.Unlock()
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
		message.SentAt = now
		if err := c.append(message); err != nil {
			logf("chat", "could not save chat message: %v", err)
			fail(http.StatusInternalServerError, "Could not save the message.")
			return
		}
		c.messages = append(c.messages, message)
		writeJSON(w, http.StatusCreated, message)
		return
	}
	writeJSON(w, http.StatusOK, append([]chatMessage{}, c.messages...))
}
