package dashboard_test

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/repo"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/dashboard"
	"github.com/benascode/o11y-otel-lgtmp/go/internal/manifest"
	"github.com/benascode/o11y-otel-lgtmp/go/internal/provision"
)

// The committed dashboards were rendered by the former Python generator;
// the Go renderer must produce them byte for byte.
func TestRenderMatchesCommittedDashboards(t *testing.T) {
	root := filepath.Join("..", "..", "..")
	files, err := manifest.LoadAll(root)
	if err != nil {
		t.Fatal(err)
	}
	out := t.TempDir()
	for _, f := range files {
		path, err := dashboard.Write(filepath.Join(root, repo.Dashboards, "templates"), out, f.Manifest, provision.Slugify(f.Manifest.Name))
		if err != nil {
			t.Fatal(err)
		}
		got, _ := os.ReadFile(path)
		want, err := os.ReadFile(filepath.Join(root, repo.Dashboards, filepath.Base(path)))
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) {
			t.Errorf("%s differs from the committed dashboard", filepath.Base(path))
		}
	}
}
