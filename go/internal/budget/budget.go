// Package budget holds the per-tenant sizing rules: retention per
// environment, daily ingestion budgets per size tier and the generic
// per-second rate limits every tenant shares.
package budget

import (
	"fmt"
	"io"
	"math"
	"slices"
	"strconv"
)

// RetentionDays per environment.
var RetentionDays = map[string]int{"eng": 10, "at": 30, "prod": 30}

// Environments in the order they are offered.
var Environments = []string{"eng", "at", "prod"}

// Sizes in the order they are offered.
var Sizes = []string{"S", "M", "L"}

// GBPerDay is the daily ingestion budget per size tier. Loki, Tempo and
// Pyroscope use it directly (bytes = GB * 1024^3).
var GBPerDay = map[string]int64{"S": 1, "M": 10, "L": 25}

// StorageGB is the showback storage budget per size tier (G06, FR-09):
// object storage of all four signals together, as stored. Showback only,
// nothing is enforced.
var StorageGB = map[string]int64{"S": 5, "M": 50, "L": 125}

// MimirSamplesPerDay is Mimir's daily budget in its own unit (samples).
// Mimir has no byte counter, so it gets its own table instead of a fake
// byte value (NFR-05); the numbers are GBPerDay * 1024^3 / 1000, kept for
// continuity with the throttling behaviour before the split.
var MimirSamplesPerDay = map[string]int64{"S": 1_073_742, "M": 10_737_418, "L": 26_843_546}

// Generic per-second rate and burst limit in MB, the same for every
// tenant: a platform-protection ceiling, not a cost control. The daily
// quota per tenant is enforced separately by the enforcer. 50/100 keeps
// the Astronomy Shop's span metrics from being rejected by Mimir.
const (
	GenericRateMB  = 50
	GenericBurstMB = 100
)

// PeakFactor is the peak-load multiplier of the budget calculator.
const PeakFactor = 5

// RetentionPeriod returns the retention of env as a Go/Prometheus
// duration in hours, e.g. "720h".
func RetentionPeriod(env string) string {
	return strconv.Itoa(RetentionDays[env]*24) + "h"
}

// DailyBytes returns the daily byte budget of a size tier.
func DailyBytes(size string) int64 {
	return GBPerDay[size] * 1024 * 1024 * 1024
}

// StorageBytes returns the showback storage budget of a size tier.
func StorageBytes(size string) int64 {
	return StorageGB[size] * 1024 * 1024 * 1024
}

// Check validates env and size.
func Check(env, size string) error {
	if !slices.Contains(Environments, env) {
		return fmt.Errorf("unknown env %q, allowed: %v", env, Environments)
	}
	if !slices.Contains(Sizes, size) {
		return fmt.Errorf("unknown size %q, allowed: %v", size, Sizes)
	}
	return nil
}

// Estimate is the result of the ingestion budget calculator.
type Estimate struct {
	TenantID      string
	RetentionDays int
	DailyGB       int64
	TotalBudgetGB int64
	AvgRateMBs    float64
	BurstRateMBs  float64
}

// Calculate derives storage budget and rate limits for one tenant.
func Calculate(app, env, size string) (Estimate, error) {
	if err := Check(env, size); err != nil {
		return Estimate{}, err
	}
	days := RetentionDays[env]
	daily := GBPerDay[size]
	avg := float64(daily*1024) / 86400
	return Estimate{
		TenantID:      app + "-" + env,
		RetentionDays: days,
		DailyGB:       daily,
		TotalBudgetGB: daily * int64(days),
		AvgRateMBs:    round(avg, 4),
		BurstRateMBs:  round(avg*PeakFactor, 4),
	}, nil
}

func round(v float64, places int) float64 {
	p := math.Pow(10, float64(places))
	return math.Round(v*p) / p
}

func num(v float64) string {
	return strconv.FormatFloat(v, 'f', -1, 64)
}

// Render writes ready-to-use override snippets for Loki, Tempo and Mimir.
func (e Estimate) Render(w io.Writer) error {
	retentionH := e.RetentionDays * 24
	rate := e.BurstRateMBs
	burst := round(rate*2, 4)
	_, err := fmt.Fprintf(w, `# --- Budget for tenant '%[1]s' ---
# Total storage budget: %[2]d GB (%[3]d GB/day x %[4]d days)
# Avg ingestion rate: %[5]s MB/s, Peak (x%[6]d): %[7]s MB/s

## Loki (loki-values.yaml -> loki.runtimeConfig.overrides)
"%[1]s":
  ingestion_rate_mb: %[7]s
  ingestion_burst_size_mb: %[8]s
  retention_period: %[9]dh

## Tempo (tempo-values.yaml -> globalOverrides.perTenantOverrides)
%[1]s:
  ingestion:
    rate_limit_bytes: %[10]d
    burst_size_bytes: %[11]d

## Mimir (mimir-values.yaml -> runtimeConfig.overrides, top-level)
# Note: Mimir limits by series/samples, not bytes.
# Values here are a rough approximation - calibrate with real series counts if needed.
"%[1]s":
  ingestion_rate: %[12]d   # approximated samples/sec
  ingestion_burst_size: %[13]d
  compactor_blocks_retention_period: %[9]dh
`,
		e.TenantID, e.TotalBudgetGB, e.DailyGB, e.RetentionDays,
		num(e.AvgRateMBs), PeakFactor, num(rate), num(burst), retentionH,
		int64(rate*1024*1024), int64(burst*1024*1024),
		int64(rate*1000), int64(burst*1000))
	return err
}
