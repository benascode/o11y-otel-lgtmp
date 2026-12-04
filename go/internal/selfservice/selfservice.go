// Package selfservice turns self-service requests (onboarding, update,
// offboarding of a system) into a pull/merge request: it changes the
// manifest in the CI checkout, regenerates the provisioning files, and
// commits both together on a new branch. It never merges anything - the
// platform owner reviews and merges.
package selfservice

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/repo"

	"go.yaml.in/yaml/v3"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/manifest"
	"github.com/benascode/o11y-otel-lgtmp/go/internal/scm"
	. "github.com/benascode/o11y-otel-lgtmp/go/internal/yamlx"
)

// Mode is the kind of request.
type Mode string

// Request modes, keyed by the variable that carries the system ID.
const (
	Onboard  Mode = "SYSTEM_ID"
	Update   Mode = "UPDATE_SYSTEM_ID"
	Offboard Mode = "OFFBOARDING_SYSTEM_ID"
)

// Modes in the order they are checked.
var Modes = []Mode{Onboard, Update, Offboard}

// Change is one generated file change produced by provisioning.
type Change struct {
	Action  string
	Path    string
	Content []byte
}

// Deps are the collaborators of a request.
type Deps struct {
	Root      string
	Client    scm.Client
	Validator *manifest.Validator
	// Provision regenerates the provisioning files in Root and returns
	// what changed.
	Provision func() ([]Change, error)
	Log       io.Writer
	// Vars returns a request variable (environment variable in CI).
	Vars func(string) string
}

var slugRe = regexp.MustCompile(`[^a-z0-9]+`)

func slugify(name string) string {
	return strings.Trim(slugRe.ReplaceAllString(strings.ToLower(strings.TrimSpace(name)), "-"), "-")
}

// jsonNode converts JSON to a YAML node, keeping the key order.
func jsonNode(raw string) (*yaml.Node, error) {
	dec := json.NewDecoder(strings.NewReader(raw))
	dec.UseNumber()
	n, err := jsonValue(dec)
	if err != nil {
		return nil, err
	}
	if dec.More() {
		return nil, errors.New("trailing data after JSON value")
	}
	return n, nil
}

func jsonValue(dec *json.Decoder) (*yaml.Node, error) {
	tok, err := dec.Token()
	if err != nil {
		return nil, err
	}
	switch t := tok.(type) {
	case json.Delim:
		if t == '[' {
			seq := Seq()
			for dec.More() {
				v, err := jsonValue(dec)
				if err != nil {
					return nil, err
				}
				seq.Content = append(seq.Content, v)
			}
			_, err := dec.Token()
			return seq, err
		}
		m := Map()
		for dec.More() {
			k, err := dec.Token()
			if err != nil {
				return nil, err
			}
			v, err := jsonValue(dec)
			if err != nil {
				return nil, err
			}
			m.Content = append(m.Content, Str(fmt.Sprint(k)), v)
		}
		_, err := dec.Token()
		return m, err
	case string:
		return Str(t), nil
	case json.Number:
		tag := "!!int"
		if strings.ContainsAny(t.String(), ".eE") {
			tag = "!!float"
		}
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: tag, Value: t.String()}, nil
	case bool:
		return Node(t), nil
	default:
		return &yaml.Node{Kind: yaml.ScalarNode, Tag: "!!null", Value: "null"}, nil
	}
}

func (d *Deps) require(names ...string) error {
	var missing []string
	for _, n := range names {
		if d.Vars(n) == "" {
			missing = append(missing, n)
		}
	}
	if len(missing) > 0 {
		return fmt.Errorf("missing required variables: %s", strings.Join(missing, ", "))
	}
	return nil
}

func (d *Deps) validate(n *yaml.Node) error {
	var raw any
	if err := n.Decode(&raw); err != nil {
		return err
	}
	if errs := d.Validator.Errors(raw); len(errs) > 0 {
		return fmt.Errorf("manifest failed schema validation:\n  - %s", strings.Join(errs, "\n  - "))
	}
	return nil
}

func render(n *yaml.Node) (string, error) {
	data, err := Encode(n)
	if err != nil {
		return "", err
	}
	return "---\n" + string(data), nil
}

// findManifest returns the single manifest file of a system ID.
func (d *Deps) findManifest(systemID, what string) (string, error) {
	var matches []string
	for _, sub := range manifest.Subdirs {
		m, _ := filepath.Glob(filepath.Join(d.Root, repo.Manifests, sub, systemID+"-*.yml"))
		matches = append(matches, m...)
	}
	switch len(matches) {
	case 0:
		return "", fmt.Errorf("no manifest found for system_id %q under observability/manifests/{platforms,applications}/ - nothing to %s", systemID, what)
	case 1:
		return matches[0], nil
	default:
		sort.Strings(matches)
		return "", fmt.Errorf("ambiguous: multiple manifests match system_id %q: %v", systemID, matches)
	}
}

