package cli

import (
	"fmt"
	"os"
	"strconv"
	"time"

	"github.com/spf13/cobra"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/ops"
	"github.com/benascode/o11y-otel-lgtmp/go/internal/workload"
)

func (a *app) runner() (*ops.Runner, error) {
	root, err := a.root()
	if err != nil {
		return nil, err
	}
	return ops.New(root, a.out, a.errOut), nil
}

func (a *app) tfCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "tf", Short: "Terraform helpers"}
	cmd.AddCommand(&cobra.Command{
		Use:   "init <environment>",
		Short: "terraform init against the pipeline's state backend",
		Long: `init initializes terraform/environments/<environment> against the state
backend of the current pipeline: Azure Storage (TFSTATE_* variables,
GitHub Actions and local runs) or the GitLab-managed HTTP state (inside
GitLab CI, or TF_BACKEND=gitlab locally with GITLAB_USERNAME,
GITLAB_TOKEN with scope api and TF_PROJECT_ID).`,
		Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			r, err := a.runner()
			if err != nil {
				return err
			}
			return r.TFInit(c.Context(), args[0])
		},
	})
	cmd.AddCommand(&cobra.Command{
		Use:   "plan <environment>",
		Short: "terraform init + plan against the pipeline's state backend",
		Long: `plan runs terraform plan for terraform/environments/<environment>, with
the state backend settings of tf init passed to every Terraform call
(needed for the GitLab backend, whose credentials are not persisted).`,
		Args: cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			r, err := a.runner()
			if err != nil {
				return err
			}
			return r.TF(c.Context(), args[0], "plan")
		},
	})
	return cmd
}

func (a *app) platformCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "platform <infra|observability-stack|aiops|tenants> <plan|apply|destroy>",
		Short: "Plan, apply or destroy a platform component",
		Long: `platform runs Terraform for one platform component. observability-stack
covers its two states (stack, then the CRs; destroy in reverse); tenants
supports destroy only - apply goes through "o11yctl tenants rollout".`,
		Args: cobra.ExactArgs(2),
		RunE: func(c *cobra.Command, args []string) error {
			r, err := a.runner()
			if err != nil {
				return err
			}
			return r.Platform(c.Context(), args[0], args[1])
		},
	}
}

func (a *app) fleetCommand() *cobra.Command {
	return &cobra.Command{
		Use:   "fleet <system> <provision|instrument|destroy>",
		Short: "Provision, instrument or destroy one demo system",
		Long: `fleet manages one demo system, e.g. 1286-linux-basis:
  provision   the system without telemetry
  instrument  add the OTel collector/agent/SDK configuration
  destroy     tear it down (4711/4722 live on the 1286/1229 VMs and go with them)`,
		Args: cobra.ExactArgs(2),
		RunE: func(c *cobra.Command, args []string) error {
			r, err := a.runner()
			if err != nil {
				return err
			}
			return r.Fleet(c.Context(), args[0], args[1])
		},
	}
}

func (a *app) tenantsCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "tenants", Short: "Tenant configuration rollout"}
	var sha, archive string
	var order int
	rollout := &cobra.Command{
		Use:   "rollout",
		Short: "Roll out Helm tenant overrides, the tenants state and the rule groups",
		Long: `rollout applies the tenant configuration of the repository (or of
--archive, a git archive of the verified main): Helm tenant overrides,
the tenants Terraform state and the Mimir ruler rule groups. A
newest-wins guard skips a run older than the last one started.`,
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			r, err := a.runner()
			if err != nil {
				return err
			}
			if archive != "" {
				dir, err := os.MkdirTemp("", "provisioned-main-")
				if err != nil {
					return err
				}
				defer func() { _ = os.RemoveAll(dir) }()
				if err := ops.ExtractTarGz(archive, dir); err != nil {
					return err
				}
				r = ops.New(dir, a.out, a.errOut)
			}
			if order == 0 {
				order, _ = strconv.Atoi(os.Getenv("PROVISIONED_ORDER"))
			}
			if sha == "" {
				sha = os.Getenv("PROVISIONED_SHA")
			}
			return r.TenantsRollout(c.Context(), sha, order)
		},
	}
	rollout.Flags().StringVar(&sha, "sha", "", "commit rolled out (default $PROVISIONED_SHA)")
	rollout.Flags().IntVar(&order, "order", 0, "first-parent commit count of main (default $PROVISIONED_ORDER)")
	rollout.Flags().StringVar(&archive, "archive", "", "roll out this git archive (tar.gz) instead of the working tree")

	var dotenv, handoffArchive string
	handoff := &cobra.Command{
		Use:   "handoff",
		Short: "Pack the checked-out main for the rollout job (GitLab)",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			r, err := a.runner()
			if err != nil {
				return err
			}
			return r.Handoff(c.Context(), handoffArchive, dotenv)
		},
	}
	handoff.Flags().StringVar(&handoffArchive, "archive", "provisioned-main.tar.gz", "git archive to write")
	handoff.Flags().StringVar(&dotenv, "dotenv", "provisioned.env", "dotenv file with PROVISIONED_SHA/_ORDER")
	cmd.AddCommand(rollout, handoff)
	return cmd
}

