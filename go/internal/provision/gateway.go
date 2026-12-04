package provision

import (
	"fmt"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/repo"

	"go.yaml.in/yaml/v3"

	. "github.com/benascode/o11y-otel-lgtmp/go/internal/yamlx"
)

// GatewaySourceNamespaceAttr is the resource attribute the gateway sets
// from the sending pod's namespace (k8sattributes/source); a client-sent
// value is deleted before.
const GatewaySourceNamespaceAttr = "gateway.source_namespace"

// TrustedNamespace runs the platform's own collectors (the node agent
// fans logs out to many tenants via the tenant_id header) - the only
// source still allowed to choose its tenant.
const TrustedNamespace = "observability"

var (
	tenantIDRe  = regexp.MustCompile(`^[a-z0-9-]+$`)
	namespaceRe = regexp.MustCompile(`^[a-z0-9]([-a-z0-9]*[a-z0-9])?$`)
	portNameRe  = regexp.MustCompile(`^p\d+$`)
	nsPipeRe    = regexp.MustCompile(`^(traces|metrics|logs)/ns-.+$`)
)

const (
	serverVolume = "otel-gateway-server-tls"
	serverMount  = "/etc/otel-gateway-tls/server"
)

func tenantVolume(id string) string { return "tenant-ca-" + id }
func tenantMount(id string) string  { return "/etc/otel-gateway-tls/" + tenantVolume(id) }

// gateway holds the parsed gateway collector manifest.
type gateway struct {
	spec, config, receivers, processors, exporters, pipelines *yaml.Node
}

func loadGateway(doc *yaml.Node) (*gateway, error) {
	g := &gateway{}
	var err error
	if g.spec, err = Path(Root(doc), "spec"); err != nil {
		return nil, err
	}
	if g.config, err = Path(g.spec, "config"); err != nil {
		return nil, err
	}
	for _, p := range []struct {
		dst  **yaml.Node
		keys []string
	}{
		{&g.receivers, []string{"receivers"}},
		{&g.processors, []string{"processors"}},
		{&g.exporters, []string{"exporters"}},
		{&g.pipelines, []string{"service", "pipelines"}},
	} {
		if *p.dst, err = Path(g.config, p.keys...); err != nil {
			return nil, err
		}
	}
	return g, nil
}

func (r *run) writeGateway() error {
	path := filepath.Join(r.root, repo.CollectorGateway, "otel-gateway-collector.yml")
	doc, err := Load(path)
	if err != nil {
		return err
	}
	g, err := loadGateway(doc)
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	steps := []func(*gateway) error{r.gatewayAllowlist, r.gatewayMTLS, r.gatewayNamespaceRouting, r.gatewayRedaction}
	for _, step := range steps {
		if err := step(g); err != nil {
			return fmt.Errorf("%s: %w", path, err)
		}
	}
	return r.write(path, "---\n", Root(doc))
}

// gatewayAllowlist keeps filter/reject_unknown_tenants in sync with the
// onboarded tenants: without it, Mimir/Loki would accept any tenant_id a
// client sets (tenants are created on first write). "anonymous"
// (self-monitoring) is always allowed. Pyroscope bypasses the gateway.
func (r *run) gatewayAllowlist(g *gateway) error {
	allowed := []string{"anonymous"}
	for _, t := range r.tenants {
		allowed = append(allowed, t.ID)
	}
	sort.Strings(allowed)
	allowed = slices.Compact(allowed)
	// Not escaped: OTTL rejects unknown backslash escapes, and tenant IDs
	// contain no regex-special characters - checked instead.
	for _, id := range allowed {
		if !tenantIDRe.MatchString(id) {
			return fmt.Errorf("tenant_id %q has unexpected characters for the gateway's OTTL allowlist", id)
		}
	}
	// attributes, not resource.attributes: attributes/tag_tenant writes
	// each record's own attributes.
	cond := fmt.Sprintf(`attributes["tenant_id"] == nil or not IsMatch(attributes["tenant_id"], "^(%s)$")`, strings.Join(allowed, "|"))
	filter := Get(g.processors, "filter/reject_unknown_tenants")
	for _, p := range [][]string{{"traces", "span"}, {"metrics", "datapoint"}, {"logs", "log_record"}} {
		seq, err := Path(filter, p...)
		if err != nil || seq.Kind != yaml.SequenceNode || len(seq.Content) == 0 {
			return fmt.Errorf("filter/reject_unknown_tenants.%s: expected a non-empty list", strings.Join(p, "."))
		}
		SetString(seq.Content[0], cond)
	}
	r.logf("Gateway: %d allowed tenant_id values, including anonymous", len(allowed))
	return nil
}

