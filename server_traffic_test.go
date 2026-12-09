//go:build windows

package main

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDashboardChatAttachmentAndUnread(t *testing.T) {
	chat := &dashboardChat{path: filepath.Join(t.TempDir(), "chat.jsonl")}
	id := strings.Repeat("a", 32)
	other := strings.Repeat("b", 32)
	since := time.Now().Add(-time.Second).UTC().Format(time.RFC3339Nano)
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	if err := form.WriteField("browser_id", id); err != nil {
		t.Fatal(err)
	}
	attachment, err := form.CreateFormFile("attachment", "report.txt")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := io.WriteString(attachment, "test payload"); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "http://localhost/api/chat", &body)
	req.Header.Set("Content-Type", form.FormDataContentType())
	out := httptest.NewRecorder()
	chat.serveHTTP(out, req)
	var message chatMessage
	if err := json.Unmarshal(out.Body.Bytes(), &message); err != nil || out.Code != 201 || message.Attachment == nil {
		t.Fatalf("upload: %d %s (%v)", out.Code, out.Body, err)
	}
	chat = &dashboardChat{path: chat.path}
	for _, test := range []struct{ path, expected string }{
		{"/api/chat/files/" + message.Attachment.ID, "test payload"},
		{"/api/chat?unread=" + id + "&since=" + since, `"count":0`},
		{"/api/chat?unread=" + other + "&since=" + since, `"count":1`},
	} {
		out = httptest.NewRecorder()
		chat.serveHTTP(out, httptest.NewRequest(http.MethodGet, "http://localhost"+test.path, nil))
		if out.Code != 200 || !strings.Contains(out.Body.String(), test.expected) {
			t.Fatalf("%s: %d %s", test.path, out.Code, out.Body)
		}
	}
}

func TestServerTrafficCountsCompressedPayloadAcrossBothLegs(t *testing.T) {
	var compressed bytes.Buffer
	gz := gzip.NewWriter(&compressed)
	payload := strings.Repeat("hello!", 200)
	if _, err := io.WriteString(gz, payload); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(requestLogMiddleware(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != "message" {
			t.Errorf("request body %q, %v", body, err)
		}
		if r.Header.Get("Accept-Encoding") != "gzip" {
			t.Error("expected gzip negotiation")
		}
		w.Header().Set("Content-Encoding", "gzip")
		_, _ = w.Write(compressed.Bytes())
	})))
	defer server.Close()
	host := strings.TrimPrefix(server.URL, "http://")
	outgoing := serverHTTPStats.bucket("Proxy → PC", trafficNormal, host)
	incoming := serverHTTPStats.bucket("Proxy clients", trafficNormal, "127.0.0.1")
	previousRequests, previousReceived, previousSent := incoming.requests.Load(), incoming.received.Load(), incoming.sent.Load()
	response, err := trafficHTTPClient(server.Client(), "Proxy → PC").Post(server.URL+"/api/proxy/relay/test", "text/plain", strings.NewReader("message"))
	if err != nil {
		t.Fatal(err)
	}
	defer response.Body.Close()
	data, err := io.ReadAll(response.Body)
	if err != nil || string(data) != payload || !response.Uncompressed {
		t.Fatalf("response size %d, %v", len(data), err)
	}
	if outgoing.requests.Load() != 1 || outgoing.sent.Load() != 7 || outgoing.received.Load() != uint64(compressed.Len()) {
		t.Error("incorrect outbound request or payload counts")
	}
	if incoming.requests.Load()-previousRequests != 1 || incoming.received.Load()-previousReceived != 7 || incoming.sent.Load()-previousSent != uint64(compressed.Len()) {
		t.Error("incorrect inbound request or payload counts")
	}
}

func TestTrafficClassificationAndBreakdown(t *testing.T) {
	stats := &serverTraffic{started: time.Now(), buckets: make(map[trafficKey]*trafficBucket)}
	for _, test := range []struct{ path, view, feature string }{
		{"/api/proxy/relay/pc/timer/status", "", "Normal operations"},
		{"/status", "", "Normal operations"},
		{"/api/billing/report?date=2026-12-10", "dashboard", "Billing Dashboard"},
		{"/api/billing/report?date=2026-12-10", "", "Admin Billing"},
		{"/api/sessions?date=2026-12-10", "", "Admin Billing"},
		{"/api/sessions/123/edit", "admin", "Admin Billing"},
		{"/api/billing/analytics", "", "Billing Report"},
		{"/internal/api/business/sync", "", "Business"},
		{"/api/chat/files/test", "", "Chat"},
		{"/1/identity", "", "System Discovery"},
	} {
		req := httptest.NewRequest(http.MethodGet, test.path, nil)
		req.Header.Set("X-Timer-Traffic-View", test.view)
		feature := trafficFeature(req)
		if feature != test.feature {
			t.Errorf("%s (%s): got %q, want %q", test.path, test.view, feature, test.feature)
		}
		bucket := stats.bucket(incomingTrafficScope(req.URL.Path), feature, "test peer")
		bucket.requests.Add(1)
		bucket.received.Add(20)
		bucket.sent.Add(30)
	}
	out := httptest.NewRecorder()
	stats.report(out, httptest.NewRequest(http.MethodGet, "/api/traffic", nil))
	var report struct {
		Direct, Proxy, Total trafficReportRow
		Features             []trafficReportRow
	}
	if err := json.Unmarshal(out.Body.Bytes(), &report); err != nil {
		t.Fatal(err)
	}
	if report.Total.Requests != 10 || report.Proxy.Requests != 1 || report.Direct.Requests != 9 ||
		report.Proxy.Received != 20 || report.Direct.Sent != 270 || len(report.Features) != 7 {
		t.Fatalf("incorrect traffic breakdown: %s", out.Body)
	}
}
