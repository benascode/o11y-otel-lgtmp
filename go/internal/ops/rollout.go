package ops

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/rules"
)

const observabilityNS = "observability"

// helmReleases are the releases that get tenant overrides: release and
// chart (Loki/Tempo from the grafana-community repository).
var helmReleases = [][2]string{
	{"mimir", "grafana/mimir-distributed"},
	{"loki", "grafana-community/loki"},
	{"tempo", "grafana-community/tempo-distributed"},
	{"pyroscope", "grafana/pyroscope"},
}

// TenantsRollout rolls out the tenant configuration of the repository:
// Helm tenant overrides, the tenants Terraform state (datasources,
// dashboards, gateway CR, alert rules) and the Mimir ruler rule groups.
//
// sha/order (first-parent commit count of main) feed a newest-wins
// guard: two merges in quick succession can queue rollouts out of
// order, and an older main must not overwrite a newer one. Runs are
// serialized by the pipeline, so the guard ConfigMap is race-free.
func (r *Runner) TenantsRollout(ctx context.Context, sha string, order int) error {
	if sha == "" || order <= 0 {
		return fmt.Errorf("commit SHA and order are required (PROVISIONED_SHA, PROVISIONED_ORDER)")
	}
	cm := []string{"-n", observabilityNS, "get", "configmap", "tenants-rollout-state", "--ignore-not-found", "-o"}
	lastOrder, err := r.output(ctx, Cmd{Name: "kubectl", Args: append(cm, "jsonpath={.data.commit_order}")})
	if err != nil {
		return err
	}
	if lastOrder != "" {
		last, err := strconv.Atoi(lastOrder)
		if err != nil {
			return fmt.Errorf("tenants-rollout-state: commit_order %q: %w", lastOrder, err)
		}
		if order < last {
			lastSHA, _ := r.output(ctx, Cmd{Name: "kubectl", Args: append(cm, "jsonpath={.data.commit_sha}")})
			r.logf("Skipping: %s is older than %s, which a newer run already started rolling out.", sha, lastSHA)
			return nil
		}
	}
	// Record BEFORE changing anything: if this run fails halfway, an
	// older queued run must still not overwrite it. Equal order passes
	// (retries).
	manifest := fmt.Sprintf(`{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"tenants-rollout-state","namespace":%q},"data":{"commit_sha":%q,"commit_order":%q}}`,
		observabilityNS, sha, strconv.Itoa(order))
	if err := r.run(ctx, Cmd{Name: "kubectl", Args: []string{"apply", "-f", "-"}, Stdin: strings.NewReader(manifest)}); err != nil {
		return err
	}
	if err := r.helmTenantOverrides(ctx); err != nil {
		return err
	}
	if err := r.TF(ctx, "tenants", "apply"); err != nil {
		return err
	}
	return r.syncRules(ctx)
}

// helmTenantOverrides layers the tenant overrides onto each release,
// never a chart upgrade: each release stays on the chart version it
// already runs, values come from --reuse-values.
func (r *Runner) helmTenantOverrides(ctx context.Context) error {
	for _, repo := range [][2]string{{"grafana", "https://grafana.github.io/helm-charts"}, {"grafana-community", "https://grafana-community.github.io/helm-charts"}} {
		_, _, _ = r.outputErr(ctx, Cmd{Name: "helm", Args: []string{"repo", "add", repo[0], repo[1]}})
	}
	if _, err := r.output(ctx, Cmd{Name: "helm", Args: []string{"repo", "update", "grafana", "grafana-community"}}); err != nil {
		return err
	}
	for _, rel := range helmReleases {
		release, chart := rel[0], rel[1]
		meta, err := r.output(ctx, Cmd{Name: "helm", Args: []string{"get", "metadata", release, "-n", observabilityNS, "-o", "json"}})
		if err != nil {
			return err
		}
		version := jsonField(meta, "version")
		if version == "" {
			return fmt.Errorf("could not read the deployed chart version of %s", release)
		}
		if _, _, err := r.outputErr(ctx, Cmd{Name: "helm", Args: []string{"show", "chart", chart, "--version", version}}); err != nil {
			// Older releases came from the grafana repository.
			chart = "grafana/" + strings.SplitN(chart, "/", 2)[1]
		}
		if err := r.run(ctx, Cmd{Name: "helm", Args: []string{"upgrade", release, chart, "-n", observabilityNS,
			"--version", version, "--reuse-values", "-f", filepath.Join(r.Root, "platform", "helm", release+"-tenant-overrides.yml")}}); err != nil {
			return err
		}
	}
	return nil
}

// syncRules uploads the rule groups to the Mimir ruler through a
// port-forward. Without a running ruler (stack not deployed yet) it
// warns and skips.
func (r *Runner) syncRules(ctx context.Context) error {
	ips, _, _ := r.outputErr(ctx, Cmd{Name: "kubectl", Args: []string{"-n", observabilityNS, "get", "endpoints", "mimir-ruler", "-o", "jsonpath={.subsets[*].addresses[*].ip}"}})
	if ips == "" {
		r.warn("Mimir ruler not running (observability stack not deployed yet?) - rule sync skipped, re-run the tenants rollout afterwards")
		return nil
	}
	base, stop, err := portForward(ctx, "svc/mimir-ruler", 8080, "/ready")
	if err != nil {
		return err
	}
	defer stop()
	failed, err := rules.Sync(ctx, r.Root, base, false, r.Out, r.ErrOut)
	if err != nil {
		return err
	}
	if failed > 0 {
		return fmt.Errorf("rule sync: %d rule group operation(s) failed", failed)
	}
	return nil
}

// portForward runs `kubectl port-forward` to a free local port until
// stop is called, and waits until path answers 200 (path "" = only wait
// for the port).
func portForward(ctx context.Context, target string, remotePort int, path string) (string, func(), error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	port := l.Addr().(*net.TCPAddr).Port
	_ = l.Close()
	pfCtx, cancel := context.WithCancel(ctx)
	cmd := exec.CommandContext(pfCtx, "kubectl", "-n", observabilityNS, "port-forward", target, fmt.Sprintf("%d:%d", port, remotePort))
	if err := cmd.Start(); err != nil {
		cancel()
		return "", nil, err
	}
	stop := func() { cancel(); _ = cmd.Wait() }
	base := fmt.Sprintf("http://127.0.0.1:%d", port)
	client := &http.Client{Timeout: 3 * time.Second}
	for range 30 {
		if path == "" {
			if c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second); err == nil {
				_ = c.Close()
				return base, stop, nil
			}
		} else if resp, err := client.Get(base + path); err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return base, stop, nil
			}
		}
		select {
		case <-ctx.Done():
			stop()
			return "", nil, ctx.Err()
		case <-time.After(2 * time.Second):
		}
	}
	stop()
	return "", nil, fmt.Errorf("port-forward to %s not ready", target)
}

// jsonField reads a top-level string field without a full schema.
func jsonField(doc, key string) string {
	var m map[string]any
	if err := json.Unmarshal([]byte(doc), &m); err != nil {
		return ""
	}
	v, _ := m[key].(string)
	return v
}
