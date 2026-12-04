package provision

import (
	"fmt"
	"slices"
	"strings"

	"go.yaml.in/yaml/v3"

	. "github.com/benascode/o11y-otel-lgtmp/go/internal/yamlx"
)

// RedactionRule is one masking rule: an RE2 regex and its replacement
// ("$1"/"$2" keep a captured prefix such as "Bearer ").
type RedactionRule struct {
	Name, Regex, Replacement string
}

// RedactionBase is the masking catalog (G02, FR-05) the gateway applies
// to every tenant's logs and traces before storage. Credit cards are
// matched by IIN prefix and length only - OTTL cannot run a Luhn check.
// Metrics are not masked: their attributes are labels, which the
// cardinality rule keeps free of identifiers.
var RedactionBase = []RedactionRule{
	{"email", `[A-Za-z0-9._%+-]+@[A-Za-z0-9.-]+\.[A-Za-z]{2,}`, "<redacted:email>"},
	{"iban", `\b[A-Z]{2}[0-9]{2}(?: ?[A-Z0-9]{4}){3,7}(?: ?[A-Z0-9]{1,3})?\b`, "<redacted:iban>"},
	{"ahv", `\b756\.?[0-9]{4}\.?[0-9]{4}\.?[0-9]{2}\b`, "<redacted:ahv>"},
	{"card", `\b(?:4[0-9]{3}|5[1-5][0-9]{2}|2[2-7][0-9]{2})(?:[ -]?[0-9]{4}){3}\b`, "<redacted:card>"},
	{"card-amex", `\b3[47][0-9]{2}[ -]?[0-9]{6}[ -]?[0-9]{5}\b`, "<redacted:card>"},
	{"bearer", `(?i)(bearer\s+)[A-Za-z0-9._~+/=-]{8,}`, "$1<redacted:token>"},
	{"url-credentials", `(://[^:/\s@]+:)[^@/\s]+@`, "$1<redacted>@"},
	{"secret-assignment", `(?i)\b(password|passwd|pwd|secret|api[_-]?key|access[_-]?token|token)("?\s*[:=]\s*"?)[^"\s,;&]+`, "$1$2<redacted>"},
}

// RedactionSensitiveKeys matches attribute (and structured log body)
// keys whose name marks them as a credential; they are deleted outright.
// cvv/cvc/card_number: the Astronomy Shop's emitRawPii flag writes them
// into spans.
const RedactionSensitiveKeys = `(?i)(^|[._-])(password|passwd|pwd|secret|client[_-]?secret|api[_-]?key|apikey|` +
	`access[_-]?token|refresh[_-]?token|token|authorization|cookie|set[_-]?cookie|cvv|cvc|card[_-]?number)$`

// RedactionProcessor is the gateway processor's name.
const RedactionProcessor = "transform/redact"

