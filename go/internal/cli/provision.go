package cli

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spf13/cobra"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/budget"
	"github.com/benascode/o11y-otel-lgtmp/go/internal/manifest"
	"github.com/benascode/o11y-otel-lgtmp/go/internal/provision"
)

func (a *app) manifestsCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "manifests", Short: "Onboarding manifests"}
	cmd.AddCommand(&cobra.Command{
		Use:   "validate",
		Short: "Validate all manifests against observability/manifests/schema.json",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			root, err := a.root()
			if err != nil {
				return err
			}
			return a.validateManifests(root)
		},
	})
	return cmd
}

func (a *app) validateManifests(root string) error {
	results, err := manifest.Problems(root)
	if err != nil {
		return err
	}
	if len(results) == 0 {
		fmt.Fprintln(a.out, "No manifest files found under observability/manifests/platforms/ or observability/manifests/applications/")
		return nil
	}
	failed := false
	for _, r := range results {
		if len(r.Errors) > 0 {
			failed = true
			fmt.Fprintf(a.out, "FAIL: %s\n", r.Rel)
			for _, e := range r.Errors {
				fmt.Fprintf(a.out, "  - %s\n", e)
			}
		} else {
			fmt.Fprintf(a.out, "OK:   %s\n", r.Rel)
		}
	}
	if failed {
		return exitCode{code: 1}
	}
	return nil
}

func (a *app) provisionCommand() *cobra.Command {
	var check bool
	cmd := &cobra.Command{
		Use:   "provision",
		Short: "Regenerate all files derived from the manifests",
		Long: `provision regenerates the per-tenant limits, daily budgets, Grafana
datasources, mTLS certificates, gateway and node agent routing, dashboards
and the status/business-service rules from manifests/. It only writes files
in the checkout; commit them with the manifest change.

--check exits with 3 if the committed files differ from what provision
produces (the regenerated files are left in the working tree).`,
		Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			root, err := a.root()
			if err != nil {
				return err
			}
			if !check {
				return a.provisionAll(root)
			}
			changes, err := a.provisionChanges(root)
			if err != nil {
				return err
			}
			if len(changes) == 0 {
				fmt.Fprintln(a.out, "Generated provisioning files are up to date with the manifests.")
				return nil
			}
			var b strings.Builder
			b.WriteString("Generated provisioning files are out of date with the manifests:\n")
			for _, c := range changes {
				fmt.Fprintf(&b, "  %-6s %s\n", c.Action, c.Path)
			}
			b.WriteString("\nRun `o11yctl provision` and commit the result in this branch. (Requests from the\n" +
				"self-service pipelines include it automatically; after a rebase onto a newer main,\nregenerate.)")
			return exitCode{code: 3, msg: b.String()}
		},
	}
	cmd.Flags().BoolVar(&check, "check", false, "fail (exit 3) if the committed files are out of date")
	return cmd
}

// provisionAll runs provision and the rules generation without SLOs.
func (a *app) provisionAll(root string) error {
	if err := provision.Run(root, a.out); err != nil {
		return err
	}
	return a.generateRules(root, rulesOptions{noSLO: true})
}

// Change is one generated file that differs after provisioning.
type Change struct {
	Action  string // create, update, delete
	Path    string // relative, slash-separated
	Content []byte
}

// snapshot reads every file under the generated paths.
func snapshot(root string) (map[string][]byte, error) {
	files := map[string][]byte{}
	for _, rel := range provision.GeneratedPaths {
		p := filepath.Join(root, filepath.FromSlash(rel))
		info, err := os.Stat(p)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return nil, err
		}
		if !info.IsDir() {
			data, err := os.ReadFile(p)
			if err != nil {
				return nil, err
			}
			files[rel] = data
			continue
		}
		err = filepath.WalkDir(p, func(path string, d os.DirEntry, err error) error {
			if err != nil || d.IsDir() {
				return err
			}
			data, err := os.ReadFile(path)
			if err != nil {
				return err
			}
			r, _ := filepath.Rel(root, path)
			files[filepath.ToSlash(r)] = data
			return nil
		})
		if err != nil {
			return nil, err
		}
	}
	return files, nil
}

// provisionChanges runs provision on the working tree and returns the
// generated-file changes.
func (a *app) provisionChanges(root string) ([]Change, error) {
	before, err := snapshot(root)
	if err != nil {
		return nil, err
	}
	if err := a.provisionAll(root); err != nil {
		return nil, err
	}
	after, err := snapshot(root)
	if err != nil {
		return nil, err
	}
	paths := map[string]bool{}
	for p := range before {
		paths[p] = true
	}
	for p := range after {
		paths[p] = true
	}
	sorted := make([]string, 0, len(paths))
	for p := range paths {
		sorted = append(sorted, p)
	}
	sort.Strings(sorted)
	var changes []Change
	for _, p := range sorted {
		b, inBefore := before[p]
		c, inAfter := after[p]
		switch {
		case !inAfter:
			changes = append(changes, Change{Action: "delete", Path: p})
		case !inBefore:
			changes = append(changes, Change{Action: "create", Path: p, Content: c})
		case string(b) != string(c):
			changes = append(changes, Change{Action: "update", Path: p, Content: c})
		}
	}
	return changes, nil
}

func (a *app) budgetCommand() *cobra.Command {
	var app, env, size string
	cmd := &cobra.Command{
		Use:   "budget",
		Short: "Print storage budget and rate limit snippets for one tenant",
		Args:  cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			e, err := budget.Calculate(app, env, size)
			if err != nil {
				return err
			}
			return e.Render(a.out)
		},
	}
	cmd.Flags().StringVar(&app, "app", "", "application name")
	cmd.Flags().StringVar(&env, "env", "", "environment: eng, at or prod")
	cmd.Flags().StringVar(&size, "size", "", "size tier: S, M or L")
	for _, f := range []string{"app", "env", "size"} {
		_ = cmd.MarkFlagRequired(f)
	}
	return cmd
}
