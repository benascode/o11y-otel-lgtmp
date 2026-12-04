package ops

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"
)

// AzureBootstrap is the input of the one-time Azure bootstrap.
type AzureBootstrap struct {
	GitHubRepo        string // <owner>/<repo>
	ResourceGroup     string
	VNet              string
	Environment       string // GitHub environment of the deploy jobs
	Container         string
	Identity          string
	StorageAccount    string // default: derived from subscription + group
	OIDCSubjectPrefix string // override when AADSTS700213 names another subject
	GitHubAPI         string // default https://api.github.com
}

const networkContributor = "4d97b98b-1d4f-4787-a291-c67834d212e7"

// BootstrapAzure creates (idempotent, safe to re-run) the Terraform state
// storage account (Entra ID auth only, versioning, 30 days soft delete),
// the deploy identity with GitHub OIDC federated credentials and its role
// assignments, and prints the repository variables to set.
func (r *Runner) BootstrapAzure(ctx context.Context, b AzureBootstrap) error {
	if b.GitHubRepo == "" || b.ResourceGroup == "" {
		return errors.New("--github-repo and --resource-group are required")
	}
	az := func(args ...string) (string, error) {
		return r.output(ctx, Cmd{Name: "az", Args: args})
	}
	sub, err := az("account", "show", "--query", "id", "-o", "tsv")
	if err != nil {
		return err
	}
	tenant, err := az("account", "show", "--query", "tenantId", "-o", "tsv")
	if err != nil {
		return err
	}
	location, err := az("group", "show", "-n", b.ResourceGroup, "--query", "location", "-o", "tsv")
	if err != nil {
		return err
	}
	r.logf("Subscription %s, resource group %s (%s)", sub, b.ResourceGroup, location)

	// Storage account names: 3-24 lowercase alphanumerics, globally
	// unique -> stable suffix derived from subscription + group.
	sa := b.StorageAccount
	if sa == "" {
		h := sha256.Sum256([]byte(sub + "/" + b.ResourceGroup))
		sa = "stotelstate" + hex.EncodeToString(h[:])[:10]
	}
	r.logf("State storage account %s", sa)
	if _, err := az("storage", "account", "create", "-g", b.ResourceGroup, "-n", sa, "-l", location,
		"--sku", "Standard_ZRS", "--kind", "StorageV2", "--min-tls-version", "TLS1_2", "--https-only", "true",
		"--allow-blob-public-access", "false", "--allow-shared-key-access", "false", "-o", "none"); err != nil {
		return err
	}
	if _, err := az("storage", "account", "blob-service-properties", "update", "-g", b.ResourceGroup, "--account-name", sa,
		"--enable-versioning", "true", "--enable-delete-retention", "true", "--delete-retention-days", "30",
		"--enable-container-delete-retention", "true", "--container-delete-retention-days", "30", "-o", "none"); err != nil {
		return err
	}
	saID, err := az("storage", "account", "show", "-g", b.ResourceGroup, "-n", sa, "--query", "id", "-o", "tsv")
	if err != nil {
		return err
	}

	// Data-plane access for the person running this, to create the container.
	me, err := az("ad", "signed-in-user", "show", "--query", "id", "-o", "tsv")
	if err != nil {
		return err
	}
	_, _, _ = r.outputErr(ctx, Cmd{Name: "az", Args: []string{"role", "assignment", "create", "--assignee-object-id", me,
		"--assignee-principal-type", "User", "--role", "Storage Blob Data Contributor", "--scope", saID, "-o", "none"}})
	r.logf("Creating container %s (waits for the role assignment to propagate)", b.Container)
	if err := retry(ctx, 18, 10*time.Second, func() error {
		_, _, err := r.outputErr(ctx, Cmd{Name: "az", Args: []string{"storage", "container", "create", "--account-name", sa,
			"-n", b.Container, "--auth-mode", "login", "-o", "none"}})
		return err
	}); err != nil {
		return fmt.Errorf("container %s: %w", b.Container, err)
	}

	r.logf("Managed identity %s", b.Identity)
	if _, err := az("identity", "create", "-g", b.ResourceGroup, "-n", b.Identity, "-l", location, "-o", "none"); err != nil {
		return err
	}
	clientID, err := az("identity", "show", "-g", b.ResourceGroup, "-n", b.Identity, "--query", "clientId", "-o", "tsv")
	if err != nil {
		return err
	}
	principalID, err := az("identity", "show", "-g", b.ResourceGroup, "-n", b.Identity, "--query", "principalId", "-o", "tsv")
	if err != nil {
		return err
	}

	// OIDC subject: repositories created since 2026 put immutable IDs into
	// the token subject (repo:<owner>@<owner-id>/<repo>@<repo-id>:...),
	// older ones use repo:<owner>/<repo>:... - both are registered.
	federate := func(name, subject string) error {
		args := []string{"-g", b.ResourceGroup, "--identity-name", b.Identity, "-n", name,
			"--issuer", "https://token.actions.githubusercontent.com", "--subject", subject,
			"--audiences", "api://AzureADTokenExchange", "-o", "none"}
		if _, _, err := r.outputErr(ctx, Cmd{Name: "az", Args: append([]string{"identity", "federated-credential", "create"}, args...)}); err != nil {
			if _, err := az(append([]string{"identity", "federated-credential", "update"}, args...)...); err != nil {
				return err
			}
		}
		r.logf("  federated: %s", subject)
		return nil
	}
	envName := "github-env-" + b.Environment
	if b.OIDCSubjectPrefix != "" {
		if err := federate(envName, b.OIDCSubjectPrefix+":environment:"+b.Environment); err != nil {
			return err
		}
	} else {
		if err := federate(envName, "repo:"+b.GitHubRepo+":environment:"+b.Environment); err != nil {
			return err
		}
		subject, err := immutableSubject(ctx, b.GitHubAPI, b.GitHubRepo)
		if err != nil {
			return err
		}
		if err := federate(envName+"-ids", subject+":environment:"+b.Environment); err != nil {
			return err
		}
	}

	rgID, err := az("group", "show", "-n", b.ResourceGroup, "--query", "id", "-o", "tsv")
	if err != nil {
		return err
	}
	vnetID, err := az("network", "vnet", "show", "-g", b.ResourceGroup, "-n", b.VNet, "--query", "id", "-o", "tsv")
	if err != nil {
		return err
	}
	// Constrained delegation: may only grant/remove Network Contributor
	// (the AKS identity needs it on the VNet).
	condition := fmt.Sprintf("((!(ActionMatches{'Microsoft.Authorization/roleAssignments/write'})) OR (@Request[Microsoft.Authorization/roleAssignments:RoleDefinitionId] ForAnyOfAnyValues:GuidEquals {%[1]s})) AND ((!(ActionMatches{'Microsoft.Authorization/roleAssignments/delete'})) OR (@Resource[Microsoft.Authorization/roleAssignments:RoleDefinitionId] ForAnyOfAnyValues:GuidEquals {%[1]s}))", networkContributor)
	r.logf("Role assignments for %s", b.Identity)
	for _, a := range [][3]string{
		{"Contributor", rgID, ""},
		{"Storage Blob Data Contributor", saID, ""},
		{"Role Based Access Control Administrator", vnetID, condition},
	} {
		args := []string{"role", "assignment", "create", "--assignee-object-id", principalID,
			"--assignee-principal-type", "ServicePrincipal", "--role", a[0], "--scope", a[1], "-o", "none"}
		if a[2] != "" {
			args = append(args, "--condition", a[2], "--condition-version", "2.0")
		}
		// A fresh identity can take a moment to show up in Entra ID.
		if err := retry(ctx, 12, 10*time.Second, func() error {
			_, _, err := r.outputErr(ctx, Cmd{Name: "az", Args: args})
			return err
		}); err != nil {
			return fmt.Errorf("role %s: %w", a[0], err)
		}
		r.logf("  role: %s", a[0])
	}

	fmt.Fprintf(r.Out, `
Done. Set these as repository variables or as secrets of the environment
%q (masked in logs) - the workflows read either:

  AZURE_TENANT_ID          %s
  AZURE_SUBSCRIPTION_ID    %s
  AZURE_CLIENT_ID          %s
  TFSTATE_RESOURCE_GROUP   %s
  TFSTATE_STORAGE_ACCOUNT  %s
  TFSTATE_CONTAINER        %s

The environment %q must allow deployments from main only.
Remaining settings and secrets: README "Configuration".
`, b.Environment, tenant, sub, clientID, b.ResourceGroup, sa, b.Container, b.Environment)
	return nil
}

