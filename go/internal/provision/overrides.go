package provision

import (
	"path/filepath"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/repo"

	"go.yaml.in/yaml/v3"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/budget"
	. "github.com/benascode/o11y-otel-lgtmp/go/internal/yamlx"
)

// Per-signal limits of one tenant. The per-second rate/burst is the
// generic platform ceiling (budget.GenericRateMB/BurstMB); retention
// follows the environment.

func mimirOverrides(t Tenant) *yaml.Node {
	return Map(
		KV("ingestion_rate", budget.GenericRateMB*1000),
		KV("ingestion_burst_size", budget.GenericBurstMB*1000),
		KV("compactor_blocks_retention_period", t.retention()),
		// Without it Mimir drops the exemplars Tempo's metrics-generator
		// sends, and the exemplar -> trace link (FR-04) has nothing to
		// link from.
		KV("max_global_exemplars_per_user", 100000),
	)
}

func lokiOverrides(t Tenant) *yaml.Node {
	return Map(
		KV("ingestion_rate_mb", budget.GenericRateMB),
		KV("ingestion_burst_size_mb", budget.GenericBurstMB),
		KV("retention_period", t.retention()),
	)
}

func tempoOverrides(t Tenant) *yaml.Node {
	return Map(
		KV("ingestion", Map(
			KV("rate_strategy", "local"),
			KV("rate_limit_bytes", budget.GenericRateMB*1024*1024),
			KV("burst_size_bytes", budget.GenericBurstMB*1024*1024),
			KV("max_traces_per_user", 10000),
		)),
		// Same as tempo-values.yml's overrides.defaults.metrics_generator:
		// a per-tenant override replaces the whole block instead of
		// merging with the default, so without it every tenant with an
		// override lost its span metrics and service graphs.
		KV("metrics_generator", Map(
			KV("processors", Strs("service-graphs", "span-metrics")),
			KV("generate_native_histograms", "classic"),
			KV("ingestion_time_range_slack", "0s"),
			KV("native_histogram_bucket_factor", 1.1),
			KV("native_histogram_max_bucket_number", 100),
			KV("native_histogram_min_reset_duration", "15m0s"),
		)),
		// NFR-15: the tenant's own retention instead of the global
		// compactor default (48h).
		KV("compaction", Map(KV("block_retention", t.retention()))),
	)
}

func pyroscopeOverrides(t Tenant) *yaml.Node {
	return Map(
		KV("ingestion_rate_mb", budget.GenericRateMB),
		KV("ingestion_burst_size_mb", budget.GenericBurstMB),
		// NFR-15: Pyroscope v2's per-tenant retention (default 31d).
		KV("retention_period", t.retention()),
	)
}

func perTenant(tenants []Tenant, values func(Tenant) *yaml.Node) *yaml.Node {
	pairs := make([]Pair, 0, len(tenants))
	for _, t := range tenants {
		pairs = append(pairs, Pair{Key: t.ID, Value: values(t), Comment: t.Comment()})
	}
	return Map(pairs...)
}

func bannerKV(key string, value *yaml.Node) Pair {
	return Pair{Key: key, Value: value, Head: Banner}
}

const mimirHeader = `---
# Per-tenant Mimir ingestion budgets, every onboarded tenant
# including 4087 (the platform itself, onboarded like everyone else) -
# applied by deploy:tenants via
# ` + "`helm upgrade mimir --reuse-values -f mimir-tenant-overrides.yml`" + `,
# which layers this file's runtimeConfig.overrides map on top of
# whatever deploy:observability-stack already deployed (Helm deep-merges
# nested maps under --reuse-values).

`

const lokiHeader = `---
# Per-tenant Loki ingestion budgets, every onboarded tenant including
# 4087 - applied by deploy:tenants via
# ` + "`helm upgrade loki --reuse-values -f loki-tenant-overrides.yml`" + `,
# which layers this file's loki.runtimeConfig.overrides map on top of
# whatever deploy:observability-stack already deployed. Nested under
# ` + "`loki:`" + ` to match the base file's path - --reuse-values merges by
# path, a bare top-level ` + "`runtimeConfig:`" + ` would be ignored.
`

