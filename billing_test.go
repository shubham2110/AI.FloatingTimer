//go:build windows

package main

import (
	"encoding/json"
	"fmt"
	"golang.org/x/sys/windows"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"reflect"
	"strconv"

	"strings"
	"sync"
	"testing"
	"time"
)

func configureBillingTest(t *testing.T) string {
	t.Helper()
	directory := t.TempDir()
	oldEnabled, oldPath := billingStore.enabled, billingStore.path
	oldDeviceID := billingStore.deviceID
	oldSyncStatuses := billingStore.syncStatuses
	oldClient := timerHTTP
	billingSessionLinks.Lock()
	oldLinks := billingSessionLinks.items
	billingSessionLinks.items = make(map[string]billingSessionLink)
	billingSessionLinks.Unlock()
	store.Lock()
	oldPCs := store.PCs
	store.PCs = nil
	store.Unlock()
	billingStore.enabled = true
	billingStore.path = directory

	billingStore.deviceID = ""

	billingStore.syncStatuses = nil
	timerHTTP = &http.Client{Timeout: 2 * time.Second}
	t.Cleanup(func() {
		billingStore.enabled, billingStore.path = oldEnabled, oldPath
		billingStore.deviceID = oldDeviceID
		billingStore.syncStatuses = oldSyncStatuses
		timerHTTP = oldClient
		billingSessionLinks.Lock()
		billingSessionLinks.items = oldLinks
		billingSessionLinks.Unlock()
		store.Lock()
		store.PCs = oldPCs
		store.Unlock()
	})
	return directory
}

func setBillingTestPCs(pcs ...PC) {
	store.Lock()
	store.PCs = append([]PC(nil), pcs...)
	store.Unlock()
}

func TestBillingAPIIsAccessibleWithoutCredentials(t *testing.T) {
	configureBillingTest(t)
	mux := http.NewServeMux()
	registerBillingHandlers(mux)
	request := httptest.NewRequest(http.MethodGet, "/api/billing/summary", nil)
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("billing summary without credentials returned HTTP %d: %s", response.Code, response.Body.String())
	}
}

func TestCustomerSuggestionsReturnDistinctSavedNames(t *testing.T) {
	configureBillingTest(t)
	ledger := &dailyLedger{changed: make(map[string]bool)}
	for i, session := range []Session{
		{ID: "S-one", PCID: "pc-one", CustomerName: "Alice", StartedAt: "2026-03-21T11:00:00+05:30", Status: "closed"},
		{ID: "S-two", PCID: "pc-two", CustomerName: " alice ", StartedAt: "2026-03-21T12:00:00+05:30", Status: "closed"},
		{ID: "S-three", PCID: "pc-one", CustomerName: "Bob", StartedAt: "2026-03-22T11:00:00+05:30", Status: "closed"},
		{ID: "S-four", PCID: "pc-one", CustomerName: " ", StartedAt: "2026-03-22T12:00:00+05:30", Status: "closed"},
	} {
		if err := ledger.put(i, session); err != nil {
			t.Fatal(err)
		}
	}
	if err := billingStore.saveLocked(ledger); err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	registerBillingHandlers(mux)
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/api/customers", nil))
	var names []string
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &names) != nil ||
		!reflect.DeepEqual(names, []string{"Alice", "Bob"}) {
		t.Fatalf("customer suggestions returned HTTP %d: %s", response.Code, response.Body.String())
	}
}

func TestBillingSessionLinkHandlerScopesLinkToExactTimer(t *testing.T) {
	configureBillingTest(t)
	const timerAddress = "http://192.0.2.10:8080/1"
	mux := http.NewServeMux()
	setBillingSessionLinkHandler(mux, "/1/billing-session", timerAddress)
	link := billingSessionLink{
		SessionID:       "S-123",
		PCAddress:       timerAddress,
		ManagerEndpoint: "http://192.0.2.20:18082/internal/api/sessions/extend",
	}
	body, err := json.Marshal(link)
	if err != nil {
		t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, "/1/billing-session", strings.NewReader(string(body)))
	request.RemoteAddr = "198.51.100.25:18082"
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("registering the link returned HTTP %d: %s", response.Code, response.Body.String())
	}
	if got, ok := billingSessionLinkForEndpoint(timerAddress); !ok || got.SessionID != link.SessionID {
		t.Fatalf("registered link was not stored for its exact endpoint: %+v", got)
	}

	link.SessionID = "S-stale"
	body, err = json.Marshal(link)
	if err != nil {
		t.Fatal(err)
	}
	request = httptest.NewRequest(http.MethodDelete, "/1/billing-session", strings.NewReader(string(body)))
	request.RemoteAddr = "198.51.100.25:18082"
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusOK {
		t.Fatalf("clearing a stale link returned HTTP %d: %s", response.Code, response.Body.String())
	}
	if got, ok := billingSessionLinkForEndpoint(timerAddress); !ok || got.SessionID != "S-123" {
		t.Fatalf("stale cleanup cleared another session's link: %+v", got)
	}
}

