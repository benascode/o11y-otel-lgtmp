package provision

import (
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/repo"

	. "github.com/benascode/o11y-otel-lgtmp/go/internal/yamlx"
)

// AgentPlatformNamespaces are the AKS namespaces whose container logs
// belong to the platform tenant 4087 (F20). Every other namespace must be
// claimed by a manifest's k8s_namespaces, otherwise its logs are dropped.
// Keep in sync with observability/manifests/schema.json (k8s_namespaces "not" enum).
var AgentPlatformNamespaces = []string{
	"calico-system",
	"cert-manager",
	"default",
	"envoy-gateway-system",
	"kube-node-lease",
	"kube-public",
	"kube-system",
	"linkerd",
	"linkerd-viz",
	"observability",
	"openclaw",
	"opentelemetry-operator-system",
	"tigera-operator",
}

// writeAgentLogRouting generates the container log routing of the 4087
// node agent from the manifests' k8s_namespaces (F20):
//   - a tenant namespace -> logs/ns-<tenant_id> (static tenant_id header);
//   - platform namespaces and node logs without a namespace -> logs/platform;
//   - anything else -> logs/unattributed (dropped, visible as
//     otelcol_exporter_sent_log_records{exporter="nop"}).
func (r *run) writeAgentLogRouting() error {
	path := filepath.Join(r.root, repo.Instrumentation, "platforms", "4087-container-platform", "config.yml")
	doc, err := Load(path)
	if err != nil {
		return err
	}
	config, err := Path(Root(doc), "spec", "config")
	if err != nil {
		return fmt.Errorf("%s: %w", path, err)
	}
	exporters, err1 := Path(config, "exporters")
	pipelines, err2 := Path(config, "service", "pipelines")
	connectors, err3 := Path(config, "connectors")
	if err1 != nil || err2 != nil || err3 != nil {
		return fmt.Errorf("%s: missing exporters, connectors or service.pipelines", path)
	}

	owner, err := r.namespaceOwners(func(ns string) bool { return slices.Contains(AgentPlatformNamespaces, ns) }, "a platform namespace")
	if err != nil {
		return err
	}
	cond := func(ns string) string { return fmt.Sprintf(`attributes["k8s.namespace.name"] == "%s"`, ns) }
	route := func(condition, pipeline string) any {
		return Map(KV("context", "resource"), KV("condition", condition), KV("pipelines", Strs(pipeline)))
	}
	table := Seq(route(`attributes["k8s.namespace.name"] == nil`, "logs/platform"))
	for _, ns := range AgentPlatformNamespaces {
		table.Content = append(table.Content, Node(route(cond(ns), "logs/platform")))
	}
	for _, ns := range sortedKeys(owner) {
		table.Content = append(table.Content, Node(route(cond(ns), "logs/ns-"+owner[ns])))
	}
	Set(connectors, "routing/logs", Map(
		KV("default_pipelines", Strs("logs/unattributed")),
		KV("error_mode", "ignore"),
		KV("table", table),
	))

	Delete(exporters, hasPrefix("otlp/gateway-"))
	Set(exporters, "nop", EmptyMap())
	Delete(pipelines, func(k string) bool { return strings.HasPrefix(k, "logs/") && k != "logs/platform" })
	Set(pipelines, "logs/unattributed", Map(KV("receivers", Strs("routing/logs")), KV("exporters", Strs("nop"))))
	for _, id := range sortedValues(owner) {
		Set(exporters, "otlp/gateway-"+id, Map(
			KV("endpoint", "otel-gateway-collector.observability.svc:4317"),
			KV("tls", Map(KV("insecure", true))),
			KV("headers", Map(KV("tenant_id", id))),
		))
		Set(pipelines, "logs/ns-"+id, Map(KV("receivers", Strs("routing/logs")), KV("exporters", Strs("otlp/gateway-"+id))))
	}
	r.logf("Agent: %d tenant namespaces, %d platform namespaces", len(owner), len(AgentPlatformNamespaces))
	return r.write(path, "---\n", Root(doc))
}
