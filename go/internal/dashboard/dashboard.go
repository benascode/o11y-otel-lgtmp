// Package dashboard renders a per-system Grafana dashboard from one of the
// templates in observability/dashboards/templates/ and an onboarding manifest.
//
// One file per system, observability/dashboards/<system_id>-<slug>.json. The dashboard
// carries an "env" variable (the manifest's environments) that switches
// the datasources every panel queries ("Mimir-<system_id>-${env}"), so
// environment is not a folder level - Grafana's file provisioning only
// handles one folder level reliably (grafana/grafana#107158).
package dashboard

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/budget"
	"github.com/benascode/o11y-otel-lgtmp/go/internal/manifest"
)

// DefaultTemplate is used when a manifest names no template.
const DefaultTemplate = "applications/k8s-app.template.json"

// FileName returns the dashboard file name of a system.
func FileName(systemID, slug string) string { return systemID + "-" + slug + ".json" }

// envOptions builds the "env" variable's options ("PROD : prod,AT : at"),
// prod first because it is the usual demo default.
func envOptions(m manifest.Manifest) string {
	envs := make([]string, 0, len(m.Environments))
	for _, e := range m.Environments {
		envs = append(envs, e.Env)
	}
	sort.SliceStable(envs, func(i, j int) bool {
		if (envs[i] == "prod") != (envs[j] == "prod") {
			return envs[i] == "prod"
		}
		return envs[i] < envs[j]
	})
	opts := make([]string, 0, len(envs))
	for _, e := range envs {
		opts = append(opts, strings.ToUpper(e)+" : "+e)
	}
	return strings.Join(opts, ",")
}

func budgetTable(m manifest.Manifest) string {
	lines := make([]string, 0, len(m.Environments))
	for _, e := range m.Environments {
		daily := budget.GBPerDay[e.Size]
		days := budget.RetentionDays[e.Env]
		lines = append(lines, fmt.Sprintf("**%s**: %d GB total (%d GB/day x %d days retention, size `%s`)",
			strings.ToUpper(e.Env), daily*int64(days), daily, days, e.Size))
	}
	return strings.Join(lines, "\n\n")
}

// Substitutions returns the template placeholders for a manifest.
func Substitutions(m manifest.Manifest) [][2]string {
	id := m.SystemID
	return [][2]string{
		{"__SYSTEM_ID__", id},
		{"__SYSTEM_NAME__", m.Name},
		{"__SYSTEM_TYPE__", m.Type},
		// ${env} stays a template literal: Grafana resolves it against
		// the dashboard's own variable.
		{"__TENANT_ID__", id + "-${env}"},
		{"__OWNER_TEAM__", m.Owner.Team},
		{"__OWNER_CONTACT__", m.Owner.Contact},
		{"__DATASOURCE_MIMIR__", "Mimir-" + id + "-${env}"},
		{"__DATASOURCE_LOKI__", "Loki-" + id + "-${env}"},
		{"__DATASOURCE_TEMPO__", "Tempo-" + id + "-${env}"},
		{"__ENV_OPTIONS__", envOptions(m)},
		{"__BUDGET_TABLE__", budgetTable(m)},
		{"__DEMO_NARRATIVE__", m.DemoNarrative},
	}
}

// TemplatePath resolves the manifest's dashboard_template inside
// templatesDir. The value comes from a self-service request, so it must
// not leave the template catalog.
func TemplatePath(templatesDir string, m manifest.Manifest) (string, error) {
	name := m.DashboardTemplate
	if name == "" {
		name = DefaultTemplate
	}
	base, err := filepath.Abs(templatesDir)
	if err == nil {
		base, err = filepath.EvalSymlinks(base)
	}
	if err != nil {
		return "", err
	}
	// Containment is checked on the resolved path: a symlink in the
	// catalog must not lead outside it.
	p, err := filepath.EvalSymlinks(filepath.Join(base, name))
	if err != nil {
		return "", fmt.Errorf("dashboard_template %q is not a template under %s", m.DashboardTemplate, templatesDir)
	}
	rel, err := filepath.Rel(base, p)
	info, statErr := os.Stat(p)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(name) || statErr != nil || !info.Mode().IsRegular() {
		return "", fmt.Errorf("dashboard_template %q is not a template under %s", m.DashboardTemplate, templatesDir)
	}
	return p, nil
}

