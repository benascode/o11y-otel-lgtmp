// Package enforcer enforces the per-tenant, per-signal daily ingestion
// budgets (platform/helm/ingestion-daily-budgets.yml). It runs every two
// minutes as a CronJob:
//
//  1. It measures each tenant's usage since local midnight (Europe/Zurich)
//     per signal from the distributors' own counters and pushes it, with
//     the budget, to Mimir (tenant "anonymous") for the dashboards:
//     demo_ingestion_since_midnight{tenant,signal} and
//     demo_ingestion_daily_budget{tenant,signal}.
//  2. A tenant/signal at or above 100% of its budget is throttled to a
//     near-zero rate in that signal's runtime ConfigMap; at the next day
//     (or after a reset) it is restored to the generic rate.
//
// Throttled pairs are remembered in a state ConfigMap and only removed
// once the restore was confirmed. A pair without a measurement this run
// (query failed, no data) stays throttled - a data gap never lifts a
// throttle.
package enforcer

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"
	_ "time/tzdata" // Europe/Zurich in a minimal image

	"github.com/benascode/o11y-otel-lgtmp/go/internal/yamlx"

	"go.yaml.in/yaml/v3"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/kube"
	"github.com/benascode/o11y-otel-lgtmp/go/internal/promwrite"
)

// Defaults of the CronJob.
const (
	DefaultMimir   = "http://mimir-gateway.observability.svc"
	DefaultBudgets = "/budgets/ingestion-daily-budgets.yaml"
	AnonymousOrgID = "anonymous"

	SinceMidnightMetric = "demo_ingestion_since_midnight"
	BudgetMetric        = "demo_ingestion_daily_budget"

	stateConfigMap = "ingestion-midnight-snapshot-state"
	stateKey       = "state.json"

	// ThrottleRateMB is the per-second rate and burst of a throttled
	// tenant/signal.
	ThrottleRateMB = 0.001
)

// Signal is one telemetry signal with its usage counter.
type Signal struct {
	Name, Metric, TenantLabel string
}

// Signals in enforcement order. Mimir counts samples, the others bytes
// (Pyroscope compressed bytes).
var Signals = []Signal{
	{"mimir", "cortex_distributor_received_samples_total", "user"},
	{"loki", "loki_distributor_bytes_received_total", "tenant"},
	{"tempo", "tempo_distributor_bytes_received_total", "tenant"},
	{"pyroscope", "pyroscope_distributor_received_compressed_bytes_sum", "tenant"},
}

// Target is where a signal's per-tenant limits live.
type Target struct {
	ConfigMap, Key string
	// Fields in order, values already formatted.
	Fields [][2]string
}

func num(f float64) string { return strconv.FormatFloat(f, 'f', -1, 64) }

func trunc(f float64) string { return strconv.FormatInt(int64(f), 10) }

// Targets returns each signal's runtime config location and the limit
// values for a rate and burst in MB/s.
func Targets(rateMB, burstMB float64) map[string]Target {
	return map[string]Target{
		"mimir":     {"mimir-runtime", "runtime.yaml", [][2]string{{"ingestion_rate", trunc(rateMB * 1000)}, {"ingestion_burst_size", trunc(burstMB * 1000)}}},
		"loki":      {"loki-runtime", "runtime-config.yaml", [][2]string{{"ingestion_rate_mb", num(rateMB)}, {"ingestion_burst_size_mb", num(burstMB)}}},
		"tempo":     {"tempo-runtime", "overrides.yaml", [][2]string{{"rate_limit_bytes", trunc(rateMB * 1024 * 1024)}, {"burst_size_bytes", trunc(burstMB * 1024 * 1024)}}},
		"pyroscope": {"pyroscope-overrides-config", "overrides.yaml", [][2]string{{"ingestion_rate_mb", num(rateMB)}, {"ingestion_burst_size_mb", num(burstMB)}}},
	}
}

// Budgets is the content of ingestion-daily-budgets.yaml (platform/helm/ingestion-daily-budgets.yml, mounted under the ConfigMap key).
type Budgets struct {
	Tenants        map[string]map[string]int64
	GenericRateMB  float64
	GenericBurstMB float64
}

// LoadBudgets reads the budgets file.
func LoadBudgets(path string) (*Budgets, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var raw map[string]any
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	if !yamlx.SingleDocument(data) {
		return nil, fmt.Errorf("%s: expected a single YAML document", path)
	}
	b := &Budgets{Tenants: map[string]map[string]int64{}}
	var haveRate, haveBurst bool
	for k, v := range raw {
		switch k {
		case "__generic_rate_mb__":
			b.GenericRateMB, haveRate = toFloat(v)
		case "__generic_burst_mb__":
			b.GenericBurstMB, haveBurst = toFloat(v)
		default:
			m, ok := v.(map[string]any)
			if !ok {
				continue
			}
			t := map[string]int64{}
			for sig, val := range m {
				if f, ok := toFloat(val); ok {
					t[sig] = int64(f)
				}
			}
			b.Tenants[k] = t
		}
	}
	if !haveRate || !haveBurst {
		return nil, fmt.Errorf("%s: __generic_rate_mb__ or __generic_burst_mb__ missing", path)
	}
	return b, nil
}

