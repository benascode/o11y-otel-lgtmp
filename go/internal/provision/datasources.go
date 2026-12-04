package provision

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/repo"

	"go.yaml.in/yaml/v3"

	. "github.com/benascode/o11y-otel-lgtmp/go/internal/yamlx"
)

// Cross-signal links between one tenant's own four datasources
// (FR-01/FR-04/FR-15), always within the same tenant. "$$" is Grafana
// provisioning's escape for a literal "$" (provisioning files expand
// $VAR from the environment). Label names: Loki stream label
// service_name plus structured metadata trace_id, span-metrics label
// service, Tempo exemplar label traceID.

func tempoCorrelation(id string) []Pair {
	return []Pair{
		KV("tracesToLogsV2", Map(
			KV("datasourceUid", "loki-"+id),
			KV("spanStartTimeShift", "-5m"),
			KV("spanEndTimeShift", "5m"),
			KV("tags", Seq(Map(KV("key", "service.name"), KV("value", "service_name")))),
			KV("customQuery", true),
			KV("query", `{$${__tags}} | trace_id="$${__trace.traceId}"`),
		)),
		KV("tracesToMetrics", Map(
			KV("datasourceUid", "mimir-"+id),
			KV("spanStartTimeShift", "-5m"),
			KV("spanEndTimeShift", "5m"),
			KV("tags", Seq(Map(KV("key", "service.name"), KV("value", "service")))),
			KV("queries", Seq(
				Map(KV("name", "Request rate"), KV("query", "sum(rate(traces_spanmetrics_calls_total{$$__tags}[5m]))")),
				Map(KV("name", "Error rate"), KV("query", `sum(rate(traces_spanmetrics_calls_total{$$__tags, status_code="STATUS_CODE_ERROR"}[5m]))`)),
				Map(KV("name", "p95 latency"), KV("query", "histogram_quantile(0.95, sum by (le) (rate(traces_spanmetrics_latency_bucket{$$__tags}[5m])))")),
			)),
		)),
		KV("tracesToProfiles", Map(
			KV("datasourceUid", "pyroscope-"+id),
			KV("tags", Seq(Map(KV("key", "service.name"), KV("value", "service_name")))),
			KV("profileTypeId", "process_cpu:cpu:nanoseconds:cpu:nanoseconds"),
		)),
		KV("serviceMap", Map(KV("datasourceUid", "mimir-"+id))),
		KV("nodeGraph", Map(KV("enabled", true))),
		KV("lokiSearch", Map(KV("datasourceUid", "loki-"+id))),
	}
}

func lokiCorrelation(id string) []Pair {
	return []Pair{KV("derivedFields", Seq(Map(
		KV("name", "TraceID"),
		KV("matcherType", "label"),
		KV("matcherRegex", "trace_id"),
		KV("url", "$${__value.raw}"),
		KV("urlDisplayLabel", "View trace"),
		KV("datasourceUid", "tempo-"+id),
	)))}
}

func mimirCorrelation(id string) []Pair {
	return []Pair{KV("exemplarTraceIdDestinations", Seq(
		Map(KV("name", "traceID"), KV("datasourceUid", "tempo-"+id)),
		Map(KV("name", "trace_id"), KV("datasourceUid", "tempo-"+id)),
	))}
}

func configMap(id string, inner *yaml.Node) (*yaml.Node, error) {
	data, err := Encode(inner)
	if err != nil {
		return nil, err
	}
	return Map(
		KV("apiVersion", "v1"),
		KV("kind", "ConfigMap"),
		KV("metadata", Map(
			KV("name", "grafana-datasource-"+id),
			KV("namespace", "observability"),
			KV("labels", Map(KV("grafana_datasource", "1"))),
		)),
		KV("data", Map(KV(id+".yaml", Literal(string(data))))),
	), nil
}

