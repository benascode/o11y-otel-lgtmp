package rules

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/repo"

	"go.yaml.in/yaml/v3"

	. "github.com/benascode/o11y-otel-lgtmp/go/internal/yamlx"
)

// Namespace is the ruler namespace all repository rules go to; rule
// groups created by hand in Grafana (other namespaces) are never touched.
const Namespace = "repo"

type syncer struct {
	base   string
	client *http.Client
	ctx    context.Context
}

func (s *syncer) do(method, u, tenant string, body []byte) (int, []byte, error) {
	req, err := http.NewRequestWithContext(s.ctx, method, u, bytes.NewReader(body))
	if err != nil {
		return 0, nil, err
	}
	req.Header.Set("Content-Type", "application/yaml")
	if tenant != "" {
		req.Header.Set("X-Scope-OrgID", tenant)
	}
	resp, err := s.client.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	// The ruler listing holds every tenant's rules: read it whole, and
	// fail rather than work with a truncated one.
	const limit = 256 << 20
	data, err := io.ReadAll(io.LimitReader(resp.Body, limit+1))
	if err == nil && len(data) > limit {
		err = fmt.Errorf("%s %s: response larger than %d bytes", method, u, limit)
	}
	return resp.StatusCode, data, err
}

func trim(b []byte, n int) string {
	if len(b) > n {
		b = b[:n]
	}
	return fmt.Sprintf("%q", b)
}

type group struct {
	name string
	node *yaml.Node
}

// desired reads {tenant: groups} from observability/rules/<tenant>/*.yml.
func desired(rulesDir string) (map[string][]group, []string, error) {
	entries, err := os.ReadDir(rulesDir)
	if err != nil {
		return nil, nil, err
	}
	out := map[string][]group{}
	var tenants []string
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		tenant := e.Name()
		tenants = append(tenants, tenant)
		// ReadDir, not Glob: an unreadable folder must fail the sync,
		// not look empty and delete the tenant's live groups.
		dirEntries, err := os.ReadDir(filepath.Join(rulesDir, tenant))
		if err != nil {
			return nil, nil, err
		}
		var files []string
		for _, d := range dirEntries {
			if d.IsDir() {
				continue
			}
			// .yml only: a skipped .yaml file would delete its live groups.
			if strings.HasSuffix(d.Name(), ".yaml") {
				return nil, nil, fmt.Errorf("%s: rename to .yml (the repository uses .yml only)", filepath.Join(rulesDir, tenant, d.Name()))
			}
			if strings.HasSuffix(d.Name(), ".yml") {
				files = append(files, filepath.Join(rulesDir, tenant, d.Name()))
			}
		}
		sort.Strings(files)
		seen := map[string]bool{}
		out[tenant] = []group{}
		for _, f := range files {
			// Duplicate keys (a second "groups") must not slip through.
			if data, err := os.ReadFile(f); err != nil {
				return nil, nil, err
			} else if err := yaml.Unmarshal(data, new(map[string]any)); err != nil {
				return nil, nil, fmt.Errorf("%s: %w", f, err)
			}
			doc, err := Load(f)
			if err != nil {
				return nil, nil, err
			}
			// Fail before any request: a broken file must never look
			// like "no groups" and delete the live ones.
			groups := Get(Root(doc), "groups")
			if groups == nil || groups.Kind != yaml.SequenceNode {
				return nil, nil, fmt.Errorf("%s: no 'groups' list", f)
			}
			for _, g := range groups.Content {
				n := Get(g, "name")
				if n == nil || n.Value == "" {
					return nil, nil, fmt.Errorf("%s: rule group without a name", f)
				}
				name := n.Value
				if seen[name] {
					return nil, nil, fmt.Errorf("%s: rule group %q defined twice", tenant, name)
				}
				seen[name] = true
				out[tenant] = append(out[tenant], group{name, g})
			}
		}
	}
	sort.Strings(tenants)
	return out, tenants, nil
}

