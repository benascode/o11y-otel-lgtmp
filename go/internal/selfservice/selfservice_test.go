package selfservice

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/repo"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/manifest"
	"github.com/benascode/o11y-otel-lgtmp/go/internal/scm"
)

var templates = map[string]bool{"applications/java-k8s.template.json": true}

func TestParse(t *testing.T) {
	for _, c := range []struct {
		raw, err string
		mode     Mode
	}{
		{`{"OFFBOARDING_SYSTEM_ID":"4721"}`, "", Offboard},
		{`{"SYSTEM_ID":"4799","DASHBOARD_TEMPLATE":"applications/java-k8s.template.json"}`, "", Onboard},
		{`{"UPDATE_SYSTEM_ID":" 4721 "}`, "", Update},
		{`{"SYSTEM_ID":"4799","UPDATE_SYSTEM_ID":"4721"}`, "exactly one", ""},
		{`{}`, "exactly one", ""},
		{`{"SYSTEM_ID":"0799"}`, "4-digit", ""},
		{`{"SYSTEM_ID":"4799","GITLAB_API_TOKEN":"x"}`, "unknown request keys: GITLAB_API_TOKEN", ""},
		{`{"SYSTEM_ID":4799}`, "must be a string", ""},
		{`{"SYSTEM_ID":"4799","SYSTEM_NAME":"` + strings.Repeat("x", MaxValueLength+1) + `"}`, "at most", ""},
		{`{"SYSTEM_ID":"4799","DASHBOARD_TEMPLATE":"../../etc/passwd"}`, "must be one of", ""},
		{`[1]`, "not a valid JSON object", ""},
	} {
		_, mode, err := Parse(c.raw, templates)
		if c.err == "" {
			if err != nil || mode != c.mode {
				t.Errorf("%s: mode=%q err=%v", c.raw[:min(len(c.raw), 60)], mode, err)
			}
		} else if err == nil || !strings.Contains(err.Error(), c.err) {
			t.Errorf("%s: err=%v, want %q", c.raw[:min(len(c.raw), 60)], err, c.err)
		}
	}
}

func TestVarsHideUnsetRequestKeys(t *testing.T) {
	t.Setenv("SYSTEM_NAME", "from-env")
	t.Setenv("CI_DEFAULT_BRANCH", "main")
	v := Vars(map[string]string{"SYSTEM_ID": "4799"})
	if v("SYSTEM_ID") != "4799" || v("SYSTEM_NAME") != "" || v("CI_DEFAULT_BRANCH") != "main" {
		t.Error("request variables leak from or into the environment")
	}
}

func TestFromIssueEvent(t *testing.T) {
	for _, body := range []string{
		"Some text\n\n```json\n{\"SYSTEM_ID\": \"4799\"}\n```\n",
		"### Request (JSON)\n\n{\"SYSTEM_ID\": \"4799\"}",
	} {
		p := filepath.Join(t.TempDir(), "event.json")
		data, _ := json.Marshal(map[string]any{"issue": map[string]string{"body": body}})
		if err := os.WriteFile(p, data, 0o600); err != nil {
			t.Fatal(err)
		}
		raw, err := FromIssueEvent(p)
		if err != nil || strings.TrimSpace(raw) != `{"SYSTEM_ID": "4799"}` {
			t.Errorf("%q: got %q, %v", body, raw, err)
		}
	}
}

type fakeClient struct {
	branch, base, message string
	actions               []scm.Action
	mr                    scm.MergeRequest
}

func (f *fakeClient) CreateBranch(_ context.Context, name, ref string) (string, error) {
	f.branch, f.base = name, ref
	return "sha1", nil
}

func (f *fakeClient) CreateCommit(_ context.Context, _, _, message string, actions []scm.Action) error {
	f.message, f.actions = message, actions
	return nil
}

func (f *fakeClient) CreateMergeRequest(_ context.Context, mr scm.MergeRequest) (string, error) {
	f.mr = mr
	return "https://example.com/pr/1", nil
}