func (a *app) ciCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "ci", Short: "Pipeline steps (GitHub Actions and GitLab CI)"}
	simple := func(use, short string, f func(c *cobra.Command, r *ops.Runner) error) *cobra.Command {
		return &cobra.Command{Use: use, Short: short, Args: cobra.NoArgs, RunE: func(c *cobra.Command, _ []string) error {
			r, err := a.runner()
			if err != nil {
				return err
			}
			return f(c, r)
		}}
	}
	cmd.AddCommand(
		simple("kubeconfig", "Fetch the AKS credentials (GitLab: signs in with its service principal)",
			func(c *cobra.Command, r *ops.Runner) error { return r.Kubeconfig(c.Context()) }),
		simple("cleanup", "Remove key material, inventories and kubeconfigs a job leaves behind",
			func(_ *cobra.Command, r *ops.Runner) error { return r.Cleanup() }),
		simple("validate-terraform", "terraform fmt -check and validate of every environment",
			func(c *cobra.Command, r *ops.Runner) error { return r.ValidateTerraform(c.Context()) }),
	)

	var image, namespace, prefix, override, tag string
	var sourceTag bool
	ref := &cobra.Command{
		Use:   "image-ref",
		Short: "Name/tag of one of the repository's images (GitHub outputs name, tag, ref)",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			r, err := a.runner()
			if err != nil {
				return err
			}
			name, err := r.ImageName(image, namespace, prefix, override)
			if err != nil {
				return err
			}
			if sourceTag {
				if tag, err = ops.ImageTag(r.Root); err != nil {
					return err
				}
			}
			return r.ImageOutputs(name, tag)
		},
	}
	ref.Flags().StringVar(&image, "image", "", "image name, e.g. o11yctl or base")
	ref.Flags().StringVar(&namespace, "namespace", "", "path between the repository and the image, e.g. ci-tools")
	ref.Flags().StringVar(&prefix, "prefix", "", "registry prefix instead of ghcr.io/<repository>[/<namespace>] (empty = default)")
	ref.Flags().StringVar(&override, "override", "", "full image name instead (empty = default)")
	ref.Flags().StringVar(&tag, "tag", "", "tag")
	ref.Flags().BoolVar(&sourceTag, "source-tag", false, "tag = hash of the o11yctl source (go/)")
	_ = ref.MarkFlagRequired("image")

	var platform string
	platformImage := &cobra.Command{
		Use:   "platform-image <name@sha256:index>",
		Short: "Image manifest of one platform of an image index (GitHub outputs image, digest)",
		Args:  cobra.ExactArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			r, err := a.runner()
			if err != nil {
				return err
			}
			return r.PlatformImage(c.Context(), args[0], platform)
		},
	}
	platformImage.Flags().StringVar(&platform, "platform", "linux/amd64", "os/arch")

	imageTag := &cobra.Command{
		Use:   "image-tag",
		Short: "Print the o11yctl image tag (hash of the go/ source)",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			root, err := a.root()
			if err != nil {
				return err
			}
			t, err := ops.ImageTag(root)
			if err != nil {
				return err
			}
			fmt.Fprintln(a.out, t)
			return nil
		},
	}

	var k struct {
		context, dockerfile, target, destination, cache, dotenv, key, existing string
		sourceTag                                                              bool
	}
	build := &cobra.Command{
		Use:   "build",
		Short: "Build and push an image with buildah (GitLab)",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			r, err := a.runner()
			if err != nil {
				return err
			}
			return r.Build(c.Context(), k.context, k.dockerfile, k.target, k.destination, k.cache, k.dotenv, k.key, k.existing, k.sourceTag)
		},
	}
	kf := build.Flags()
	kf.StringVar(&k.context, "context", "", "build context, relative to the repository")
	kf.StringVar(&k.dockerfile, "dockerfile", "", "Dockerfile, relative to the repository")
	kf.StringVar(&k.target, "target", "", "build target")
	kf.StringVar(&k.destination, "destination", "", "image to push")
	kf.StringVar(&k.cache, "cache-repo", "", "layer cache repository (enables the cache)")
	kf.StringVar(&k.dotenv, "dotenv", "", "write <key>=<image>@<digest> to this dotenv file")
	kf.StringVar(&k.key, "dotenv-key", "TF_VAR_o11yctl_image", "variable name in the dotenv file")
	kf.StringVar(&k.existing, "existing", "", "use this image (pinned by digest) instead of building")
	kf.BoolVar(&k.sourceTag, "source-tag", false, "tag the destination with the hash of the o11yctl source (go/)")
	for _, f := range []string{"context", "dockerfile", "destination"} {
		_ = build.MarkFlagRequired(f)
	}

	var trivyImage string
	var warnOnly bool
	scan := &cobra.Command{
		Use:   "scan-images <image>...",
		Short: "Scan images for fixable HIGH/CRITICAL CVEs (trivy)",
		Args:  cobra.MinimumNArgs(1),
		RunE: func(c *cobra.Command, args []string) error {
			r, err := a.runner()
			if err != nil {
				return err
			}
			return r.ScanImages(c.Context(), trivyImage, warnOnly, args...)
		},
	}
	scan.Flags().StringVar(&trivyImage, "trivy-image", "", "run trivy from this image through docker (default: trivy binary)")
	scan.Flags().BoolVar(&warnOnly, "warn-only", false, "report fixable CVEs as a warning instead of failing")

	var out, repoURL string
	pages := &cobra.Command{
		Use:   "pages",
		Short: "Render the self-service form for GitHub/GitLab Pages",
		Args:  cobra.NoArgs,
		RunE: func(_ *cobra.Command, _ []string) error {
			r, err := a.runner()
			if err != nil {
				return err
			}
			return r.Pages(out, repoURL)
		},
	}
	pages.Flags().StringVar(&out, "out", "public", "output directory")
	pages.Flags().StringVar(&repoURL, "repo-url", "", "repository URL the form links to (default: from the pipeline)")

	var p struct {
		workflow, scope, systems, confirm string
		planOnly                          bool
	}
	plan := &cobra.Command{
		Use:   "plan",
		Short: "Job switches and fleet matrices of the deploy/destroy workflow (GitHub outputs)",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			r, err := a.runner()
			if err != nil {
				return err
			}
			return r.PlanRun(c.Context(), p.workflow, p.scope, p.systems, p.planOnly, p.confirm)
		},
	}
	pf := plan.Flags()
	pf.StringVar(&p.workflow, "workflow", "", "deploy or destroy")
	pf.StringVar(&p.scope, "scope", "everything", "scope input")
	pf.StringVar(&p.systems, "systems", "all", `systems input: "all" or IDs, e.g. "1286,4711"`)
	pf.BoolVar(&p.planOnly, "plan-only", false, "plan_only input (deploy)")
	pf.StringVar(&p.confirm, "confirm", "", "confirm input (destroy)")
	_ = plan.MarkFlagRequired("workflow")

	order := &cobra.Command{
		Use:   "commit-order",
		Short: "First-parent commit count of HEAD (GitHub output commit_order)",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			r, err := a.runner()
			if err != nil {
				return err
			}
			n, err := r.CommitOrder(c.Context())
			if err != nil {
				return err
			}
			return r.SetOutput("commit_order", strconv.Itoa(n))
		},
	}

	var rel struct {
		version, out string
		publish      bool
	}
	release := &cobra.Command{
		Use:   "release",
		Short: "Cross-compile o11yctl with SHA256SUMS and (--publish) create the GitHub release",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			r, err := a.runner()
			if err != nil {
				return err
			}
			if rel.version == "" {
				rel.version = os.Getenv("GITHUB_REF_NAME")
			}
			return r.Release(c.Context(), rel.version, rel.out, rel.publish)
		},
	}
	release.Flags().StringVar(&rel.version, "version", "", "release tag, e.g. v1.2.0 (default: $GITHUB_REF_NAME)")
	release.Flags().StringVar(&rel.out, "out", "dist", "output directory")
	release.Flags().BoolVar(&rel.publish, "publish", false, "create the GitHub release with gh (needs GH_TOKEN)")

	cmd.AddCommand(ref, platformImage, imageTag, build, scan, pages, plan, order, release)
	return cmd
}