const tempoHeader = `---
# Per-tenant Tempo ingestion budgets, every onboarded tenant including
# 4087, same convention as mimir-tenant-overrides.yml - applied by
# deploy:tenants via
# ` + "`helm upgrade tempo grafana-community/tempo-distributed --reuse-values -f tempo-tenant-overrides.yml`" + `.
# Tempo enforces these (tempo_discarded_spans_total{reason="rate_limited"}).
# The chart requires all values of a per-tenant block, so every block
# is complete.
`

const pyroscopeHeader = `---
# Per-tenant Pyroscope ingestion budgets, every onboarded tenant
# including 4087, same convention as loki-tenant-overrides.yml -
# applied by deploy:tenants via
# ` + "`helm upgrade pyroscope grafana/pyroscope --reuse-values -f pyroscope-tenant-overrides.yml`" + `.
# Nested under ` + "`pyroscope:`" + ` to match the chart's values path
# (pyroscope.tenantOverrides). Pyroscope enforces these (HTTP 429
# resource_exhausted).
`

const budgetsHeader = `---
# Per-tenant, per-signal daily ingestion budget, every onboarded tenant
# including 4087 (see go/internal/budget). Loki/Tempo/Pyroscope budgets
# are in bytes, Mimir's in samples (its own unit - Mimir has no byte
# counter). Each signal is enforced on its own (NFR-05): one blended
# budget let a tenant heavy on one signal throttle its other signals
# and mixed different units. Read by the ingestion-budget-enforcer
# CronJob (mounted as a plain file, no chart consumes this) to throttle
# a tenant on a signal once it crosses 100% of that signal's daily
# quota. The two __generic_..._mb__ keys (never a valid tenant_id)
# carry the generic rate/burst every tenant's runtime override uses,
# so the enforcer restores the same values. The per-tenant "storage"
# key is not an ingestion budget: it is the showback storage budget in
# bytes (G06), read by the storage-usage CronJob.

`

func (r *run) writeOverrides() error {
	values := filepath.Join(r.root, repo.Helm)

	mimir := Map(KV("runtimeConfig", Map(bannerKV("overrides", perTenant(r.tenants, mimirOverrides)))))
	if err := r.write(filepath.Join(values, "mimir-tenant-overrides.yml"), mimirHeader, mimir); err != nil {
		return err
	}

	loki := Map(KV("loki", Map(KV("runtimeConfig", Map(bannerKV("overrides", perTenant(r.tenants, lokiOverrides)))))))
	if err := r.write(filepath.Join(values, "loki-tenant-overrides.yml"), lokiHeader, loki); err != nil {
		return err
	}

	tempo := Map(bannerKV("per_tenant_overrides", perTenant(r.tenants, tempoOverrides)))
	if err := r.write(filepath.Join(values, "tempo-tenant-overrides.yml"), tempoHeader, tempo); err != nil {
		return err
	}

	pyroscope := Map(KV("pyroscope", Map(bannerKV("tenantOverrides", perTenant(r.tenants, pyroscopeOverrides)))))
	if err := r.write(filepath.Join(values, "pyroscope-tenant-overrides.yml"), pyroscopeHeader, pyroscope); err != nil {
		return err
	}

	pairs := []Pair{
		{Key: "__generic_rate_mb__", Value: budget.GenericRateMB, Head: Banner},
		KV("__generic_burst_mb__", budget.GenericBurstMB),
	}
	for _, t := range r.tenants {
		daily := budget.DailyBytes(t.Size)
		pairs = append(pairs, Pair{Key: t.ID, Comment: t.Comment(), Value: Map(
			KV("loki", daily),
			KV("tempo", daily),
			KV("pyroscope", daily),
			KV("mimir", budget.MimirSamplesPerDay[t.Size]),
			KV("storage", budget.StorageBytes(t.Size)),
		)})
	}
	return r.write(filepath.Join(values, "ingestion-daily-budgets.yml"), budgetsHeader, Map(pairs...))
}
