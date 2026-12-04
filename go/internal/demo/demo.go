// Package demo drives the demo use cases: the UC3 correlation request and
// the UC4 log flood that pushes a tenant over its daily budget.
package demo

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

// newUUID returns a random (version 4) UUID.
func newUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// UC3 fires one request at the Astronomy Shop with a
// correlation.transaction_id baggage entry. The shop's services do not
// copy baggage onto spans (open-telemetry/opentelemetry-demo#1572), so the
// value is not searchable in Tempo - the demo shows the header itself.
func UC3(ctx context.Context, url string, log io.Writer) error {
	id := newUUID()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("baggage", "correlation.transaction_id="+id)
	fmt.Fprintf(log, "Requesting %s with correlation.transaction_id=%s\n", url, id)
	resp, err := (&http.Client{Timeout: 15 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	fmt.Fprintf(log, "HTTP %d\n\ncorrelation.transaction_id: %s\n", resp.StatusCode, id)
	if resp.StatusCode/100 != 2 {
		return fmt.Errorf("the shop answered HTTP %d", resp.StatusCode)
	}
	fmt.Fprintln(log, "This value does not show up as a searchable span attribute in Tempo: the shop's services "+
		"don't copy baggage onto spans (open-telemetry/opentelemetry-demo#1572). Show the `baggage` request "+
		"header in the browser/curl request instead.")
	return nil
}

// FloodOptions configure UC4.
type FloodOptions struct {
	URL          string // Loki push endpoint
	Tenant       string
	Duration     time.Duration
	LineBytes    int
	LinesPerPush int
	Workers      int
}

// Flood pushes synthetic log lines to Loki as fast as Workers concurrent
// pushers can (through one kubectl port-forward this settles around
// 8.5 MB/s), to cross the tenant's daily budget within a demo window.
func Flood(ctx context.Context, o FloodOptions, log, errLog io.Writer) error {
	line := strings.Repeat("X", o.LineBytes)
	client := &http.Client{Timeout: 10 * time.Second}
	var sent, pushed, failed atomic.Int64
	ctx, cancel := context.WithTimeout(ctx, o.Duration)
	defer cancel()
	push := func() (int, error) {
		now := time.Now().UnixNano()
		values := make([][2]string, o.LinesPerPush)
		for i := range values {
			values[i] = [2]string{strconv.FormatInt(now+int64(i), 10), line}
		}
		payload, err := json.Marshal(map[string]any{"streams": []any{map[string]any{
			"stream": map[string]string{"job": "demo-uc4-flood"}, "values": values,
		}}})
		if err != nil {
			return 0, err
		}
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, o.URL, bytes.NewReader(payload))
		if err != nil {
			return 0, err
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Scope-OrgID", o.Tenant)
		resp, err := client.Do(req)
		if err != nil {
			return 0, err
		}
		_, _ = io.Copy(io.Discard, resp.Body)
		_ = resp.Body.Close()
		if resp.StatusCode/100 != 2 {
			return 0, fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		return len(payload), nil
	}
	var wg sync.WaitGroup
	for range o.Workers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for ctx.Err() == nil {
				n, err := push()
				switch {
				case err == nil:
					sent.Add(int64(n))
					pushed.Add(1)
				case ctx.Err() != nil:
					return
				default:
					if !strings.HasPrefix(err.Error(), "HTTP ") {
						fmt.Fprintf(errLog, "push failed: %v\n", err)
					}
					failed.Add(1)
				}
			}
		}()
	}
	wg.Wait()
	fmt.Fprintf(log, "Pushed %d batch(es) across %d worker(s) (~%.1f MB accepted-attempt volume, %d rejected/failed) of synthetic log lines to %s over %s.\n",
		pushed.Load(), o.Workers, float64(sent.Load())/(1024*1024), failed.Load(), o.Tenant, o.Duration)
	return nil
}
