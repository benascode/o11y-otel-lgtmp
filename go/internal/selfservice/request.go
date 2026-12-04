package selfservice

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"unicode/utf8"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/repo"
)

// MaxValueLength caps every request value.
const MaxValueLength = 2000

var (
	systemIDRe = regexp.MustCompile(`^[1-9][0-9]{3}$`)
	fencedRe   = regexp.MustCompile("(?s)```(?:json)?\\s*\\n(.*?)\\n```")
	headingRe  = regexp.MustCompile(`(?s)###[^\n]*\n+(\{.*\})`)
)

// allowedKeys are the variables a request may set - nothing else, so a
// request cannot override CI variables such as the API token.
var allowedKeys = map[string]bool{
	string(Onboard): true, string(Update): true, string(Offboard): true,
	"SYSTEM_TYPE": true, "SYSTEM_NAME": true, "OWNER_TEAM": true, "OWNER_CONTACT": true,
	"COST_CENTER": true, "DASHBOARD_TEMPLATE": true, "PLATFORM_REFS_JSON": true, "ENVIRONMENTS_JSON": true,
}

// FromIssueEvent extracts the request JSON from a GitHub issues event:
// a fenced code block, or the JSON object under the form's heading.
func FromIssueEvent(path string) (string, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	var event struct {
		Issue *struct {
			Body string `json:"body"`
		} `json:"issue"`
	}
	if err := json.Unmarshal(data, &event); err != nil {
		return "", err
	}
	body := ""
	if event.Issue != nil {
		body = event.Issue.Body
	}
	if m := fencedRe.FindStringSubmatch(body); m != nil {
		return m[1], nil
	}
	if m := headingRe.FindStringSubmatch(body); m != nil {
		return m[1], nil
	}
	return "", errors.New("no JSON request found in the issue body - use the self-service form")
}

// Templates lists the dashboard templates (relative, slash-separated).
func Templates(root string) (map[string]bool, error) {
	dir := filepath.Join(root, repo.Dashboards, "templates")
	out := map[string]bool{}
	err := filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if !d.IsDir() && strings.HasSuffix(p, ".template.json") {
			rel, _ := filepath.Rel(dir, p)
			out[filepath.ToSlash(rel)] = true
		}
		return nil
	})
	return out, err
}

// Parse checks a request (JSON object of string values) and returns it
// with its mode: exactly one of the mode variables must be set to a
// 4-digit system ID, and DASHBOARD_TEMPLATE must name a template.
func Parse(raw string, templates map[string]bool) (map[string]string, Mode, error) {
	var obj map[string]any
	if err := json.Unmarshal([]byte(raw), &obj); err != nil {
		return nil, "", fmt.Errorf("request is not a valid JSON object: %w", err)
	}
	var unknown []string
	req := map[string]string{}
	for k, v := range obj {
		if !allowedKeys[k] {
			unknown = append(unknown, k)
			continue
		}
		s, ok := v.(string)
		if !ok || utf8.RuneCountInString(s) > MaxValueLength {
			return nil, "", fmt.Errorf("%s must be a string of at most %d characters", k, MaxValueLength)
		}
		req[k] = s
	}
	if len(unknown) > 0 {
		sort.Strings(unknown)
		return nil, "", fmt.Errorf("unknown request keys: %s", strings.Join(unknown, ", "))
	}
	var modes []Mode
	for _, m := range Modes {
		if strings.TrimSpace(req[string(m)]) != "" {
			modes = append(modes, m)
		}
	}
	if len(modes) != 1 {
		return nil, "", fmt.Errorf("exactly one of %s, %s, %s must be set", Onboard, Update, Offboard)
	}
	if !systemIDRe.MatchString(strings.TrimSpace(req[string(modes[0])])) {
		return nil, "", fmt.Errorf("%s must be a 4-digit system ID", modes[0])
	}
	if t, ok := req["DASHBOARD_TEMPLATE"]; ok && !templates[t] {
		names := make([]string, 0, len(templates))
		for n := range templates {
			names = append(names, n)
		}
		sort.Strings(names)
		return nil, "", fmt.Errorf("DASHBOARD_TEMPLATE must be one of: %s", strings.Join(names, ", "))
	}
	return req, modes[0], nil
}

// Vars returns a variable lookup in which the request's values replace
// the environment and the other request keys are unset.
func Vars(req map[string]string) func(string) string {
	return func(k string) string {
		if allowedKeys[k] {
			return req[k]
		}
		return os.Getenv(k)
	}
}