func (a *app) bootstrapCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "bootstrap", Short: "One-time setup (Azure, GitHub runners)"}
	b := ops.AzureBootstrap{}
	az := &cobra.Command{
		Use:   "azure",
		Short: "Create the Terraform state storage and the GitHub OIDC deploy identity",
		Long: `azure runs once, in Azure Cloud Shell as Owner of the resource group
(idempotent, safe to re-run). It creates a storage account for the
Terraform state (Entra ID auth only, versioning, 30 days soft delete,
container "tfstate"), the managed identity id-otel-demo-deploy with GitHub
OIDC federated credentials for the environment "demo" and its role
assignments (Contributor on the resource group, Storage Blob Data
Contributor on the state account, Role Based Access Control
Administrator on the AKS VNet limited by an ABAC condition to Network
Contributor), and prints the repository variables to set.

Prerequisites (README section A): resource group, DNS zone,
aks-vnet/aks-subnet, cert-manager service principal.

If a run fails with AADSTS700213 "No matching federated identity
record", re-run with --oidc-subject-prefix set to everything before
":environment:" in that error message.`,
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			r, err := a.runner()
			if err != nil {
				r = ops.New(".", a.out, a.errOut)
			}
			return r.BootstrapAzure(c.Context(), b)
		},
	}
	f := az.Flags()
	f.StringVar(&b.GitHubRepo, "github-repo", "", "<owner>/<repo>")
	f.StringVar(&b.ResourceGroup, "resource-group", "", "resource group, e.g. rg-otel-demo")
	f.StringVar(&b.VNet, "vnet", "aks-vnet", "AKS virtual network")
	f.StringVar(&b.Environment, "environment", "demo", "GitHub environment of the deploy jobs")
	f.StringVar(&b.Container, "container", "tfstate", "state blob container")
	f.StringVar(&b.Identity, "identity", "id-otel-demo-deploy", "deploy managed identity")
	f.StringVar(&b.StorageAccount, "storage-account", "", "state storage account (default: derived, globally unique)")
	f.StringVar(&b.OIDCSubjectPrefix, "oidc-subject-prefix", "", "OIDC subject before :environment: (only after AADSTS700213)")
	_ = az.MarkFlagRequired("github-repo")
	_ = az.MarkFlagRequired("resource-group")

	rb := ops.RunnerBootstrap{}
	runner := &cobra.Command{
		Use:   "runner",
		Short: "Install self-hosted GitHub Actions runners on the management VM",
		Long: `runner installs RUNNER_COUNT self-hosted runners (label "otel-demo") on
the management VM, next to the GitLab runner - the fleet VMs only accept
SSH/WinRM from its public IP. Run as root (sudo) with the registration
token in RUNNER_TOKEN (Settings -> Actions -> Runners -> New self-hosted
runner, valid for one hour). Each runner runs one job at a time; jobs run
in containers as a dedicated non-login user in the docker group. The
runner package is checked against the SHA-256 published in its release
notes.

Public repository: only maintainer-started workflows (workflow_dispatch,
push to main, issues from collaborators) use these runners - nothing
triggered by pull requests does. Also set Settings -> Actions -> General
-> "Require approval for all external contributors".`,
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			rb.Token = os.Getenv("RUNNER_TOKEN")
			return ops.New(".", a.out, a.errOut).BootstrapRunner(c.Context(), rb)
		},
	}
	rf := runner.Flags()
	rf.StringVar(&rb.GitHubRepo, "github-repo", "", "<owner>/<repo>")
	rf.IntVar(&rb.Count, "count", 2, "number of runners (mind the VM's memory)")
	rf.StringVar(&rb.Version, "version", "2.338.2", "actions/runner release")
	rf.StringVar(&rb.User, "user", "ghrunner", "system user the runners run as")
	rf.StringVar(&rb.Labels, "labels", "otel-demo", "runner labels")
	_ = runner.MarkFlagRequired("github-repo")
	cmd.AddCommand(az, runner)
	return cmd
}

