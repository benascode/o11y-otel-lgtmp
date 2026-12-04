package workload

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// telemetry buffers spans, log records and metric state and exports
// them as OTLP/HTTP JSON (the collector's /v1/{traces,metrics,logs}).
type telemetry struct {
	endpoint string
	headers  map[string]string
	resource []kv
	scope    string
	http     *http.Client
	start    time.Time

	mu       sync.Mutex
	spans    []map[string]any
	logs     []map[string]any
	counters map[string]map[string]*counterPoint   // metric -> attr key -> point
	hists    map[string]map[string]*histogramPoint // metric -> attr key -> point
	gauges   map[string]*gaugePoint
	meta     map[string][2]string // metric -> description, unit

	// queue feeds the background exporter (startExporter), so a slow
	// or unreachable collector never delays the workload loop.
	queue chan export
}

type export struct {
	signal string
	body   map[string]any
}

// exportQueue bounds the batches waiting for the exporter; when full,
// new batches are dropped (like the SDK's batch processors).
const exportQueue = 64

type kv struct {
	Key   string         `json:"key"`
	Value map[string]any `json:"value"`
}

func str(k, v string) kv { return kv{Key: k, Value: map[string]any{"stringValue": v}} }

func integer(k string, v int64) kv {
	return kv{Key: k, Value: map[string]any{"intValue": strconv.FormatInt(v, 10)}}
}

type counterPoint struct {
	attrs []kv
	value int64
}

type histogramPoint struct {
	attrs    []kv
	count    int64
	sum      float64
	min, max float64
	buckets  []int64
}

type gaugePoint struct {
	value int64
	at    time.Time
}

// defaultBounds are the SDK's default explicit histogram boundaries.
var defaultBounds = []float64{0, 5, 10, 25, 50, 75, 100, 250, 500, 750, 1000, 2500, 5000, 7500, 10000}

func newTelemetry(endpoint string, headers map[string]string, resource []kv, scope string) *telemetry {
	return &telemetry{
		endpoint: strings.TrimRight(endpoint, "/"),
		headers:  headers,
		resource: resource,
		scope:    scope,
		http:     &http.Client{Timeout: 10 * time.Second},
		start:    time.Now(),
		counters: map[string]map[string]*counterPoint{},
		hists:    map[string]map[string]*histogramPoint{},
		gauges:   map[string]*gaugePoint{},
		meta:     map[string][2]string{},
		queue:    make(chan export, exportQueue),
	}
}

func nanos(t time.Time) string { return strconv.FormatInt(t.UnixNano(), 10) }

func randomHex(n int) string {
	b := make([]byte, n)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func attrKey(attrs []kv) string {
	parts := make([]string, 0, len(attrs))
	for _, a := range attrs {
		parts = append(parts, fmt.Sprintf("%s=%v", a.Key, a.Value))
	}
	sort.Strings(parts)
	return strings.Join(parts, ",")
}

// span is one operation in progress.
type span struct {
	t       *telemetry
	traceID string
	spanID  string
	name    string
	start   time.Time
	attrs   []kv
	events  []map[string]any
	err     error
}

func (t *telemetry) startSpan(name string) *span {
	return &span{t: t, traceID: randomHex(16), spanID: randomHex(8), name: name, start: time.Now()}
}

func (s *span) set(a ...kv) { s.attrs = append(s.attrs, a...) }

// fail marks the span as failed and records the error as an event.
func (s *span) fail(err error) {
	s.err = err
	s.events = append(s.events, map[string]any{
		"timeUnixNano": nanos(time.Now()),
		"name":         "exception",
		"attributes":   []kv{str("exception.type", fmt.Sprintf("%T", err)), str("exception.message", err.Error())},
	})
}

func (s *span) end() {
	status := map[string]any{"code": 1} // OK
	if s.err != nil {
		status = map[string]any{"code": 2, "message": s.err.Error()} // ERROR
	}
	sp := map[string]any{
		"traceId":           s.traceID,
		"spanId":            s.spanID,
		"name":              s.name,
		"kind":              1, // INTERNAL
		"startTimeUnixNano": nanos(s.start),
		"endTimeUnixNano":   nanos(time.Now()),
		"attributes":        s.attrs,
		"status":            status,
	}
	if len(s.events) > 0 {
		sp["events"] = s.events
	}
	s.t.mu.Lock()
	s.t.spans = append(s.t.spans, sp)
	s.t.mu.Unlock()
}

// log records a log line (stdout and OTLP), correlated with s if set.
func (t *telemetry) log(out io.Writer, s *span, severity string, format string, a ...any) {
	msg := fmt.Sprintf(format, a...)
	now := time.Now()
	fmt.Fprintf(out, "%s %s %s\n", now.UTC().Format(time.RFC3339), severity, msg)
	num := 9 // INFO
	if severity == "ERROR" {
		num = 17
	}
	rec := map[string]any{
		"timeUnixNano":         nanos(now),
		"observedTimeUnixNano": nanos(now),
		"severityNumber":       num,
		"severityText":         severity,
		"body":                 map[string]any{"stringValue": msg},
	}
	if s != nil {
		rec["traceId"], rec["spanId"] = s.traceID, s.spanID
	}
	t.mu.Lock()
	t.logs = append(t.logs, rec)
	t.mu.Unlock()
}

func (t *telemetry) describe(name, description, unit string) {
	t.meta[name] = [2]string{description, unit}
}

func (t *telemetry) add(name string, v int64, attrs ...kv) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.counters[name] == nil {
		t.counters[name] = map[string]*counterPoint{}
	}
	k := attrKey(attrs)
	if t.counters[name][k] == nil {
		t.counters[name][k] = &counterPoint{attrs: attrs}
	}
	t.counters[name][k].value += v
}