func upsertVolume(spec *yaml.Node, name, secret, mount string) {
	volumes, mounts := Get(spec, "volumes"), Get(spec, "volumeMounts")
	found := false
	for _, v := range volumes.Content {
		if Get(v, "name").Value == name {
			SetString(Get(Get(v, "secret"), "secretName"), secret)
			found = true
			break
		}
	}
	if !found {
		volumes.Content = append(volumes.Content, Map(KV("name", name), KV("secret", Map(KV("secretName", secret)))))
	}
	found = false
	for _, m := range mounts.Content {
		if Get(m, "name").Value == name {
			SetString(Get(m, "mountPath"), mount)
			found = true
			break
		}
	}
	if !found {
		mounts.Content = append(mounts.Content, Map(KV("name", name), KV("mountPath", mount), KV("readOnly", true)))
	}
}

// sortServerFirst sorts volume entries by name, the server volume first,
// so the output depends only on the manifests.
func sortServerFirst(seq *yaml.Node) {
	sort.SliceStable(seq.Content, func(i, j int) bool {
		a, b := Get(seq.Content[i], "name").Value, Get(seq.Content[j], "name").Value
		if (a == serverVolume) != (b == serverVolume) {
			return a == serverVolume
		}
		return a < b
	})
}

func filterSeq(seq *yaml.Node, keep func(*yaml.Node) bool) {
	out := seq.Content[:0]
	for _, c := range seq.Content {
		if keep(c) {
			out = append(out, c)
		}
	}
	seq.Content = out
}

func hasPrefix(prefixes ...string) func(string) bool {
	return func(k string) bool {
		for _, p := range prefixes {
			if strings.HasPrefix(k, p) {
				return true
			}
		}
		return false
	}
}