// immutableSubject reads owner and repository IDs from the GitHub API
// (public repository: no token needed).
func immutableSubject(ctx context.Context, api, repo string) (string, error) {
	if api == "" {
		api = "https://api.github.com"
	}
	var info struct {
		ID    int64  `json:"id"`
		Name  string `json:"name"`
		Owner struct {
			Login string `json:"login"`
			ID    int64  `json:"id"`
		} `json:"owner"`
	}
	if err := getJSON(ctx, strings.TrimRight(api, "/")+"/repos/"+repo, &info); err != nil {
		return "", fmt.Errorf("could not read %s from the GitHub API - is it public and spelled correctly? %w", repo, err)
	}
	if info.ID == 0 || info.Owner.ID == 0 {
		return "", fmt.Errorf("GitHub API: no IDs for %s", repo)
	}
	return fmt.Sprintf("repo:%s@%d/%s@%d", info.Owner.Login, info.Owner.ID, info.Name, info.ID), nil
}

func getJSON(ctx context.Context, url string, v any) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("GET %s: HTTP %d", url, resp.StatusCode)
	}
	return json.NewDecoder(io.LimitReader(resp.Body, 10<<20)).Decode(v)
}

func retry(ctx context.Context, attempts int, wait time.Duration, f func() error) error {
	var err error
	for i := range attempts {
		if err = f(); err == nil {
			return nil
		}
		if i < attempts-1 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
		}
	}
	return err
}

