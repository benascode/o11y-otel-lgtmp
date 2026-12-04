package manifest

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

var root = filepath.Join("..", "..", "..")

func TestRepositoryManifestsAreValid(t *testing.T) {
	v, err := NewValidator(root)
	if err != nil {
		t.Fatal(err)
	}
	files, err := LoadAll(root)
	if err != nil {
		t.Fatal(err)
	}
	if len(files) == 0 {
		t.Fatal("no manifests found")
	}
	for _, f := range files {
		data, err := os.ReadFile(f.Path)
		if err != nil {
			t.Fatal(err)
		}
		if errs := v.ErrorsYAML(data); len(errs) > 0 {
			t.Errorf("%s: %v", f.Rel, errs)
		}
	}
}

func TestValidatorErrors(t *testing.T) {
	v, err := NewValidator(root)
	if err != nil {
		t.Fatal(err)
	}
	base := "system_id: '4799'\ntype: application\nname: X\nowner: {team: T, contact: t@example.com}\ncost_center: CC-1\n" +
		"dashboard_template: applications/java-k8s.template.json\nplatform_refs: ['4087']\n"
	for _, c := range []struct{ extra, want string }{
		{"environments: [{env: prod, size: S}, {env: prod, size: M}]", "more than once"},
		{"environments: [{env: prod, size: S}]\nk8s_namespaces: {at: [x]}", "at"},
		{"environments: [{env: prod, size: S}]\nredaction: {patterns: [{name: x, regex: '(?<=a)b'}]}", "regex"},
		{"environments: [{env: prod, size: XL}]", "environments"},
	} {
		errs := v.ErrorsYAML([]byte(base + c.extra + "\n"))
		if len(errs) == 0 || !strings.Contains(strings.Join(errs, "\n"), c.want) {
			t.Errorf("%q: errors %v, want one mentioning %q", c.extra, errs, c.want)
		}
	}
	if errs := v.ErrorsYAML([]byte(base + "environments: [{env: prod, size: S}]\n")); len(errs) > 0 {
		t.Errorf("valid manifest rejected: %v", errs)
	}
}

// A leftover .yaml manifest must stop the run, not vanish (its tenant
// would look offboarded).
func TestPathsRejectsYamlExtension(t *testing.T) {
	dir := t.TempDir()
	apps := filepath.Join(dir, "observability", "manifests", "applications")
	if err := os.MkdirAll(apps, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(apps, "4711-shop.yaml"), []byte("x: 1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Paths(dir); err == nil || !strings.Contains(err.Error(), "rename to .yml") {
		t.Fatalf("got %v", err)
	}
}
