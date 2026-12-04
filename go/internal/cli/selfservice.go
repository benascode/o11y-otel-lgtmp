package cli

import (
	"fmt"
	"os"

	"github.com/spf13/cobra"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/manifest"
	"github.com/benascode/o11y-otel-lgtmp/go/internal/scm"
	"github.com/benascode/o11y-otel-lgtmp/go/internal/selfservice"
)

func (a *app) selfServiceDeps(root string, vars func(string) string) (*selfservice.Deps, error) {
	client, err := scm.FromEnv(a.errOut)
	if err != nil {
		return nil, err
	}
	v, err := manifest.NewValidator(root)
	if err != nil {
		return nil, err
	}
	return &selfservice.Deps{
		Root: root, Client: client, Validator: v, Log: a.out, Vars: vars,
		Provision: func() ([]selfservice.Change, error) {
			changes, err := a.provisionChanges(root)
			out := make([]selfservice.Change, 0, len(changes))
			for _, c := range changes {
				out = append(out, selfservice.Change{Action: c.Action, Path: c.Path, Content: c.Content})
			}
			return out, err
		},
	}, nil
}

func (a *app) selfServiceCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "selfservice",
		Short: "Turn self-service requests into pull/merge requests",
		Long: `selfservice changes a manifest in the CI checkout, regenerates the
provisioning files and opens a pull request (GitHub Actions) or merge
request (GitLab CI) with both in one commit. It never merges.

The request comes from environment variables (GitLab pipeline variables) or,
with "request", from the self-service issue form or a workflow input.`,
	}
	mode := func(use, short string, m selfservice.Mode) *cobra.Command {
		return &cobra.Command{
			Use:   use,
			Short: short,
			Args:  cobra.NoArgs,
			RunE: func(c *cobra.Command, _ []string) error {
				root, err := a.root()
				if err != nil {
					return err
				}
				d, err := a.selfServiceDeps(root, os.Getenv)
				if err != nil {
					return err
				}
				_, err = selfservice.Run(c.Context(), m, d)
				return err
			},
		}
	}
	var event, request string
	req := &cobra.Command{
		Use:   "request",
		Short: "Run a request given as JSON (--request) or in an issue event (--event)",
		Long: `request runs a self-service request given as JSON (--request) or in a
GitHub issues event (--event). Without either flag inside GitHub Actions,
an issues event uses $GITHUB_EVENT_PATH and any other event $REQUEST.`,
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			if event == "" && request == "" && os.Getenv("GITHUB_ACTIONS") == "true" {
				if os.Getenv("GITHUB_EVENT_NAME") == "issues" {
					event = os.Getenv("GITHUB_EVENT_PATH")
				} else {
					request = os.Getenv("REQUEST")
				}
			}
			if (event == "") == (request == "") {
				return fmt.Errorf("exactly one of --event or --request is required")
			}
			root, err := a.root()
			if err != nil {
				return err
			}
			raw := request
			if event != "" {
				if raw, err = selfservice.FromIssueEvent(event); err != nil {
					return err
				}
			}
			templates, err := selfservice.Templates(root)
			if err != nil {
				return err
			}
			values, m, err := selfservice.Parse(raw, templates)
			if err != nil {
				return err
			}
			d, err := a.selfServiceDeps(root, selfservice.Vars(values))
			if err != nil {
				return err
			}
			url, err := selfservice.Run(c.Context(), m, d)
			if err != nil {
				return err
			}
			if out := os.Getenv("GITHUB_OUTPUT"); out != "" {
				f, err := os.OpenFile(out, os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600)
				if err != nil {
					return err
				}
				defer f.Close()
				if _, err := fmt.Fprintf(f, "pr_url=%s\n", url); err != nil {
					return err
				}
			}
			return nil
		},
	}
	req.Flags().StringVar(&event, "event", "", "GitHub issues event payload")
	req.Flags().StringVar(&request, "request", "", "request JSON")
	cmd.AddCommand(
		mode("onboard", "Onboard a new system (SYSTEM_ID, SYSTEM_TYPE, SYSTEM_NAME, ...)", selfservice.Onboard),
		mode("update", "Update owner/environments (UPDATE_SYSTEM_ID, OWNER_*, ENVIRONMENTS_JSON)", selfservice.Update),
		mode("offboard", "Offboard a system (OFFBOARDING_SYSTEM_ID)", selfservice.Offboard),
		req,
	)
	return cmd
}