// RunnerBootstrap is the input of the GitHub runner installation.
type RunnerBootstrap struct {
	GitHubRepo string
	Token      string // registration token, valid for one hour
	Count      int
	Version    string
	User       string
	Labels     string
	GitHubAPI  string
}

var runnerSHA = regexp.MustCompile(`<!-- BEGIN SHA linux-x64 -->([0-9a-f]{64})`)

// BootstrapRunner installs self-hosted GitHub Actions runners (one job
// at a time each) on the management VM, as services of a dedicated
// non-login user in the docker group. Run as root.
func (r *Runner) BootstrapRunner(ctx context.Context, b RunnerBootstrap) error {
	if b.GitHubRepo == "" || b.Token == "" {
		return errors.New("--github-repo and RUNNER_TOKEN are required")
	}
	if os.Geteuid() != 0 {
		return errors.New("run as root (sudo)")
	}
	if _, _, err := r.outputErr(ctx, Cmd{Name: "docker", Args: []string{"version"}}); err != nil {
		return errors.New("docker is required (already installed for the GitLab runner)")
	}
	if _, _, err := r.outputErr(ctx, Cmd{Name: "id", Args: []string{b.User}}); err != nil {
		if err := r.run(ctx, Cmd{Name: "useradd", Args: []string{"--system", "--create-home", "--shell", "/usr/sbin/nologin", b.User}}); err != nil {
			return err
		}
	}
	if err := r.run(ctx, Cmd{Name: "usermod", Args: []string{"-aG", "docker", b.User}}); err != nil {
		return err
	}

	// The release notes publish the SHA-256 of every package; check it.
	api := b.GitHubAPI
	if api == "" {
		api = "https://api.github.com"
	}
	var rel struct {
		Body string `json:"body"`
	}
	if err := getJSON(ctx, api+"/repos/actions/runner/releases/tags/v"+b.Version, &rel); err != nil {
		return err
	}
	m := runnerSHA.FindStringSubmatch(rel.Body)
	if m == nil {
		return fmt.Errorf("no published linux-x64 checksum for runner v%s", b.Version)
	}
	tarball, err := download(ctx, fmt.Sprintf("https://github.com/actions/runner/releases/download/v%[1]s/actions-runner-linux-x64-%[1]s.tar.gz", b.Version), m[1])
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(tarball) }()

	host, _ := os.Hostname()
	for i := 1; i <= b.Count; i++ {
		dir := fmt.Sprintf("/opt/actions-runner-%d", i)
		name := fmt.Sprintf("%s-%d", host, i)
		if _, err := os.Stat(filepath.Join(dir, ".runner")); err == nil {
			r.logf("%s already configured, skipping", name)
			continue
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		if err := ExtractTarGz(tarball, dir); err != nil {
			return err
		}
		if err := r.run(ctx, Cmd{Name: "chown", Args: []string{"-R", b.User + ":" + b.User, dir}}); err != nil {
			return err
		}
		if err := r.run(ctx, Cmd{Name: filepath.Join(dir, "bin", "installdependencies.sh"), Quiet: true}); err != nil {
			return err
		}
		// The token goes through the environment (the runner reads
		// ACTIONS_RUNNER_INPUT_<ARG>), not the process list; runuser
		// keeps the environment.
		if err := r.run(ctx, Cmd{Name: "runuser", Dir: dir, Args: []string{"-u", b.User, "--", "./config.sh", "--unattended",
			"--url", "https://github.com/" + b.GitHubRepo, "--name", name,
			"--labels", b.Labels, "--work", "_work", "--replace"},
			Env: []string{"ACTIONS_RUNNER_INPUT_TOKEN=" + b.Token}}); err != nil {
			return err
		}
		for _, a := range [][]string{{"install", b.User}, {"start"}} {
			if err := r.run(ctx, Cmd{Name: "./svc.sh", Args: a, Dir: dir}); err != nil {
				return err
			}
		}
	}
	r.logf("Runners registered - check Settings -> Actions -> Runners.")
	return nil
}

