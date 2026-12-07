package ops

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Terraform state backends.
const (
	BackendAzure  = "azurerm" // Azure Storage, GitHub Actions and local runs
	BackendGitLab = "gitlab"  // GitLab-managed HTTP state
)

// destroyImage is a placeholder for the required o11yctl_image input on
// a destroy, where it has no effect (its workloads go too).
const destroyImage = "ghcr.io/destroy/o11yctl:destroy@sha256:0000000000000000000000000000000000000000000000000000000000000000"

// backendOverride switches the code's azurerm backend to GitLab's HTTP
// backend (override files are git-ignored).
const backendOverride = "terraform {\n  backend \"http\" {}\n}\n"

func (r *Runner) envDir(env string) (string, error) {
	if env == "" || strings.ContainsAny(env, `/\.`) {
		return "", fmt.Errorf("invalid environment %q", env)
	}
	dir := filepath.Join(r.Root, "terraform", "environments", env)
	if fi, err := os.Stat(dir); err != nil || !fi.IsDir() {
		return "", fmt.Errorf("no such environment: terraform/environments/%s", env)
	}
	return dir, nil
}

// backend is gitlab inside GitLab CI, otherwise TF_BACKEND or azurerm.
func (r *Runner) backend() string {
	if b := r.Getenv("TF_BACKEND"); b != "" {
		return b
	}
	if r.CI() == GitLab {
		return BackendGitLab
	}
	return BackendAzure
}

// TFInit runs terraform init for one environment against the state
// backend of the current pipeline.
func (r *Runner) TFInit(ctx context.Context, env string) error {
	dir, err := r.envDir(env)
	if err != nil {
		return err
	}
	args := []string{"-chdir=" + dir, "init", "-input=false", "-no-color"}
	var extra []string
	switch r.backend() {
	case BackendAzure:
		if err := r.require("TFSTATE_RESOURCE_GROUP", "TFSTATE_STORAGE_ACCOUNT", "TFSTATE_CONTAINER"); err != nil {
			return fmt.Errorf("%w (values printed by o11yctl bootstrap azure)", err)
		}
		// An unset repository variable arrives as "", which Terraform
		// accepts for a required variable - fail with a clear message.
		if err := r.require("TF_VAR_resource_group_name", "TF_VAR_dns_zone_name"); err != nil {
			return fmt.Errorf("%w (set AZURE_RESOURCE_GROUP and DNS_ZONE as repository variables or demo environment secrets)", err)
		}
		args = append(args,
			"-backend-config=resource_group_name="+r.Getenv("TFSTATE_RESOURCE_GROUP"),
			"-backend-config=storage_account_name="+r.Getenv("TFSTATE_STORAGE_ACCOUNT"),
			"-backend-config=container_name="+r.Getenv("TFSTATE_CONTAINER"),
			"-backend-config=key="+env+".tfstate")
	case BackendGitLab:
		if extra, err = r.gitlabBackend(env); err != nil {
			return err
		}
		if err := os.WriteFile(filepath.Join(dir, "backend_override.tf"), []byte(backendOverride), 0o600); err != nil {
			return err
		}
	default:
		return fmt.Errorf("unknown TF_BACKEND %q (azurerm or gitlab)", r.backend())
	}
	return r.run(ctx, Cmd{Name: "terraform", Args: args, Env: extra})
}

// gitlabBackend returns the HTTP backend settings as TF_HTTP_* variables
// (keeps the token off the command line). In CI the job token is used;
// locally GITLAB_USERNAME/GITLAB_TOKEN (scope api) and TF_PROJECT_ID.
func (r *Runner) gitlabBackend(env string) ([]string, error) {
	const jobTokenUser = "gitlab-ci-token" //nolint:gosec // G101: a fixed user name, not a secret
	api, project, user := r.Getenv("CI_API_V4_URL"), r.Getenv("CI_PROJECT_ID"), jobTokenUser
	secret := r.Getenv("CI_JOB_TOKEN")
	if r.CI() != GitLab {
		if err := r.require("TF_PROJECT_ID", "GITLAB_USERNAME", "GITLAB_TOKEN"); err != nil {
			return nil, err
		}
		api, project, user = "https://gitlab.com/api/v4", r.Getenv("TF_PROJECT_ID"), r.Getenv("GITLAB_USERNAME")
		secret = r.Getenv("GITLAB_TOKEN")
		if v := r.Getenv("GITLAB_API_URL"); v != "" {
			api = v
		}
	}
	if api == "" || project == "" || secret == "" {
		return nil, fmt.Errorf("GitLab state backend: CI_API_V4_URL, CI_PROJECT_ID and CI_JOB_TOKEN are required")
	}
	addr := fmt.Sprintf("%s/projects/%s/terraform/state/%s", strings.TrimRight(api, "/"), project, env)
	return []string{
		"TF_HTTP_ADDRESS=" + addr,
		"TF_HTTP_LOCK_ADDRESS=" + addr + "/lock",
		"TF_HTTP_UNLOCK_ADDRESS=" + addr + "/lock",
		"TF_HTTP_USERNAME=" + user,
		"TF_HTTP_PASSWORD=" + secret,
		"TF_HTTP_LOCK_METHOD=POST",
		"TF_HTTP_UNLOCK_METHOD=DELETE",
		"TF_HTTP_RETRY_WAIT_MIN=5",
	}, nil
}

// TF runs plan, apply or destroy (after init) with extra arguments.
func (r *Runner) TF(ctx context.Context, env, action string, extra ...string) error {
	return r.tf(ctx, env, action, r.ErrOut, extra...)
}

// tf is TF with the command's stderr going to stderr (to inspect it).
func (r *Runner) tf(ctx context.Context, env, action string, stderr io.Writer, extra ...string) error {
	var args []string
	switch action {
	case "plan":
		args = []string{"plan", "-input=false", "-lock-timeout=5m"}
	case "apply", "destroy":
		args = []string{action, "-input=false", "-lock-timeout=5m", "-auto-approve"}
	default:
		return fmt.Errorf("unknown action %q (plan, apply or destroy)", action)
	}
	if err := r.TFInit(ctx, env); err != nil {
		return err
	}
	dir, _ := r.envDir(env)
	cmdEnv := r.httpEnv(env)
	if action == "destroy" && r.Getenv("TF_VAR_o11yctl_image") == "" {
		cmdEnv = append(cmdEnv, "TF_VAR_o11yctl_image="+destroyImage)
	}
	return r.runTo(ctx, Cmd{Name: "terraform", Args: append(append([]string{"-chdir=" + dir}, args...), extra...), Env: cmdEnv}, stderr)
}

// httpEnv repeats the GitLab backend settings for commands after init
// (state locking and reads go through the backend too).
func (r *Runner) httpEnv(env string) []string {
	if r.backend() != BackendGitLab {
		return nil
	}
	e, err := r.gitlabBackend(env)
	if err != nil {
		return nil
	}
	return e
}

// tfOutput reads one output of an initialized environment.
func (r *Runner) tfOutput(ctx context.Context, env, name string) (string, error) {
	dir, err := r.envDir(env)
	if err != nil {
		return "", err
	}
	return r.output(ctx, Cmd{Name: "terraform", Args: []string{"-chdir=" + dir, "output", "-raw", name}, Env: r.httpEnv(env)})
}

// initQuiet initializes an environment only to read its outputs.
func (r *Runner) initQuiet(ctx context.Context, env string) error {
	out := r.Out
	r.Out = discard{}
	defer func() { r.Out = out }()
	return r.TFInit(ctx, env)
}

type discard struct{}

func (discard) Write(p []byte) (int, error) { return len(p), nil }
