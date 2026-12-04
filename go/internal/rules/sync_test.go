package rules

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/repo"
)

// A broken rules file must stop the sync before any request - it must
// never look like "no groups" and delete the live ones.
func TestDesiredRejectsBrokenFiles(t *testing.T) {
	for _, c := range []struct{ content, want string }{
		{"foo: bar\n", "no 'groups' list"},
		{"groups:\n", "no 'groups' list"},
		{"groups:\n  - rules: []\n", "without a name"},
		{"groups:\n  - name: a\n  - name: a\n", "defined twice"},
		{"groups: []\ngroups:\n  - name: a\n", "already defined"},
	} {
		dir := t.TempDir()
		if err := os.MkdirAll(filepath.Join(dir, "4711-prod"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "4711-prod", "x.yml"), []byte(c.content), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := desired(dir); err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%q: err %v, want %q", c.content, err, c.want)
		}
	}
}

// A rejected upsert must stop all deletes of that run.
func TestSyncDeletesNothingAfterFailedUpsert(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, repo.Rules, "4711-prod")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "x.yml"), []byte("groups:\n  - name: renamed\n    rules: []\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	deletes := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method {
		case http.MethodGet:
			_, _ = io.WriteString(w, "4711-prod:\n  repo:\n    - name: old\n")
		case http.MethodPost:
			w.WriteHeader(http.StatusBadRequest)
		case http.MethodDelete:
			deletes++
		}
	}))
	defer srv.Close()
	errs, err := Sync(context.Background(), root, srv.URL, false, io.Discard, io.Discard)
	if err != nil || errs != 1 || deletes != 0 {
		t.Errorf("errs=%d err=%v deletes=%d", errs, err, deletes)
	}
}
