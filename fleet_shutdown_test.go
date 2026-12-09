//go:build windows

package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestFleetShutdownWaitsForEveryPCAndUsesDifferentDelays(t *testing.T) {
	configureBillingTest(t)
	setBillingTestPCs(
		PC{ID: "peer", Name: "Peer", Address: "http://MyPC1:18081", UIPort: 18082},
		PC{ID: "self-alias", Name: "Local alias", Address: "http://localhost:" + strconv.Itoa(appConfig.TimerPort), UIPort: appConfig.UIDiscoveryPort},
	)
	proxy := newProxyService(filepath.Join(t.TempDir(), "auth.json"))
	for _, failPrepare := range []bool{false, true} {
		var events []string
		peer := &shutdownManager{
			closeBills: func() error {
				events = append(events, "peer closed")
				if failPrepare {
					return errors.New("bill did not save")
				}
				return nil
			},
			powerOff: func(delay int) error { events = append(events, "peer "+strconv.Itoa(delay)); return nil },
		}
		host := &shutdownManager{
			closeBills: func() error { events = append(events, "host closed"); return nil },
			powerOff:   func(delay int) error { events = append(events, "host "+strconv.Itoa(delay)); return nil },
			client: &http.Client{Transport: proxyTestTransport(func(r *http.Request) (*http.Response, error) {
				if !strings.EqualFold(r.URL.Host, "MyPC1:18082") {
					return nil, errors.New("shutdown did not use the registered hostname")
				}
				raw, _ := io.ReadAll(r.Body)
				var order shutdownOrder
				if err := json.Unmarshal(raw, &order); err != nil {
					return nil, err
				}
				var err error
				switch order.Phase {
				case "prepare":
					err = peer.prepare(order.ID)
				case "schedule":
					err = peer.schedule(order.ID, 60)
				case "cancel":
					peer.cancel(order.ID)
				case "abort":
					err = peer.abort(order.ID)
				}
				status := 200
				body := "true"
				if err != nil {
					status = 409
					body = err.Error()
				}
				return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
			})},
		}
		targets := shutdownTargets()
		if len(targets) != 2 {
			t.Fatalf("expected one peer, got %v", targets)
		}
		req := httptest.NewRequest("POST", "http://localhost:18082/api/shutdown/all", strings.NewReader(`{"Revision":"`+reconcileDigest(targets)+`"}`))
		req.RemoteAddr = "127.0.0.1:10000"
		req.Header.Set("Origin", "http://localhost:18082")
		response := httptest.NewRecorder()
		host.dashboard(response, req, proxy)
		pendingShutdown.Store(false)
		if failPrepare {
			if response.Code != 409 || !slices.Equal(events, []string{"peer closed", "host closed"}) {
				t.Fatalf("failed preparation must not power off anything: %d %v", response.Code, events)
			}
		} else if response.Code != 200 || !slices.Equal(events, []string{"peer closed", "host closed", "peer 60", "host 120"}) {
			t.Fatalf("unexpected shutdown sequence: %d %v %s", response.Code, events, response.Body)
		}
	}
}

func TestCancelledFleetShutdownCannotBeReplayed(t *testing.T) {
	m := &shutdownManager{closeBills: func() error { t.Fatal("cancelled request reached billing"); return nil }}
	m.cancel("request-1")
	if err := m.prepare("request-1"); err == nil {
		t.Fatal("cancelled shutdown could be replayed")
	}
}

func TestFleetPeerAcceptsDirectLANAndRejectsCrossOrigin(t *testing.T) {
	called := false
	m := &shutdownManager{closeBills: func() error { called = true; return nil }}
	body, _ := json.Marshal(shutdownOrder{ID: "lan-test", Phase: "prepare", Time: time.Now().Unix()})
	for _, test := range []struct {
		origin, peer string
		status       int
	}{
		{"https://unrelated.example", "127.0.0.1:12345", 403},
		{"", "203.0.113.10:12345", 403},
		{"", "127.0.0.1:12345", 200},
	} {
		req := httptest.NewRequest(http.MethodPost, "http://localhost:18082"+shutdownPeerPath, bytes.NewReader(body))
		req.RemoteAddr = test.peer
		if test.origin != "" {
			req.Header.Set("Origin", test.origin)
		}
		out := httptest.NewRecorder()
		m.peer(out, req)
		if out.Code != test.status || called != (test.status == 200) {
			t.Fatalf("peer policy: got %d, wanted %d (%s)", out.Code, test.status, out.Body)
		}
	}
	m.cancel("lan-test")
}
