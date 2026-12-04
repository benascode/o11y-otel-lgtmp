package cli

import (
	"fmt"
	"path/filepath"

	"github.com/spf13/cobra"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/rules"
)

type rulesOptions struct {
	noSLO bool
	sloth string
	check bool
}

func (a *app) rel(root string) func(string) string {
	return func(p string) string {
		if r, err := filepath.Rel(root, p); err == nil {
			return filepath.ToSlash(r)
		}
		return p
	}
}

// generateRules writes (or with check, verifies) the generated rules.
func (a *app) generateRules(root string, o rulesOptions) error {
	res, err := rules.Build(root, rules.Options{Sloth: o.sloth, NoSLO: o.noSLO, Warn: a.errOut})
	if err != nil {
		return err
	}
	if !o.check {
		return res.Write(a.out, a.rel(root))
	}
	bad := res.OutOfDate()
	for _, p := range bad {
		fmt.Fprintf(a.out, "out of date: %s\n", a.rel(root)(p))
	}
	if len(bad) > 0 {
		return exitCode{code: 1, msg: "run `o11yctl rules generate` and commit the result"}
	}
	fmt.Fprintf(a.out, "observability/rules/ up to date (%d generated files)\n", len(res.Files))
	return nil
}

func (a *app) rulesCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "rules", Short: "Mimir ruler rules (SLOs, status model, business services)"}

	var o rulesOptions
	gen := &cobra.Command{
		Use:   "generate",
		Short: "Generate observability/rules/ from observability/slo/, the manifests and observability/services/",
		Long: `generate writes observability/rules/<tenant>/slo.yml (from observability/slo/<tenant>/*.yml via Sloth),
observability/rules/<tenant>/status.yml and observability/rules/anonymous/business-services.yml, and
removes the rules and SLOs of tenants that are no longer onboarded.

Sloth: --sloth, $SLOTH, sloth on PATH, else the pinned image via docker.`,
		Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			root, err := a.root()
			if err != nil {
				return err
			}
			return a.generateRules(root, o)
		},
	}
	gen.Flags().BoolVar(&o.check, "check", false, "exit 1 if observability/rules/ is out of date")
	gen.Flags().BoolVar(&o.noSLO, "no-slo", false, "keep the existing slo.yml files (no Sloth needed)")
	gen.Flags().StringVar(&o.sloth, "sloth", "", "sloth binary")

	test := &cobra.Command{
		Use:   "test",
		Short: "Check and unit-test the rules with promtool",
		Long: `test runs promtool check rules on every rule file, promtool test rules on
observability/rules/<tenant>/tests/*.test.yml, and evaluates the calendar rules at the
dates in observability/rules/<tenant>/tests/calendar-cases.yml.

promtool: from PATH, else the pinned image via docker.`,
		Args: cobra.NoArgs,
		RunE: func(*cobra.Command, []string) error {
			root, err := a.root()
			if err != nil {
				return err
			}
			ok, err := rules.Test(root, a.out)
			if err != nil {
				return err
			}
			if !ok {
				return exitCode{code: 1}
			}
			return nil
		},
	}

	var url string
	var dryRun bool
	sync := &cobra.Command{
		Use:   "sync",
		Short: "Upload observability/rules/ into the Mimir ruler (namespace \"repo\" per tenant)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			root, err := a.root()
			if err != nil {
				return err
			}
			errs, err := rules.Sync(cmd.Context(), root, url, dryRun, a.out, a.errOut)
			if err != nil {
				return err
			}
			if errs > 0 {
				return exitCode{code: 1}
			}
			return nil
		},
	}
	sync.Flags().StringVar(&url, "url", "http://localhost:8080", "Mimir ruler base URL")
	sync.Flags().BoolVar(&dryRun, "dry-run", false, "only print what would change")

	cmd.AddCommand(gen, test, sync)
	return cmd
}
