//go:build windows

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net"
	"net/http"
	"net/textproto"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	billingDriveCallback    = "/api/billing/drive/callback"
	billingDriveCredentials = "google-drive-client.json"
	billingDriveToken       = "google-drive-token.bin"
	billingDriveCookie      = "floating_timer_drive_state"
	billingDriveScope       = "https://www.googleapis.com/auth/drive.file"
	billingDriveFiles       = "https://www.googleapis.com/drive/v3/files"
)

type billingDrive struct {
	mu         sync.Mutex
	pending    map[string]driveConsent
	client     *http.Client
	clientPath string
	tokenPath  string
}

type driveClient struct {
	ID        string   `json:"client_id"`
	Secret    string   `json:"client_secret"`
	Redirects []string `json:"redirect_uris"`
}

type driveConsent struct {
	redirect string
	verifier string
	clientID string
	expires  time.Time
}

type driveConnection struct {
	ClientID     string `json:"client_id"`
	RefreshToken string `json:"refresh_token"`
	Folder       string `json:"folder"`
}

func registerBillingDrive(mux *http.ServeMux, proxy *proxyService) {
	d := &billingDrive{
		pending:    make(map[string]driveConsent),
		client:     &http.Client{Timeout: 2 * time.Minute, CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		clientPath: appDataPath(billingDriveCredentials),
		tokenPath:  appDataPath(billingDriveToken),
	}
	mux.HandleFunc("GET /api/billing/drive/status", d.status)
	mux.HandleFunc("POST /api/billing/drive/credentials", func(w http.ResponseWriter, r *http.Request) {
		d.uploadCredentials(w, r, proxy)
	})
	mux.HandleFunc("POST /api/billing/drive/connect", func(w http.ResponseWriter, r *http.Request) { d.connect(w, r, proxy) })
	mux.HandleFunc("GET "+billingDriveCallback, d.callback)
	mux.HandleFunc("POST /api/billing/drive/upload", d.upload)
	mux.HandleFunc("POST /api/billing/drive/upload-full", d.upload)
}

func parseDriveClient(data []byte) (driveClient, error) {
	var config struct {
		Web driveClient `json:"web"`
	}
	if json.Unmarshal(data, &config) != nil || config.Web.ID == "" || config.Web.Secret == "" || len(config.Web.Redirects) == 0 {
		return driveClient{}, errors.New("select the Google OAuth JSON for a Web application client with a registered redirect URI")
	}
	return config.Web, nil
}

func (d *billingDrive) credentials() (driveClient, error) {
	data, err := os.ReadFile(d.clientPath)
	if err != nil {
		return driveClient{}, errors.New("upload the Google Web application OAuth JSON in Admin Billing or save it beside OverlayTimer.exe as " + billingDriveCredentials)
	}
	return parseDriveClient(data)
}

func (d *billingDrive) status(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	_, err := os.Stat(d.clientPath)
	writeJSON(w, http.StatusOK, map[string]bool{"configured": err == nil})
}

func canConfigureDrive(r *http.Request, proxy *proxyService) bool {
	if !proxyOrigin(r) {
		return false
	}
	if (proxyLAN(r) && localProxyHost(r.Host)) || forwardedLAN(r) {
		return true
	}
	return strings.HasPrefix(r.Header.Get("Origin"), "https://") && proxy.valid(r)
}

func (d *billingDrive) uploadCredentials(w http.ResponseWriter, r *http.Request, proxy *proxyService) {
	w.Header().Set("Cache-Control", "no-store")
	if !canConfigureDrive(r, proxy) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "Open this dashboard directly on the LAN, or sign in over HTTPS to upload credentials."})
		return
	}
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 64<<10))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Could not read the OAuth JSON file."})
		return
	}
	if _, err := parseDriveClient(data); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	file, err := os.OpenFile(d.clientPath, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if errors.Is(err, os.ErrExist) {
		writeJSON(w, http.StatusConflict, map[string]string{"error": "Google OAuth credentials are already installed on this PC."})
		return
	}
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "Could not save credentials on this PC."})
		return
	}
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		_ = os.Remove(d.clientPath)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "Could not save credentials on this PC."})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]bool{"configured": true})
}

