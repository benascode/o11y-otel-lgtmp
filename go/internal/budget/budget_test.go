package budget

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// The golden files are the output of the former Python calculator.
func TestRenderMatchesGolden(t *testing.T) {
	for _, env := range []string{"eng", "at", "prod"} {
		for _, size := range []string{"S", "M", "L"} {
			want, err := os.ReadFile(filepath.Join("testdata", "checkout-"+env+"-"+size+".txt"))
			if err != nil {
				t.Fatal(err)
			}
			e, err := Calculate("checkout", env, size)
			if err != nil {
				t.Fatal(err)
			}
			var got bytes.Buffer
			if err := e.Render(&got); err != nil {
				t.Fatal(err)
			}
			if got.String() != string(want) {
				t.Errorf("%s/%s:\n got: %s\nwant: %s", env, size, got.String(), want)
			}
		}
	}
}

func TestCheckRejectsUnknown(t *testing.T) {
	if err := Check("dev", "S"); err == nil {
		t.Error("unknown env accepted")
	}
	if err := Check("prod", "XL"); err == nil {
		t.Error("unknown size accepted")
	}
}