// gatewayMTLS adds one otlp/tenant-<id> receiver per tenant (NFR-04),
// each on its own port and trusting only that tenant's intermediate CA.
// tenant_id is then set by a hardcoded processor in the tenant's own
// pipelines, and per-tenant exporters send a static X-Scope-OrgID - the
// shared exporters' headers_setter reads it from client metadata, which
// these receivers never get. Ports derive from system_id and env, so
// onboarding another tenant never moves an existing one. gRPC only: the
// ingress routes the VM collectors' gRPC (14317) to these ports.
func (r *run) gatewayMTLS(g *gateway) error {
	spec := g.spec
	for _, key := range []string{"volumes", "volumeMounts", "ports"} {
		if Get(spec, key) == nil {
			Set(spec, key, Seq())
		}
	}
	valid := map[string]bool{serverVolume: true}
	for _, t := range r.tenants {
		valid[tenantVolume(t.ID)] = true
	}
	for _, key := range []string{"volumes", "volumeMounts"} {
		filterSeq(Get(spec, key), func(n *yaml.Node) bool { return valid[Get(n, "name").Value] })
	}
	upsertVolume(spec, serverVolume, "otel-gateway-server-cert", serverMount)
	for _, t := range r.tenants {
		// The tenant's intermediate CA Secret, not its client leaf: only
		// the intermediate's tls.crt scopes trust to this tenant.
		upsertVolume(spec, tenantVolume(t.ID), "otlp-intermediate-ca-cert-"+t.ID, tenantMount(t.ID))
	}
	sortServerFirst(Get(spec, "volumes"))
	sortServerFirst(Get(spec, "volumeMounts"))

	// Ports are named "p<port>": Service port names are capped at 15
	// characters, too short for "tenant-<id>-grpc".
	ports := Get(spec, "ports")
	filterSeq(ports, func(n *yaml.Node) bool { return !portNameRe.MatchString(Get(n, "name").Value) })
	owner := map[int]string{}
	for _, t := range r.tenants {
		port, err := t.GRPCPort()
		if err != nil {
			return err
		}
		if o, ok := owner[port]; ok {
			return fmt.Errorf("port %d of %s already used by %s", port, t.ID, o)
		}
		owner[port] = t.ID
		ports.Content = append(ports.Content, Map(KV("name", fmt.Sprintf("p%d", port)), KV("port", port)))
	}

	Delete(g.receivers, hasPrefix("otlp/tenant-"))
	for _, t := range r.tenants {
		port, _ := t.GRPCPort()
		Set(g.receivers, "otlp/tenant-"+t.ID, Map(KV("protocols", Map(KV("grpc", Map(
			KV("endpoint", fmt.Sprintf("0.0.0.0:%d", port)),
			KV("tls", Map(
				KV("cert_file", serverMount+"/tls.crt"),
				KV("key_file", serverMount+"/tls.key"),
				// tls.crt of the tenant's intermediate CA Secret is the
				// trust anchor (its ca.crt is the shared root).
				KV("client_ca_file", tenantMount(t.ID)+"/tls.crt"),
				// F11: cert-manager renews the server cert and the tenant
				// CA in place; re-read them (client_ca_file separately).
				KV("reload_interval", "1h"),
				KV("client_ca_file_reload", true),
			)),
			KV("include_metadata", true),
			// Allow the clients' 30s keepalive pings; gRPC's default
			// enforcement answers them with GOAWAY too_many_pings.
			KV("keepalive", Map(KV("enforcement_policy", Map(KV("min_time", "10s"), KV("permit_without_stream", true))))),
		))))))
	}

	Delete(g.processors, hasPrefix("attributes/tag_tenant_"))
	for _, t := range r.tenants {
		Set(g.processors, "attributes/tag_tenant_"+t.Underscored(), Map(KV("actions", Seq(
			Map(KV("key", "tenant_id"), KV("action", "upsert"), KV("value", t.ID)),
		))))
	}

	Delete(g.exporters, hasPrefix("prometheusremotewrite/tenant-", "otlphttp/loki/tenant-", "otlp/tempo/tenant-"))
	for _, t := range r.tenants {
		headers := func() *yaml.Node { return Map(KV("X-Scope-OrgID", t.ID)) }
		Set(g.exporters, "prometheusremotewrite/tenant-"+t.ID, Map(
			KV("endpoint", "http://mimir-gateway.observability.svc:80/api/v1/push"),
			KV("resource_to_telemetry_conversion", Map(KV("enabled", true))),
			KV("headers", headers()),
		))
		Set(g.exporters, "otlphttp/loki/tenant-"+t.ID, Map(
			KV("logs_endpoint", "http://loki-gateway.observability.svc:80/otlp/v1/logs"),
			KV("headers", headers()),
		))
		Set(g.exporters, "otlp/tempo/tenant-"+t.ID, Map(
			KV("endpoint", "tempo-distributor.observability.svc:4317"),
			KV("tls", Map(KV("insecure", true))),
			KV("headers", headers()),
		))
	}

	// No filter/reject_unknown_tenants here: tenant_id is fixed per
	// receiver, nothing client-supplied is left to check.
	Delete(g.pipelines, hasPrefix("traces/tenant-", "metrics/tenant-", "logs/tenant-"))
	for _, t := range r.tenants {
		tag := "attributes/tag_tenant_" + t.Underscored()
		recv := Strs("otlp/tenant-" + t.ID)
		Set(g.pipelines, "traces/tenant-"+t.ID, Map(
			KV("receivers", recv),
			KV("processors", Strs("memory_limiter", "k8sattributes", "resourcedetection", tag, "batch")),
			KV("exporters", Strs("otlp/tempo/tenant-"+t.ID, "debug")),
		))
		Set(g.pipelines, "metrics/tenant-"+t.ID, Map(
			KV("receivers", Strs("otlp/tenant-"+t.ID)),
			KV("processors", Strs("memory_limiter", "k8sattributes", tag, "transform/strip_high_cardinality_metrics", "batch")),
			KV("exporters", Strs("prometheusremotewrite/tenant-"+t.ID, "debug")),
		))
		Set(g.pipelines, "logs/tenant-"+t.ID, Map(
			KV("receivers", Strs("otlp/tenant-"+t.ID)),
			KV("processors", Strs("memory_limiter", "k8sattributes", "resourcedetection", tag, "batch")),
			KV("exporters", Strs("otlphttp/loki/tenant-"+t.ID, "debug")),
		))
	}
	r.logf("Gateway: %d per-tenant mTLS receivers/pipelines", len(r.tenants))
	return nil
}