func TestOverlayExtensionUsesItsRegisteredBillingSession(t *testing.T) {
	configureBillingTest(t)
	var got ExtendSessionRequest
	manager := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/internal/api/sessions/extend" {
			t.Errorf("unexpected billing callback: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		if err := json.NewDecoder(r.Body).Decode(&got); err != nil {
			t.Errorf("decode billing callback: %v", err)
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		writeJSON(w, http.StatusOK, ExtendSessionResponse{SessionFound: true, RemainingSeconds: 1800})
	}))
	defer manager.Close()

	localPC := localRegistryPC()
	setBillingTestPCs(localPC)
	billingStore.enabled = false
	billingSessionLinks.Lock()
	billingSessionLinks.items[normalizeSessionAddress(localPC.Address)] = billingSessionLink{
		SessionID:       "S-overlay",
		PCAddress:       localPC.Address,
		ManagerEndpoint: manager.URL + "/internal/api/sessions/extend",
	}
	billingSessionLinks.Unlock()

	handled, remaining, err := notifyManagerExtension(15 * 60)
	if err != nil {
		t.Fatalf("overlay extension failed: %v", err)
	}
	if !handled || remaining != 1800 {
		t.Fatalf("overlay extension was not confirmed by its billing manager: handled=%v remaining=%d", handled, remaining)
	}
	if got.SessionID != "S-overlay" || got.PCAddress != localPC.Address || got.PCID != localPC.ID || got.Seconds != 15*60 || got.RequestID == "" {
		t.Fatalf("overlay sent an incorrect session extension: %+v", got)
	}
}

