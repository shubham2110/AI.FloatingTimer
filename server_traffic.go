//go:build windows

package main

import (
	"compress/gzip"
	"context"
	"io"
	"net"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

type trafficBody struct {
	io.ReadCloser
	add func(int)
}

func (body *trafficBody) Read(buffer []byte) (int, error) {
	n, err := body.ReadCloser.Read(buffer)
	body.add(n)
	return n, err
}

type trafficKey struct{ scope, feature, peer string }

type trafficBucket struct {
	requests atomic.Uint64
	received atomic.Uint64
	sent     atomic.Uint64
}

type serverTraffic struct {
	mu      sync.Mutex
	started time.Time
	buckets map[trafficKey]*trafficBucket
}

var serverHTTPStats = &serverTraffic{started: time.Now(), buckets: make(map[trafficKey]*trafficBucket)}

func (s *serverTraffic) bucket(scope, feature, peer string) *trafficBucket {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := trafficKey{scope, feature, peer}
	if bucket := s.buckets[key]; bucket != nil {
		return bucket
	}
	if len(s.buckets) >= 256 {
		key.peer = "Other endpoints"
	}
	if bucket := s.buckets[key]; bucket != nil {
		return bucket
	}
	bucket := &trafficBucket{}
	s.buckets[key] = bucket
	return bucket
}

const (
	trafficNormal           = "Normal operations"
	trafficDiscovery        = "System Discovery"
	trafficBillingDashboard = "Billing Dashboard"
	trafficAdminBilling     = "Admin Billing"
	trafficBillingReport    = "Billing Report"
	trafficBusiness         = "Business"
	trafficChat             = "Chat"
)

var trafficFeatures = []string{trafficNormal, trafficBillingDashboard, trafficAdminBilling, trafficBillingReport, trafficBusiness, trafficChat, trafficDiscovery}

type trafficFeatureKey struct{}

func incomingTrafficScope(path string) string {
	if strings.HasPrefix(path, "/api/proxy/relay/") {
		return "Proxy clients"
	}
	return "Incoming HTTP"
}

func trafficFeature(r *http.Request) string {
	path := strings.TrimPrefix(r.URL.Path, "/internal")
	switch {
	case strings.HasPrefix(path, "/api/chat"):
		return trafficChat
	case strings.HasPrefix(path, "/api/business"):
		return trafficBusiness
	case strings.HasPrefix(path, "/api/discovery"), path == "/api/node", strings.HasSuffix(path, "/identity"):
		return trafficDiscovery
	case path == "/api/billing/analytics":
		return trafficBillingReport
	case path == "/api/billing/report":
		if r.Header.Get("X-Timer-Traffic-View") == "dashboard" {
			return trafficBillingDashboard
		}
		return trafficAdminBilling
	case path == "/api/billing/export.xlsx", path == "/api/billing/download", path == "/api/billing/sync", strings.HasPrefix(path, "/api/billing/drive/"), strings.HasPrefix(path, "/api/billing/sync/"):
		return trafficAdminBilling
	case path == "/api/sessions" && (r.URL.Query().Has("date") || r.Header.Get("X-Timer-Traffic-View") == "admin"):
		return trafficAdminBilling
	case strings.HasPrefix(path, "/api/sessions/"), strings.HasPrefix(path, "/api/billing/reconcile"):
		if r.Header.Get("X-Timer-Traffic-View") == "admin" {
			return trafficAdminBilling
		}
		return trafficBillingDashboard
	case strings.HasPrefix(path, "/api/billing/"), strings.HasPrefix(path, "/api/local/sessions"), strings.HasPrefix(path, "/api/pricing"), path == "/api/sessions", path == "/api/customers", strings.HasSuffix(path, "/billing-session"):
		return trafficBillingDashboard
	default:
		return trafficNormal
	}
}

func outboundTrafficFeature(r *http.Request, operation string) string {
	switch {
	case strings.HasPrefix(operation, "discovery-"), operation == "peer-distribution":
		return trafficDiscovery
	case strings.HasPrefix(r.URL.Path, "/upload/drive/"), r.URL.Hostname() == "oauth2.googleapis.com":
		return trafficAdminBilling
	}
	if feature, _ := r.Context().Value(trafficFeatureKey{}).(string); feature != "" && feature != trafficNormal {
		return feature
	}
	if strings.HasPrefix(operation, "billing-") && trafficFeature(r) == trafficNormal {
		return trafficBillingDashboard
	}
	return trafficFeature(r)
}

func withTrafficFeature(r *http.Request, feature string) *http.Request {
	return r.WithContext(context.WithValue(r.Context(), trafficFeatureKey{}, feature))
}

func trafficRemoteHost(address string) string {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return address
	}
	return host
}

