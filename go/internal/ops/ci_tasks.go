package ops

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
)

// Kubeconfig fetches the AKS credentials. GitHub signs in beforehand
// (azure/login, OIDC); GitLab signs in here with its service principal.
func (r *Runner) Kubeconfig(ctx context.Context) error {
	if err := r.require("AZURE_RESOURCE_GROUP", "AKS_CLUSTER_NAME"); err != nil {
		return err
	}
	if r.CI() == GitLab {
		if err := r.AzLogin(ctx); err != nil {
			return err
		}
	}
	if err := r.run(ctx, Cmd{Name: "az", Args: []string{"aks", "get-credentials", "-g", r.Getenv("AZURE_RESOURCE_GROUP"),
		"-n", r.Getenv("AKS_CLUSTER_NAME"), "--overwrite-existing", "--only-show-errors"}}); err != nil {
		return err
	}
	if err := r.run(ctx, Cmd{Name: "kubectl", Args: []string{"config", "current-context"}}); err != nil {
		return err
	}
	return r.run(ctx, Cmd{Name: "kubectl", Args: []string{"get", "nodes"}})
}

// AzLogin signs the Azure CLI in with the service principal of the
// GitLab pipeline (AZURE_CLIENT_ID/_SECRET/_TENANT_ID/_SUBSCRIPTION_ID).
func (r *Runner) AzLogin(ctx context.Context) error {
	if err := r.require("AZURE_CLIENT_ID", "AZURE_CLIENT_SECRET", "AZURE_TENANT_ID", "AZURE_SUBSCRIPTION_ID"); err != nil {
		return err
	}
	// --password=@- reads the secret from stdin (Azure CLI's @file
	// expansion), so it never shows up in the process list.
	if err := r.run(ctx, Cmd{Name: "az", Args: []string{"login", "--service-principal", "-u", r.Getenv("AZURE_CLIENT_ID"),
		"--password=@-", "--tenant", r.Getenv("AZURE_TENANT_ID"), "--output", "none"},
		Stdin: strings.NewReader(r.Getenv("AZURE_CLIENT_SECRET"))}); err != nil {
		return err
	}
	return r.run(ctx, Cmd{Name: "az", Args: []string{"account", "set", "--subscription", r.Getenv("AZURE_SUBSCRIPTION_ID")}})
}

// Cleanup is the last step of every self-hosted job: the jobs run as
// root in the CI image on a persistent VM, so the sensitive files they
// leave behind go - SSH/WinRM key material, the generated inventory
// (Windows admin password), kubeconfigs and Terraform working
// directories. Deliberately not a full workspace wipe: post-job steps
// load .github/actions/ from the workspace after this step.
func (r *Runner) Cleanup() error {
	var errs []error
	rm := func(p string) {
		if err := os.RemoveAll(p); err != nil {
			errs = append(errs, err)
		}
	}
	if dir, err := r.tmpDir(); err == nil {
		rm(dir)
	}
	rm(filepath.Join(r.Root, "ansible", "inventory", "generated.ini"))
	envs, _ := filepath.Glob(filepath.Join(r.Root, "terraform", "environments", "*"))
	for _, e := range envs {
		rm(filepath.Join(e, ".terraform-kubeconfig"))
		rm(filepath.Join(e, ".terraform"))
		rm(filepath.Join(e, "backend_override.tf"))
	}
	// The job's kubeconfig - never a developer's own outside CI.
	if home, err := os.UserHomeDir(); err == nil && r.CI() != Local {
		rm(filepath.Join(home, ".kube"))
	}
	return errors.Join(errs...)
}

