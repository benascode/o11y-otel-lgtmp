// Package storageusage measures the object storage volume per tenant and
// signal for showback (G06, FR-09) and pushes it to Mimir.
//
// It lists every current blob of the four telemetry containers via the
// Blob REST API with a read/list-only account SAS (never the account key)
// and attributes its size to a tenant by path:
//
//	mimir-blocks/<tenant>/...                                metrics
//	loki-chunks/<tenant>/..., index/<table>/<tenant>/...      logs
//	tempo-traces/<tenant>/...                                traces
//	pyroscope-data/blocks/<shard>/<tenant>/...               profiles
//
// Anything else (Pyroscope's not yet compacted multi-tenant segments,
// bucket metadata) is reported as tenant="unattributed".
package storageusage

import (
	"context"
	"encoding/xml"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strings"
	"time"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/enforcer"
	"github.com/benascode/o11y-otel-lgtmp/go/internal/promwrite"
)

// Metric names.
const (
	UsageMetric  = "demo_storage_bytes"
	BudgetMetric = "demo_storage_budget_bytes"
)

// Containers maps blob containers to signals, in listing order.
var Containers = [][2]string{
	{"mimir-blocks", "metrics"},
	{"loki-chunks", "logs"},
	{"tempo-traces", "traces"},
	{"pyroscope-data", "profiles"},
}

var tenantRe = regexp.MustCompile(`^(?:[1-9][0-9]{3}-(?:prod|at|eng)|anonymous)$`)

// TenantOf returns the tenant a blob belongs to.
func TenantOf(container, name string) string {
	parts := strings.Split(name, "/")
	candidate := parts[0]
	switch {
	case container == "pyroscope-data":
		candidate = ""
		if parts[0] == "blocks" && len(parts) > 2 {
			candidate = parts[2]
		}
	case container == "loki-chunks" && parts[0] == "index":
		candidate = ""
		if len(parts) > 2 {
			candidate = parts[2]
		}
	}
	if tenantRe.MatchString(candidate) {
		return candidate
	}
	return "unattributed"
}

// Lister lists the blobs of a container as (name, size).
type Lister func(ctx context.Context, container string, fn func(name string, size int64)) error

// BlobLister lists blobs of a storage account with a SAS token.
func BlobLister(account, sas string) Lister {
	client := &http.Client{Timeout: 60 * time.Second}
	sas = strings.TrimPrefix(sas, "?")
	return func(ctx context.Context, container string, fn func(string, int64)) error {
		marker := ""
		for {
			q := url.Values{"restype": {"container"}, "comp": {"list"}, "maxresults": {"5000"}}
			if marker != "" {
				q.Set("marker", marker)
			}
			u := fmt.Sprintf("https://%s.blob.core.windows.net/%s?%s&%s", account, container, q.Encode(), sas)
			req, err := http.NewRequestWithContext(ctx, http.MethodGet, u, nil)
			if err != nil {
				return err
			}
			resp, err := client.Do(req)
			if err != nil {
				// The URL carries the SAS - never print it.
				return fmt.Errorf("listing %s failed", container)
			}
			var res struct {
				Blobs []struct {
					Name string `xml:"Name"`
					Size int64  `xml:"Properties>Content-Length"`
				} `xml:"Blobs>Blob"`
				NextMarker string `xml:"NextMarker"`
			}
			body, err := io.ReadAll(resp.Body)
			_ = resp.Body.Close()
			if err != nil {
				return err
			}
			if resp.StatusCode != http.StatusOK {
				return fmt.Errorf("listing %s: HTTP %d", container, resp.StatusCode)
			}
			if err := xml.Unmarshal(body, &res); err != nil {
				return fmt.Errorf("listing %s: %w", container, err)
			}
			for _, b := range res.Blobs {
				fn(b.Name, b.Size)
			}
			if res.NextMarker == "" {
				return nil
			}
			marker = res.NextMarker
		}
	}
}

// Rows measures all containers and returns the samples to push: usage
// per tenant and signal (zero for every budgeted tenant without data, so
// the series exist) and each tenant's storage budget.
func Rows(ctx context.Context, list Lister, budgets *enforcer.Budgets) ([]promwrite.Row, int64, error) {
	type key struct{ tenant, signal string }
	usage := map[key]int64{}
	tenants := []string{"unattributed"}
	if budgets != nil {
		for t := range budgets.Tenants {
			tenants = append(tenants, t)
		}
	}
	for _, t := range tenants {
		for _, c := range Containers {
			usage[key{t, c[1]}] = 0
		}
	}
	for _, c := range Containers {
		container, signal := c[0], c[1]
		if err := list(ctx, container, func(name string, size int64) {
			usage[key{TenantOf(container, name), signal}] += size
		}); err != nil {
			return nil, 0, err
		}
	}
	keys := make([]key, 0, len(usage))
	var total int64
	for k, v := range usage {
		keys = append(keys, k)
		total += v
	}
	sort.Slice(keys, func(i, j int) bool {
		if keys[i].tenant != keys[j].tenant {
			return keys[i].tenant < keys[j].tenant
		}
		return keys[i].signal < keys[j].signal
	})
	var rows []promwrite.Row
	for _, k := range keys {
		rows = append(rows, promwrite.Row{Metric: UsageMetric, Labels: map[string]string{"tenant": k.tenant, "signal": k.signal}, Value: float64(usage[k])})
	}
	if budgets != nil {
		names := make([]string, 0, len(budgets.Tenants))
		for t := range budgets.Tenants {
			names = append(names, t)
		}
		sort.Strings(names)
		for _, t := range names {
			if s, ok := budgets.Tenants[t]["storage"]; ok {
				rows = append(rows, promwrite.Row{Metric: BudgetMetric, Labels: map[string]string{"tenant": t}, Value: float64(s)})
			}
		}
	}
	return rows, total, nil
}
