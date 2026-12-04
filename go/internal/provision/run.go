package provision

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/repo"

	"go.yaml.in/yaml/v3"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/dashboard"
	"github.com/benascode/o11y-otel-lgtmp/go/internal/manifest"
	"github.com/benascode/o11y-otel-lgtmp/go/internal/yamlx"
)

// GeneratedPaths lists everything provision (and the status/business
// service rules generation) writes or deletes, relative to the repository
// root. The CI artifact lists must cover the same paths.
var GeneratedPaths = []string{
	"platform/helm/mimir-tenant-overrides.yml",
	"platform/helm/loki-tenant-overrides.yml",
	"platform/helm/tempo-tenant-overrides.yml",
	"platform/helm/pyroscope-tenant-overrides.yml",
	"platform/helm/ingestion-daily-budgets.yml",
	"platform/collector-gateway/otel-gateway-collector.yml",
	"observability/instrumentation/platforms/4087-container-platform/config.yml",
	"observability/datasources",
	"observability/dashboards",
	"platform/tls-certs",
	// G03/G04/G08: status model and business-service rules depend on the
	// onboarded tenants; observability/slo/ because offboarding deletes a system's SLOs.
	"observability/rules",
	"observability/slo",
}

type run struct {
	root    string
	files   []manifest.File
	tenants []Tenant
	log     io.Writer
}

func (r *run) logf(format string, args ...any) {
	fmt.Fprintf(r.log, format+"\n", args...)
}

func (r *run) rel(path string) string {
	if rel, err := filepath.Rel(r.root, path); err == nil {
		return filepath.ToSlash(rel)
	}
	return path
}

func (r *run) write(path, header string, n *yaml.Node) error {
	return yamlx.WriteFile(path, header, n)
}

func (r *run) remove(path string) error {
	return os.Remove(path)
}

// Run regenerates all provisioning files of the repository at root from
// its manifests. Progress goes to log.
func Run(root string, log io.Writer) error {
	files, err := manifest.LoadAll(root)
	if err != nil {
		return err
	}
	// Nothing is written from an invalid manifest: an unknown size or
	// environment would otherwise turn into zero budgets/retention.
	if err := manifest.Check(root); err != nil {
		return err
	}
	r := &run{root: root, files: files, tenants: Tenants(files), log: log}
	steps := []func() error{
		r.writeOverrides,
		r.writeDatasources,
		r.writeClientCerts,
		r.writeGateway,
		r.writeAgentLogRouting,
		r.writeDashboards,
	}
	for _, step := range steps {
		if err := step(); err != nil {
			return err
		}
	}
	return nil
}

var dashboardIDRe = regexp.MustCompile(`^(\d+)-`)

// writeDashboards renders one dashboard per manifest and deletes the
// dashboards of systems without a manifest (offboarded). Grafana's
// dashboard provisioning handles file deletions, unlike datasources.
func (r *run) writeDashboards() error {
	templates := filepath.Join(r.root, repo.Dashboards, "templates")
	out := filepath.Join(r.root, repo.Dashboards)
	valid := map[string]bool{}
	for _, f := range r.files {
		valid[f.Manifest.SystemID] = true
		path, err := dashboard.Write(templates, out, f.Manifest, Slugify(f.Manifest.Name))
		if err != nil {
			return fmt.Errorf("%s: %w", f.Rel, err)
		}
		r.logf("Wrote %s", r.rel(path))
	}
	existing, err := filepath.Glob(filepath.Join(out, "*.json"))
	if err != nil {
		return err
	}
	removed := 0
	for _, path := range existing {
		m := dashboardIDRe.FindStringSubmatch(filepath.Base(path))
		if m != nil && !valid[m[1]] {
			if err := r.remove(path); err != nil {
				return err
			}
			removed++
			r.logf("Removed orphaned dashboard %s", r.rel(path))
		}
	}
	r.logf("Cleaned up %d orphaned dashboard file(s)", removed)
	return nil
}
