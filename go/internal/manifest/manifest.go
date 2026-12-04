// Package manifest loads and validates the onboarding manifests under
// observability/manifests/{platforms,applications}/.
package manifest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/repo"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/yamlx"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"go.yaml.in/yaml/v3"
	"golang.org/x/text/language"
	"golang.org/x/text/message"
)

// Subdirs are the manifest folders, in load order.
var Subdirs = []string{"platforms", "applications"}

// Environment is one entry of a manifest's environments list.
type Environment struct {
	Env  string `yaml:"env" json:"env"`
	Size string `yaml:"size" json:"size"`
}

// Owner of a system.
type Owner struct {
	Team    string `yaml:"team" json:"team"`
	Contact string `yaml:"contact" json:"contact"`
}

// Pattern is a system-specific redaction rule (G02).
type Pattern struct {
	Name  string `yaml:"name" json:"name"`
	Regex string `yaml:"regex" json:"regex"`
}

// Manifest is one onboarding manifest.
type Manifest struct {
	SystemID          string              `yaml:"system_id" json:"system_id"`
	Type              string              `yaml:"type" json:"type"`
	Name              string              `yaml:"name" json:"name"`
	Owner             Owner               `yaml:"owner" json:"owner"`
	CostCenter        string              `yaml:"cost_center" json:"cost_center"`
	PlatformRefs      []string            `yaml:"platform_refs" json:"platform_refs"`
	Environments      []Environment       `yaml:"environments" json:"environments"`
	K8sNamespaces     map[string][]string `yaml:"k8s_namespaces" json:"k8s_namespaces"`
	Redaction         Redaction           `yaml:"redaction" json:"redaction"`
	DashboardTemplate string              `yaml:"dashboard_template" json:"dashboard_template"`
	DemoNarrative     string              `yaml:"demo_narrative" json:"demo_narrative"`
}

// Redaction holds the system-specific masking rules.
type Redaction struct {
	Patterns []Pattern `yaml:"patterns" json:"patterns"`
}

// File is a manifest together with where it was loaded from.
type File struct {
	Path     string // absolute
	Rel      string // relative to the repository root, slash-separated
	Manifest Manifest
}

// Base returns the file name.
func (f File) Base() string { return filepath.Base(f.Path) }

// Paths lists all manifest files under root, platforms first, each folder
// sorted by name.
func Paths(root string) ([]string, error) {
	var out []string
	for _, sub := range Subdirs {
		// ReadDir, not Glob: an unreadable folder must be an error, not
		// "no tenants" (which would remove their generated files).
		dir := filepath.Join(root, repo.Manifests, sub)
		entries, err := os.ReadDir(dir)
		if errors.Is(err, os.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, err
		}
		var m []string
		for _, e := range entries {
			if e.IsDir() {
				continue
			}
			// The repository uses .yml only. A .yaml manifest would be
			// skipped silently - and its tenant treated as offboarded.
			if strings.HasSuffix(e.Name(), ".yaml") {
				return nil, fmt.Errorf("%s: rename to .yml (the repository uses .yml only)", filepath.Join(dir, e.Name()))
			}
			if strings.HasSuffix(e.Name(), ".yml") {
				m = append(m, filepath.Join(dir, e.Name()))
			}
		}
		sort.Strings(m)
		out = append(out, m...)
	}
	return out, nil
}

// Check validates every manifest of the repository (schema, extra rules,
// unique system_id) and returns one error listing all problems. Every
// command that writes or deletes files from the manifests calls it first.
func Check(root string) error {
	problems, err := Problems(root)
	if err != nil {
		return err
	}
	var lines []string
	for _, p := range problems {
		for _, e := range p.Errors {
			lines = append(lines, p.Rel+": "+e)
		}
	}
	if len(lines) > 0 {
		return fmt.Errorf("invalid manifests (o11yctl manifests validate):\n  - %s", strings.Join(lines, "\n  - "))
	}
	return nil
}

// Result is the validation result of one manifest file.
type Result struct {
	Rel    string
	Errors []string
}

// Problems validates all manifests and returns one result per file.
func Problems(root string) ([]Result, error) {
	paths, err := Paths(root)
	if err != nil {
		return nil, err
	}
	v, err := NewValidator(root)
	if err != nil {
		return nil, err
	}
	var out []Result
	owners := map[string]string{}
	for _, p := range paths {
		rel, _ := filepath.Rel(root, p)
		rel = filepath.ToSlash(rel)
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		errs := v.ErrorsYAML(data)
		// system_id must be unique: it is the tenant ID and derives ports,
		// dashboards and file names (F18).
		if m, err := Parse(data); err == nil && m.SystemID != "" {
			if o, ok := owners[m.SystemID]; ok {
				errs = append(errs, fmt.Sprintf("system_id: %s already used by %s", m.SystemID, o))
			} else {
				owners[m.SystemID] = rel
			}
		}
		out = append(out, Result{Rel: rel, Errors: errs})
	}
	return out, nil
}

