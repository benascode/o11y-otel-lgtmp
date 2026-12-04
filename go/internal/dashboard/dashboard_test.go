package dashboard

import (
	"bytes"
	"testing"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/manifest"
)

func TestTemplatePathStaysInside(t *testing.T) {
	for _, tpl := range []string{"../../etc/passwd", "/etc/passwd", "applications/x.json"} {
		if _, err := TemplatePath(t.TempDir(), manifest.Manifest{DashboardTemplate: tpl}); err == nil {
			t.Errorf("%q accepted", tpl)
		}
	}
}

func TestStringEscaping(t *testing.T) {
	var b bytes.Buffer
	writeString(&b, "a"+string(rune(0xe4))+string(rune(0x1F600))+"\x7f")
	// Like Python's json.dumps(ensure_ascii=True): only non-ASCII is
	// escaped, astral characters as surrogate pairs.
	u := `\` + "u"
	if got, want := b.String(), `"a`+u+"00e4"+u+"d83d"+u+"de00\x7f\""; got != want {
		t.Errorf("got %s, want %s", got, want)
	}
}