func (t *telemetry) record(name string, v float64, attrs ...kv) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.hists[name] == nil {
		t.hists[name] = map[string]*histogramPoint{}
	}
	k := attrKey(attrs)
	p := t.hists[name][k]
	if p == nil {
		p = &histogramPoint{attrs: attrs, min: v, max: v, buckets: make([]int64, len(defaultBounds)+1)}
		t.hists[name][k] = p
	}
	p.count++
	p.sum += v
	p.min, p.max = min(p.min, v), max(p.max, v)
	i := sort.SearchFloat64s(defaultBounds, v) // first bound >= v
	p.buckets[i]++
}

func (t *telemetry) gauge(name string, v int64) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.gauges[name] = &gaugePoint{value: v, at: time.Now()}
}

func (t *telemetry) payload(kind string, items []map[string]any) map[string]any {
	res := map[string]any{"attributes": t.resource}
	scope := map[string]any{"name": t.scope}
	switch kind {
	case "traces":
		return map[string]any{"resourceSpans": []any{map[string]any{"resource": res, "scopeSpans": []any{map[string]any{"scope": scope, "spans": items}}}}}
	case "logs":
		return map[string]any{"resourceLogs": []any{map[string]any{"resource": res, "scopeLogs": []any{map[string]any{"scope": scope, "logRecords": items}}}}}
	}
	return map[string]any{"resourceMetrics": []any{map[string]any{"resource": res, "scopeMetrics": []any{map[string]any{"scope": scope, "metrics": items}}}}}
}