type trafficReportRow struct {
	Scope    string `json:"scope"`
	Feature  string `json:"feature"`
	Peer     string `json:"peer"`
	Requests uint64 `json:"requests"`
	Received uint64 `json:"received"`
	Sent     uint64 `json:"sent"`
}

func (s *serverTraffic) report(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	s.mu.Lock()
	rows := make([]trafficReportRow, 0, len(s.buckets))
	for key, bucket := range s.buckets {
		rows = append(rows, trafficReportRow{key.scope, key.feature, key.peer, bucket.requests.Load(), bucket.received.Load(), bucket.sent.Load()})
	}
	s.mu.Unlock()
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Feature != rows[j].Feature {
			return rows[i].Feature < rows[j].Feature
		}
		if rows[i].Scope != rows[j].Scope {
			return rows[i].Scope < rows[j].Scope
		}
		return rows[i].Peer < rows[j].Peer
	})
	var total, direct, proxy trafficReportRow
	summaries := make([]trafficReportRow, len(trafficFeatures))
	featureIndex := make(map[string]int, len(trafficFeatures))
	for i, feature := range trafficFeatures {
		featureIndex[feature] = i
		summaries[i].Feature = feature
	}
	for _, row := range rows {
		total.add(row)
		if strings.HasPrefix(row.Scope, "Proxy ") {
			proxy.add(row)
		} else {
			direct.add(row)
		}
		summaries[featureIndex[row.Feature]].add(row)
	}
	writeJSON(w, http.StatusOK, map[string]any{"since": s.started, "total": total, "direct": direct, "proxy": proxy, "features": summaries, "rows": rows})
}

func (row *trafficReportRow) add(other trafficReportRow) {
	row.Requests += other.Requests
	row.Received += other.Received
	row.Sent += other.Sent
}

type trafficTransport struct {
	next      http.RoundTripper
	scope     string
	operation string
}

type trafficGzipBody struct {
	io.ReadCloser
	reader *gzip.Reader
	err    error
}

func (body *trafficGzipBody) Read(buffer []byte) (int, error) {
	if body.reader == nil && body.err == nil {
		body.reader, body.err = gzip.NewReader(body.ReadCloser)
	}
	if body.err != nil {
		return 0, body.err
	}
	return body.reader.Read(buffer)
}

func (t trafficTransport) RoundTrip(request *http.Request) (*http.Response, error) {
	feature := outboundTrafficFeature(request, t.operation)
	if t.scope == "Proxy → PC" {
		feature = trafficNormal
	}
	bucket := serverHTTPStats.bucket(t.scope, feature, request.URL.Host)
	bucket.requests.Add(1)
	transport, standard := t.next.(*http.Transport)
	gzipRequested := standard && !transport.DisableCompression && request.Header.Get("Accept-Encoding") == "" &&
		request.Header.Get("Range") == "" && request.Method != http.MethodHead
	hasBody := request.Body != nil && request.Body != http.NoBody
	if gzipRequested || hasBody {
		request = request.Clone(request.Context())
	}
	if gzipRequested {
		if request.Header == nil {
			request.Header = make(http.Header)
		}
		request.Header.Set("Accept-Encoding", "gzip")
	}
	if hasBody {
		request.Body = &trafficBody{ReadCloser: request.Body, add: func(n int) { bucket.sent.Add(uint64(n)) }}
		if getBody := request.GetBody; getBody != nil {
			request.GetBody = func() (io.ReadCloser, error) {
				body, err := getBody()
				if err != nil {
					return nil, err
				}
				return &trafficBody{ReadCloser: body, add: func(n int) { bucket.sent.Add(uint64(n)) }}, nil
			}
		}
	}
	response, err := t.next.RoundTrip(request)
	if err == nil && response.Body != nil {
		response.Body = &trafficBody{ReadCloser: response.Body, add: func(n int) { bucket.received.Add(uint64(n)) }}
		if gzipRequested && strings.EqualFold(response.Header.Get("Content-Encoding"), "gzip") {
			response.Body = &trafficGzipBody{ReadCloser: response.Body}
			response.Header.Del("Content-Encoding")
			response.Header.Del("Content-Length")
			response.ContentLength = -1
			response.Uncompressed = true
		}
	}
	return response, err
}

func trafficHTTPClient(client *http.Client, scope string) *http.Client {
	copy := *client
	transport := client.Transport
	if transport == nil {
		transport = http.DefaultTransport
	}
	copy.Transport = trafficTransport{next: transport, scope: scope}
	return &copy
}

func monitoredTrafficClient(client *http.Client, operation string) *http.Client {
	wrapped := trafficHTTPClient(client, "Outbound HTTP")
	transport := wrapped.Transport.(trafficTransport)
	transport.operation = operation
	wrapped.Transport = transport
	return wrapped
}