// download fetches url to a temporary file and checks its SHA-256.
func download(ctx context.Context, url, wantSHA string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return "", err
	}
	resp, err := (&http.Client{Timeout: 10 * time.Minute}).Do(req)
	if err != nil {
		return "", err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("GET %s: HTTP %d", url, resp.StatusCode)
	}
	f, err := os.CreateTemp("", "download-*")
	if err != nil {
		return "", err
	}
	h := sha256.New()
	if _, err := io.Copy(io.MultiWriter(f, h), resp.Body); err != nil {
		_ = f.Close()
		_ = os.Remove(f.Name())
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	if got := hex.EncodeToString(h.Sum(nil)); got != wantSHA {
		_ = os.Remove(f.Name())
		return "", fmt.Errorf("%s: checksum %s, want %s", url, got, wantSHA)
	}
	return f.Name(), nil
}

// maxMember bounds one file of an archive (the runner tarball's largest
// is far below).
const maxMember = 1 << 31

// ExtractTarGz unpacks a tar.gz (release tarball, git archive) (files, directories and
// relative symlinks that stay inside dir).
func ExtractTarGz(archive, dir string) error {
	f, err := os.Open(filepath.Clean(archive))
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return err
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return err
	}
	defer func() { _ = root.Close() }()
	tr := tar.NewReader(gz)
	for {
		h, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		name := filepath.Clean(h.Name)
		switch h.Typeflag {
		case tar.TypeDir:
			if err := root.MkdirAll(name, 0o755); err != nil {
				return err
			}
		case tar.TypeReg:
			if h.Size > maxMember {
				return fmt.Errorf("%s: %d bytes, more than %d", h.Name, h.Size, int64(maxMember))
			}
			if err := root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
				return err
			}
			w, err := root.OpenFile(name, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, os.FileMode(h.Mode)&0o755)
			if err != nil {
				return err
			}
			if _, err := io.Copy(w, io.LimitReader(tr, maxMember)); err != nil {
				_ = w.Close()
				return err
			}
			if err := w.Close(); err != nil {
				return err
			}
		case tar.TypeSymlink:
			// The check itself: the link must resolve inside the target
			// (os.Root refuses to follow it out anyway).
			if filepath.IsAbs(h.Linkname) || !filepath.IsLocal(filepath.Join(filepath.Dir(name), h.Linkname)) { //nolint:gosec // G305: this is the traversal check
				return fmt.Errorf("%s: symlink leaves the target directory", h.Name)
			}
			if err := root.MkdirAll(filepath.Dir(name), 0o755); err != nil {
				return err
			}
			if err := root.Symlink(h.Linkname, name); err != nil && !errors.Is(err, os.ErrExist) {
				return err
			}
		case tar.TypeXGlobalHeader:
		default:
			return fmt.Errorf("%s: unsupported entry type %c", h.Name, h.Typeflag)
		}
	}
}