func (c driveClient) redirectFor(origin, host string) string {
	for _, value := range c.Redirects {
		target, err := url.Parse(value)
		if err != nil || target.User != nil || target.Path != billingDriveCallback || target.RawQuery != "" || target.Fragment != "" || !strings.EqualFold(target.Host, host) {
			continue
		}
		ip := net.ParseIP(target.Hostname())
		loopback := strings.EqualFold(target.Hostname(), "localhost") || ip != nil && ip.IsLoopback()
		if target.Scheme != "https" && !(target.Scheme == "http" && loopback) {
			continue
		}
		if strings.EqualFold(origin, target.Scheme+"://"+target.Host) {
			return value
		}
	}
	return ""
}

func (d *billingDrive) connect(w http.ResponseWriter, r *http.Request, proxy *proxyService) {
	w.Header().Set("Cache-Control", "no-store")
	if !canConfigureDrive(r, proxy) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "Open this dashboard directly on the LAN, or sign in over HTTPS to connect Google Drive."})
		return
	}
	config, err := d.credentials()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		return
	}
	redirect := config.redirectFor(r.Header.Get("Origin"), r.Host)
	if redirect == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Open the dashboard at one of the redirect origins registered in your Google OAuth client."})
		return
	}
	state := base64.RawURLEncoding.EncodeToString(randomDriveBytes())
	verifier := base64.RawURLEncoding.EncodeToString(randomDriveBytes())
	digest := sha256.Sum256([]byte(verifier))
	now := time.Now()
	d.mu.Lock()
	for key, item := range d.pending {
		if !item.expires.After(now) {
			delete(d.pending, key)
		}
	}
	if len(d.pending) >= 32 {
		d.mu.Unlock()
		writeJSON(w, http.StatusTooManyRequests, map[string]string{"error": "Too many pending Google connections. Try again shortly."})
		return
	}
	d.pending[state] = driveConsent{redirect, verifier, config.ID, now.Add(10 * time.Minute)}
	d.mu.Unlock()
	http.SetCookie(w, &http.Cookie{Name: billingDriveCookie, Value: state, Path: billingDriveCallback, MaxAge: 600, HttpOnly: true, Secure: strings.HasPrefix(redirect, "https://"), SameSite: http.SameSiteLaxMode})
	query := url.Values{
		"client_id": {config.ID}, "redirect_uri": {redirect}, "response_type": {"code"}, "scope": {billingDriveScope},
		"access_type": {"offline"}, "prompt": {"consent select_account"}, "state": {state},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(digest[:])}, "code_challenge_method": {"S256"},
	}
	writeJSON(w, http.StatusOK, map[string]string{"url": "https://accounts.google.com/o/oauth2/v2/auth?" + query.Encode()})
}

func randomDriveBytes() []byte {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return b
}

func (d *billingDrive) callback(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Referrer-Policy", "no-referrer")
	query := r.URL.Query()
	state, code := query.Get("state"), query.Get("code")
	cookie, err := r.Cookie(billingDriveCookie)
	if err != nil || state == "" || subtle.ConstantTimeCompare([]byte(cookie.Value), []byte(state)) != 1 {
		http.Error(w, "Invalid or expired Google connection. Start again in Admin Billing.", http.StatusBadRequest)
		return
	}
	d.mu.Lock()
	pending, ok := d.pending[state]
	delete(d.pending, state)
	d.mu.Unlock()
	target, _ := url.Parse(pending.redirect)
	if !ok || !pending.expires.After(time.Now()) || !strings.EqualFold(target.Host, r.Host) {
		http.Error(w, "Invalid or expired Google connection. Start again in Admin Billing.", http.StatusBadRequest)
		return
	}
	http.SetCookie(w, &http.Cookie{Name: billingDriveCookie, Path: billingDriveCallback, MaxAge: -1, HttpOnly: true, Secure: target.Scheme == "https", SameSite: http.SameSiteLaxMode})
	if code == "" {
		http.Redirect(w, r, "/?drive=cancelled", http.StatusSeeOther)
		return
	}
	config, err := d.credentials()
	if err != nil || config.ID != pending.clientID {
		http.Redirect(w, r, "/?drive=failed", http.StatusSeeOther)
		return
	}
	token, err := d.exchange(r.Context(), config, url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {pending.redirect}, "code_verifier": {pending.verifier}})
	if err != nil || token.RefreshToken == "" {
		http.Redirect(w, r, "/?drive=failed", http.StatusSeeOther)
		return
	}
	d.mu.Lock()
	err = d.saveConnection(driveConnection{ClientID: config.ID, RefreshToken: token.RefreshToken})
	d.mu.Unlock()
	if err != nil {
		logf("billing-drive", "could not save Google authorization: %v", err)
		http.Redirect(w, r, "/?drive=failed", http.StatusSeeOther)
		return
	}
	http.Redirect(w, r, "/?drive=connected", http.StatusSeeOther)
}

