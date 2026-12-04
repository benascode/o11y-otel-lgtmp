// Package cli implements the o11yctl commands.
package cli

import (
	"context"
	"fmt"
	"io"
	"os"

	"github.com/spf13/cobra"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/repo"
)

// Version is set at build time (-ldflags "-X ...cli.Version=v1.2.3").
var Version = "dev"

type app struct {
	repoDir string
	out     io.Writer
	errOut  io.Writer
}

// Execute runs the CLI and returns the process exit code.
func Execute(ctx context.Context) int {
	a := &app{out: os.Stdout, errOut: os.Stderr}
	root := a.rootCommand()
	if err := root.ExecuteContext(ctx); err != nil {
		var ec exitCode
		if asExit(err, &ec) {
			if ec.msg != "" {
				fmt.Fprintln(a.errOut, ec.msg)
			}
			return ec.code
		}
		fmt.Fprintln(a.errOut, "Error:", err)
		return 1
	}
	return 0
}

// exitCode ends the program with a specific code.
type exitCode struct {
	code int
	msg  string
}

func (e exitCode) Error() string { return fmt.Sprintf("exit %d", e.code) }

func asExit(err error, target *exitCode) bool {
	if e, ok := err.(exitCode); ok { //nolint:errorlint // never wrapped
		*target = e
		return true
	}
	return false
}

func (a *app) root() (string, error) { return repo.Find(a.repoDir) }

func (a *app) rootCommand() *cobra.Command {
	root := &cobra.Command{
		Use:   "o11yctl",
		Short: "Operate the observability platform",
		Long: `o11yctl manages the observability platform's tenants: it validates the
onboarding manifests, regenerates everything derived from them (limits,
budgets, datasources, certificates, collector routing, dashboards, rules),
turns self-service requests into pull/merge requests, enforces the daily
ingestion budgets in the cluster, deploys the platform and the demo fleet
from the CI pipelines and drives the demo use cases.`,
		Version:       Version,
		SilenceUsage:  true,
		SilenceErrors: true,
	}
	root.PersistentFlags().StringVar(&a.repoDir, "repo", "", "repository root (default: found from the working directory)")
	root.AddCommand(
		a.manifestsCommand(),
		a.provisionCommand(),
		a.budgetCommand(),
		a.rulesCommand(),
		a.redactionCommand(),
		a.selfServiceCommand(),
		a.enforcerCommand(),
		a.storageUsageCommand(),
		a.demoCommand(),
		a.tfCommand(),
		a.platformCommand(),
		a.fleetCommand(),
		a.tenantsCommand(),
		a.ciCommand(),
		a.bootstrapCommand(),
		a.workloadCommand(),
	)
	return root
}
