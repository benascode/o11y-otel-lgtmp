package ops

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
)

// ReleasePlatforms are the GOOS/GOARCH pairs a release ships.
var ReleasePlatforms = []string{"linux/amd64", "linux/arm64", "darwin/arm64", "windows/amd64"}

var releaseVersion = regexp.MustCompile(`^v\d+\.\d+\.\d+(-[0-9A-Za-z.-]+)?$`)

// Release cross-compiles o11yctl for ReleasePlatforms into out, writes
// SHA256SUMS and, with publish, creates the GitHub release for version
// (a tag) with gh.
func (r *Runner) Release(ctx context.Context, version, out string, publish bool) error {
	if !releaseVersion.MatchString(version) {
		return fmt.Errorf("invalid version %q (vMAJOR.MINOR.PATCH)", version)
	}
	if err := os.MkdirAll(out, 0o755); err != nil {
		return err
	}
	var files []string
	for _, p := range ReleasePlatforms {
		goos, goarch, _ := strings.Cut(p, "/")
		name := fmt.Sprintf("o11yctl_%s_%s_%s", strings.TrimPrefix(version, "v"), goos, goarch)
		if goos == "windows" {
			name += ".exe"
		}
		dst, err := filepath.Abs(filepath.Join(out, name))
		if err != nil {
			return err
		}
		r.logf("Building %s", name)
		if err := r.run(ctx, Cmd{Name: "go", Dir: filepath.Join(r.Root, "go"),
			Args: []string{"build", "-trimpath", "-ldflags=-s -w -X github.com/benascode/o11y-otel-lgtmp/go/internal/cli.Version=" + version, "-o", dst, "./cmd/o11yctl"},
			Env:  []string{"CGO_ENABLED=0", "GOOS=" + goos, "GOARCH=" + goarch}}); err != nil {
			return err
		}
		files = append(files, dst)
	}
	sums, err := checksums(files)
	if err != nil {
		return err
	}
	sumFile := filepath.Join(out, "SHA256SUMS")
	if err := os.WriteFile(sumFile, []byte(sums), 0o644); err != nil {
		return err
	}
	if !publish {
		return nil
	}
	args := append([]string{"release", "create", version, "--verify-tag", "--title", version, "--generate-notes"}, append(files, sumFile)...)
	return r.run(ctx, Cmd{Name: "gh", Args: args})
}

// checksums renders files in sha256sum format (name without directory).
func checksums(files []string) (string, error) {
	sorted := append([]string(nil), files...)
	sort.Strings(sorted)
	var b strings.Builder
	for _, f := range sorted {
		sum, err := fileSHA256(f)
		if err != nil {
			return "", err
		}
		fmt.Fprintf(&b, "%s  %s\n", sum, filepath.Base(f))
	}
	return b.String(), nil
}

func fileSHA256(name string) (string, error) {
	f, err := os.Open(name)
	if err != nil {
		return "", err
	}
	defer func() { _ = f.Close() }()
	h := sha256.New()
	if _, err := io.Copy(h, f); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
