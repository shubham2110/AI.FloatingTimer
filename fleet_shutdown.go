//go:build windows

package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sys/windows"
)

const shutdownPeerPath = "/internal/api/node/shutdown"

var pendingShutdown atomic.Bool

type shutdownTarget struct {
	Name     string `json:"name"`
	Endpoint string `json:"endpoint,omitempty"`
}

type shutdownOrder struct {
	ID     string `json:"id"`
	Phase  string `json:"phase"`
	Time   int64  `json:"time"`
	Sender string `json:"sender,omitempty"`
}

type shutdownManager struct {
	client     *http.Client
	closeBills func() error
	powerOff   func(int) error
	run        sync.Mutex
	mu         sync.Mutex
	id         string
	scheduled  bool
	cancelled  map[string]time.Time
}

func registerFleetShutdown(mux *http.ServeMux, proxy *proxyService) {
	manager := &shutdownManager{
		client: &http.Client{
			Timeout:       30 * time.Second,
			Transport:     &http.Transport{Proxy: nil, IdleConnTimeout: 30 * time.Second},
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
		closeBills: closeLocalShutdownBills,
		powerOff:   scheduleWindowsShutdown,
	}
	mux.HandleFunc("/api/shutdown/all", func(w http.ResponseWriter, r *http.Request) { manager.dashboard(w, r, proxy) })
	mux.HandleFunc("POST "+shutdownPeerPath, manager.peer)
}

func localShutdownTarget(pc PC) bool {
	if localConfigAddress(pc) {
		return true
	}
	endpoint, err := url.Parse(pc.Address)
	return err == nil && strings.EqualFold(endpoint.Hostname(), "localhost") &&
		endpoint.Port() == strconv.Itoa(appConfig.TimerPort) &&
		(pc.UIPort == 0 || pc.UIPort == appConfig.UIDiscoveryPort)
}

func shutdownTargets() []shutdownTarget {
	targets := []shutdownTarget{{Name: configuredFriendlyName()}}
	seen := map[string]bool{}
	for _, pc := range store.list() {
		if pc.Missing || localShutdownTarget(pc) {
			continue
		}
		endpoint, err := billingPeerEndpoint(pc, "")
		if err != nil || seen[endpoint] {
			continue
		}
		seen[endpoint] = true
		name := pc.Owner
		if name == "" {
			name = pc.Name
		}
		targets = append(targets, shutdownTarget{Name: name, Endpoint: endpoint})
	}
	return targets
}

func (m *shutdownManager) dashboard(w http.ResponseWriter, r *http.Request, proxy *proxyService) {
	w.Header().Set("Cache-Control", "no-store")
	targets := shutdownTargets()
	revision := reconcileDigest(targets)
	if r.Method == http.MethodGet {
		writeJSON(w, 200, map[string]any{"targets": targets, "revision": revision})
		return
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "GET, POST")
		writeJSON(w, 405, map[string]string{"error": "GET or POST required"})
		return
	}
	if !proxyOrigin(r) || !(proxyLAN(r) && localProxyHost(r.Host) || forwardedLAN(r) || proxy.valid(r)) {
		writeJSON(w, 403, map[string]string{"error": "Open the dashboard directly on the LAN or sign in before shutting down PCs."})
		return
	}
	var request struct{ Revision string }
	if json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&request) != nil || request.Revision != revision {
		writeJSON(w, 409, map[string]string{"error": "The PC list changed. Open the shutdown confirmation again."})
		return
	}
	if !m.run.TryLock() {
		writeJSON(w, 409, map[string]string{"error": "A shutdown is already being prepared."})
		return
	}
	defer m.run.Unlock()
	_ = http.NewResponseController(w).SetWriteDeadline(time.Now().Add(105 * time.Second))
	id := rand.Text()
	problems := m.sendPhase(targets[1:], id, "prepare")
	localErr := m.prepare(id)
	if localErr != nil {
		problems = append(problems, targets[0].Name+": "+localErr.Error())
	}
	if len(problems) > 0 {
		m.cancel(id)
		_ = m.sendPhase(targets[1:], id, "cancel")
		writeJSON(w, 409, map[string]string{"error": "No shutdowns scheduled. " + strings.Join(problems, " | ")})
		return
	}
	problems = m.sendPhase(targets[1:], id, "schedule")
	if len(problems) > 0 {
		m.cancel(id)
		_ = m.sendPhase(targets[1:], id, "abort")
		writeJSON(w, 502, map[string]string{"error": "Could not confirm shutdown on every PC. Cancellation was sent to the peers. " + strings.Join(problems, " | ")})
		return
	}
	if err := m.schedule(id, 120); err != nil {
		m.cancel(id)
		_ = m.sendPhase(targets[1:], id, "abort")
		writeJSON(w, 502, map[string]string{"error": "Could not schedule this PC. Cancellation was sent to the peers. " + err.Error()})
		return
	}
	writeJSON(w, 200, map[string]any{"targets": len(targets), "peer_delay_seconds": 60, "host_delay_seconds": 120})
}

func (m *shutdownManager) sendPhase(targets []shutdownTarget, id, phase string) []string {
	var wg sync.WaitGroup
	slots := make(chan struct{}, 8)
	failures := make([]string, len(targets))
	ctx, cancel := context.WithTimeout(context.Background(), 32*time.Second)
	defer cancel()
	for i, target := range targets {
		wg.Go(func() {
			select {
			case slots <- struct{}{}:
				defer func() { <-slots }()
			case <-ctx.Done():
				failures[i] = target.Name + ": request timed out"
				return
			}
			if err := m.send(ctx, target, id, phase); err != nil {
				failures[i] = target.Name + ": " + err.Error()
			}
		})
	}
	wg.Wait()
	var problems []string
	for _, failure := range failures {
		if failure != "" {
			problems = append(problems, failure)
		}
	}
	return problems
}

