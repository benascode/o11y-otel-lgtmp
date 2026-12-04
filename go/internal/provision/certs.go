package provision

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/repo"

	. "github.com/benascode/o11y-otel-lgtmp/go/internal/yamlx"
)

// writeClientCerts writes, per tenant, a three-resource chain rooted at
// the shared internal-ca ClusterIssuer (NFR-04):
//  1. intermediate-cas/<id>.yml: the tenant's own intermediate CA,
//  2. issuers/<id>.yml: a namespaced Issuer backed by it,
//  3. clients/<id>.yml: the OTLP client certificate issued by (2).
//
// Each tenant's gateway receiver trusts only its own intermediate (its
// tls.crt, not ca.crt - cert-manager propagates the shared root as
// ca.crt), so one tenant's certificate is rejected on another tenant's
// receiver. Files of offboarded tenants are deleted: removing a
// cert-manager resource really removes it, no tombstone needed.
func (r *run) writeClientCerts() error {
	base := filepath.Join(r.root, repo.TLSCerts)
	dirs := map[string]string{
		"intermediate": filepath.Join(base, "intermediate-cas"),
		"issuer":       filepath.Join(base, "issuers"),
		"client":       filepath.Join(base, "clients"),
	}
	for _, d := range dirs {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	header := "---\n# " + Banner + "\n"
	current := map[string]bool{}
	for _, t := range r.tenants {
		id := t.ID
		current[id] = true
		intermediate := Map(
			KV("apiVersion", "cert-manager.io/v1"),
			KV("kind", "Certificate"),
			KV("metadata", Map(KV("name", "otlp-intermediate-ca-"+id), KV("namespace", "observability"))),
			KV("spec", Map(
				KV("isCA", true),
				KV("secretName", "otlp-intermediate-ca-cert-"+id),
				KV("issuerRef", Map(KV("name", "internal-ca"), KV("kind", "ClusterIssuer"))),
				KV("commonName", id+" OTLP Intermediate CA"),
				KV("usages", Strs("cert sign", "crl sign", "digital signature", "key encipherment")),
				KV("duration", "8760h"),
				KV("renewBefore", "720h"),
				// Keep the key on renewal (cert-manager >= 1.18 rotates it
				// by default): a new key would invalidate every VM client
				// certificate this CA signed. Key rotation is a deliberate
				// manual step (README "mTLS certificate lifecycle").
				KV("privateKey", Map(KV("rotationPolicy", "Never"))),
			)),
		)
		issuer := Map(
			KV("apiVersion", "cert-manager.io/v1"),
			KV("kind", "Issuer"),
			KV("metadata", Map(KV("name", "otlp-issuer-"+id), KV("namespace", "observability"))),
			KV("spec", Map(KV("ca", Map(KV("secretName", "otlp-intermediate-ca-cert-"+id))))),
		)
		client := Map(
			KV("apiVersion", "cert-manager.io/v1"),
			KV("kind", "Certificate"),
			KV("metadata", Map(KV("name", "otlp-client-"+id), KV("namespace", "observability"))),
			KV("spec", Map(
				KV("secretName", "otlp-client-cert-"+id),
				KV("issuerRef", Map(KV("name", "otlp-issuer-"+id), KV("kind", "Issuer"))),
				KV("commonName", id),
				KV("usages", Strs("client auth")),
				KV("duration", "2160h"),
				KV("renewBefore", "360h"),
			)),
		)
		for kind, n := range map[string]any{"intermediate": intermediate, "issuer": issuer, "client": client} {
			if err := r.write(filepath.Join(dirs[kind], id+".yml"), header, Node(n)); err != nil {
				return err
			}
		}
	}

	removed := 0
	for _, kind := range []string{"intermediate", "issuer", "client"} {
		files, err := filepath.Glob(filepath.Join(dirs[kind], "*.yml"))
		if err != nil {
			return err
		}
		for _, f := range files {
			if !current[strings.TrimSuffix(filepath.Base(f), ".yml")] {
				if err := r.remove(f); err != nil {
					return err
				}
				removed++
				r.logf("Removed orphaned manifest %s", r.rel(f))
			}
		}
	}
	r.logf("Updated %s (%d per-tenant intermediate CA / Issuer / client cert chains, %d removed)", r.rel(base), len(current), removed)
	return nil
}