func toFloat(v any) (float64, bool) {
	switch x := v.(type) {
	case int:
		return float64(x), true
	case int64:
		return float64(x), true
	case uint64:
		return float64(x), true
	case float64:
		return x, true
	}
	return 0, false
}

// State is persisted between runs.
type State struct {
	Date      *string            `json:"date"`
	Throttled []string           `json:"throttled"`
	ResetAt   map[string]float64 `json:"reset_at"`
}

// ConfigMaps is the part of the Kubernetes API the enforcer uses.
type ConfigMaps interface {
	GetConfigMap(ctx context.Context, name string) (*kube.ConfigMap, error)
	PatchConfigMapData(ctx context.Context, name string, data map[string]string) error
}

// Mimir is the part of the Mimir client the enforcer uses.
type Mimir interface {
	Query(ctx context.Context, promql, label string) (map[string]float64, error)
	Push(ctx context.Context, rows []promwrite.Row) error
}

// Enforcer holds the collaborators of one run.
type Enforcer struct {
	Kube    ConfigMaps
	Mimir   Mimir
	Budgets *Budgets
	Now     func() time.Time
	Log     io.Writer
	ErrLog  io.Writer

	runtime, throttle map[string]Target
}

func (e *Enforcer) init() {
	e.runtime = Targets(e.Budgets.GenericRateMB, e.Budgets.GenericBurstMB)
	e.throttle = Targets(ThrottleRateMB, ThrottleRateMB)
	if e.Now == nil {
		e.Now = time.Now
	}
}

var zurich = func() *time.Location {
	loc, err := time.LoadLocation("Europe/Zurich")
	if err != nil {
		panic(err)
	}
	return loc
}()

var tenantIDRe = regexp.MustCompile(`^[a-z0-9-]+$`)

func (e *Enforcer) sinceMidnight(ctx context.Context, s Signal, seconds int64, only string) (map[string]float64, error) {
	matcher := s.TenantLabel + `=~".+"`
	if only != "" {
		if !tenantIDRe.MatchString(only) {
			return nil, fmt.Errorf("unexpected tenant_id shape: %q", only)
		}
		matcher = fmt.Sprintf(`%s="%s"`, s.TenantLabel, only)
	}
	promql := fmt.Sprintf("sum by (%s) (increase(%s{%s}[%ds]))", s.TenantLabel, s.Metric, matcher, seconds)
	return e.Mimir.Query(ctx, promql, s.TenantLabel)
}

// PatchTenantFields replaces numeric field values inside a tenant's block
// of a runtime config text, keeping everything else byte for byte. It
// reports whether the tenant was found and which fields were missing.
func PatchTenantFields(text, tenant string, fields [][2]string) (string, bool, []string) {
	tenantRe := regexp.MustCompile(`^(\s*)"?` + regexp.QuoteMeta(tenant) + `"?:\s*$`)
	lines := strings.SplitAfter(text, "\n")
	inBlock, found := false, false
	indent := 0
	matched := map[string]bool{}
	fieldRes := make([]*regexp.Regexp, len(fields))
	for i, f := range fields {
		fieldRes[i] = regexp.MustCompile(`^(\s*)` + regexp.QuoteMeta(f[0]) + `:\s*[0-9.]+\s*$`)
	}
	for i, line := range lines {
		body := strings.TrimRight(line, "\n")
		if !inBlock {
			if m := tenantRe.FindStringSubmatch(body); m != nil {
				inBlock, found, indent = true, true, len(m[1])
			}
			continue
		}
		if strings.TrimSpace(body) == "" {
			continue
		}
		if len(body)-len(strings.TrimLeft(body, " ")) <= indent {
			inBlock = false
			continue
		}
		for k, f := range fields {
			if m := fieldRes[k].FindStringSubmatch(body); m != nil {
				lines[i] = m[1] + f[0] + ": " + f[1] + "\n"
				matched[f[0]] = true
				break
			}
		}
	}
	var missing []string
	for _, f := range fields {
		if !matched[f[0]] {
			missing = append(missing, f[0])
		}
	}
	sort.Strings(missing)
	return strings.Join(lines, ""), found, missing
}

