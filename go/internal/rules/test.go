package rules

import (
	"bytes"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/repo"

	"go.yaml.in/yaml/v3"

	. "github.com/benascode/o11y-otel-lgtmp/go/internal/yamlx"
)

// PromtoolImage is used when no promtool binary is available; keep in
// sync with ci/images/Dockerfile.
const PromtoolImage = "prom/prometheus:v3.16.0@sha256:e04987641b57704f408e31f6373ba4138ecf27cb4a165d24aabb6c38fddd0f06"

// promtool runs promtool with every .yml argument relative to mount.
func promtool(mount string, args ...string) (string, error) {
	var cmd *exec.Cmd
	if p, err := exec.LookPath("promtool"); err == nil {
		full := make([]string, len(args))
		for i, a := range args {
			full[i] = a
			if strings.HasSuffix(a, ".yml") {
				full[i] = filepath.Join(mount, a)
			}
		}
		cmd = exec.Command(p, full...)
	} else {
		full := []string{"run", "--rm", "-v", mount + ":/m:ro", "--entrypoint", "promtool", PromtoolImage}
		for _, a := range args {
			if strings.HasSuffix(a, ".yml") {
				a = "/m/" + a
			}
			full = append(full, a)
		}
		cmd = exec.Command("docker", full...)
	}
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	err := cmd.Run()
	return out.String(), err
}

func isRecordChar(b byte) bool {
	return b == '_' || b == ':' || (b >= 'a' && b <= 'z') || (b >= 'A' && b <= 'Z') || (b >= '0' && b <= '9')
}

// replaceName replaces whole-word occurrences of a recording rule name.
func replaceName(expr, name, repl string) string {
	var b strings.Builder
	for {
		i := strings.Index(expr, name)
		if i < 0 {
			b.WriteString(expr)
			return b.String()
		}
		end := i + len(name)
		whole := (i == 0 || !isRecordChar(expr[i-1])) && (end == len(expr) || !isRecordChar(expr[end]))
		b.WriteString(expr[:i])
		if whole {
			b.WriteString(repl)
		} else {
			b.WriteString(name)
		}
		expr = expr[end:]
	}
}

// calendarTest builds a promtool test file for a tenant's "calendar"
// recording rules at the real dates in tests/calendar-cases.yml:
// promtool unit tests start at the Unix epoch, so each formula is inlined
// with the case's timestamp in place of time() and checked as an
// expression test.
func calendarTest(casesFile string) (*yaml.Node, error) {
	tenantDir := filepath.Dir(filepath.Dir(casesFile))
	type rule struct{ record, expr string }
	var rules []rule
	files, _ := filepath.Glob(filepath.Join(tenantDir, "*.yml"))
	sort.Strings(files)
	for _, f := range files {
		var doc struct {
			Groups []struct {
				Name  string `yaml:"name"`
				Rules []struct {
					Record string `yaml:"record"`
					Expr   string `yaml:"expr"`
				} `yaml:"rules"`
			} `yaml:"groups"`
		}
		data, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		if err := yaml.Unmarshal(data, &doc); err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		for _, g := range doc.Groups {
			if g.Name != "calendar" {
				continue
			}
			rules = rules[:0]
			for _, r := range g.Rules {
				if r.Record == "" {
					return nil, fmt.Errorf("%s: group 'calendar' may only hold recording rules", f)
				}
				rules = append(rules, rule{r.Record, strings.Join(strings.Fields(r.Expr), " ")})
			}
		}
	}
	if len(rules) == 0 {
		return nil, fmt.Errorf("%s: no 'calendar' rule group in %s", casesFile, tenantDir)
	}
	inline := func(expr string, ts int64) string {
		for range 5 {
			for _, r := range rules {
				expr = replaceName(expr, r.record, "("+r.expr+")")
			}
		}
		return strings.ReplaceAll(expr, "time()", fmt.Sprint(ts))
	}

	doc, err := Load(casesFile)
	if err != nil {
		return nil, err
	}
	cases := Get(Root(doc), "cases")
	if cases == nil {
		return nil, fmt.Errorf("%s: no cases", casesFile)
	}
	tests := Seq()
	for _, c := range cases.Content {
		at := Get(c, "at").Value
		t, err := time.Parse(time.RFC3339, at)
		if err != nil {
			return nil, fmt.Errorf("%s: case at %q: %w", casesFile, at, err)
		}
		exprs := Seq()
		for i := 0; i+1 < len(c.Content); i += 2 {
			key, val := c.Content[i].Value, c.Content[i+1]
			if key == "at" {
				continue
			}
			var match *rule
			for j := range rules {
				if parts := strings.Split(rules[j].record, ":"); len(parts) > 1 && parts[1] == key {
					match = &rules[j]
					break
				}
			}
			if match == nil {
				return nil, fmt.Errorf("%s: no calendar rule for %q", casesFile, key)
			}
			exprs.Content = append(exprs.Content, Map(
				KV("expr", inline(match.expr, t.Unix())),
				KV("eval_time", "0m"),
				KV("exp_samples", Seq(Map(KV("labels", "{}"), KV("value", &yaml.Node{Kind: yaml.ScalarNode, Tag: val.Tag, Value: val.Value})))),
			))
		}
		tests.Content = append(tests.Content, Map(KV("name", "calendar at "+at), KV("promql_expr_test", exprs)))
	}
	return Map(KV("rule_files", Seq()), KV("evaluation_interval", "1m"), KV("tests", tests)), nil
}