func (d *Deps) rel(p string) string {
	r, err := filepath.Rel(d.Root, p)
	if err != nil {
		return p
	}
	return filepath.ToSlash(r)
}

// submit regenerates the provisioning files and opens the request with
// the manifest action plus the generated changes in one commit.
func (d *Deps) submit(ctx context.Context, branch, title, description, what string, first scm.Action) (string, error) {
	fmt.Fprintln(d.Log, "Running provision for the "+what+"...")
	changes, err := d.Provision()
	if err != nil {
		return "", err
	}
	defaultBranch := d.Vars("CI_DEFAULT_BRANCH")
	if defaultBranch == "" {
		return "", errors.New("missing required variable: CI_DEFAULT_BRANCH")
	}
	base := d.Vars("CI_COMMIT_SHA")
	if base == "" {
		base = defaultBranch
	}
	fmt.Fprintf(d.Log, "Creating branch %s...\n", branch)
	sha, err := d.Client.CreateBranch(ctx, branch, base)
	if err != nil {
		return "", err
	}
	actions := []scm.Action{first}
	for _, c := range changes {
		actions = append(actions, scm.Action{Action: c.Action, FilePath: c.Path, Content: string(c.Content)})
	}
	fmt.Fprintf(d.Log, "Committing %s and %d generated file change(s)...\n", first.FilePath, len(changes))
	if err := d.Client.CreateCommit(ctx, branch, sha, title, actions); err != nil {
		return "", err
	}
	fmt.Fprintln(d.Log, "Opening merge request...")
	url, err := d.Client.CreateMergeRequest(ctx, scm.MergeRequest{SourceBranch: branch, TargetBranch: defaultBranch, Title: title, Description: description})
	if err != nil {
		return "", err
	}
	fmt.Fprintf(d.Log, "Merge request created: %s\n", url)
	return url, nil
}

// RunOnboard creates the manifest of a new system from SYSTEM_ID,
// SYSTEM_TYPE, SYSTEM_NAME, OWNER_TEAM, OWNER_CONTACT, COST_CENTER,
// DASHBOARD_TEMPLATE, ENVIRONMENTS_JSON and optional PLATFORM_REFS_JSON.
func RunOnboard(ctx context.Context, d *Deps) (string, error) {
	if err := d.require("SYSTEM_ID", "SYSTEM_TYPE", "SYSTEM_NAME", "OWNER_TEAM", "OWNER_CONTACT", "COST_CENTER", "DASHBOARD_TEMPLATE", "ENVIRONMENTS_JSON"); err != nil {
		return "", err
	}
	envs, err := jsonNode(d.Vars("ENVIRONMENTS_JSON"))
	if err != nil {
		return "", fmt.Errorf("ENVIRONMENTS_JSON: %w", err)
	}
	id, typ, name := d.Vars("SYSTEM_ID"), d.Vars("SYSTEM_TYPE"), d.Vars("SYSTEM_NAME")
	pairs := []Pair{
		KV("system_id", id),
		KV("type", typ),
		KV("name", name),
		KV("owner", Map(KV("team", d.Vars("OWNER_TEAM")), KV("contact", d.Vars("OWNER_CONTACT")))),
		KV("cost_center", d.Vars("COST_CENTER")),
		KV("dashboard_template", d.Vars("DASHBOARD_TEMPLATE")),
		KV("environments", envs),
	}
	if refs := strings.TrimSpace(d.Vars("PLATFORM_REFS_JSON")); refs != "" {
		n, err := jsonNode(refs)
		if err != nil {
			return "", fmt.Errorf("PLATFORM_REFS_JSON: %w", err)
		}
		pairs = append(pairs, KV("platform_refs", n))
	}
	m := Map(pairs...)
	if err := d.validate(m); err != nil {
		return "", err
	}
	sub := "applications"
	if typ == "platform" {
		sub = "platforms"
	}
	rel := filepath.ToSlash(filepath.Join(repo.Manifests, sub, id+"-"+slugify(name)+".yml"))
	path := filepath.Join(d.Root, filepath.FromSlash(rel))
	if _, err := os.Stat(path); err == nil {
		return "", fmt.Errorf("%s already exists - onboarding only creates new systems; use an update request or a normal pull request", rel)
	}
	files, err := manifest.LoadAll(d.Root)
	if err != nil {
		return "", err
	}
	for _, f := range files {
		if f.Manifest.SystemID == id {
			return "", fmt.Errorf("system_id %s is already onboarded (%s)", id, f.Rel)
		}
	}
	content, err := render(m)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		return "", err
	}
	title := fmt.Sprintf("Onboard %s (%s)", name, id)
	desc := fmt.Sprintf("Automated onboarding request for **%s** (`%s`, type `%s`).\n\n"+
		"Submitted via the self-service onboarding pipeline - review and merge to provision it. "+
		"See docs/self-service.md#onboarding-process.", name, id, typ)
	return d.submit(ctx, "onboard/"+id+"-"+slugify(name), title, desc, "new manifest",
		scm.Action{Action: "create", FilePath: rel, Content: content})
}

