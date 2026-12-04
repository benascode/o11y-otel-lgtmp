package yamlx

import (
	"io/fs"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"go.yaml.in/yaml/v3"
)

// Every single-document YAML file the tooling edits must survive a
// round trip unchanged in meaning, and a second round trip byte for byte.
func TestRoundTripRepositoryFiles(t *testing.T) {
	repo := filepath.Join("..", "..", "..")
	n := 0
	for _, dir := range []string{"observability/manifests", "platform/collector-gateway", "platform/helm", "observability/rules", "observability/services"} {
		err := filepath.WalkDir(filepath.Join(repo, dir), func(p string, d fs.DirEntry, err error) error {
			if err != nil || d.IsDir() || !strings.HasSuffix(p, ".yml") {
				return err
			}
			data, err := os.ReadFile(p)
			if err != nil {
				return err
			}
			var want any
			if yaml.Unmarshal(data, &want) != nil || strings.Contains(string(data), "\n---\n") {
				return nil // multi-document or templated files are not edited
			}
			doc, err := Load(p)
			if err != nil {
				t.Errorf("%s: %v", p, err)
				return nil
			}
			out, err := Encode(doc)
			if err != nil {
				t.Errorf("%s: %v", p, err)
				return nil
			}
			var got any
			if err := yaml.Unmarshal(out, &got); err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("%s: content changed in a round trip (%v)", p, err)
				return nil
			}
			tmp := filepath.Join(t.TempDir(), "x.yaml")
			if err := os.WriteFile(tmp, out, 0o600); err != nil {
				return err
			}
			doc2, err := Load(tmp)
			if err != nil {
				return err
			}
			out2, err := Encode(doc2)
			if err != nil {
				return err
			}
			if string(out2) != string(out) {
				t.Errorf("%s: second round trip differs", p)
			}
			n++
			return nil
		})
		if err != nil {
			t.Fatal(err)
		}
	}
	if n < 20 {
		t.Errorf("only %d files checked", n)
	}
}

func TestBlankLinesAndComments(t *testing.T) {
	in := "a: 1  # one\n\n# about b\nb:\n  c: |\n    x\n\n    y\n\n  d: 2\n"
	p := filepath.Join(t.TempDir(), "x.yaml")
	if err := os.WriteFile(p, []byte(in), 0o600); err != nil {
		t.Fatal(err)
	}
	doc, err := Load(p)
	if err != nil {
		t.Fatal(err)
	}
	out, err := Encode(doc)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != in {
		t.Errorf("got:\n%s\nwant:\n%s", out, in)
	}
}

func TestSetKeepsOrderAndAppends(t *testing.T) {
	m := Map(KV("a", 1), KV("b", "x"))
	Set(m, "a", Node(2))
	Set(m, "c", Strs("y"))
	Delete(m, func(k string) bool { return k == "b" })
	if got := Keys(m); !reflect.DeepEqual(got, []string{"a", "c"}) {
		t.Errorf("keys %v", got)
	}
	out, err := Encode(m)
	if err != nil {
		t.Fatal(err)
	}
	if string(out) != "a: 2\nc:\n  - y\n" {
		t.Errorf("got %q", out)
	}
}

func TestLoadRefusesSeveralDocuments(t *testing.T) {
	p := filepath.Join(t.TempDir(), "x.yaml")
	if err := os.WriteFile(p, []byte("---\na: 1\n---\nb: 2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(p); err == nil {
		t.Error("second document would be dropped on rewrite")
	}
}