func (m *shutdownManager) send(ctx context.Context, target shutdownTarget, id, phase string) error {
	order := shutdownOrder{ID: id, Phase: phase, Time: time.Now().Unix(), Sender: billingNodeInstance}
	body, _ := json.Marshal(order)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, target.Endpoint+shutdownPeerPath, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := trafficHTTPClient(m.client, "Outbound HTTP").Do(req)
	if err != nil {
		return errors.New("PC did not respond")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		data, _ := io.ReadAll(io.LimitReader(res.Body, 2048))
		return fmt.Errorf("HTTP %d %s", res.StatusCode, strings.TrimSpace(string(data)))
	}
	return nil
}

func (m *shutdownManager) peer(w http.ResponseWriter, r *http.Request) {
	if !proxyLAN(r) || r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != "" {
		http.Error(w, "shutdown access is disabled or unauthorized", 403)
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 2048))
	if err != nil {
		http.Error(w, "invalid shutdown request", 400)
		return
	}
	var order shutdownOrder
	if json.Unmarshal(body, &order) != nil || order.ID == "" || len(order.ID) > 64 || time.Since(time.Unix(order.Time, 0)).Abs() > 2*time.Minute {
		http.Error(w, "invalid or expired shutdown request", 400)
		return
	}
	if order.Sender == billingNodeInstance {
		writeJSON(w, 200, true)
		return
	}
	switch order.Phase {
	case "prepare":
		err = m.prepare(order.ID)
	case "schedule":
		err = m.schedule(order.ID, 60)
	case "cancel":
		m.cancel(order.ID)
	case "abort":
		err = m.abort(order.ID)
	default:
		http.Error(w, "invalid shutdown phase", 400)
		return
	}
	if err != nil {
		http.Error(w, err.Error(), 409)
		return
	}
	writeJSON(w, 200, true)
}

func (m *shutdownManager) prepare(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	for old, expiry := range m.cancelled {
		if time.Now().After(expiry) {
			delete(m.cancelled, old)
		}
	}
	if _, cancelled := m.cancelled[id]; cancelled {
		return errors.New("this shutdown was already cancelled")
	}
	if m.id == id {
		return nil
	}
	if m.id != "" {
		return errors.New("another shutdown is already pending")
	}
	billingStartMu.Lock()
	pendingShutdown.Store(true)
	billingStartMu.Unlock()
	if err := m.closeBills(); err != nil {
		pendingShutdown.Store(false)
		return err
	}
	m.id = id
	time.AfterFunc(2*time.Minute, func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		if m.id == id && !m.scheduled {
			m.recordCancellationLocked(id)
			m.id = ""
			pendingShutdown.Store(false)
		}
	})
	return nil
}

func (m *shutdownManager) schedule(id string, seconds int) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.id != id {
		return errors.New("billing was not prepared for this shutdown")
	}
	if m.scheduled {
		return nil
	}
	if err := m.powerOff(seconds); err != nil {
		return err
	}
	m.scheduled = true
	return nil
}

func (m *shutdownManager) cancel(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.recordCancellationLocked(id)
	if m.id == id && !m.scheduled {
		m.id = ""
		pendingShutdown.Store(false)
	}
}

func (m *shutdownManager) abort(id string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.recordCancellationLocked(id)
	if m.id != id {
		return nil
	}
	if m.scheduled {
		if err := m.powerOff(0); err != nil {
			return err
		}
	}
	m.id = ""
	m.scheduled = false
	pendingShutdown.Store(false)
	return nil
}

func (m *shutdownManager) recordCancellationLocked(id string) {
	if m.cancelled == nil {
		m.cancelled = make(map[string]time.Time)
	}
	m.cancelled[id] = time.Now().Add(4 * time.Minute)
}

func scheduleWindowsShutdown(seconds int) error {
	dir, err := windows.GetSystemDirectory()
	if err != nil {
		return err
	}
	args := []string{"/s", "/f", "/t", strconv.Itoa(seconds)}
	if seconds == 0 {
		args = []string{"/a"}
	}
	command := exec.Command(filepath.Join(dir, "shutdown.exe"), args...)
	if data, err := command.CombinedOutput(); err != nil {
		return fmt.Errorf("Windows shutdown command failed: %w %s", err, strings.TrimSpace(string(data)))
	}
	return nil
}

func closeLocalShutdownBills() error {
	if !appConfig.Billing.Enabled {
		return nil
	}
	rows, err := billingStore.sessions("", "", "open")
	if err != nil {
		return err
	}
	var failures []error
	for _, row := range rows {
		if !strings.EqualFold(row.DeviceID, configuredFriendlyName()) && !previousDeviceName(row.DeviceID) {
			continue
		}
		pc, ok := routeForSession(row)
		if ok && localBillingPC(pc) {
			if _, err := closeOwnedSession(row.ID, row, pc); err == nil {
				continue
			}
		}
		current, err := billingStore.sessionByID(row.ID)
		if err == nil && current.Status == "closed" {
			continue
		}
		if err == nil && current.Status == "open" {
			_, err = closeOrRemoveOfflineBill(current, "close", min(525600, (max(0, current.ActualDurationSeconds)+59)/60), max(current.Snacks, current.FinalAmount))
		}
		if err != nil {
			if saved, readErr := billingStore.sessionByID(row.ID); readErr == nil && saved.Status == "closed" {
				continue
			}
			failures = append(failures, fmt.Errorf("session %s could not be saved: %w", row.ID, err))
		}
	}
	return errors.Join(failures...)
}
