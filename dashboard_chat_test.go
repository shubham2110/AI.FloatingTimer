//go:build windows

package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDashboardChatLocalLogAndRetention(t *testing.T) {
	path := filepath.Join(t.TempDir(), "chat.jsonl")
	chat := &dashboardChat{path: path}
	if err := chat.append(chatMessage{Text: "expired", SentAt: time.Now().Add(-25 * time.Hour)}); err != nil {
		t.Fatal(err)
	}
	post := httptest.NewRequest(http.MethodPost, "http://pc3/api/chat", strings.NewReader(`{"browser_id":"0123456789abcdef0123456789abcdef","text":"Hello"}`))
	post.Header.Set("Content-Type", "application/json")
	post.Header.Set("Origin", "http://pc3")
	post.Header.Set("Sec-Fetch-Site", "same-origin")
	out := httptest.NewRecorder()
	chat.serveHTTP(out, post)
	if out.Code != http.StatusCreated {
		t.Fatalf("post returned %d: %s", out.Code, out.Body)
	}
	restarted := &dashboardChat{path: path}
	out = httptest.NewRecorder()
	restarted.serveHTTP(out, httptest.NewRequest(http.MethodGet, "http://pc3/api/chat", nil))
	var messages []chatMessage
	if err := json.Unmarshal(out.Body.Bytes(), &messages); err != nil {
		t.Fatal(err)
	}
	if out.Code != http.StatusOK || len(messages) != 1 || messages[0].Text != "Hello" || messages[0].Name != "Guest 012345" {
		t.Fatalf("unexpected visible chat: %d %s", out.Code, out.Body)
	}
	data, err := os.ReadFile(path)
	if err != nil || !strings.Contains(string(data), "expired") {
		t.Fatalf("old message should remain in the local log: %s %v", data, err)
	}
	other := &dashboardChat{path: filepath.Join(t.TempDir(), "chat.jsonl")}
	out = httptest.NewRecorder()
	other.serveHTTP(out, httptest.NewRequest(http.MethodGet, "http://pc2/api/chat", nil))
	if out.Code != http.StatusOK || strings.TrimSpace(out.Body.String()) != "[]" {
		t.Fatalf("another dashboard should have its own chat: %s", out.Body)
	}
}
