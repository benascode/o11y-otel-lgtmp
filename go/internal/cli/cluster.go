package cli

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/spf13/cobra"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/enforcer"
	"github.com/benascode/o11y-otel-lgtmp/go/internal/kube"
	"github.com/benascode/o11y-otel-lgtmp/go/internal/promwrite"
	"github.com/benascode/o11y-otel-lgtmp/go/internal/storageusage"
)

func (a *app) enforcerCommand() *cobra.Command {
	var budgetsPath, mimir, reset string
	cmd := &cobra.Command{
		Use:   "enforcer",
		Short: "Enforce the daily ingestion budgets (in-cluster CronJob)",
		Long: `enforcer measures each tenant's usage since local midnight per signal,
pushes it with the budget to Mimir, and throttles a tenant/signal at or above
100% of its daily budget in that signal's runtime ConfigMap (restored the
next day). Runs in the cluster with the pod's service account.

--reset-tenant un-throttles one tenant and restarts its daily usage at 0%
(demo UC4 recovery), then exits.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if _, err := os.Stat(budgetsPath); errors.Is(err, os.ErrNotExist) {
				fmt.Fprintf(a.errOut, "WARNING: %s not found - tenant budgets are not provisioned (run the tenants rollout), skipping enforcement this run\n", budgetsPath)
				return nil
			}
			budgets, err := enforcer.LoadBudgets(budgetsPath)
			if err != nil {
				return err
			}
			k, err := kube.InCluster()
			if err != nil {
				return err
			}
			e := &enforcer.Enforcer{
				Kube: k, Mimir: promwrite.New(strings.TrimRight(mimir, "/"), enforcer.AnonymousOrgID),
				Budgets: budgets, Log: a.out, ErrLog: a.errOut,
			}
			if reset != "" {
				return e.ResetTenant(cmd.Context(), reset)
			}
			return e.Run(cmd.Context())
		},
	}
	cmd.Flags().StringVar(&budgetsPath, "budgets", enforcer.DefaultBudgets, "ingestion daily budgets (the ConfigMap key ingestion-daily-budgets.yaml, mounted)")
	cmd.Flags().StringVar(&mimir, "mimir", enforcer.DefaultMimir, "Mimir gateway base URL")
	cmd.Flags().StringVar(&reset, "reset-tenant", "", "un-throttle this tenant and reset its daily usage, then exit")
	return cmd
}

func (a *app) storageUsageCommand() *cobra.Command {
	var budgetsPath, mimir, account, sasFile string
	cmd := &cobra.Command{
		Use:   "storage-usage",
		Short: "Push object storage volume per tenant and signal (in-cluster CronJob)",
		Long: `storage-usage lists the telemetry containers of the storage account with a
read/list-only SAS, attributes every blob to a tenant and pushes
demo_storage_bytes{tenant,signal} and demo_storage_budget_bytes{tenant} to
Mimir.

The SAS is read from --sas-file (default $STORAGE_SAS_FILE), else $STORAGE_SAS.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if account == "" {
				return errors.New("--account (or STORAGE_ACCOUNT) is required")
			}
			sas := os.Getenv("STORAGE_SAS")
			if sasFile != "" {
				data, err := os.ReadFile(sasFile)
				if err != nil {
					return err
				}
				sas = strings.TrimSpace(string(data))
			}
			if sas == "" {
				return errors.New("no SAS: set --sas-file, STORAGE_SAS_FILE or STORAGE_SAS")
			}
			var budgets *enforcer.Budgets
			if _, err := os.Stat(budgetsPath); err == nil {
				if budgets, err = enforcer.LoadBudgets(budgetsPath); err != nil {
					return err
				}
			} else {
				fmt.Fprintf(a.errOut, "WARNING: %s missing - pushing usage without budgets\n", budgetsPath)
			}
			rows, total, err := storageusage.Rows(cmd.Context(), storageusage.BlobLister(account, sas), budgets)
			if err != nil {
				return err
			}
			if err := promwrite.New(strings.TrimRight(mimir, "/"), enforcer.AnonymousOrgID).Push(cmd.Context(), rows); err != nil {
				return err
			}
			fmt.Fprintf(a.out, "pushed %d series, %.2f GiB in %d containers\n", len(rows), float64(total)/(1<<30), len(storageusage.Containers))
			return nil
		},
	}
	cmd.Flags().StringVar(&budgetsPath, "budgets", enforcer.DefaultBudgets, "ingestion daily budgets (the ConfigMap key ingestion-daily-budgets.yaml, mounted)")
	cmd.Flags().StringVar(&mimir, "mimir", enforcer.DefaultMimir, "Mimir gateway base URL")
	cmd.Flags().StringVar(&account, "account", os.Getenv("STORAGE_ACCOUNT"), "storage account name")
	cmd.Flags().StringVar(&sasFile, "sas-file", os.Getenv("STORAGE_SAS_FILE"), "file with the account SAS")
	return cmd
}
