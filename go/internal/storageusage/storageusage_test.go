package storageusage

import (
	"context"
	"testing"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/enforcer"
)

func TestTenantOf(t *testing.T) {
	for _, c := range []struct{ container, name, want string }{
		{"mimir-blocks", "4711-prod/01J/index", "4711-prod"},
		{"mimir-blocks", "__mimir_cluster/x", "unattributed"},
		{"loki-chunks", "4711-at/abc", "4711-at"},
		{"loki-chunks", "index/index_123/4711-eng/x.gz", "4711-eng"},
		{"loki-chunks", "index/index_123", "unattributed"},
		{"tempo-traces", "anonymous/block/meta.json", "anonymous"},
		{"pyroscope-data", "blocks/3/1286-prod/01J/block.bin", "1286-prod"},
		{"pyroscope-data", "segments/3/anonymous/x", "unattributed"},
		{"mimir-blocks", "0123-prod/x", "unattributed"},
		{"mimir-blocks", "4711-dev/x", "unattributed"},
	} {
		if got := TenantOf(c.container, c.name); got != c.want {
			t.Errorf("TenantOf(%q, %q) = %q, want %q", c.container, c.name, got, c.want)
		}
	}
}

func TestRows(t *testing.T) {
	blobs := map[string][][2]any{
		"mimir-blocks":   {{"4711-prod/a", int64(100)}, {"4711-prod/b", int64(50)}},
		"pyroscope-data": {{"segments/x", int64(7)}},
	}
	list := func(_ context.Context, c string, fn func(string, int64)) error {
		for _, b := range blobs[c] {
			fn(b[0].(string), b[1].(int64))
		}
		return nil
	}
	budgets := &enforcer.Budgets{Tenants: map[string]map[string]int64{
		"4711-prod": {"storage": 1000},
		"1286-prod": {"mimir": 5},
	}}
	rows, total, err := Rows(context.Background(), list, budgets)
	if err != nil {
		t.Fatal(err)
	}
	if total != 157 {
		t.Errorf("total %d", total)
	}
	// 3 tenants x 4 signals of usage + 1 storage budget.
	if len(rows) != 13 {
		t.Fatalf("%d rows", len(rows))
	}
	got := map[string]float64{}
	for _, r := range rows {
		got[r.Metric+"/"+r.Labels["tenant"]+"/"+r.Labels["signal"]] = r.Value
	}
	for k, v := range map[string]float64{
		UsageMetric + "/4711-prod/metrics":     150,
		UsageMetric + "/unattributed/profiles": 7,
		UsageMetric + "/1286-prod/logs":        0,
		BudgetMetric + "/4711-prod/":           1000,
	} {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
	if rows[0].Labels["tenant"] != "1286-prod" || rows[0].Labels["signal"] != "logs" {
		t.Errorf("rows not sorted: first %v", rows[0].Labels)
	}
}
