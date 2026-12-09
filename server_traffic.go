//go:build windows

package main

import (
	"compress/gzip"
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

type trafficKey struct{ scope, peer string }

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

func (s *serverTraffic) bucket(scope, peer string) *trafficBucket {
	s.mu.Lock()
	defer s.mu.Unlock()
	key := trafficKey{scope, peer}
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

func incomingTrafficScope(path string) string {
	if strings.HasPrefix(path, "/api/proxy/relay/") {
		return "Proxy clients"
	}
	return "Incoming HTTP"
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
		rows = append(rows, trafficReportRow{key.scope, key.peer, bucket.requests.Load(), bucket.received.Load(), bucket.sent.Load()})
	}
	s.mu.Unlock()
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Scope != rows[j].Scope {
			return rows[i].Scope < rows[j].Scope
		}
		return rows[i].Peer < rows[j].Peer
	})
	var total trafficReportRow
	for _, row := range rows {
		total.Requests += row.Requests
		total.Received += row.Received
		total.Sent += row.Sent
	}
	writeJSON(w, 200, map[string]any{"since": s.started, "total": total, "rows": rows})
}

type trafficTransport struct {
	next  http.RoundTripper
	scope string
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
	bucket := serverHTTPStats.bucket(t.scope, request.URL.Host)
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
	copy.Transport = trafficTransport{transport, scope}
	return &copy
}