type driveOAuthToken struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
}

func (d *billingDrive) exchange(ctx context.Context, config driveClient, form url.Values) (driveOAuthToken, error) {
	form.Set("client_id", config.ID)
	form.Set("client_secret", config.Secret)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://oauth2.googleapis.com/token", strings.NewReader(form.Encode()))
	if err != nil {
		return driveOAuthToken{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	var token driveOAuthToken
	err = d.do(req, &token)
	return token, err
}

func (d *billingDrive) do(req *http.Request, target any) error {
	resp, err := trafficHTTPClient(d.client, "Outbound HTTP").Do(req)
	if err != nil {
		return errors.New("could not reach Google")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("Google returned HTTP %d", resp.StatusCode)
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 1<<20)).Decode(target); err != nil {
		return errors.New("Google returned an invalid response")
	}
	return nil
}

func (d *billingDrive) upload(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	if !proxyOrigin(r) {
		writeJSON(w, http.StatusForbidden, map[string]string{"error": "Open this dashboard directly to upload to Google Drive."})
		return
	}
	config, err := d.credentials()
	if err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"error": err.Error()})
		return
	}
	full := r.URL.Path == "/api/billing/drive/upload-full"
	timeout := 24 * time.Second
	var workbook []byte
	var filename string
	if full {
		timeout = 2 * time.Minute
		_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(timeout))
		workbook, filename, err = buildBillingArchive()
	} else {
		workbook, filename, err = buildBillingExcel(r.URL.Query())
	}
	if err != nil {
		writeBillingError(w, err)
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	defer cancel()
	token, folder, err := d.uploadDestination(ctx, config)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": err.Error()})
		return
	}
	name := strings.TrimSuffix(filename, ".xlsx") + "-" + time.Now().In(billingTimezone).Format("20060102-150405") + ".xlsx"
	id, err := d.uploadWorkbook(ctx, token, folder, name, workbook)
	if err != nil {
		writeJSON(w, http.StatusBadGateway, map[string]string{"error": "Upload failed: " + err.Error()})
		return
	}
	writeJSON(w, http.StatusCreated, map[string]string{"name": name, "url": "https://drive.google.com/open?id=" + url.QueryEscape(id)})
}

func (d *billingDrive) uploadDestination(ctx context.Context, config driveClient) (string, string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	conn, err := d.loadConnection()
	if err != nil || conn.ClientID != config.ID || conn.RefreshToken == "" {
		return "", "", errors.New("connect Google Drive from Admin Billing first")
	}
	token, err := d.exchange(ctx, config, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {conn.RefreshToken}})
	if err != nil || token.AccessToken == "" {
		return "", "", errors.New("could not refresh Google Drive access. Reconnect Google Drive if access has expired")
	}
	original := conn
	if token.RefreshToken != "" {
		conn.RefreshToken = token.RefreshToken
	}
	if conn.Folder == "" {
		folder, err := d.createDriveFolder(ctx, token.AccessToken)
		if err != nil {
			return "", "", fmt.Errorf("could not create Floating Timer Backups: %w", err)
		}
		conn.Folder = folder
	}
	if conn != original {
		if err := d.saveConnection(conn); err != nil {
			logf("billing-drive", "could not update Google connection: %v", err)
			return "", "", errors.New("could not save Google Drive connection on this PC")
		}
	}
	return token.AccessToken, conn.Folder, nil
}

func (d *billingDrive) createDriveFolder(ctx context.Context, token string) (string, error) {
	body := strings.NewReader(`{"name":"Floating Timer Backups","mimeType":"application/vnd.google-apps.folder"}`)
	return d.createDriveFile(ctx, token, billingDriveFiles+"?fields=id", "application/json", body)
}