// testRepo builds a temporary root from the fixed fixtures in
// testdata/manifests and the repository's live schema.
func testRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	schema, err := os.ReadFile(filepath.Join("..", "..", "..", repo.Manifests, "schema.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(root, repo.Manifests), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, repo.Manifests, "schema.json"), schema, 0o644); err != nil {
		t.Fatal(err)
	}
	src := filepath.Join("testdata", "manifests")
	err = filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		dst := filepath.Join(root, repo.Manifests, rel)
		if d.IsDir() {
			return os.MkdirAll(dst, 0o755)
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(dst, data, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
	return root
}

func deps(t *testing.T, root string, vars map[string]string) (*Deps, *fakeClient) {
	t.Helper()
	v, err := manifest.NewValidator(root)
	if err != nil {
		t.Fatal(err)
	}
	c := &fakeClient{}
	vars["CI_DEFAULT_BRANCH"] = "main"
	return &Deps{
		Root: root, Client: c, Validator: v, Log: io.Discard,
		Vars: func(k string) string { return vars[k] },
		Provision: func() ([]Change, error) {
			return []Change{{Action: "update", Path: "gen.yml", Content: []byte("x")}}, nil
		},
	}, c
}

func TestOnboard(t *testing.T) {
	root := testRepo(t)
	d, c := deps(t, root, map[string]string{
		"SYSTEM_ID": "4799", "SYSTEM_TYPE": "application", "SYSTEM_NAME": "Neue Kasse",
		"OWNER_TEAM": "Team A", "OWNER_CONTACT": "a@example.com", "COST_CENTER": "CC-4799",
		"DASHBOARD_TEMPLATE": "applications/java-k8s.template.json",
		"ENVIRONMENTS_JSON":  `[{"env":"prod","size":"S"},{"env":"eng","size":"S"}]`,
		"PLATFORM_REFS_JSON": `["4087"]`, "CI_COMMIT_SHA": "abc",
	})
	url, err := RunOnboard(context.Background(), d)
	if err != nil {
		t.Fatal(err)
	}
	if url != "https://example.com/pr/1" || c.branch != "onboard/4799-neue-kasse" || c.base != "abc" || c.message != "Onboard Neue Kasse (4799)" {
		t.Errorf("branch=%q base=%q message=%q", c.branch, c.base, c.message)
	}
	if len(c.actions) != 2 || c.actions[0].FilePath != "observability/manifests/applications/4799-neue-kasse.yml" || c.actions[0].Action != "create" {
		t.Fatalf("actions %+v", c.actions)
	}
	m, err := manifest.Parse([]byte(c.actions[0].Content))
	if err != nil {
		t.Fatal(err)
	}
	if m.SystemID != "4799" || len(m.Environments) != 2 || m.Environments[1].Env != "eng" {
		t.Errorf("manifest %+v", m)
	}
	if !strings.HasPrefix(c.actions[0].Content, "---\nsystem_id: \"4799\"\ntype: application\n") {
		t.Errorf("content:\n%s", c.actions[0].Content)
	}

	// The same system again is refused.
	d2, _ := deps(t, root, map[string]string{
		"SYSTEM_ID": "4799", "SYSTEM_TYPE": "application", "SYSTEM_NAME": "Andere Kasse",
		"OWNER_TEAM": "Team A", "OWNER_CONTACT": "a@example.com", "COST_CENTER": "CC-4799",
		"DASHBOARD_TEMPLATE": "applications/java-k8s.template.json", "ENVIRONMENTS_JSON": `[{"env":"prod","size":"S"}]`,
		"PLATFORM_REFS_JSON": `["4087"]`,
	})
	if _, err := RunOnboard(context.Background(), d2); err == nil || !strings.Contains(err.Error(), "already onboarded") {
		t.Errorf("duplicate onboarding: %v", err)
	}
}

func TestOnboardRejectsInvalidManifest(t *testing.T) {
	d, c := deps(t, testRepo(t), map[string]string{
		"SYSTEM_ID": "4799", "SYSTEM_TYPE": "application", "SYSTEM_NAME": "X",
		"OWNER_TEAM": "T", "OWNER_CONTACT": "not-an-email", "COST_CENTER": "CC-4799",
		"DASHBOARD_TEMPLATE": "applications/java-k8s.template.json", "ENVIRONMENTS_JSON": `[{"env":"prod","size":"XXL"}]`,
	})
	if _, err := RunOnboard(context.Background(), d); err == nil || !strings.Contains(err.Error(), "schema validation") {
		t.Errorf("err = %v", err)
	}
	if c.branch != "" {
		t.Error("branch created for an invalid manifest")
	}
}

func TestUpdateKeepsIdentityAndComments(t *testing.T) {
	root := testRepo(t)
	d, c := deps(t, root, map[string]string{
		"UPDATE_SYSTEM_ID": "4721", "OWNER_TEAM": "Team B", "OWNER_CONTACT": "b@example.com",
		"ENVIRONMENTS_JSON": `[{"env":"prod","size":"L"}]`,
	})
	if _, err := RunUpdate(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	got := c.actions[0].Content
	for _, want := range []string{"name: Kundenverwaltung", "team: Team B", "size: L", "# G02: the \"Created customer\" log line", "regex: '\"name\":\"[^\"]*\"'"} {
		if !strings.Contains(got, want) {
			t.Errorf("updated manifest lacks %q:\n%s", want, got)
		}
	}
	if c.branch != "update/4721-kundenverwaltung" || !strings.Contains(c.mr.Description, "**Environments**: prod=L") {
		t.Errorf("branch %q, description %q", c.branch, c.mr.Description)
	}
}

func TestOffboard(t *testing.T) {
	root := testRepo(t)
	d, c := deps(t, root, map[string]string{"OFFBOARDING_SYSTEM_ID": "4721"})
	if _, err := RunOffboard(context.Background(), d); err != nil {
		t.Fatal(err)
	}
	if c.actions[0] != (scm.Action{Action: "delete", FilePath: "observability/manifests/applications/4721-kundenverwaltung.yml"}) {
		t.Errorf("actions %+v", c.actions)
	}
	if _, err := os.Stat(filepath.Join(root, "observability/manifests/applications/4721-kundenverwaltung.yml")); !os.IsNotExist(err) {
		t.Error("manifest not removed from the checkout")
	}
	d2, _ := deps(t, root, map[string]string{"OFFBOARDING_SYSTEM_ID": "4721"})
	if _, err := RunOffboard(context.Background(), d2); err == nil || !strings.Contains(err.Error(), "no manifest found") {
		t.Errorf("second offboarding: %v", err)
	}
}