func newBillingTimerServer(t *testing.T, failPlay bool) (*httptest.Server, *sync.Mutex, *[]string, *TimerStatus) {
	t.Helper()
	var mu sync.Mutex
	requests := []string{}
	state := &TimerStatus{RemainingSeconds: 77, TimerStatus: "paused"}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		requests = append(requests, r.Method+" "+r.URL.Path)
		mu.Unlock()
		if r.URL.Path != "/1/status" && !strings.HasPrefix(r.URL.Path, "/1/") {
			http.Error(w, "unexpected timer target", http.StatusNotFound)
			return
		}
		if r.Method == http.MethodGet && r.URL.Path == "/1/status" {
			mu.Lock()
			response := *state
			mu.Unlock()
			writeJSON(w, http.StatusOK, response)
			return
		}
		if r.URL.Path == "/1/billing-session" {
			var link billingSessionLink
			if err := json.NewDecoder(r.Body).Decode(&link); err != nil {
				http.Error(w, "invalid billing session link", http.StatusBadRequest)
				return
			}
			key := normalizeSessionAddress(link.PCAddress)
			billingSessionLinks.Lock()
			if r.Method == http.MethodPost {
				billingSessionLinks.items[key] = link
			} else if r.Method == http.MethodDelete {
				delete(billingSessionLinks.items, key)
			} else {
				billingSessionLinks.Unlock()
				http.Error(w, "unsupported method", http.StatusMethodNotAllowed)
				return
			}
			billingSessionLinks.Unlock()
			writeJSON(w, http.StatusOK, map[string]string{"status": "success"})
			return
		}
		if r.Method != http.MethodPost {
			http.Error(w, "POST required", http.StatusMethodNotAllowed)
			return
		}
		switch r.URL.Path {
		case "/1/set":
			var body struct {
				Seconds int `json:"seconds"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, "invalid set request", http.StatusBadRequest)
				return
			}
			mu.Lock()
			state.RemainingSeconds = body.Seconds
			mu.Unlock()
		case "/1/play":
			if failPlay {
				writeJSON(w, http.StatusBadGateway, map[string]string{"status": "error", "message": "simulated play failure"})
				return
			}
			mu.Lock()
			state.IsRunning = true
			state.TimerStatus = "running"
			mu.Unlock()
		case "/1/tweak":
			var body struct {
				Amount int `json:"amount"`
			}
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				http.Error(w, "invalid tweak request", http.StatusBadRequest)
				return
			}
			mu.Lock()
			state.RemainingSeconds += body.Amount
			remaining := state.RemainingSeconds
			mu.Unlock()
			writeJSON(w, http.StatusOK, map[string]interface{}{"status": "success", "remaining_seconds": remaining})
			return
		case "/1/pause":
			mu.Lock()
			state.IsRunning = false
			state.TimerStatus = "paused"
			mu.Unlock()
		case "/1/reset", "/1/" + resetForBilling:
			mu.Lock()
			state.RemainingSeconds = 0
			state.IsRunning = false
			state.TimerStatus = "paused"
			state.TimeUpVisible = false
			mu.Unlock()
		case "/1/hide":
			mu.Lock()
			state.TimeUpVisible = false
			mu.Unlock()
		default:
			http.NotFound(w, r)
			return
		}
		writeJSON(w, http.StatusOK, map[string]string{"status": "success"})
	}))
	t.Cleanup(server.Close)
	timerHTTP = server.Client()
	originalPort := appConfig.TimerPort
	endpoint, _ := url.Parse(server.URL)
	appConfig.TimerPort, _ = strconv.Atoi(endpoint.Port())
	t.Cleanup(func() { appConfig.TimerPort = originalPort })
	return server, &mu, &requests, state
}

func TestManualPriceOverridePersistsAndCloseStopsTimerIdempotently(t *testing.T) {
	configureBillingTest(t)
	server, mu, requests, state := newBillingTimerServer(t, false)
	setBillingTestPCs(PC{ID: "host", Name: "Host", Address: server.URL + "/1"})
	entry := pricingCatalog().Entries[0]
	mux := http.NewServeMux()
	registerBillingHandlers(mux)
	body := fmt.Sprintf(`{"pc_id":"host","category":%q,"customer_name":"Override Customer","players":%d,"duration_minutes":%d,"manual_price":123}`, entry.Category, entry.Players, entry.DurationMinutes)
	start := httptest.NewRecorder()
	mux.ServeHTTP(start, httptest.NewRequest(http.MethodPost, "/api/sessions", strings.NewReader(body)))
	if start.Code != http.StatusCreated {
		t.Fatalf("start returned %d: %s", start.Code, start.Body.String())
	}
	var session Session
	if err := json.Unmarshal(start.Body.Bytes(), &session); err != nil {
		t.Fatal(err)
	}
	if session.FinalAmount != 123 || session.EstimatedAmount != entry.Amount || session.ManualPrice == nil || *session.ManualPrice != 123 {
		t.Fatalf("manual override or catalog snapshot was not preserved: %+v", session)
	}
	closed := httptest.NewRecorder()
	mux.ServeHTTP(closed, httptest.NewRequest(http.MethodPost, "/api/sessions/"+session.ID+"/close", strings.NewReader(`{}`)))
	if closed.Code != http.StatusOK {
		t.Fatalf("close returned %d: %s", closed.Code, closed.Body.String())
	}
	if err := json.Unmarshal(closed.Body.Bytes(), &session); err != nil {
		t.Fatal(err)
	}
	if session.Status != "closed" || session.EndedAt == "" || session.ActualDurationSeconds < 0 || session.FinalAmount != 123 {
		t.Fatalf("closed record is incomplete: %+v", session)
	}
	mu.Lock()
	if state.RemainingSeconds != 0 || state.IsRunning {
		t.Errorf("timer was not stopped: %+v", state)
	}
	requestCount := len(*requests)
	mu.Unlock()
	duplicate := httptest.NewRecorder()
	mux.ServeHTTP(duplicate, httptest.NewRequest(http.MethodPost, "/api/sessions/"+session.ID+"/close", strings.NewReader(`{}`)))
	if duplicate.Code != http.StatusOK {
		t.Fatalf("duplicate close returned %d; want 200: %s", duplicate.Code, duplicate.Body.String())
	}
	var duplicateSession Session
	if err := json.Unmarshal(duplicate.Body.Bytes(), &duplicateSession); err != nil {
		t.Fatal(err)
	}
	if duplicateSession.Status != "closed" || duplicateSession.ID != session.ID {
		t.Fatalf("duplicate close did not return the existing closed session: %+v", duplicateSession)
	}
	status := httptest.NewRecorder()
	mux.ServeHTTP(status, httptest.NewRequest(http.MethodGet, "/api/sessions/"+session.ID+"/status", nil))
	if status.Code != http.StatusOK {
		t.Fatalf("session status returned %d: %s", status.Code, status.Body.String())
	}
	var statusResponse struct {
		ID     string `json:"id"`
		Status string `json:"status"`
	}
	if err := json.Unmarshal(status.Body.Bytes(), &statusResponse); err != nil {
		t.Fatal(err)
	}
	if statusResponse.ID != session.ID || statusResponse.Status != "closed" {
		t.Fatalf("status endpoint returned %+v; want the closed session", statusResponse)
	}
	storedDuplicate, err := billingStore.update(session.ID, "close", 0, 0)
	if err != nil || storedDuplicate.Status != "closed" {
		t.Fatalf("duplicate store close returned %+v, %v; want the existing closed session", storedDuplicate, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(*requests) != requestCount {
		t.Errorf("duplicate close touched the timer: %v", *requests)
	}
	for _, price := range []string{"-1", `"bad"`, "1.25"} {
		invalidBody := fmt.Sprintf(`{"pc_id":"host","category":%q,"customer_name":"Invalid Price","players":%d,"duration_minutes":%d,"manual_price":%s}`, entry.Category, entry.Players, entry.DurationMinutes, price)
		invalid := httptest.NewRecorder()
		mux.ServeHTTP(invalid, httptest.NewRequest(http.MethodPost, "/api/sessions", strings.NewReader(invalidBody)))
		if invalid.Code != http.StatusBadRequest {
			t.Errorf("manual price %s returned %d; want 400: %s", price, invalid.Code, invalid.Body.String())
		}
	}
}

func TestCloseWorkbookFailureRestoresTimerAndKeepsSessionOpen(t *testing.T) {
	configureBillingTest(t)
	server, mu, _, state := newBillingTimerServer(t, false)
	setBillingTestPCs(PC{ID: "host", Name: "Host", Address: server.URL + "/1"})
	entry := pricingCatalog().Entries[0]
	started, err := startBillingSession(StartSessionRequest{PCID: "host", Category: entry.Category, CustomerName: "Write Failure", Players: entry.Players, DurationMinutes: entry.DurationMinutes})
	if err != nil {
		t.Fatal(err)
	}
	originalPath := billingStore.path
	billingStore.path = filepath.Join(originalPath, "missing") // Existing directory cannot be opened as an XLSX workbook.
	_, err = closeOwnedSession(started.ID, started, PC{ID: "host", Name: "Host", Address: server.URL + "/1"})
	if err == nil {
		t.Fatal("close unexpectedly succeeded with an invalid workbook path")
	}
	billingStore.path = originalPath
	stored, err := billingStore.sessionByID(started.ID)
	if err != nil || stored.Status != "open" {
		t.Fatalf("failed close changed persisted session: %+v, %v", stored, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if state.RemainingSeconds != entry.DurationMinutes*60 || !state.IsRunning {
		t.Fatalf("failed close did not restore the prior timer state: %+v", state)
	}
}

func TestSessionStartAPIStartsOnlySelectedSharedHostTimer(t *testing.T) {
	configureBillingTest(t)
	server, mu, requests, state := newBillingTimerServer(t, false)
	setBillingTestPCs(
		PC{ID: "host", Name: "Host Timer", Address: server.URL},
		PC{ID: "console-1", Name: "Console 1", Address: server.URL + "/1"},
	)
	entry := pricingCatalog().Entries[0]
	mux := http.NewServeMux()
	registerBillingHandlers(mux)
	body := fmt.Sprintf(`{"pc_id":"console-1","category":%q,"customer_name":"Test Customer","players":%d,"duration_minutes":%d}`,
		entry.Category, entry.Players, entry.DurationMinutes)
	request := httptest.NewRequest(http.MethodPost, "/api/sessions", strings.NewReader(body))
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusCreated {
		t.Fatalf("session start returned HTTP %d: %s", response.Code, response.Body.String())
	}
	var started Session
	if err := json.Unmarshal(response.Body.Bytes(), &started); err != nil {
		t.Fatal(err)
	}
	if started.AmountPaid != entry.Amount || started.PaymentStatus != "paid" {
		t.Fatalf("session did not record the full selected price: %+v", started)
	}
	mu.Lock()
	gotRequests := append([]string(nil), (*requests)...)
	remaining, running := state.RemainingSeconds, state.IsRunning
	mu.Unlock()
	if !reflect.DeepEqual(gotRequests, []string{"GET /1/status", "POST /1/set", "POST /1/play", "POST /1/billing-session"}) {
		t.Fatalf("unexpected timer requests (must target only /1): %v", gotRequests)
	}
	link, linked := billingSessionLinkForEndpoint(server.URL + "/1")
	if !linked || link.SessionID != started.ID || link.PCAddress != server.URL+"/1" {
		t.Fatalf("selected timer was not linked to its exact billing session: %+v", link)
	}
	if remaining != entry.DurationMinutes*60 || !running {
		t.Fatalf("selected timer did not start at purchased duration: remaining=%d running=%v", remaining, running)
	}
	rows, err := billingStore.sessions("", "")
	if err != nil || len(rows) != 1 || rows[0].CustomerName != started.CustomerName || rows[0].AmountPaid != entry.Amount {
		t.Fatalf("incorrect daily CSV record: %v %v", rows, err)
	}
	request = httptest.NewRequest(http.MethodPost, "/api/sessions", strings.NewReader(body))
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusConflict {
		t.Fatalf("duplicate session start returned HTTP %d, want %d: %s", response.Code, http.StatusConflict, response.Body.String())
	}
	mu.Lock()
	defer mu.Unlock()
	if len(*requests) != len(gotRequests) {
		t.Fatalf("duplicate start sent additional timer commands: %v", *requests)
	}
}

func TestSessionStartTimerFailureRestoresTimerAndDoesNotWriteSession(t *testing.T) {
	configureBillingTest(t)
	server, mu, requests, state := newBillingTimerServer(t, true)
	setBillingTestPCs(PC{ID: "console-1", Name: "Console 1", Address: server.URL + "/1"})
	entry := pricingCatalog().Entries[0]
	mux := http.NewServeMux()
	registerBillingHandlers(mux)
	body := fmt.Sprintf(`{"pc_id":"console-1","category":%q,"customer_name":"Test Customer","players":%d,"duration_minutes":%d}`,
		entry.Category, entry.Players, entry.DurationMinutes)
	request := httptest.NewRequest(http.MethodPost, "/api/sessions", strings.NewReader(body))
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusBadGateway || !strings.Contains(response.Body.String(), "previous timer state was restored") {
		t.Fatalf("timer failure was not reported with rollback: HTTP %d %s", response.Code, response.Body.String())
	}
	if sessions, err := billingStore.sessions("", ""); err != nil || len(sessions) != 0 {
		t.Fatalf("failed timer start created a session: sessions=%v err=%v", sessions, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if state.RemainingSeconds != 77 || state.IsRunning || state.TimerStatus != "paused" {
		t.Fatalf("previous timer state was not restored: %+v", state)
	}
	if !reflect.DeepEqual(*requests, []string{
		"GET /1/status", "POST /1/set", "POST /1/play", "POST /1/set", "POST /1/pause", "POST /1/hide",
	}) {
		t.Fatalf("unexpected timer rollback sequence: %v", *requests)
	}
}

func TestSessionStartWorkbookFailureRestoresSelectedTimer(t *testing.T) {
	configureBillingTest(t)
	csvPath := billingPCDayPath(billingStore.path, "Console 1", time.Now().In(billingTimezone).Format(time.DateOnly))
	if err := os.MkdirAll(filepath.Dir(csvPath), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(csvPath, 0700); err != nil {
		t.Fatal(err)
	}
	server, mu, requests, state := newBillingTimerServer(t, false)
	setBillingTestPCs(PC{ID: "console-1", Name: "Console 1", Address: server.URL + "/1"})
	entry := pricingCatalog().Entries[0]
	mux := http.NewServeMux()
	registerBillingHandlers(mux)
	body := fmt.Sprintf(`{"pc_id":"console-1","category":%q,"customer_name":"Test Customer","players":%d,"duration_minutes":%d}`,
		entry.Category, entry.Players, entry.DurationMinutes)
	request := httptest.NewRequest(http.MethodPost, "/api/sessions", strings.NewReader(body))
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, request)
	if response.Code != http.StatusInternalServerError || !strings.Contains(response.Body.String(), "previous timer state was restored") {
		t.Fatalf("workbook failure was not reported with timer rollback: HTTP %d %s", response.Code, response.Body.String())
	}
	if sessions, err := billingStore.sessions("", ""); err != nil || len(sessions) != 0 {
		t.Fatalf("workbook failure created a session: sessions=%v err=%v", sessions, err)
	}
	mu.Lock()
	defer mu.Unlock()
	if state.RemainingSeconds != 77 || state.IsRunning || state.TimerStatus != "paused" {
		t.Fatalf("previous timer state was not restored: %+v", state)
	}
	if !reflect.DeepEqual(*requests, []string{
		"GET /1/status", "POST /1/set", "POST /1/play", "POST /1/billing-session", "DELETE /1/billing-session",
		"POST /1/set", "POST /1/pause", "POST /1/hide",
	}) {
		t.Fatalf("unexpected timer rollback sequence: %v", *requests)
	}
}

func TestSessionExtensionUpdatesBillingAndTimer(t *testing.T) {
	configureBillingTest(t)
	server, mu, requests, state := newBillingTimerServer(t, false)
	setBillingTestPCs(PC{ID: "pc-3", Name: "PC3", Address: server.URL + "/1"})

	mux := http.NewServeMux()
	registerBillingHandlers(mux)

	// 1. Start a session for PC Lite, 1 player, 30 min (₹30)
	body := `{"pc_id":"pc-3","category":"PC Lite","customer_name":"Alice","players":1,"duration_minutes":30}`
	req := httptest.NewRequest(http.MethodPost, "/api/sessions", strings.NewReader(body))
	resp := httptest.NewRecorder()
	mux.ServeHTTP(resp, req)
	if resp.Code != http.StatusCreated {
		t.Fatalf("expected 201 Created, got HTTP %d: %s", resp.Code, resp.Body.String())
	}

	mu.Lock()
	if state.RemainingSeconds != 1800 || !state.IsRunning {
		t.Fatalf("timer was not started with 1800s: %+v", state)
	}
	mu.Unlock()

	// Verify initial session in workbook
	sessions, err := billingStore.sessions("", "")
	if err != nil || len(sessions) != 1 {
		t.Fatalf("expected 1 session, got %v (err: %v)", sessions, err)
	}
	if sessions[0].PurchasedMinutes != 30 || sessions[0].AmountPaid != 30 {
		t.Fatalf("unexpected initial billing: %+v", sessions[0])
	}

	// 2. Extend the session by 15 minutes (lookup price for PC Lite, 1 player, 15 min is ₹15 -> total ₹45)
	extBody := `{"pc_id":"pc-3","minutes":15,"request_id":"req-ext-1"}`
	extReq := httptest.NewRequest(http.MethodPost, "/api/sessions/extend", strings.NewReader(extBody))
	extResp := httptest.NewRecorder()
	mux.ServeHTTP(extResp, extReq)
	if extResp.Code != http.StatusOK {
		t.Fatalf("expected 200 OK on extend, got HTTP %d: %s", extResp.Code, extResp.Body.String())
	}

	var extResult ExtendSessionResponse
	if err := json.Unmarshal(extResp.Body.Bytes(), &extResult); err != nil {
		t.Fatal(err)
	}
	if !extResult.SessionFound || extResult.Session == nil {
		t.Fatalf("expected session_found=true, got %+v", extResult)
	}
	if extResult.Session.PurchasedMinutes != 45 || extResult.Session.AmountPaid != 45 {
		t.Fatalf("expected 45 purchased minutes and 45 amount paid, got minutes=%d amount=%d",
			extResult.Session.PurchasedMinutes, extResult.Session.AmountPaid)
	}

	// Verify overlay timer was tweaked by 900s
	mu.Lock()
	if state.RemainingSeconds != 1800+900 {
		t.Fatalf("timer was not extended: remaining=%d", state.RemainingSeconds)
	}
	mu.Unlock()

	// Verify exactly 1 row remains in workbook (no duplicate row created)
	sessionsAfter, err := billingStore.sessions("", "")
	if err != nil || len(sessionsAfter) != 1 {
		t.Fatalf("expected exactly 1 row in workbook, got %d rows", len(sessionsAfter))
	}
	if sessionsAfter[0].PurchasedMinutes != 45 || sessionsAfter[0].AmountPaid != 45 {
		t.Fatalf("workbook row did not update: %+v", sessionsAfter[0])
	}

	// 3. Retry with same request_id -> must be idempotent, no extra minutes added
	extReq2 := httptest.NewRequest(http.MethodPost, "/api/sessions/extend", strings.NewReader(extBody))
	extResp2 := httptest.NewRecorder()
	mux.ServeHTTP(extResp2, extReq2)
	if extResp2.Code != http.StatusOK {
		t.Fatalf("idempotent retry failed: %d %s", extResp2.Code, extResp2.Body.String())
	}
	sessionsAfterRetry, _ := billingStore.sessions("", "")
	if sessionsAfterRetry[0].PurchasedMinutes != 45 || sessionsAfterRetry[0].AmountPaid != 45 {
		t.Fatalf("retry modified session: %+v", sessionsAfterRetry[0])
	}

	// Verify requests sent to timer
	if !reflect.DeepEqual(*requests, []string{
		"GET /1/status", "POST /1/set", "POST /1/play", "POST /1/billing-session", "POST /1/tweak", "GET /1/status",
	}) {
		t.Fatalf("unexpected timer requests: %v", *requests)
	}
}

func TestConcurrentSessionsAndExtensionsStayIsolatedByEndpoint(t *testing.T) {
	configureBillingTest(t)
	serverA, muA, requestsA, stateA := newBillingTimerServer(t, false)
	serverB, muB, _, stateB := newBillingTimerServer(t, false)
	setBillingTestPCs(
		PC{ID: "pc-a", Name: "PC A", Address: serverA.URL + "/1"},
		PC{ID: "pc-b", Name: "PC B", Address: serverB.URL + "/1"},
	)

	type startResult struct {
		session Session
		err     error
	}
	results := make(chan startResult, 2)
	go func() {
		session, err := startBillingSession(StartSessionRequest{
			PCID: "pc-a", Category: "PC Lite", CustomerName: "Customer A", Players: 1, DurationMinutes: 30,
		})
		results <- startResult{session: session, err: err}
	}()
	go func() {
		session, err := startBillingSession(StartSessionRequest{
			PCID: "pc-b", Category: "PC Pro", CustomerName: "Customer B", Players: 2, DurationMinutes: 60,
		})
		results <- startResult{session: session, err: err}
	}()
	started := make([]Session, 0, 2)
	for range 2 {
		result := <-results
		if result.err != nil {
			t.Fatal(result.err)
		}
		started = append(started, result.session)
	}
	if started[0].ID == started[1].ID {
		t.Fatalf("simultaneous sessions received the same ID: %q", started[0].ID)
	}

	requestA := ExtendSessionRequest{
		PCID: "pc-a", PCAddress: serverA.URL + "/1", Seconds: 15 * 60, RequestID: "stable-extension-a",
	}
	requestB := ExtendSessionRequest{
		PCID: "pc-b", PCAddress: serverB.URL + "/1", Seconds: 15 * 60, RequestID: "stable-extension-b",
	}
	extensionResults := make(chan struct {
		result ExtendSessionResponse
		err    error
	}, 2)
	go func() {
		result, err := extendSessionForSystem(requestA, true)
		extensionResults <- struct {
			result ExtendSessionResponse
			err    error
		}{result, err}
	}()
	go func() {
		result, err := extendSessionForSystem(requestB, true)
		extensionResults <- struct {
			result ExtendSessionResponse
			err    error
		}{result, err}
	}()
	extended := make([]ExtendSessionResponse, 0, 2)
	for range 2 {
		outcome := <-extensionResults
		if outcome.err != nil {
			t.Fatal(outcome.err)
		}
		extended = append(extended, outcome.result)
	}
	for _, result := range extended {
		if !result.SessionFound || result.Session == nil {
			t.Fatalf("extension did not resolve a started session: %+v", result)
		}
		if (result.Session.PCID == "pc-a" && result.Session.PurchasedMinutes != 45) ||
			(result.Session.PCID == "pc-b" && result.Session.PurchasedMinutes != 75) {
			t.Fatalf("extension updated the wrong session or duration: %+v", result.Session)
		}
	}
	muA.Lock()
	if stateA.RemainingSeconds != 2700 {
		t.Fatalf("PC A timer did not increase by exactly 15 minutes: %+v", stateA)
	}
	requestsAfterExtension := len(*requestsA)
	muA.Unlock()
	muB.Lock()
	if stateB.RemainingSeconds != 4500 {
		t.Fatalf("PC B timer was not extended independently: %+v", stateB)
	}
	muB.Unlock()

	retried, err := extendSessionForSystem(requestA, true)
	if err != nil {
		t.Fatal(err)
	}
	if retried.Session == nil || retried.Session.PurchasedMinutes != 45 {
		t.Fatalf("retry changed the extension result: %+v", retried)
	}
	muA.Lock()
	if stateA.RemainingSeconds != 2700 || len(*requestsA) != requestsAfterExtension+1 {
		t.Fatalf("retry changed timer or failed to use the persisted idempotency key: state=%+v requests=%v", stateA, *requestsA)
	}
	muA.Unlock()

	sessions, err := billingStore.sessions("", "")
	if err != nil || len(sessions) != 2 {
		t.Fatalf("expected two workbook sessions without duplicate rows; got %d, err=%v", len(sessions), err)
	}
	for _, session := range sessions {
		if session.PCID == "pc-b" && (session.PurchasedMinutes != 75 || session.AmountPaid != 113) {
			t.Fatalf("PC B session has an unexpected independent extension: %+v", session)
		}
	}
}

func TestSessionExtensionWorkbookFailureRollsBackTimer(t *testing.T) {
	configureBillingTest(t)
	server, mu, _, state := newBillingTimerServer(t, false)
	setBillingTestPCs(PC{ID: "pc-fail", Name: "PC failure", Address: server.URL + "/1"})
	session, err := startBillingSession(StartSessionRequest{
		PCID: "pc-fail", Category: "PC Lite", CustomerName: "Customer", Players: 1, DurationMinutes: 30,
	})
	if err != nil {
		t.Fatal(err)
	}
	day, _ := billingDay(session)
	handle, err := windows.CreateFile(windows.StringToUTF16Ptr(billingPCDayPath(billingStore.path, session.PCName, day)), windows.GENERIC_READ, windows.FILE_SHARE_READ, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer windows.CloseHandle(handle)
	_, err = extendSessionForSystem(ExtendSessionRequest{
		SessionID: session.ID, PCID: session.PCID, PCAddress: session.PCAddress,
		Minutes: 15, RequestID: "workbook-failure",
	}, true)
	if err == nil || !strings.Contains(err.Error(), "could not update CSV billing record") {
		t.Fatalf("expected explicit Excel write failure, got %v", err)
	}
	mu.Lock()
	if state.RemainingSeconds != 1800 {
		t.Fatalf("timer was not rolled back after workbook failure: %+v", state)
	}
	mu.Unlock()
	sessions, readErr := billingStore.sessions("", "")
	if readErr != nil || len(sessions) != 1 || sessions[0].PurchasedMinutes != 30 {
		t.Fatalf("failed extension modified the workbook: sessions=%+v err=%v", sessions, readErr)
	}
}

func TestSessionExtensionNoActiveSession(t *testing.T) {
	configureBillingTest(t)
	originalPort := appConfig.TimerPort
	appConfig.TimerPort = 55555
	t.Cleanup(func() { appConfig.TimerPort = originalPort })
	setBillingTestPCs(PC{ID: "pc-unbilled", Name: "Unbilled PC", Address: "http://127.0.0.1:55555"})

	mux := http.NewServeMux()
	registerBillingHandlers(mux)

	extBody := `{"pc_id":"pc-unbilled","minutes":15,"request_id":"req-unbilled-1"}`
	extReq := httptest.NewRequest(http.MethodPost, "/api/sessions/extend", strings.NewReader(extBody))
	extResp := httptest.NewRecorder()
	mux.ServeHTTP(extResp, extReq)
	if extResp.Code != http.StatusOK {
		t.Fatalf("expected 200 OK, got HTTP %d: %s", extResp.Code, extResp.Body.String())
	}

	var extResult ExtendSessionResponse
	if err := json.Unmarshal(extResp.Body.Bytes(), &extResult); err != nil {
		t.Fatal(err)
	}
	if extResult.SessionFound {
		t.Fatalf("expected session_found=false for unbilled PC, got true")
	}

	// Ensure no fabricated session created in workbook
	sessions, err := billingStore.sessions("", "")
	if err != nil || len(sessions) != 0 {
		t.Fatalf("fabricated session was created: %v", sessions)
	}
}

func TestInternalOverlayExtensionNeedsNoAuthentication(t *testing.T) {
	configureBillingTest(t)
	server, mu, _, state := newBillingTimerServer(t, false)
	pc := PC{ID: "registered-pc", Name: "Registered PC", Address: server.URL + "/1"}
	setBillingTestPCs(pc)
	session, err := startBillingSession(StartSessionRequest{
		PCID: pc.ID, Category: "PC Lite", CustomerName: "Overlay customer", Players: 1, DurationMinutes: 30,
	})
	if err != nil {
		t.Fatal(err)
	}
	mux := http.NewServeMux()
	registerBillingHandlers(mux)
	body, err := json.Marshal(ExtendSessionRequest{
		SessionID: session.ID, PCID: "overlay-local-id", PCAddress: pc.Address, Seconds: 15 * 60, RequestID: "overlay-extension",
	})
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPost, "/internal/api/sessions/extend", strings.NewReader(string(body)))
	req.RemoteAddr = "127.0.0.1:54321"
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, req)
	if response.Code != http.StatusOK {
		t.Fatalf("registered overlay extension rejected: HTTP %d: %s", response.Code, response.Body.String())
	}
	mu.Lock()
	if state.RemainingSeconds != 2700 {
		t.Fatalf("overlay timer did not increase exactly 15 minutes: %+v", state)
	}
	mu.Unlock()

	req = httptest.NewRequest(http.MethodPost, "/internal/api/sessions/extend", strings.NewReader(string(body)))
	req.RemoteAddr = "198.51.100.25:54321"
	response = httptest.NewRecorder()
	mux.ServeHTTP(response, req)
	if response.Code != http.StatusOK {
		t.Fatalf("extension without an authentication credential returned HTTP %d: %s", response.Code, response.Body.String())
	}
	mu.Lock()
	if state.RemainingSeconds != 2700 {
		t.Fatalf("idempotent retry changed timer state: %+v", state)
	}
	mu.Unlock()
}

func TestRegistrationLearnsIdentityAndDistinguishesOnBehalfTimer(t *testing.T) {
	old := appConfig
	appConfig = defaultAppConfig()
	t.Cleanup(func() { appConfig = old })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/identity" {
			http.NotFound(w, r)
			return
		}
		writeJSON(w, 200, NodeIdentity{Service: "overlay-timer", Name: "MyPC2", UIPort: 18084, Timers: []TimerIdentity{{ID: "2", Path: "/2"}}})
	}))
	defer server.Close()
	for _, path := range []string{"", "/2"} {
		pc, err := resolveRegistration(server.URL + path)
		if err != nil || pc.Owner != "MyPC2" || pc.UIPort != 18084 || billingPath(pc.Address) != path {
			t.Fatalf("%+v %v", pc, err)
		}
		if path != "" && pc.Name != "Agent 2" {
			t.Fatalf("unnamed timer: %s", pc.Name)
		}
	}
	if localBillingPC(PC{Address: "http://127.0.0.1:18083"}) {
		t.Fatal("other loopback port treated as local timer")
	}
}