func (a *app) workloadCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "workload", Short: "Synthetic demo workloads"}
	var interval, metricInterval time.Duration
	fs := &cobra.Command{
		Use:   "filestorage",
		Short: "4015 Filestorage: blob operations against Azure Storage with own telemetry",
		Long: `filestorage uploads, downloads and lists small blobs every few seconds
against STORAGE_ACCOUNT_NAME/STORAGE_CONTAINER (key STORAGE_ACCOUNT_KEY)
and sends spans, metrics and logs over OTLP/HTTP to
OTEL_EXPORTER_OTLP_ENDPOINT with the tenant_id header TENANT_ID.
FAULT_MODE=1 sends about every second operation to a container that
does not exist (real storage errors).`,
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			tenant := os.Getenv("TENANT_ID")
			if tenant == "" {
				tenant = "4015-prod"
			}
			container := os.Getenv("STORAGE_CONTAINER")
			if container == "" {
				container = "demo-files"
			}
			return workload.Filestorage(c.Context(), workload.Config{
				Endpoint:       os.Getenv("OTEL_EXPORTER_OTLP_ENDPOINT"),
				TenantID:       tenant,
				Account:        os.Getenv("STORAGE_ACCOUNT_NAME"),
				Key:            os.Getenv("STORAGE_ACCOUNT_KEY"),
				Container:      container,
				Interval:       interval,
				MetricInterval: metricInterval,
				FaultMode:      workload.FaultModeFromEnv(os.Getenv),
			}, a.out, a.errOut)
		},
	}
	fs.Flags().DurationVar(&interval, "interval", 5*time.Second, "pause between operations")
	fs.Flags().DurationVar(&metricInterval, "metric-interval", 15*time.Second, "metric export interval")
	cmd.AddCommand(fs)
	return cmd
}