// Parse decodes a manifest. Strict: unknown fields are an error (the
// schema forbids them anyway).
func Parse(data []byte) (Manifest, error) {
	var m Manifest
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	if err := dec.Decode(&m); err != nil {
		return m, err
	}
	if !yamlx.SingleDocument(data) {
		return m, errors.New("expected a single YAML document")
	}
	return m, nil
}

// LoadAll loads every manifest under root.
func LoadAll(root string) ([]File, error) {
	paths, err := Paths(root)
	if err != nil {
		return nil, err
	}
	files := make([]File, 0, len(paths))
	for _, p := range paths {
		data, err := os.ReadFile(p)
		if err != nil {
			return nil, err
		}
		m, err := Parse(data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", p, err)
		}
		rel, _ := filepath.Rel(root, p)
		files = append(files, File{Path: p, Rel: filepath.ToSlash(rel), Manifest: m})
	}
	return files, nil
}

// Validator checks manifests against observability/manifests/schema.json plus the rules
// JSON Schema draft-07 cannot express (F18).
type Validator struct {
	schema *jsonschema.Schema
}

// NewValidator compiles the schema of the repository at root.
func NewValidator(root string) (*Validator, error) {
	path := filepath.Join(root, repo.Manifests, "schema.json")
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	doc, err := jsonschema.UnmarshalJSON(f)
	if err != nil {
		return nil, fmt.Errorf("%s: %w", path, err)
	}
	c := jsonschema.NewCompiler()
	c.DefaultDraft(jsonschema.Draft7)
	// Without this, "format": "email" is only an annotation.
	c.AssertFormat()
	if err := c.AddResource("schema.json", doc); err != nil {
		return nil, err
	}
	s, err := c.Compile("schema.json")
	if err != nil {
		return nil, err
	}
	return &Validator{schema: s}, nil
}

// ErrorsYAML returns all problems with a manifest given as YAML.
func (v *Validator) ErrorsYAML(data []byte) []string {
	var raw any
	if err := yaml.Unmarshal(data, &raw); err != nil {
		return []string{"(root): invalid YAML: " + err.Error()}
	}
	if !yamlx.SingleDocument(data) {
		return []string{"(root): expected a single YAML document"}
	}
	return v.Errors(raw)
}

// Errors returns all problems with one decoded manifest as
// "<location>: <message>" strings, sorted by location.
func (v *Validator) Errors(raw any) []string {
	// Round-trip through JSON: the schema library expects JSON types.
	js, err := json.Marshal(raw)
	if err != nil {
		return []string{"(root): " + err.Error()}
	}
	inst, err := jsonschema.UnmarshalJSON(bytes.NewReader(js))
	if err != nil {
		return []string{"(root): " + err.Error()}
	}
	if err := v.schema.Validate(inst); err != nil {
		var ve *jsonschema.ValidationError
		if !errors.As(err, &ve) {
			return []string{"(root): " + err.Error()}
		}
		errs := leafErrors(ve)
		sort.Strings(errs)
		return slices.Compact(errs)
	}

	// The checks below rely on the schema's structure, so they only run
	// once the schema is satisfied.
	var m Manifest
	if err := json.Unmarshal(js, &m); err != nil {
		return []string{"(root): " + err.Error()}
	}
	return extraErrors(m)
}

var printer = message.NewPrinter(language.English)

func leafErrors(ve *jsonschema.ValidationError) []string {
	if len(ve.Causes) == 0 {
		loc := strings.Join(ve.InstanceLocation, "/")
		if loc == "" {
			loc = "(root)"
		}
		return []string{loc + ": " + ve.ErrorKind.LocalizedString(printer)}
	}
	var out []string
	for _, c := range ve.Causes {
		out = append(out, leafErrors(c)...)
	}
	return out
}

func extraErrors(m Manifest) []string {
	var errs []string
	seen := map[string]bool{}
	var dups []string
	for _, e := range m.Environments {
		if seen[e.Env] && !slices.Contains(dups, e.Env) {
			dups = append(dups, e.Env)
		}
		seen[e.Env] = true
	}
	if len(dups) > 0 {
		sort.Strings(dups)
		errs = append(errs, "environments: env listed more than once: "+strings.Join(dups, ", "))
	}
	var unknown []string
	for env := range m.K8sNamespaces {
		if !seen[env] {
			unknown = append(unknown, env)
		}
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		errs = append(errs, "k8s_namespaces: env(s) not in environments: "+strings.Join(unknown, ", "))
	}
	// G02: the gateway runs these as RE2 (OTTL) - Go's regexp is RE2, so
	// compiling here is the real check.
	for i, p := range m.Redaction.Patterns {
		if _, err := regexp.Compile(p.Regex); err != nil {
			errs = append(errs, fmt.Sprintf("redaction/patterns/%d/regex: invalid RE2 regex: %v", i, err))
		}
	}
	return errs
}
