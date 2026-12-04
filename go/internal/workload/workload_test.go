package workload

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"
)

// The Shared Key string-to-sign for a list request, built by hand from
// the documented layout.
func TestSignMatchesDocumentedLayout(t *testing.T) {
	key := base64.StdEncoding.EncodeToString([]byte("0123456789abcdef"))
	c, err := newBlobClient("acct", key)
	if err != nil {
		t.Fatal(err)
	}
	q := url.Values{"restype": {"container"}, "comp": {"list"}}
	req, _ := http.NewRequest(http.MethodGet, "https://acct.blob.core.windows.net/files?"+q.Encode(), nil)
	req.Header.Set("x-ms-date", "Mon, 01 Jan 2026 00:00:00 GMT")
	req.Header.Set("x-ms-version", storageAPIVersion)
	got := c.sign(req, "/files", q)

	want := "GET\n\n\n\n\n\n\n\n\n\n\n\n" +
		"x-ms-date:Mon, 01 Jan 2026 00:00:00 GMT\nx-ms-version:" + storageAPIVersion + "\n" +
		"/acct/files\ncomp:list\nrestype:container"
	if got != signString([]byte("0123456789abcdef"), want) {
		t.Fatalf("signature differs from the documented string-to-sign")
	}
}

func TestHistogramBuckets(t *testing.T) {
	tel := newTelemetry("http://x", nil, nil, "s")
	for _, v := range []float64{0, 5, 6, 10001} {
		tel.record("h", v)
	}
	p := tel.hists["h"][""]
	// (-inf,0], (0,5], (5,10], ... , (10000,+inf)
	if p.buckets[0] != 1 || p.buckets[1] != 1 || p.buckets[2] != 1 || p.buckets[len(p.buckets)-1] != 1 || p.count != 4 {
		t.Fatalf("buckets %v", p.buckets)
	}
}

// One run against fake storage and a fake collector: every signal
// arrives with the tenant header, the counter carries the operation.
func TestFilestorageExportsTelemetry(t *testing.T) {
	var mu sync.Mutex
	got := map[string][]string{}
	collector := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		got[r.URL.Path] = append(got[r.URL.Path], r.Header.Get("tenant_id")+" "+string(body))
		mu.Unlock()
	}))
	defer collector.Close()
	storage := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !strings.HasPrefix(r.Header.Get("Authorization"), "SharedKey acct:") {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		switch {
		case r.Method == http.MethodPut:
			w.WriteHeader(http.StatusCreated)
		case r.URL.Query().Get("comp") == "list":
			_, _ = io.WriteString(w, "\xef\xbb\xbf<EnumerationResults><Blobs><Blob><Name>a</Name><Properties><Content-Length>10</Content-Length></Properties></Blob></Blobs><NextMarker/></EnumerationResults>")
		default:
			_, _ = io.WriteString(w, "0123456789")
		}
	}))
	defer storage.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 600*time.Millisecond)
	defer cancel()
	cfg := Config{Endpoint: collector.URL, TenantID: "4015-prod", Account: "acct",
		Key: base64.StdEncoding.EncodeToString([]byte("k")), Container: "files",
		Interval: 20 * time.Millisecond, MetricInterval: 50 * time.Millisecond}
	err := runWith(ctx, cfg, storage)
	if err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	for _, p := range []string{"/v1/traces", "/v1/logs", "/v1/metrics"} {
		if len(got[p]) == 0 || !strings.HasPrefix(got[p][0], "4015-prod ") {
			t.Fatalf("%s: %v", p, got[p])
		}
	}
	metrics := strings.Join(got["/v1/metrics"], "\n")
	if !strings.Contains(metrics, `"storage.operations"`) || !strings.Contains(metrics, `"operation"`) {
		t.Fatalf("metrics: %s", metrics)
	}
	var doc map[string]any
	if err := json.Unmarshal([]byte(strings.SplitN(got["/v1/traces"][0], " ", 2)[1]), &doc); err != nil {
		t.Fatal(err)
	}
}

func runWith(ctx context.Context, cfg Config, storage *httptest.Server) error {
	c, err := newBlobClient(cfg.Account, cfg.Key)
	if err != nil {
		return err
	}
	c.base, c.http = storage.URL, storage.Client()
	return run(ctx, cfg, c, io.Discard, io.Discard)
}

// A transient 503 is retried; the fault mode's 404 returns at once.
func TestBlobRetriesTransientErrorsOnly(t *testing.T) {
	var calls int
	status := []int{http.StatusServiceUnavailable, http.StatusCreated}
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status[min(calls, len(status)-1)])
		calls++
	}))
	defer srv.Close()
	c, err := newBlobClient("acct", base64.StdEncoding.EncodeToString([]byte("k")))
	if err != nil {
		t.Fatal(err)
	}
	c.base, c.http, c.backoff = srv.URL, srv.Client(), time.Millisecond
	if err := c.upload(context.Background(), "files", "a", []byte("x")); err != nil || calls != 2 {
		t.Fatalf("upload after 503: err %v, calls %d", err, calls)
	}
	calls, status = 0, []int{http.StatusNotFound}
	if err := c.upload(context.Background(), "files", "a", []byte("x")); err == nil || calls != 1 {
		t.Fatalf("404: err %v, calls %d", err, calls)
	}
}

// The exporter retries a 503 and never blocks the caller.
func TestExporterRetriesInBackground(t *testing.T) {
	var mu sync.Mutex
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		if calls == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()
	tel := newTelemetry(srv.URL, nil, nil, "s")
	stop := tel.startExporter(context.Background(), io.Discard)
	tel.add("c", 1)
	tel.flushMetrics(io.Discard)
	stop(5 * time.Second)
	mu.Lock()
	defer mu.Unlock()
	if calls != 2 {
		t.Fatalf("calls %d, want 2 (one retry)", calls)
	}
}

// OTLP retries only 429/502/503/504: a 500 is final.
func TestExporterDoesNotRetry500(t *testing.T) {
	var mu sync.Mutex
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		calls++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	tel := newTelemetry(srv.URL, nil, nil, "s")
	stop := tel.startExporter(context.Background(), io.Discard)
	tel.add("c", 1)
	tel.flushMetrics(io.Discard)
	stop(5 * time.Second)
	mu.Lock()
	defer mu.Unlock()
	if calls != 1 {
		t.Fatalf("calls %d, want 1", calls)
	}
}