// ImageTag is the tag of the o11yctl image for the current source:
// "src-" + a hash over go.mod, go.sum, the Dockerfile and the non-test
// Go files. The same source always gets the same tag, so the pipelines
// build and push only when go/ changed.
func ImageTag(root string) (string, error) {
	goDir := filepath.Join(root, "go")
	var files []string
	err := filepath.WalkDir(goDir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if d.Name() == "testdata" {
				return filepath.SkipDir
			}
			return nil
		}
		n := d.Name()
		if (strings.HasSuffix(n, ".go") && !strings.HasSuffix(n, "_test.go")) || n == "go.mod" || n == "go.sum" || n == "Dockerfile" {
			rel, err := filepath.Rel(goDir, p)
			if err != nil {
				return err
			}
			files = append(files, filepath.ToSlash(rel))
		}
		return nil
	})
	if err != nil {
		return "", err
	}
	sort.Strings(files)
	sum := sha256.New()
	for _, f := range files {
		data, err := os.ReadFile(filepath.Join(goDir, filepath.FromSlash(f)))
		if err != nil {
			return "", err
		}
		h := sha256.Sum256(data)
		fmt.Fprintf(sum, "%s  ./%s\n", hex.EncodeToString(h[:]), f)
	}
	return "src-" + hex.EncodeToString(sum.Sum(nil))[:16], nil
}

// ImageName is the name of one of the repository's images:
// override as is, else <prefix or ghcr.io/<repository>[/<namespace>]>/<image>,
// lower case (GHCR rejects upper case).
func (r *Runner) ImageName(image, namespace, prefix, override string) (string, error) {
	if override != "" {
		return override, nil
	}
	if prefix == "" {
		repo := r.Getenv("GITHUB_REPOSITORY")
		if repo == "" {
			return "", errors.New("GITHUB_REPOSITORY not set")
		}
		prefix = "ghcr.io/" + strings.ToLower(repo)
		if namespace != "" {
			prefix += "/" + namespace
		}
	}
	return strings.TrimRight(prefix, "/") + "/" + image, nil
}

// Build builds and pushes an image with buildah (GitLab's build jobs,
// quay.io/buildah/stable), authenticated against the project's registry,
// and optionally writes the pushed reference (with digest) to a dotenv
// file. Rootless-friendly settings (STORAGE_DRIVER, BUILDAH_ISOLATION)
// come from the job's environment.
//
// existing (an image pinned by digest) skips the build and only writes
// the dotenv; sourceTag tags the destination with ImageTag.
func (r *Runner) Build(ctx context.Context, contextDir, dockerfile, target, destination, cacheRepo, dotenv, dotenvKey, existing string, sourceTag bool) error {
	if existing != "" {
		if dotenv == "" {
			return errors.New("--existing needs --dotenv")
		}
		r.logf("Using %s, no build", existing)
		return os.WriteFile(dotenv, []byte(dotenvKey+"="+existing+"\n"), 0o600)
	}
	if sourceTag {
		tag, err := ImageTag(r.Root)
		if err != nil {
			return err
		}
		destination += ":" + tag
	}
	if err := r.require("CI_REGISTRY", "CI_REGISTRY_USER", "CI_REGISTRY_PASSWORD"); err != nil {
		return err
	}
	tmp, err := os.MkdirTemp("", "o11yctl-build-")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	// Registry credentials go to a private auth file, removed afterwards;
	// the password reaches buildah on stdin, never as an argument.
	env := []string{"REGISTRY_AUTH_FILE=" + filepath.Join(tmp, "auth.json")}
	if err := r.run(ctx, Cmd{Name: "buildah", Args: []string{"login", "--username", r.Getenv("CI_REGISTRY_USER"), "--password-stdin", r.Getenv("CI_REGISTRY")},
		Env: env, Stdin: strings.NewReader(r.Getenv("CI_REGISTRY_PASSWORD"))}); err != nil {
		return err
	}
	args := []string{"build", "--file", filepath.Join(r.Root, dockerfile), "--tag", destination}
	if target != "" {
		args = append(args, "--target", target)
	}
	if cacheRepo != "" {
		args = append(args, "--layers", "--cache-from", cacheRepo, "--cache-to", cacheRepo)
	}
	args = append(args, filepath.Join(r.Root, contextDir))
	if err := r.run(ctx, Cmd{Name: "buildah", Args: args, Env: env}); err != nil {
		return err
	}
	digestFile := filepath.Join(tmp, "digest")
	if err := r.run(ctx, Cmd{Name: "buildah", Args: []string{"push", "--digestfile", digestFile, destination}, Env: env}); err != nil {
		return err
	}
	if dotenv == "" {
		return nil
	}
	digest, err := os.ReadFile(digestFile) // #nosec G304 -- written by buildah push above
	if err != nil {
		return err
	}
	return os.WriteFile(dotenv, []byte(fmt.Sprintf("%s=%s@%s\n", dotenvKey, destination, strings.TrimSpace(string(digest)))), 0o600)
}