// Test checks the rules under observability/rules/: promtool check rules on every rule
// file (Mimir's source_tenants field stripped first), promtool test rules
// on observability/rules/<tenant>/tests/*.test.yml, and the calendar cases. It returns
// false if anything failed.
func Test(root string, log io.Writer) (bool, error) {
	rulesDir := filepath.Join(root, repo.Rules)
	tmp, err := os.MkdirTemp("", "o11yctl-rules-")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(tmp)
	// Readable for the promtool container's user.
	if err := os.Chmod(tmp, 0o755); err != nil {
		return false, err
	}
	mirror := filepath.Join(tmp, "rules")
	ruleFiles, _ := filepath.Glob(filepath.Join(rulesDir, "*", "*.yml"))
	testFiles, _ := filepath.Glob(filepath.Join(rulesDir, "*", "tests", "*.yml"))
	sort.Strings(ruleFiles)
	sort.Strings(testFiles)
	var checked []string
	for _, src := range append(append([]string(nil), ruleFiles...), testFiles...) {
		rel, _ := filepath.Rel(rulesDir, src)
		dst := filepath.Join(mirror, rel)
		if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
			return false, err
		}
		for _, d := range []string{filepath.Dir(dst), filepath.Dir(filepath.Dir(dst))} {
			_ = os.Chmod(d, 0o755)
		}
		data, err := os.ReadFile(src)
		if err != nil {
			return false, err
		}
		if filepath.Base(filepath.Dir(src)) != "tests" {
			doc, err := Load(src)
			if err != nil {
				return false, err
			}
			if groups := Get(Root(doc), "groups"); groups != nil {
				for _, g := range groups.Content {
					Delete(g, func(k string) bool { return k == "source_tenants" })
				}
			}
			if data, err = Encode(Root(doc)); err != nil {
				return false, err
			}
			checked = append(checked, filepath.ToSlash(rel))
		}
		if err := os.WriteFile(dst, data, 0o644); err != nil {
			return false, err
		}
	}

	ok := true
	out, err := promtool(mirror, append([]string{"check", "rules"}, checked...)...)
	fmt.Fprintln(log, strings.TrimSpace(out))
	if err != nil {
		ok = false
	}
	tests, _ := filepath.Glob(filepath.Join(mirror, "*", "tests", "*.test.yml"))
	sort.Strings(tests)
	for _, t := range tests {
		rel, _ := filepath.Rel(mirror, t)
		out, err := promtool(mirror, "test", "rules", filepath.ToSlash(rel))
		report(log, filepath.ToSlash(rel), out, err, &ok)
	}
	cases, _ := filepath.Glob(filepath.Join(rulesDir, "*", "tests", "calendar-cases.yml"))
	sort.Strings(cases)
	for _, c := range cases {
		test, err := calendarTest(c)
		if err != nil {
			return false, err
		}
		name := "calendar-" + filepath.Base(filepath.Dir(filepath.Dir(c))) + ".test.yml"
		if err := WriteFile(filepath.Join(tmp, name), "", test); err != nil {
			return false, err
		}
		_ = os.Chmod(filepath.Join(tmp, name), 0o644)
		out, err := promtool(tmp, "test", "rules", name)
		rel, _ := filepath.Rel(rulesDir, c)
		report(log, filepath.ToSlash(rel), out, err, &ok)
	}
	return ok, nil
}

func report(log io.Writer, name, out string, err error, ok *bool) {
	if err == nil {
		fmt.Fprintf(log, "%s: OK\n", name)
		return
	}
	*ok = false
	fmt.Fprintf(log, "%s: FAILED\n%s\n", name, out)
}