// Render substitutes the placeholders inside the template's parsed JSON
// strings (keys included) - not in the raw text, so a quote in a manifest
// value cannot break or inject JSON (F19) - and returns the dashboard
// formatted like the committed files (2-space indent, ASCII only).
func Render(template []byte, subs [][2]string) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(template))
	dec.UseNumber()
	var buf bytes.Buffer
	if err := copyValue(dec, &buf, subs, 0); err != nil {
		return nil, err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return nil, errors.New("trailing data after the template's JSON value")
	}
	buf.WriteByte('\n')
	return buf.Bytes(), nil
}

func substitute(s string, subs [][2]string) string {
	for _, kv := range subs {
		s = strings.ReplaceAll(s, kv[0], kv[1])
	}
	return s
}

func newline(buf *bytes.Buffer, depth int) {
	buf.WriteByte('\n')
	buf.WriteString(strings.Repeat("  ", depth))
}

func copyValue(dec *json.Decoder, buf *bytes.Buffer, subs [][2]string, depth int) error {
	tok, err := dec.Token()
	if err != nil {
		return err
	}
	switch t := tok.(type) {
	case json.Delim:
		closing := map[json.Delim]byte{'{': '}', '[': ']'}[t]
		buf.WriteByte(byte(t))
		n := 0
		for dec.More() {
			if n > 0 {
				buf.WriteByte(',')
			}
			newline(buf, depth+1)
			if t == '{' {
				k, err := dec.Token()
				if err != nil {
					return err
				}
				writeString(buf, substitute(k.(string), subs))
				buf.WriteString(": ")
			}
			if err := copyValue(dec, buf, subs, depth+1); err != nil {
				return err
			}
			n++
		}
		if _, err := dec.Token(); err != nil {
			return err
		}
		if n > 0 {
			newline(buf, depth)
		}
		buf.WriteByte(closing)
	case string:
		writeString(buf, substitute(t, subs))
	case json.Number:
		buf.WriteString(pyNumber(t))
	case bool:
		buf.WriteString(strconv.FormatBool(t))
	case nil:
		buf.WriteString("null")
	}
	return nil
}

// pyNumber formats a number like Python's json module: integers as
// written, floats in their shortest repr ("1.0", "1e-05").
func pyNumber(n json.Number) string {
	s := n.String()
	if !strings.ContainsAny(s, ".eE") {
		return s
	}
	f, err := n.Float64()
	if err != nil || math.IsInf(f, 0) {
		return s
	}
	if f == 0 {
		if math.Signbit(f) {
			return "-0.0"
		}
		return "0.0"
	}
	exp := int(math.Floor(math.Log10(math.Abs(f))))
	// Correct rounding at decade boundaries via the 'e' form.
	if e := strconv.FormatFloat(f, 'e', -1, 64); strings.Contains(e, "e") {
		exp, _ = strconv.Atoi(e[strings.Index(e, "e")+1:])
	}
	if exp < -4 || exp >= 16 {
		return strconv.FormatFloat(f, 'e', -1, 64)
	}
	out := strconv.FormatFloat(f, 'f', -1, 64)
	if !strings.Contains(out, ".") {
		out += ".0"
	}
	return out
}

// writeString writes s as a JSON string with Python's default escaping
// (ensure_ascii: everything outside ASCII as \uXXXX).
func writeString(buf *bytes.Buffer, s string) {
	buf.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"':
			buf.WriteString(`\"`)
		case r == '\\':
			buf.WriteString(`\\`)
		case r == '\n':
			buf.WriteString(`\n`)
		case r == '\r':
			buf.WriteString(`\r`)
		case r == '\t':
			buf.WriteString(`\t`)
		case r == '\b':
			buf.WriteString(`\b`)
		case r == '\f':
			buf.WriteString(`\f`)
		case r < 0x20 || (r > 0x7f && r < 0x10000):
			fmt.Fprintf(buf, `\u%04x`, r)
		case r >= 0x10000:
			r1, r2 := utf16.EncodeRune(r)
			fmt.Fprintf(buf, `\u%04x\u%04x`, r1, r2)
		default:
			buf.WriteRune(r)
		}
	}
	buf.WriteByte('"')
}

// Write renders the dashboard of one manifest into outDir and returns
// the written path.
func Write(templatesDir, outDir string, m manifest.Manifest, slug string) (string, error) {
	tpl, err := TemplatePath(templatesDir, m)
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(tpl)
	if err != nil {
		return "", err
	}
	out, err := Render(data, Substitutions(m))
	if err != nil {
		return "", fmt.Errorf("%s: %w", tpl, err)
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return "", err
	}
	path := filepath.Join(outDir, FileName(m.SystemID, slug))
	return path, os.WriteFile(path, out, 0o644)
}
