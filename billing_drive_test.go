//go:build windows

package main

import (
	"encoding/json"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
)

type driveTransport func(*http.Request) (*http.Response, error)

func (f driveTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestBillingDriveSetupAndUpload(t *testing.T) {
	configureBillingTest(t)
	dir := t.TempDir()
	d := &billingDrive{clientPath: filepath.Join(dir, billingDriveCredentials), tokenPath: filepath.Join(dir, billingDriveToken), pending: make(map[string]driveConsent)}
	proxy := newProxyService(filepath.Join(dir, "proxy.json"))
	const origin = "http://localhost:18102"
	config := `{"web":{"client_id":"example-id","client_secret":"example-secret","redirect_uris":["http://localhost:18102/api/billing/drive/callback"]}}`
	request := func(method, path, body string) *http.Request {
		r := httptest.NewRequest(method, origin+path, strings.NewReader(body))
		r.Header.Set("Origin", origin)
		r.RemoteAddr = "127.0.0.1:19900"
		return r
	}
	w := httptest.NewRecorder()
	d.uploadCredentials(w, request("POST", "/api/billing/drive/credentials", config), proxy)
	if w.Code != 201 {
		t.Fatalf("credentials: %d %s", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	d.uploadCredentials(w, request("POST", "/api/billing/drive/credentials", config), proxy)
	if w.Code != 409 {
		t.Fatalf("should protect existing credentials: %d", w.Code)
	}
	w = httptest.NewRecorder()
	d.connect(w, request("POST", "/api/billing/drive/connect", ""), proxy)
	var out map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &out); err != nil || w.Code != 200 {
		t.Fatalf("connect: %v %d", err, w.Code)
	}
	auth, err := url.Parse(out["url"])
	if err != nil || auth.Host != "accounts.google.com" {
		t.Fatalf("invalid authorize URL: %v", err)
	}
	state := auth.Query().Get("state")
	if state == "" || auth.Query().Get("code_challenge_method") != "S256" || auth.Query().Get("scope") != billingDriveScope {
		t.Fatal("missing scoped consent or PKCE")
	}
	var uploaded int
	d.client = &http.Client{Transport: driveTransport(func(r *http.Request) (*http.Response, error) {
		body := ""
		switch r.URL.Path {
		case "/token":
			if err := r.ParseForm(); err != nil {
				t.Fatal(err)
			}
			switch r.Form.Get("grant_type") {
			case "authorization_code":
				if r.Form.Get("code_verifier") == "" || r.Form.Get("code") != "example-code" {
					t.Fatal("invalid token exchange")
				}
				body = `{"access_token":"initial","refresh_token":"refresh"}`
			case "refresh_token":
				if r.Form.Get("refresh_token") != "refresh" {
					t.Fatal("wrong refresh token")
				}
				body = `{"access_token":"access"}`
			default:
				t.Fatal("unexpected grant")
			}
		case "/drive/v3/files":
			body = `{"id":"folder-1"}`
		case "/upload/drive/v3/files":
			if r.Header.Get("Authorization") != "Bearer access" {
				t.Fatal("missing Google authorization")
			}
			kind, params, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
			if err != nil || kind != "multipart/related" {
				t.Fatalf("invalid upload type: %v", err)
			}
			reader := multipart.NewReader(r.Body, params["boundary"])
			part, err := reader.NextPart()
			if err != nil {
				t.Fatal(err)
			}
			var metadata struct{ Parents []string }
			if err := json.NewDecoder(part).Decode(&metadata); err != nil || len(metadata.Parents) != 1 || metadata.Parents[0] != "folder-1" {
				t.Fatalf("invalid metadata: %+v %v", metadata, err)
			}
			part, err = reader.NextPart()
			if err != nil {
				t.Fatal(err)
			}
			if part.Header.Get("Content-Type") != billingExcelType {
				t.Fatal("expected Excel MIME type")
			}
			data, err := io.ReadAll(part)
			if err != nil || !strings.HasPrefix(string(data), "PK") {
				t.Fatal("expected Excel workbook")
			}
			uploaded++
			body = `{"id":"file-1"}`
		default:
			t.Fatalf("unexpected Google call: %s", r.URL)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
	})}
	callback := request("GET", billingDriveCallback+"?state="+state+"&code=example-code", "")
	rejected := httptest.NewRecorder()
	d.callback(rejected, callback)
	if rejected.Code != 400 {
		t.Fatal("callback accepted without its browser cookie")
	}
	callback.AddCookie(w.Result().Cookies()[0])
	w = httptest.NewRecorder()
	d.callback(w, callback)
	if w.Header().Get("Location") != "/?drive=connected" {
		t.Fatalf("callback failed: %d %s", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	d.upload(w, request("POST", "/api/billing/drive/upload?start=2026-11-30&end=2026-12-09", ""))
	if w.Code != 201 || uploaded != 1 || !strings.Contains(w.Body.String(), "file-1") {
		t.Fatalf("upload failed: %d %s", w.Code, w.Body)
	}
	w = httptest.NewRecorder()
	d.upload(w, request("POST", "/api/billing/drive/upload-full", ""))
	if w.Code != 201 || uploaded != 2 || !strings.Contains(w.Body.String(), "billing-full-history-") {
		t.Fatalf("full upload failed: %d %s", w.Code, w.Body)
	}
}

func TestDriveCredentialsAcceptDirectLANWithoutProxyPassword(t *testing.T) {
	addresses := localIPv4s()
	if len(addresses) == 0 {
		t.Skip("no LAN address available")
	}
	ip := addresses[0].String()
	host := net.JoinHostPort(ip, "18102")
	d := &billingDrive{clientPath: filepath.Join(t.TempDir(), billingDriveCredentials)}
	proxy := newProxyService(filepath.Join(t.TempDir(), "proxy.json"))
	// The setup address and the later OAuth callback can be different.
	const config = `{"web":{"client_id":"example-id","client_secret":"example-secret","redirect_uris":["https://portal.example/api/billing/drive/callback"]}}`
	for _, tc := range []struct {
		name, peer, origin string
		forwarded          bool
		want               int
	}{
		{"outside", "203.0.113.10", "http://" + host, false, http.StatusForbidden},
		{"cross-origin", ip, "https://unrelated.example", false, http.StatusForbidden},
		{"untrusted forwarding", ip, "http://" + host, true, http.StatusForbidden},
		{"direct LAN", ip, "http://" + host, false, http.StatusCreated},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodPost, "http://"+host+"/api/billing/drive/credentials", strings.NewReader(config))
			req.RemoteAddr = net.JoinHostPort(tc.peer, "12345")
			req.Header.Set("Origin", tc.origin)
			if tc.forwarded {
				req.Header.Set("X-Forwarded-For", ip)
			}
			response := httptest.NewRecorder()
			d.uploadCredentials(response, req, proxy)
			if response.Code != tc.want {
				t.Fatalf("got %d want %d: %s", response.Code, tc.want, response.Body)
			}
		})
	}
}