// ottlString quotes s as an OTTL string literal; "$" is doubled because
// the collector expands ${...} in its configuration first.
func ottlString(s string) string {
	s = strings.ReplaceAll(s, `\`, `\\`)
	s = strings.ReplaceAll(s, `"`, `\"`)
	return `"` + strings.ReplaceAll(s, "$", "$$") + `"`
}

// redactionStatements applies rules to log bodies (kind "body": string
// bodies and the top-level values of map bodies) or to attribute maps.
// Values nested deeper are not reached - OTTL's replace functions do not
// recurse.
func redactionStatements(rules []RedactionRule, kind, condition string) []string {
	where := func(conds ...string) string {
		var parts []string
		for _, c := range append(conds, condition) {
			if c != "" {
				parts = append(parts, c)
			}
		}
		return strings.Join(parts, " and ")
	}
	var out []string
	for _, rule := range rules {
		pattern, repl := ottlString(rule.Regex), ottlString(rule.Replacement)
		if kind == "body" {
			out = append(out,
				fmt.Sprintf("replace_pattern(body, %s, %s) where %s", pattern, repl, where("IsString(body)")),
				fmt.Sprintf(`replace_all_patterns(body, "value", %s, %s) where %s`, pattern, repl, where("IsMap(body)")))
			continue
		}
		stmt := fmt.Sprintf(`replace_all_patterns(attributes, "value", %s, %s)`, pattern, repl)
		if condition != "" {
			stmt += " where " + condition
		}
		out = append(out, stmt)
	}
	return out
}

func sensitiveKeyStatements(kind string) []string {
	keys := ottlString(RedactionSensitiveKeys)
	if kind == "body" {
		return []string{fmt.Sprintf("delete_matching_keys(body, %s) where IsMap(body)", keys)}
	}
	return []string{fmt.Sprintf("delete_matching_keys(attributes, %s)", keys)}
}

// RedactionProcessorConfig builds transform/redact: the base catalog for
// everyone plus each tenant's own patterns, scoped by the tenant_id
// record attribute every pipeline sets before this processor.
func RedactionProcessorConfig(tenants []Tenant) *yaml.Node {
	logs := append(append(sensitiveKeyStatements("body"), sensitiveKeyStatements("attributes")...),
		append(redactionStatements(RedactionBase, "body", ""), redactionStatements(RedactionBase, "attributes", "")...)...)
	spans := append(sensitiveKeyStatements("attributes"), redactionStatements(RedactionBase, "attributes", "")...)
	events := append([]string(nil), spans...)
	for _, t := range tenants {
		if len(t.RedactionPatterns) == 0 {
			continue
		}
		var rules []RedactionRule
		for _, p := range t.RedactionPatterns {
			rules = append(rules, RedactionRule{p.Name, p.Regex, "<redacted:" + p.Name + ">"})
		}
		cond := fmt.Sprintf(`attributes["tenant_id"] == "%s"`, t.ID)
		logs = append(logs, redactionStatements(rules, "body", cond)...)
		logs = append(logs, redactionStatements(rules, "attributes", cond)...)
		spans = append(spans, redactionStatements(rules, "attributes", cond)...)
		// Span events carry no tenant_id of their own - their span does.
		events = append(events, redactionStatements(rules, "attributes", fmt.Sprintf(`span.attributes["tenant_id"] == "%s"`, t.ID))...)
	}
	return Map(
		KV("error_mode", "ignore"),
		KV("log_statements", Seq(Map(KV("context", "log"), KV("statements", Strs(logs...))))),
		KV("trace_statements", Seq(
			Map(KV("context", "span"), KV("statements", Strs(spans...))),
			Map(KV("context", "spanevent"), KV("statements", Strs(events...))),
		)),
	)
}

// gatewayRedaction writes transform/redact and inserts it right before
// "batch" in every traces/ and logs/ pipeline. Runs after the other
// gateway steps created their pipelines.
func (r *run) gatewayRedaction(g *gateway) error {
	Set(g.processors, RedactionProcessor, RedactionProcessorConfig(r.tenants))
	count := 0
	for i := 0; i+1 < len(g.pipelines.Content); i += 2 {
		name, pipeline := g.pipelines.Content[i].Value, g.pipelines.Content[i+1]
		procs := Get(pipeline, "processors")
		if procs == nil || !strings.HasPrefix(name, "traces/") && !strings.HasPrefix(name, "logs/") {
			continue
		}
		// Pipelines without batch are left exactly as they are (an
		// existing redaction step there stays).
		if !slices.ContainsFunc(procs.Content, func(n *yaml.Node) bool { return n.Value == "batch" }) {
			continue
		}
		filterSeq(procs, func(n *yaml.Node) bool { return n.Value != RedactionProcessor })
		batch := slices.IndexFunc(procs.Content, func(n *yaml.Node) bool { return n.Value == "batch" })
		procs.Content = append(procs.Content[:batch], append([]*yaml.Node{Str(RedactionProcessor)}, procs.Content[batch:]...)...)
		count++
	}
	r.logf("Gateway: redaction in %d pipelines", count)
	return nil
}