// datasourceConfigMap renders the tenant's Mimir/Loki/Tempo/Pyroscope
// datasources. The uid is deterministic (<signal>-<tenant_id>) so alert
// rules can reference it. manageAlerts is off for Mimir and Loki: their
// rulers are scaled to 0 (Grafana evaluates the alert rules), so the
// Alerting page would only show fetch errors.
func datasourceConfigMap(id string) (*yaml.Node, error) {
	type ds struct {
		name, typ, prefix, url string
		extra                  []Pair
	}
	list := []ds{
		{"Mimir-" + id, "prometheus", "mimir", "http://mimir-gateway.observability.svc:80/prometheus", append([]Pair{KV("manageAlerts", false)}, mimirCorrelation(id)...)},
		{"Loki-" + id, "loki", "loki", "http://loki-gateway.observability.svc:80/", append([]Pair{KV("manageAlerts", false)}, lokiCorrelation(id)...)},
		{"Tempo-" + id, "tempo", "tempo", "http://tempo-query-frontend.observability.svc:3200", tempoCorrelation(id)},
		{"Pyroscope-" + id, "grafana-pyroscope-datasource", "pyroscope", "http://pyroscope-query-frontend.observability.svc:4040", nil},
	}
	entries := Seq()
	for _, d := range list {
		jsonData := append([]Pair{KV("httpHeaderName1", "X-Scope-OrgID")}, d.extra...)
		entries.Content = append(entries.Content, Map(
			KV("name", d.name),
			KV("type", d.typ),
			KV("uid", d.prefix+"-"+id),
			KV("url", d.url),
			KV("access", "proxy"),
			KV("jsonData", Map(jsonData...)),
			KV("secureJsonData", Map(KV("httpHeaderValue1", id))),
		))
	}
	return configMap(id, Map(KV("apiVersion", 1), KV("datasources", entries)))
}

// tombstoneConfigMap replaces an offboarded tenant's datasources.
// Grafana's datasource provisioning only adds and updates - removing the
// file leaves the datasources in Grafana's database, read-only. Only an
// explicit deleteDatasources entry removes them, so the file stays,
// rewritten to this tombstone (harmless once the datasources are gone).
func tombstoneConfigMap(id string) (*yaml.Node, error) {
	entries := Seq()
	for _, s := range []string{"Mimir", "Loki", "Tempo", "Pyroscope"} {
		entries.Content = append(entries.Content, Map(KV("name", s+"-"+id), KV("orgId", 1)))
	}
	return configMap(id, Map(KV("apiVersion", 1), KV("deleteDatasources", entries)))
}

// writeDatasources gives every tenant its own datasource quartet, pinned
// to it via X-Scope-OrgID - one ConfigMap per tenant in observability/datasources/,
// picked up by Grafana's datasource sidecar. File names are
// <system_id>-<slug>-<env>.yml; the tenant is read back from
// metadata.name, never from the file name. An offboarded tenant's file
// becomes a tombstone in place; a file under an outdated name (system
// re-onboarded under a new name) is removed.
func (r *run) writeDatasources() error {
	dir := filepath.Join(r.root, repo.Datasources)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	current := map[string]string{} // tenant ID -> file name
	for _, t := range r.tenants {
		current[t.ID] = fmt.Sprintf("%s-%s-%s.yml", t.SystemID, Slugify(t.Name), t.Env)
	}

	existing, err := filepath.Glob(filepath.Join(dir, "*.yml"))
	if err != nil {
		return err
	}
	tombstones := 0
	for _, path := range existing {
		doc, err := Load(path)
		if err != nil {
			return err
		}
		name, err := Path(Root(doc), "metadata", "name")
		if err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
		id := strings.TrimPrefix(name.Value, "grafana-datasource-")
		if file, ok := current[id]; ok {
			if filepath.Base(path) != file {
				if err := r.remove(path); err != nil {
					return err
				}
			}
			continue
		}
		cm, err := tombstoneConfigMap(id)
		if err != nil {
			return err
		}
		header := fmt.Sprintf("---\n# %s\n# %s is no longer onboarded - this ConfigMap is a permanent\n"+
			"# tombstone (deleteDatasources), not a stale leftover: Grafana keeps\n"+
			"# provisioned datasources whose file is removed.\n", Banner, id)
		if err := r.write(path, header, cm); err != nil {
			return err
		}
		tombstones++
	}

	ids := make([]string, 0, len(current))
	for id := range current {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		cm, err := datasourceConfigMap(id)
		if err != nil {
			return err
		}
		if err := r.write(filepath.Join(dir, current[id]), "---\n# "+Banner+"\n", cm); err != nil {
			return err
		}
	}
	r.logf("Updated %s (%d per-tenant datasource ConfigMaps, %d offboarded-tenant tombstones)", r.rel(dir), len(ids), tombstones)
	return nil
}