// setThrottle throttles or restores one tenant/signal; false if it could
// not be confirmed.
func (e *Enforcer) setThrottle(ctx context.Context, tenant, signal string, throttled bool) bool {
	target, verb := e.runtime[signal], "restore"
	if throttled {
		target, verb = e.throttle[signal], "throttle"
	}
	cm, err := e.Kube.GetConfigMap(ctx, target.ConfigMap)
	if errors.Is(err, kube.ErrNotFound) {
		fmt.Fprintf(e.ErrLog, "ERROR: configmap %s not found - could not %s %s on %s\n", target.ConfigMap, verb, tenant, signal)
		return false
	}
	if err != nil {
		fmt.Fprintf(e.ErrLog, "ERROR: failed to read %s - could not %s %s on %s: %v\n", target.ConfigMap, verb, tenant, signal, err)
		return false
	}
	text := cm.Data[target.Key]
	patched, found, missing := PatchTenantFields(text, tenant, target.Fields)
	if !found {
		fmt.Fprintf(e.ErrLog, "ERROR: tenant %q not found in %s - could not %s on %s\n", tenant, target.ConfigMap, verb, signal)
		return false
	}
	if len(missing) > 0 {
		fmt.Fprintf(e.ErrLog, "ERROR: %q found in %s but field(s) %v missing from its block - could not %s on %s\n", tenant, target.ConfigMap, missing, verb, signal)
		return false
	}
	if patched == text {
		return true
	}
	if err := e.Kube.PatchConfigMapData(ctx, target.ConfigMap, map[string]string{target.Key: patched}); err != nil {
		fmt.Fprintf(e.ErrLog, "ERROR: failed to patch %s for %s/%s: %v\n", target.ConfigMap, tenant, signal, err)
		return false
	}
	if throttled {
		fmt.Fprintf(e.Log, "Throttled %s on %s\n", tenant, signal)
	} else {
		fmt.Fprintf(e.Log, "Restored %s on %s\n", tenant, signal)
	}
	return true
}

func (e *Enforcer) loadState(ctx context.Context) (*State, error) {
	st := &State{ResetAt: map[string]float64{}}
	cm, err := e.Kube.GetConfigMap(ctx, stateConfigMap)
	if errors.Is(err, kube.ErrNotFound) {
		// Terraform creates it; without it no throttle could be undone.
		return nil, fmt.Errorf("configmap %s not found - not changing any limit", stateConfigMap)
	}
	if err != nil {
		return nil, err
	}
	raw, ok := cm.Data[stateKey]
	if !ok {
		return st, nil
	}
	if err := json.Unmarshal([]byte(raw), st); err != nil {
		return nil, fmt.Errorf("%s: %w", stateConfigMap, err)
	}
	if st.ResetAt == nil {
		st.ResetAt = map[string]float64{}
	}
	return st, nil
}

func (e *Enforcer) saveState(ctx context.Context, st *State) error {
	if st.Throttled == nil {
		st.Throttled = []string{}
	}
	data, err := json.Marshal(st)
	if err != nil {
		return err
	}
	err = e.Kube.PatchConfigMapData(ctx, stateConfigMap, map[string]string{stateKey: string(data)})
	if err != nil {
		// Fail the Job visibly: without the state the next run no
		// longer knows which limits to restore.
		return fmt.Errorf("state was NOT persisted to %s: %w", stateConfigMap, err)
	}
	return nil
}

// ResetTenant un-throttles a tenant on every signal and restarts its
// daily usage at 0% now (demo UC4 recovery), without touching others.
func (e *Enforcer) ResetTenant(ctx context.Context, tenant string) error {
	e.init()
	st, err := e.loadState(ctx)
	if err != nil {
		return err
	}
	var still []string
	unthrottled := false
	for _, key := range st.Throttled {
		t, signal, _ := strings.Cut(key, ":")
		if t != tenant {
			still = append(still, key)
			continue
		}
		if e.setThrottle(ctx, tenant, signal, false) {
			unthrottled = true
		} else {
			still = append(still, key)
			fmt.Fprintf(e.ErrLog, "WARNING: could not confirm un-throttle for %s/%s - left throttled, next run will retry\n", tenant, signal)
		}
	}
	st.Throttled = still
	if unthrottled {
		fmt.Fprintf(e.Log, "Un-throttled %s\n", tenant)
	} else {
		fmt.Fprintf(e.Log, "%s was not throttled\n", tenant)
	}
	st.ResetAt[tenant] = float64(e.Now().UnixNano()) / 1e9
	if err := e.saveState(ctx, st); err != nil {
		return err
	}
	fmt.Fprintf(e.Log, "Reset %s's daily usage to 0%% of today's budget on every signal.\n", tenant)
	return nil
}

type pair struct{ tenant, signal string }

