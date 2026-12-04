package enforcer

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/kube"
	"github.com/benascode/o11y-otel-lgtmp/go/internal/promwrite"
)

// testdata/patch.json and budgets.json are results of the former Python
// enforcer on the same inputs.
func TestPatchTenantFieldsMatchesPython(t *testing.T) {
	text, err := os.ReadFile("testdata/runtime.yaml")
	if err != nil {
		t.Fatal(err)
	}
	// The Python results were computed without the document start.
	text = bytes.TrimPrefix(text, []byte("---\n"))
	data, err := os.ReadFile("testdata/patch.json")
	if err != nil {
		t.Fatal(err)
	}
	var cases []struct {
		Tenant  string            `json:"tenant"`
		Rate    float64           `json:"rate"`
		Out     string            `json:"out"`
		Found   bool              `json:"found"`
		Missing []string          `json:"missing"`
		Signal  string            `json:"signal"`
		Fields  map[string]string `json:"fields"`
		Restore map[string]string `json:"restore"`
	}
	if err := json.Unmarshal(data, &cases); err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		if c.Signal != "" {
			check := func(got Target, want map[string]string) {
				m := map[string]string{}
				for _, f := range got.Fields {
					m[f[0]] = f[1]
				}
				if !reflect.DeepEqual(m, want) {
					t.Errorf("%s fields %v, want %v", c.Signal, m, want)
				}
			}
			check(Targets(ThrottleRateMB, ThrottleRateMB)[c.Signal], c.Fields)
			check(Targets(50, 100)[c.Signal], c.Restore)
			continue
		}
		out, found, missing := PatchTenantFields(string(text), c.Tenant, Targets(c.Rate, c.Rate)["mimir"].Fields)
		if out != c.Out || found != c.Found || len(missing) != len(c.Missing) {
			t.Errorf("%s: found=%v missing=%v\n%s\nwant found=%v missing=%v\n%s", c.Tenant, found, missing, out, c.Found, c.Missing, c.Out)
		}
	}
}

