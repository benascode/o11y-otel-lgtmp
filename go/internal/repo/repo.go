// Package repo locates the repository checkout o11yctl works on.
package repo

import (
	"errors"
	"os"
	"path/filepath"
)

// marker identifies the repository root.
var marker = filepath.Join(Manifests, "schema.json")

// Find returns dir if it is the repository root, otherwise walks up from
// dir (or the working directory when dir is empty) to the first directory
// containing observability/manifests/schema.json.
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
			return "", errors.New("repository root not found (no observability/manifests/schema.json above the working directory); use --repo")
		}
		dir = parent
	}
}

// Repository layout, relative to the root. The one place that knows where
// the folders live.
var (
	Manifests        = filepath.Join("observability", "manifests")
	Rules            = filepath.Join("observability", "rules")
	SLO              = filepath.Join("observability", "slo")
	Services         = filepath.Join("observability", "services")
	Dashboards       = filepath.Join("observability", "dashboards")
	Datasources      = filepath.Join("observability", "datasources")
	Instrumentation  = filepath.Join("observability", "instrumentation")
	Helm             = filepath.Join("platform", "helm")
	CollectorGateway = filepath.Join("platform", "collector-gateway")
	TLSCerts         = filepath.Join("platform", "tls-certs")
)
