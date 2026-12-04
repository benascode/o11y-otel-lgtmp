// Package repo locates the repository checkout o11yctl works on.
package repo

import (
	"errors"
	"os"
	"path/filepath"
)

// marker identifies the repository root.
var marker = filepath.Join("manifests", "schema.json")

// Find returns dir if it is the repository root, otherwise walks up from
// dir (or the working directory when dir is empty) to the first directory
// containing manifests/schema.json.
func Find(dir string) (string, error) {
	if dir == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		dir = wd
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", err
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, marker)); err == nil {
			return dir, nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", errors.New("repository root not found (no manifests/schema.json above the working directory); use --repo")
		}
		dir = parent
	}
}