// metrics renders the cumulative metric state.
func (t *telemetry) metrics(now time.Time) []map[string]any {
	t.mu.Lock()
	defer t.mu.Unlock()
	var out []map[string]any
	named := func(name string, body map[string]any) map[string]any {
		m := map[string]any{"name": name, "description": t.meta[name][0]}
		if u := t.meta[name][1]; u != "" {
			m["unit"] = u
		}
		for k, v := range body {
			m[k] = v
		}
		return m
	}
	for _, name := range sortedKeys(t.counters) {
		var dps []map[string]any
		for _, k := range sortedKeys(t.counters[name]) {
			p := t.counters[name][k]
			dps = append(dps, map[string]any{"attributes": p.attrs, "startTimeUnixNano": nanos(t.start), "timeUnixNano": nanos(now), "asInt": strconv.FormatInt(p.value, 10)})
		}
		out = append(out, named(name, map[string]any{"sum": map[string]any{"dataPoints": dps, "aggregationTemporality": 2, "isMonotonic": true}}))
	}
	for _, name := range sortedKeys(t.hists) {
		var dps []map[string]any
		for _, k := range sortedKeys(t.hists[name]) {
			p := t.hists[name][k]
			buckets := make([]string, len(p.buckets))
			for i, b := range p.buckets {
				buckets[i] = strconv.FormatInt(b, 10)
			}
			dps = append(dps, map[string]any{"attributes": p.attrs, "startTimeUnixNano": nanos(t.start), "timeUnixNano": nanos(now),
				"count": strconv.FormatInt(p.count, 10), "sum": p.sum, "min": p.min, "max": p.max,
				"bucketCounts": buckets, "explicitBounds": defaultBounds})
		}
		out = append(out, named(name, map[string]any{"histogram": map[string]any{"dataPoints": dps, "aggregationTemporality": 2}}))
	}
	for _, name := range sortedKeys(t.gauges) {
		g := t.gauges[name]
		out = append(out, named(name, map[string]any{"gauge": map[string]any{"dataPoints": []any{
			map[string]any{"timeUnixNano": nanos(g.at), "asInt": strconv.FormatInt(g.value, 10)}}}}))
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// flushSignals exports buffered spans and logs (dropped on failure, like
// the SDK's batch processors after their retries).
func (t *telemetry) flushSignals(errOut io.Writer) {
	t.mu.Lock()
	spans, logs := t.spans, t.logs
	t.spans, t.logs = nil, nil
	t.mu.Unlock()
	if len(spans) > 0 {
		t.enqueue(errOut, "traces", t.payload("traces", spans))
	}
	if len(logs) > 0 {
		t.enqueue(errOut, "logs", t.payload("logs", logs))
	}
}

func (t *telemetry) flushMetrics(errOut io.Writer) {
	if m := t.metrics(time.Now()); len(m) > 0 {
		t.enqueue(errOut, "metrics", t.payload("metrics", m))
	}
}

func (t *telemetry) enqueue(errOut io.Writer, signal string, body map[string]any) {
	select {
	case t.queue <- export{signal: signal, body: body}:
	default:
		fmt.Fprintf(errOut, "otlp %s: export queue full, batch dropped\n", signal)
	}
}

// startExporter sends queued batches in the background, each with up to
// three attempts on transport errors, 429 and 5xx. stop closes the
// queue and waits up to timeout for what is left.
func (t *telemetry) startExporter(parent context.Context, errOut io.Writer) (stop func(timeout time.Duration)) {
	ctx, cancel := context.WithCancel(parent)
	done := make(chan struct{})
	go func() {
		defer close(done)
		for e := range t.queue {
			t.send(ctx, errOut, e)
		}
	}()
	return func(timeout time.Duration) {
		close(t.queue)
		select {
		case <-done:
		case <-time.After(timeout):
			// Stop the in-flight request and the drain, then wait for
			// the worker: nothing is sent after stop returns.
			cancel()
			<-done
			fmt.Fprintln(errOut, "otlp: shutdown timeout, unsent batches dropped")
		}
		cancel()
	}
}

func (t *telemetry) send(ctx context.Context, errOut io.Writer, e export) {
	data, err := json.Marshal(e.body)
	if err != nil {
		fmt.Fprintf(errOut, "otlp %s: %v\n", e.signal, err)
		return
	}
	for attempt := 1; ; attempt++ {
		wait, err := t.post(ctx, e.signal, data)
		if err == nil || ctx.Err() != nil {
			return
		}
		if wait < 0 || attempt == 3 {
			fmt.Fprintf(errOut, "otlp %s: %v\n", e.signal, err)
			return
		}
		if wait == 0 {
			wait = time.Duration(attempt) * time.Second
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(wait):
		}
	}
}

// post sends one batch. On a failure, wait says whether and how long to
// wait before a retry: < 0 no retry, 0 the default backoff, else the
// collector's Retry-After.
func (t *telemetry) post(ctx context.Context, signal string, data []byte) (wait time.Duration, err error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, t.endpoint+"/v1/"+signal, bytes.NewReader(data))
	if err != nil {
		return -1, err
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range t.headers {
		req.Header.Set(k, v)
	}
	resp, err := t.http.Do(req)
	if err != nil {
		return 0, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 1<<20))
	_ = resp.Body.Close()
	if resp.StatusCode < 300 {
		return 0, nil
	}
	err = fmt.Errorf("HTTP %d", resp.StatusCode)
	switch resp.StatusCode {
	// The only retryable OTLP/HTTP responses (OTLP specification).
	case http.StatusTooManyRequests, http.StatusBadGateway, http.StatusServiceUnavailable, http.StatusGatewayTimeout:
		if s, perr := strconv.Atoi(resp.Header.Get("Retry-After")); perr == nil && s > 0 {
			return min(time.Duration(s)*time.Second, maxRetryAfter), err
		}
		return 0, err
	}
	return -1, err
}

// maxRetryAfter caps a collector's Retry-After.
const maxRetryAfter = 30 * time.Second

// retryableStatus: throttling and server-side errors (Blob Storage,
// like the Azure SDK's retry policy).
func retryableStatus(code int) bool {
	return code == http.StatusTooManyRequests || code == http.StatusRequestTimeout || code >= 500
}