// ScanImages runs trivy against images - the trivy binary, or the
// given trivy image through docker. With warnOnly (GitHub's weekly scan)
// fixable HIGH/CRITICAL CVEs become a warning instead of failing.
func (r *Runner) ScanImages(ctx context.Context, trivyImage string, warnOnly bool, refs ...string) error {
	var failed []string
	for _, ref := range refs {
		r.logf("== %s", ref)
		c := Cmd{Name: "trivy"}
		if trivyImage != "" {
			c = Cmd{Name: "docker", Args: []string{"run", "--rm", "-e", "TRIVY_USERNAME", "-e", "TRIVY_PASSWORD", trivyImage}}
		}
		c.Args = append(c.Args, "image", "--image-src", "remote", "--exit-code", "2",
			"--severity", "HIGH,CRITICAL", "--ignore-unfixed", ref)
		err := r.run(ctx, c)
		var ee *exec.ExitError
		switch {
		case err == nil:
		case errors.As(err, &ee) && ee.ExitCode() == 2:
			if warnOnly {
				r.warn(ref + ": fixable HIGH/CRITICAL CVEs - rebuild the CI images or bump the base image (see the log)")
			} else {
				failed = append(failed, ref)
			}
		default:
			return err
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("fixable HIGH/CRITICAL CVEs in %s", strings.Join(failed, ", "))
	}
	return nil
}

// ValidateTerraform checks formatting and validates every environment
// without a backend.
func (r *Runner) ValidateTerraform(ctx context.Context) error {
	if d := r.Getenv("TF_PLUGIN_CACHE_DIR"); d != "" {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	if err := r.run(ctx, Cmd{Name: "terraform", Args: []string{"fmt", "-check", "-recursive", "-diff", filepath.Join(r.Root, "terraform")}}); err != nil {
		return err
	}
	envs, err := filepath.Glob(filepath.Join(r.Root, "terraform", "environments", "*"))
	if err != nil {
		return err
	}
	var failed []string
	for _, dir := range envs {
		r.logf("== %s", filepath.Base(dir))
		if err := r.run(ctx, Cmd{Name: "terraform", Args: []string{"-chdir=" + dir, "init", "-backend=false", "-input=false"}, Quiet: true}); err != nil {
			failed = append(failed, filepath.Base(dir))
			continue
		}
		if err := r.run(ctx, Cmd{Name: "terraform", Args: []string{"-chdir=" + dir, "validate", "-no-color"}}); err != nil {
			failed = append(failed, filepath.Base(dir))
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("terraform validate failed: %s", strings.Join(failed, ", "))
	}
	return nil
}

// Pages renders the self-service form for GitHub/GitLab Pages into out,
// with the repository URL the form links its requests to.
func (r *Runner) Pages(out, repoURL string) error {
	if repoURL == "" {
		switch r.CI() {
		case GitHub:
			repoURL = r.Getenv("GITHUB_SERVER_URL") + "/" + r.Getenv("GITHUB_REPOSITORY")
		case GitLab:
			repoURL = r.Getenv("CI_PROJECT_URL")
		}
	}
	if repoURL == "" || strings.ContainsAny(repoURL, "\"'<> ") {
		return fmt.Errorf("invalid repository URL %q", repoURL)
	}
	data, err := os.ReadFile(filepath.Join(r.Root, "observability", "onboarding-form", "index.html"))
	if err != nil {
		return err
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(out, "index.html"), []byte(strings.ReplaceAll(string(data), "__REPO_URL__", repoURL)), 0o644) // #nosec G306 -- public web page
}

// CommitOrder is the position of HEAD in its first-parent history
// (newest-wins guard of the tenants rollout).
func (r *Runner) CommitOrder(ctx context.Context) (int, error) {
	out, err := r.output(ctx, Cmd{Name: "git", Args: []string{"-C", r.Root, "rev-list", "--count", "--first-parent", "HEAD"}})
	if err != nil {
		return 0, err
	}
	return strconv.Atoi(out)
}

// Handoff (GitLab tenants:apply) packs the verified main for
// tenants:rollout: a git archive plus PROVISIONED_SHA/_ORDER as dotenv.
func (r *Runner) Handoff(ctx context.Context, archive, dotenv string) error {
	sha, err := r.output(ctx, Cmd{Name: "git", Args: []string{"-C", r.Root, "rev-parse", "HEAD"}})
	if err != nil {
		return err
	}
	order, err := r.CommitOrder(ctx)
	if err != nil {
		return err
	}
	if err := r.run(ctx, Cmd{Name: "git", Args: []string{"-C", r.Root, "archive", "--format=tar.gz", "-o", archive, "HEAD"}}); err != nil {
		return err
	}
	r.logf("Verified main %s - handed to tenants:rollout", sha[:min(12, len(sha))])
	return os.WriteFile(dotenv, []byte(fmt.Sprintf("PROVISIONED_SHA=%s\nPROVISIONED_ORDER=%d\n", sha, order)), 0o600)
}

// Scopes of the deploy and destroy workflows.
var (
	deployScopes  = []string{"infra", "observability-stack", "tenants", "fleets", "instrumentations", "aiops"}
	destroyScopes = []string{"aiops", "fleets", "tenants", "observability-stack", "infra"}
)

// PlanRun turns the inputs of the deploy or destroy workflow into the
// job switches and fleet matrices (GitHub outputs).
func (r *Runner) PlanRun(ctx context.Context, workflow, scope, systems string, planOnly bool, confirm string) error {
	scopes := deployScopes
	if workflow == "destroy" {
		scopes = destroyScopes
		if confirm != "destroy" {
			return errors.New(`safety check: type "destroy" into the confirm field to actually destroy`)
		}
		// A partial fleet teardown before deleting the cluster/VNet
		// would strand the remaining fleet states.
		if scope == "everything" && systems != "all" {
			return errors.New(`scope "everything" destroys all systems - leave systems at "all" or use scope "fleets"`)
		}
	} else if workflow != "deploy" {
		return fmt.Errorf("unknown workflow %q", workflow)
	}
	valid := scope == "everything"
	for _, s := range scopes {
		valid = valid || s == scope
	}
	if !valid {
		return fmt.Errorf("unknown scope %q", scope)
	}
	on := func(s string) bool { return scope == "everything" || scope == s }
	if planOnly && scope != "infra" && scope != "observability-stack" && scope != "aiops" {
		return errors.New("plan_only works for infra, observability-stack and aiops only")
	}
	out := [][2]string{
		{"infra", strconv.FormatBool(on("infra"))},
		{"stack", strconv.FormatBool(on("observability-stack"))},
		{"tenants", strconv.FormatBool(on("tenants"))},
		{"aiops", strconv.FormatBool(on("aiops"))},
	}
	matrices := func(prefix, action, s string) error {
		p, a := []MatrixEntry{}, []MatrixEntry{}
		if on(s) {
			var err error
			if p, a, err = SelectSystems(action, systems); err != nil {
				return err
			}
		}
		pj, _ := json.Marshal(p)
		aj, _ := json.Marshal(a)
		out = append(out, [2]string{prefix + "_platform", string(pj)}, [2]string{prefix + "_apps", string(aj)})
		return nil
	}
	if workflow == "deploy" {
		if err := matrices("fleets", Provision, "fleets"); err != nil {
			return err
		}
		if err := matrices("instr", Instrument, "instrumentations"); err != nil {
			return err
		}
		order, err := r.CommitOrder(ctx)
		if err != nil {
			return err
		}
		out = append(out, [2]string{"commit_order", strconv.Itoa(order)})
	} else if err := matrices("fleets", Destroy, "fleets"); err != nil {
		return err
	}
	return r.setOutputs(out)
}

// confirmDestroy is GitLab's safety check for its destroy jobs.
func (r *Runner) confirmDestroy() error {
	if r.CI() == GitLab && r.Getenv("CONFIRM_DESTROY") != "yes" {
		return errors.New("safety check: set the CI/CD variable CONFIRM_DESTROY=yes when starting the pipeline manually (Run pipeline > Variables) to actually destroy")
	}
	return nil
}
