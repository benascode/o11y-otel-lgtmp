package ops

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// CI is the pipeline the process runs in.
type CI int

// The supported pipelines.
const (
	Local CI = iota
	GitHub
	GitLab
)

// CI detects the pipeline from its predefined variables.
func (r *Runner) CI() CI {
	switch {
	case r.Getenv("GITHUB_ACTIONS") == "true":
		return GitHub
	case r.Getenv("GITLAB_CI") == "true":
		return GitLab
	}
	return Local
}

// tfVarSources maps CI variables to Terraform inputs. GitHub workflows
// set TF_VAR_* in their env: blocks; GitLab passes the CI/CD variables
// under their own names. A TF_VAR_* already set always wins.
var tfVarSources = []struct {
	src, tfVar string
	// optional: only passed when non-empty, so the Terraform default
	// applies otherwise.
	optional bool
}{
	{"CERT_MANAGER_CLIENT_ID", "cert_manager_client_id", false},
	{"CERT_MANAGER_CLIENT_SECRET", "cert_manager_client_secret", false},
	{"GRAFANA_ADMIN_PASSWORD", "grafana_admin_password", false},
	{"OPENCLAW_HOOKS_TOKEN", "openclaw_hooks_token", false},
	{"OPENCLAW_GATEWAY_TOKEN", "openclaw_gateway_token", false},
	{"ANTHROPIC_SETUP_TOKEN", "anthropic_setup_token", false},
	{"OPENCLAW_MODEL", "openclaw_model", true},
	{"AGENT_NAME", "openclaw_agent_name", true},
	{"ORGANISATION_NAME", "openclaw_organisation_name", true},
	{"OPERATOR_NAME", "openclaw_operator_name", true},
}

// mappedEnv returns the variables Terraform and the Azure CLI need that
// the pipeline provides under other names.
func (r *Runner) mappedEnv() []string {
	var env []string
	set := func(k, v string) {
		if r.Getenv(k) == "" {
			env = append(env, k+"="+v)
		}
	}
	ci := r.CI()
	for _, m := range tfVarSources {
		v := r.Getenv(m.src)
		if v == "" && (m.optional || ci != GitLab) {
			continue
		}
		set("TF_VAR_"+m.tfVar, v)
	}
	// GitLab signs in with a service principal secret (GitHub: OIDC,
	// ARM_* set by the workflow).
	if ci == GitLab && r.Getenv("AZURE_CLIENT_ID") != "" {
		set("ARM_CLIENT_ID", r.Getenv("AZURE_CLIENT_ID"))
		set("ARM_CLIENT_SECRET", r.Getenv("AZURE_CLIENT_SECRET"))
		set("ARM_TENANT_ID", r.Getenv("AZURE_TENANT_ID"))
		set("ARM_SUBSCRIPTION_ID", r.Getenv("AZURE_SUBSCRIPTION_ID"))
	}
	return env
}

// mask keeps a secret value out of the GitHub job log. GitLab masks its
// CI/CD variables itself; derived values are never printed there.
func (r *Runner) mask(v string) {
	if v != "" && r.CI() == GitHub {
		fmt.Fprintf(r.Out, "::add-mask::%s\n", v)
	}
}

// warn prints a warning, as an annotation on GitHub.
func (r *Runner) warn(msg string) {
	if r.CI() == GitHub {
		fmt.Fprintf(r.Out, "::warning::%s\n", msg)
		return
	}
	fmt.Fprintf(r.Out, "WARNING: %s\n", msg)
}

// setOutputs appends key=value lines to $GITHUB_OUTPUT (if set) and
// prints them.
func (r *Runner) setOutputs(kv [][2]string) error {
	var b strings.Builder
	for _, p := range kv {
		if strings.ContainsAny(p[1], "\r\n") {
			return fmt.Errorf("output %s: multi-line values are not supported", p[0])
		}
		fmt.Fprintf(&b, "%s=%s\n", p[0], p[1])
	}
	fmt.Fprint(r.Out, b.String())
	path := r.Getenv("GITHUB_OUTPUT")
	if path == "" {
		return nil
	}
	f, err := os.OpenFile(filepath.Clean(path), os.O_APPEND|os.O_WRONLY|os.O_CREATE, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.WriteString(b.String()); err != nil {
		_ = f.Close()
		return err
	}
	return f.Close()
}

// tmpDir is the scratch directory for key material, removed by Cleanup.
func (r *Runner) tmpDir() (string, error) {
	base := r.Getenv("RUNNER_TEMP")
	if base == "" {
		base = os.TempDir()
	}
	dir := filepath.Join(base, "otel-demo")
	return dir, os.MkdirAll(dir, 0o700)
}

func (r *Runner) require(names ...string) error {
	var missing []string
	for _, n := range names {
		if r.Getenv(n) == "" {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("not set: %s", strings.Join(missing, ", "))
	}
	return nil
}

// SetOutput sets one GitHub output.
func (r *Runner) SetOutput(key, value string) error {
	return r.setOutputs([][2]string{{key, value}})
}

// ImageOutputs sets the outputs name and, with a tag, tag and ref.
func (r *Runner) ImageOutputs(name, tag string) error {
	kv := [][2]string{{"name", name}}
	if tag != "" {
		kv = append(kv, [2]string{"tag", tag}, [2]string{"ref", name + ":" + tag})
	}
	return r.setOutputs(kv)
}

// PlatformImage resolves an image index (name@sha256:...) to the image
// manifest of one platform and sets the outputs image=name@<its digest>
// and digest.
// Pinning that digest instead of the index keeps a redeploy of the same
// source a no-op: the image manifest is reproducible, the attestation
// manifests in the index (build times, SBOM IDs) are not.
func (r *Runner) PlatformImage(ctx context.Context, index, platform string) error {
	name, _, ok := strings.Cut(index, "@sha256:")
	if !ok {
		return fmt.Errorf("%s: not pinned by digest", index)
	}
	goos, goarch, ok := strings.Cut(platform, "/")
	if !ok {
		return fmt.Errorf("platform %q: want os/arch", platform)
	}
	raw, err := r.output(ctx, Cmd{Name: "docker", Args: []string{"buildx", "imagetools", "inspect", "--raw", index}})
	if err != nil {
		return err
	}
	var idx struct {
		Manifests []struct {
			Digest   string `json:"digest"`
			Platform struct {
				OS           string `json:"os"`
				Architecture string `json:"architecture"`
			} `json:"platform"`
		} `json:"manifests"`
	}
	if err := json.Unmarshal([]byte(raw), &idx); err != nil {
		return fmt.Errorf("%s: %w", index, err)
	}
	for _, m := range idx.Manifests {
		if m.Platform.OS == goos && m.Platform.Architecture == goarch {
			return r.setOutputs([][2]string{{"image", name + "@" + m.Digest}, {"digest", m.Digest}})
		}
	}
	return fmt.Errorf("%s: no %s manifest", index, platform)
}