func (d *billingDrive) uploadWorkbook(ctx context.Context, token, folder, name string, data []byte) (string, error) {
	if len(data) > 5_000_000 {
		return d.uploadLargeWorkbook(ctx, token, folder, name, data)
	}
	var body bytes.Buffer
	writer := multipart.NewWriter(&body)
	metadata, err := writer.CreatePart(textproto.MIMEHeader{"Content-Type": {"application/json; charset=UTF-8"}})
	if err != nil {
		return "", err
	}
	if err := json.NewEncoder(metadata).Encode(map[string]any{"name": name, "parents": []string{folder}}); err != nil {
		return "", err
	}
	file, err := writer.CreatePart(textproto.MIMEHeader{"Content-Type": {billingExcelType}})
	if err != nil {
		return "", err
	}
	if _, err := file.Write(data); err != nil {
		return "", err
	}
	if err := writer.Close(); err != nil {
		return "", err
	}
	return d.createDriveFile(ctx, token, "https://www.googleapis.com/upload/drive/v3/files?uploadType=multipart&fields=id", "multipart/related; boundary="+writer.Boundary(), &body)
}

func (d *billingDrive) uploadLargeWorkbook(ctx context.Context, token, folder, name string, data []byte) (string, error) {
	metadata, err := json.Marshal(map[string]any{"name": name, "parents": []string{folder}})
	if err != nil {
		return "", err
	}
	initURL := "https://www.googleapis.com/upload/drive/v3/files?uploadType=resumable&fields=id"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, initURL, bytes.NewReader(metadata))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json; charset=UTF-8")
	req.Header.Set("X-Upload-Content-Type", billingExcelType)
	req.Header.Set("X-Upload-Content-Length", strconv.Itoa(len(data)))
	response, err := trafficHTTPClient(d.client, "Outbound HTTP").Do(req)
	if err != nil {
		return "", errors.New("could not start Google Drive upload")
	}
	response.Body.Close()
	if response.StatusCode < 200 || response.StatusCode >= 300 {
		return "", fmt.Errorf("Google returned HTTP %d starting the upload", response.StatusCode)
	}
	location, err := url.Parse(response.Header.Get("Location"))
	if err != nil || location.Scheme != "https" || location.Host != "www.googleapis.com" || location.User != nil || location.Path != "/upload/drive/v3/files" {
		return "", errors.New("Google returned an invalid upload URL")
	}
	req, err = http.NewRequestWithContext(ctx, http.MethodPut, location.String(), bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", billingExcelType)
	var file struct {
		ID string `json:"id"`
	}
	if err := d.do(req, &file); err != nil {
		return "", err
	}
	if file.ID == "" {
		return "", errors.New("Google did not return a file ID")
	}
	return file.ID, nil
}

func (d *billingDrive) createDriveFile(ctx context.Context, token, endpoint, contentType string, body io.Reader) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, body)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", contentType)
	var file struct {
		ID string `json:"id"`
	}
	if err := d.do(req, &file); err != nil {
		return "", err
	}
	if file.ID == "" {
		return "", errors.New("Google did not return a file ID")
	}
	return file.ID, nil
}

func (d *billingDrive) loadConnection() (driveConnection, error) {
	var connection driveConnection
	data, err := os.ReadFile(d.tokenPath)
	if err != nil || len(data) == 0 {
		return connection, errors.New("no saved Google connection")
	}
	var plaintext windows.DataBlob
	input := windows.DataBlob{Size: uint32(len(data)), Data: &data[0]}
	if err := windows.CryptUnprotectData(&input, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &plaintext); err != nil {
		return connection, err
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(plaintext.Data)))
	err = json.Unmarshal(unsafe.Slice(plaintext.Data, plaintext.Size), &connection)
	return connection, err
}

func (d *billingDrive) saveConnection(connection driveConnection) error {
	plain, err := json.Marshal(connection)
	if err != nil {
		return err
	}
	var ciphertext windows.DataBlob
	input := windows.DataBlob{Size: uint32(len(plain)), Data: &plain[0]}
	if err := windows.CryptProtectData(&input, nil, nil, 0, nil, windows.CRYPTPROTECT_UI_FORBIDDEN, &ciphertext); err != nil {
		return err
	}
	defer windows.LocalFree(windows.Handle(unsafe.Pointer(ciphertext.Data)))
	f, err := os.CreateTemp(filepath.Dir(d.tokenPath), ".google-drive-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	_, err = f.Write(unsafe.Slice(ciphertext.Data, ciphertext.Size))
	if err := errors.Join(err, f.Close()); err != nil {
		return err
	}
	return os.Rename(f.Name(), d.tokenPath)
}