func TestLoadBudgetsMatchesPython(t *testing.T) {
	b, err := LoadBudgets("testdata/ingestion-daily-budgets.yaml")
	if err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile("testdata/budgets.json")
	if err != nil {
		t.Fatal(err)
	}
	var want struct {
		Tenants map[string]map[string]int64 `json:"tenants"`
		Rate    float64                     `json:"rate"`
		Burst   float64                     `json:"burst"`
	}
	if err := json.Unmarshal(data, &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(b.Tenants, want.Tenants) || b.GenericRateMB != want.Rate || b.GenericBurstMB != want.Burst {
		t.Errorf("got %+v\nwant %+v", b, want)
	}
}

type fakeKube struct{ cms map[string]map[string]string }

func (f *fakeKube) GetConfigMap(_ context.Context, name string) (*kube.ConfigMap, error) {
	d, ok := f.cms[name]
	if !ok {
		return nil, kube.ErrNotFound
	}
	cp := map[string]string{}
	for k, v := range d {
		cp[k] = v
	}
	return &kube.ConfigMap{Data: cp}, nil
}

func (f *fakeKube) PatchConfigMapData(_ context.Context, name string, data map[string]string) error {
	if _, ok := f.cms[name]; !ok {
		return kube.ErrNotFound
	}
	for k, v := range data {
		f.cms[name][k] = v
	}
	return nil
}

type fakeMimir struct {
	usage  map[string]map[string]float64 // metric -> tenant -> value
	fail   map[string]bool               // metric -> query fails
	pushed []promwrite.Row
}

func (f *fakeMimir) Query(_ context.Context, promql, _ string) (map[string]float64, error) {
	for metric, values := range f.usage {
		if strings.Contains(promql, metric+"{") {
			if f.fail[metric] {
				return nil, errors.New("boom")
			}
			out := map[string]float64{}
			for k, v := range values {
				if strings.Contains(promql, `=~".+"`) || strings.Contains(promql, `"`+k+`"`) {
					out[k] = v
				}
			}
			return out, nil
		}
	}
	return map[string]float64{}, nil
}

func (f *fakeMimir) Push(_ context.Context, rows []promwrite.Row) error {
	f.pushed = append(f.pushed, rows...)
	return nil
}

const runtimeYAML = `overrides:
  "4711-prod":
    ingestion_rate_mb: 50
    ingestion_burst_size_mb: 100
`

func newEnforcer(now time.Time) (*Enforcer, *fakeKube, *fakeMimir, *bytes.Buffer) {
	k := &fakeKube{cms: map[string]map[string]string{
		"loki-runtime":  {"runtime-config.yaml": runtimeYAML},
		stateConfigMap:  {},
		"mimir-runtime": {},
		"tempo-runtime": {},
	}}
	m := &fakeMimir{usage: map[string]map[string]float64{
		"loki_distributor_bytes_received_total": {"4711-prod": 2000},
	}, fail: map[string]bool{}}
	var log bytes.Buffer
	e := &Enforcer{
		Kube: k, Mimir: m, Log: &log, ErrLog: &log, Now: func() time.Time { return now },
		Budgets: &Budgets{Tenants: map[string]map[string]int64{"4711-prod": {"loki": 1000}}, GenericRateMB: 50, GenericBurstMB: 100},
	}
	return e, k, m, &log
}

func state(t *testing.T, k *fakeKube) State {
	t.Helper()
	var st State
	if err := json.Unmarshal([]byte(k.cms[stateConfigMap][stateKey]), &st); err != nil {
		t.Fatal(err)
	}
	return st
}

func TestRunThrottlesAndRestores(t *testing.T) {
	day1 := time.Date(2026, 12, 4, 15, 0, 0, 0, zurich)
	e, k, m, log := newEnforcer(day1)
	if err := e.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(k.cms["loki-runtime"]["runtime-config.yaml"], "ingestion_rate_mb: 0.001") {
		t.Fatalf("not throttled:\n%s\n%s", k.cms["loki-runtime"]["runtime-config.yaml"], log)
	}
	if st := state(t, k); !reflect.DeepEqual(st.Throttled, []string{"4711-prod:loki"}) || *st.Date != "2026-12-04" {
		t.Errorf("state %+v", st)
	}
	if len(m.pushed) != 2 {
		t.Errorf("pushed %d rows, want usage + budget", len(m.pushed))
	}

	// Data gap: the query fails - the throttle stays.
	m.fail["loki_distributor_bytes_received_total"] = true
	if err := e.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if st := state(t, k); len(st.Throttled) != 1 || !strings.Contains(log.String(), "keeping it throttled") {
		t.Errorf("throttle lifted on a data gap: %+v", st)
	}

	// Next day, usage back under budget: restored.
	m.fail = map[string]bool{}
	m.usage["loki_distributor_bytes_received_total"]["4711-prod"] = 10
	e.Now = func() time.Time { return day1.Add(10 * time.Hour) }
	if err := e.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := k.cms["loki-runtime"]["runtime-config.yaml"]; got != runtimeYAML {
		t.Errorf("not restored:\n%s", got)
	}
	if st := state(t, k); len(st.Throttled) != 0 || *st.Date != "2026-12-05" {
		t.Errorf("state %+v", st)
	}
}

func TestResetTenant(t *testing.T) {
	now := time.Date(2026, 12, 4, 15, 0, 0, 0, zurich)
	e, k, _, _ := newEnforcer(now)
	if err := e.Run(context.Background()); err != nil {
		t.Fatal(err)
	}
	if err := e.ResetTenant(context.Background(), "4711-prod"); err != nil {
		t.Fatal(err)
	}
	st := state(t, k)
	if len(st.Throttled) != 0 || st.ResetAt["4711-prod"] != float64(now.Unix()) {
		t.Errorf("state %+v", st)
	}
	if got := k.cms["loki-runtime"]["runtime-config.yaml"]; got != runtimeYAML {
		t.Errorf("not restored:\n%s", got)
	}
}

func TestRunRefusesWithoutStateConfigMap(t *testing.T) {
	e, k, _, _ := newEnforcer(time.Date(2026, 12, 4, 15, 0, 0, 0, zurich))
	delete(k.cms, stateConfigMap)
	if err := e.Run(context.Background()); err == nil {
		t.Fatal("ran without its state ConfigMap")
	}
	if k.cms["loki-runtime"]["runtime-config.yaml"] != runtimeYAML {
		t.Error("limits changed without a place to record them")
	}
}