// RunUpdate replaces owner and environments of an onboarded system
// (UPDATE_SYSTEM_ID, OWNER_TEAM, OWNER_CONTACT, ENVIRONMENTS_JSON).
// system_id, type and name stay: they are the system's identity.
func RunUpdate(ctx context.Context, d *Deps) (string, error) {
	if err := d.require("UPDATE_SYSTEM_ID", "OWNER_TEAM", "OWNER_CONTACT", "ENVIRONMENTS_JSON"); err != nil {
		return "", err
	}
	id := strings.TrimSpace(d.Vars("UPDATE_SYSTEM_ID"))
	path, err := d.findManifest(id, "update (not onboarded, or already offboarded)")
	if err != nil {
		return "", err
	}
	doc, err := Load(path)
	if err != nil {
		return "", err
	}
	m := Root(doc)
	name := id
	if n := Get(m, "name"); n != nil {
		name = n.Value
	}
	envs, err := jsonNode(d.Vars("ENVIRONMENTS_JSON"))
	if err != nil {
		return "", fmt.Errorf("ENVIRONMENTS_JSON: %w", err)
	}
	team, contact := d.Vars("OWNER_TEAM"), d.Vars("OWNER_CONTACT")
	Set(m, "owner", Map(KV("team", team), KV("contact", contact)))
	Set(m, "environments", envs)
	if err := d.validate(m); err != nil {
		return "", err
	}
	content, err := render(m)
	if err != nil {
		return "", err
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		return "", err
	}
	var sizes []string
	var parsed []manifest.Environment
	if err := envs.Decode(&parsed); err == nil {
		for _, e := range parsed {
			sizes = append(sizes, e.Env+"="+e.Size)
		}
	}
	title := fmt.Sprintf("Update %s (%s)", name, id)
	desc := fmt.Sprintf("Automated update request for **%s** (`%s`) - new owner/environments below.\n\n"+
		"Submitted via the self-service onboarding pipeline's update mode - review and merge to apply it. "+
		"See docs/self-service.md#onboarding-process.\n\n**Owner**: %s (%s)\n\n**Environments**: %s",
		name, id, team, contact, strings.Join(sizes, ", "))
	return d.submit(ctx, "update/"+id+"-"+slugify(name), title, desc, "updated manifest",
		scm.Action{Action: "update", FilePath: d.rel(path), Content: content})
}

// RunOffboard deletes a system's manifest (OFFBOARDING_SYSTEM_ID).
func RunOffboard(ctx context.Context, d *Deps) (string, error) {
	id := strings.TrimSpace(d.Vars("OFFBOARDING_SYSTEM_ID"))
	if id == "" {
		return "", errors.New("missing required variable: OFFBOARDING_SYSTEM_ID")
	}
	path, err := d.findManifest(id, "offboard (already removed, or never onboarded)")
	if err != nil {
		return "", err
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	name := id
	if m, err := manifest.Parse(data); err == nil && m.Name != "" {
		name = m.Name
	}
	rel := d.rel(path)
	if err := os.Remove(path); err != nil {
		return "", err
	}
	title := fmt.Sprintf("Offboard %s (%s)", name, id)
	desc := fmt.Sprintf("Automated offboarding request for **%s** (`%s`).\n\n"+
		"Submitted via the self-service onboarding pipeline's offboarding mode - review and merge to remove it. "+
		"Its ingestion budgets, gateway allowlist entry, certificates, rules and dashboard are removed with this "+
		"change; its Grafana datasources are tombstoned (Grafana's datasource provisioning cannot delete them). "+
		"See docs/self-service.md#onboarding-process.", name, id)
	return d.submit(ctx, "offboard/"+id+"-"+slugify(name), title, desc, "removed manifest",
		scm.Action{Action: "delete", FilePath: rel})
}

// Run dispatches to the mode.
func Run(ctx context.Context, mode Mode, d *Deps) (string, error) {
	switch mode {
	case Onboard:
		return RunOnboard(ctx, d)
	case Update:
		return RunUpdate(ctx, d)
	case Offboard:
		return RunOffboard(ctx, d)
	}
	return "", fmt.Errorf("unknown mode %q", mode)
}