// namespaceOwners maps each claimed Kubernetes namespace to its tenant.
func (r *run) namespaceOwners(reserved func(string) bool, what string) (map[string]string, error) {
	owner := map[string]string{}
	for _, t := range r.tenants {
		for _, ns := range t.K8sNamespaces {
			if reserved(ns) {
				return nil, fmt.Errorf("%s: namespace %q is %s", t.ID, ns, what)
			}
			if !namespaceRe.MatchString(ns) {
				return nil, fmt.Errorf("%s: bad namespace %q", t.ID, ns)
			}
			if o, ok := owner[ns]; ok && o != t.ID {
				return nil, fmt.Errorf("namespace %q claimed by both %s and %s", ns, o, t.ID)
			}
			owner[ns] = t.ID
		}
	}
	return owner, nil
}

func sortedKeys(m map[string]string) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

func sortedValues(m map[string]string) []string {
	var vals []string
	for _, v := range m {
		vals = append(vals, v)
	}
	sort.Strings(vals)
	return slices.Compact(vals)
}

// gatewayNamespaceRouting (F03): in-cluster workloads no longer pick
// their own tenant. Each signal's entry pipeline ends in a routing
// connector keyed on the sending pod's namespace:
//   - a namespace from a manifest's k8s_namespaces -> that tenant's
//     branch (hardcoded tenant tag, per-tenant exporters);
//   - TrustedNamespace -> <signal>/trusted, the tenant_id header chain;
//   - anything else -> <signal>/unattributed, dropped.
func (r *run) gatewayNamespaceRouting(g *gateway) error {
	owner, err := r.namespaceOwners(func(ns string) bool { return ns == TrustedNamespace }, "reserved")
	if err != nil {
		return err
	}
	connectors := Get(g.config, "connectors")
	if connectors == nil {
		connectors = Map()
		Set(g.config, "connectors", connectors)
	}
	signals := []struct{ name, exporter, trusted, extra string }{
		{"traces", "otlp/tempo/tenant-", "otlp/tempo", ""},
		{"metrics", "prometheusremotewrite/tenant-", "prometheusremotewrite", "transform/strip_high_cardinality_metrics"},
		{"logs", "otlphttp/loki/tenant-", "otlphttp/loki", ""},
	}
	Delete(g.pipelines, nsPipeRe.MatchString)
	cond := func(ns string) string { return fmt.Sprintf(`attributes["%s"] == "%s"`, GatewaySourceNamespaceAttr, ns) }
	for _, s := range signals {
		connector := "routing/" + s.name
		trusted, unattributed := s.name+"/trusted", s.name+"/unattributed"
		table := Seq(Map(KV("context", "resource"), KV("condition", cond(TrustedNamespace)), KV("pipelines", Strs(trusted))))
		for _, ns := range sortedKeys(owner) {
			table.Content = append(table.Content, Map(KV("context", "resource"), KV("condition", cond(ns)), KV("pipelines", Strs(s.name+"/ns-"+owner[ns]))))
		}
		Set(connectors, connector, Map(KV("default_pipelines", Strs(unattributed)), KV("table", table)))

		entry := Get(g.pipelines, s.name)
		if entry == nil {
			return fmt.Errorf("pipeline %q not found", s.name)
		}
		Set(entry, "exporters", Strs(connector))
		procs := []string{"resource/strip_source_namespace", "attributes/tag_tenant", "filter/reject_unknown_tenants"}
		if s.extra != "" {
			procs = append(procs, s.extra)
		}
		Set(g.pipelines, trusted, Map(
			KV("receivers", Strs(connector)),
			KV("processors", Strs(append(procs, "batch")...)),
			KV("exporters", Strs(s.trusted, "debug")),
		))
		Set(g.pipelines, unattributed, Map(KV("receivers", Strs(connector)), KV("exporters", Strs("nop"))))
		for _, id := range sortedValues(owner) {
			p := []string{"resource/strip_source_namespace", "attributes/tag_tenant_" + strings.ReplaceAll(id, "-", "_")}
			if s.extra != "" {
				p = append(p, s.extra)
			}
			Set(g.pipelines, s.name+"/ns-"+id, Map(
				KV("receivers", Strs(connector)),
				KV("processors", Strs(append(p, "batch")...)),
				KV("exporters", Strs(s.exporter+id, "debug")),
			))
		}
	}
	r.logf("Gateway: %d namespace->tenant routes", len(owner))
	return nil
}