// Sync uploads observability/rules/<tenant>/*.yml into the Mimir ruler at base (one
// namespace "repo" per tenant): every group is created or replaced,
// groups no longer in the files are deleted, and tenants without a rules
// folder lose their "repo" namespace. It talks to the ruler directly (the
// Mimir gateway does not route the admin listing); in CI through a
// port-forward. Returns the number of failed requests.
func Sync(ctx context.Context, root, base string, dryRun bool, log, errLog io.Writer) (int, error) {
	s := &syncer{base: strings.TrimRight(base, "/"), client: &http.Client{Timeout: 30 * time.Second}, ctx: ctx}
	want, tenants, err := desired(filepath.Join(root, repo.Rules))
	if err != nil {
		return 0, err
	}
	status, body, err := s.do(http.MethodGet, s.base+"/ruler/rule_groups", "", nil)
	if err != nil {
		return 0, err
	}
	if status != http.StatusOK {
		return 0, fmt.Errorf("GET /ruler/rule_groups: HTTP %d: %s", status, trim(body, 300))
	}
	var listing map[string]map[string][]struct {
		Name string `yaml:"name"`
	}
	if err := yaml.Unmarshal(body, &listing); err != nil {
		return 0, fmt.Errorf("GET /ruler/rule_groups: %w", err)
	}
	current := map[string]map[string]bool{}
	for tenant, namespaces := range listing {
		if gs, ok := namespaces[Namespace]; ok {
			current[tenant] = map[string]bool{}
			for _, g := range gs {
				current[tenant][g.Name] = true
			}
		}
	}

	nsURL := s.base + "/prometheus/config/v1/rules/" + Namespace
	errs := 0
	check := func(status int, body []byte, err error, ok ...int) {
		if err != nil {
			fmt.Fprintf(errLog, "  ERROR %v\n", err)
			errs++
			return
		}
		for _, o := range ok {
			if status == o {
				return
			}
		}
		fmt.Fprintf(errLog, "  ERROR HTTP %d: %s\n", status, trim(body, 500))
		errs++
	}
	total := 0
	for _, tenant := range tenants {
		for _, g := range want[tenant] {
			total++
			fmt.Fprintf(log, "%s: upsert %s\n", tenant, g.name)
			if dryRun {
				continue
			}
			data, err := Encode(g.node)
			if err != nil {
				return errs, err
			}
			st, b, err := s.do(http.MethodPost, nsURL, tenant, data)
			check(st, b, err, http.StatusOK, http.StatusAccepted)
		}
	}
	// Deletes only after every upsert succeeded: a rejected replacement
	// (e.g. a renamed group) must not cost the working old group.
	if errs > 0 {
		fmt.Fprintf(errLog, "%d upsert(s) failed - no group or namespace deleted this run\n", errs)
		return errs, nil
	}
	for _, tenant := range tenants {
		names := map[string]bool{}
		for _, g := range want[tenant] {
			names[g.name] = true
		}
		var stale []string
		for name := range current[tenant] {
			if !names[name] {
				stale = append(stale, name)
			}
		}
		sort.Strings(stale)
		for _, name := range stale {
			fmt.Fprintf(log, "%s: delete %s\n", tenant, name)
			if !dryRun {
				st, b, err := s.do(http.MethodDelete, nsURL+"/"+url.PathEscape(name), tenant, nil)
				check(st, b, err, http.StatusOK, http.StatusAccepted, http.StatusNotFound)
			}
		}
	}
	var gone []string
	for tenant := range current {
		if _, ok := want[tenant]; !ok {
			gone = append(gone, tenant)
		}
	}
	sort.Strings(gone)
	for _, tenant := range gone {
		fmt.Fprintf(log, "%s: delete namespace %s (no observability/rules/%s/ any more)\n", tenant, Namespace, tenant)
		if !dryRun {
			st, b, err := s.do(http.MethodDelete, nsURL, tenant, nil)
			check(st, b, err, http.StatusOK, http.StatusAccepted, http.StatusNotFound)
		}
	}
	prefix := ""
	if dryRun {
		prefix = "dry run: "
	}
	fmt.Fprintf(log, "%s%d groups in %d tenants, %d error(s)\n", prefix, total, len(tenants), errs)
	return errs, nil
}