// Run is one enforcement cycle.
func (e *Enforcer) Run(ctx context.Context) error {
	e.init()
	st, err := e.loadState(ctx)
	if err != nil {
		return err
	}
	now := e.Now().In(zurich)
	today := now.Format("2006-01-02")
	if st.Date == nil || *st.Date != today {
		st = &State{Date: &today, Throttled: st.Throttled, ResetAt: map[string]float64{}}
	}
	midnight := time.Date(now.Year(), now.Month(), now.Day(), 0, 0, 0, 0, zurich)
	nowSec := float64(now.UnixNano()) / 1e9
	elapsed := max(60, int64(nowSec-float64(midnight.Unix())))

	var rows []promwrite.Row
	since := map[pair]float64{}
	measured := map[string]bool{}
	for _, s := range Signals {
		values, err := e.sinceMidnight(ctx, s, elapsed, "")
		if err != nil {
			fmt.Fprintf(e.ErrLog, "ERROR: failed to query since-midnight usage for %s: %v - skipping this signal this run, no throttle/restore decisions made for it\n", s.Name, err)
			continue
		}
		measured[s.Name] = true
		resetTenants := make([]string, 0, len(st.ResetAt))
		for t := range st.ResetAt {
			resetTenants = append(resetTenants, t)
		}
		sort.Strings(resetTenants)
		for _, t := range resetTenants {
			sinceReset := max(60, int64(nowSec-st.ResetAt[t]))
			override, err := e.sinceMidnight(ctx, s, sinceReset, t)
			if err != nil {
				fmt.Fprintf(e.ErrLog, "ERROR: failed to query reset-override usage for %s/%s: %v - no valid measurement for this tenant/signal this run\n", t, s.Name, err)
				delete(values, t)
				continue
			}
			if v, ok := override[t]; ok {
				values[t] = v
			} else {
				delete(values, t)
			}
		}
		tenants := make([]string, 0, len(values))
		for t := range values {
			tenants = append(tenants, t)
		}
		sort.Strings(tenants)
		for _, t := range tenants {
			since[pair{t, s.Name}] = values[t]
			rows = append(rows, promwrite.Row{Metric: SinceMidnightMetric, Labels: map[string]string{"signal": s.Name, "tenant": t}, Value: values[t]})
			if b, ok := e.Budgets.Tenants[t][s.Name]; ok {
				rows = append(rows, promwrite.Row{Metric: BudgetMetric, Labels: map[string]string{"tenant": t, "signal": s.Name}, Value: float64(b)})
			}
		}
	}
	if len(rows) > 0 {
		if err := e.Mimir.Push(ctx, rows); err != nil {
			fmt.Fprintf(e.ErrLog, "ERROR: failed to push usage metrics: %v - continuing with enforcement\n", err)
		} else {
			fmt.Fprintf(e.Log, "Pushed %d sample(s) (%d tenant/signal pair(s) with usage).\n", len(rows), len(since))
		}
	}

	confirmed := map[string]bool{}
	for _, k := range st.Throttled {
		confirmed[k] = true
	}
	should := map[string]bool{}
	for p, v := range since {
		if b := e.Budgets.Tenants[p.tenant][p.signal]; b > 0 && v >= float64(b) {
			should[p.tenant+":"+p.signal] = true
		}
	}
	for _, key := range sortedKeys(should) {
		t, signal, _ := strings.Cut(key, ":")
		if !confirmed[key] {
			unit := "bytes"
			if signal == "mimir" {
				unit = "samples"
			}
			fmt.Fprintf(e.Log, "%s/%s: %s/%d %s today - crossed 100%%, throttling\n", t, signal, num(math.Round(since[pair{t, signal}])), e.Budgets.Tenants[t][signal], unit)
		}
		if e.setThrottle(ctx, t, signal, true) {
			confirmed[key] = true
		} else {
			fmt.Fprintf(e.ErrLog, "ERROR: could not confirm throttle for %s - will retry next run\n", key)
		}
	}
	for _, key := range sortedKeys(confirmed) {
		t, signal, _ := strings.Cut(key, ":")
		if _, ok := since[pair{t, signal}]; !measured[signal] || !ok {
			fmt.Fprintf(e.ErrLog, "WARNING: no measurement for %s this run - keeping it throttled, not auto-restoring on a data gap\n", key)
			if !e.setThrottle(ctx, t, signal, true) {
				fmt.Fprintf(e.ErrLog, "ERROR: could not re-assert throttle for %s - will retry next run\n", key)
			}
			continue
		}
		if should[key] {
			continue
		}
		if e.setThrottle(ctx, t, signal, false) {
			delete(confirmed, key)
		} else {
			fmt.Fprintf(e.ErrLog, "ERROR: could not confirm restore for %s - will retry next run\n", key)
		}
	}
	st.Throttled = sortedKeys(confirmed)
	return e.saveState(ctx, st)
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
