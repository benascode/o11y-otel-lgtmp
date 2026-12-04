package promwrite

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// The golden files were encoded by the former Python remote-write code.
func TestEncodingMatchesGolden(t *testing.T) {
	want, err := os.ReadFile("testdata/write-request.bin")
	if err != nil {
		t.Fatal(err)
	}
	var req bytes.Buffer
	for _, r := range []Row{
		{Metric: "demo_ingestion_since_midnight", Labels: map[string]string{"tenant": "4711-prod", "signal": "loki"}, Value: 1234.5},
		{Metric: "x", Labels: map[string]string{"tenant": strings.Repeat("a", 70)}, Value: 0},
	} {
		ts := encodeTimeseries(r, 1733300000000)
		writeTag(&req, 1, 2)
		writeVarint(&req, uint64(len(ts)))
		req.Write(ts)
	}
	if got := snappyLiteral(req.Bytes()); !bytes.Equal(got, want) {
		t.Errorf("write request differs:\n got %x\nwant %x", got, want)
	}
}

func TestSnappyChunks(t *testing.T) {
	want, err := os.ReadFile("testdata/snappy-big.bin")
	if err != nil {
		t.Fatal(err)
	}
	var data []byte
	for range 300 {
		for b := range 256 {
			data = append(data, byte(b))
		}
	}
	if got := snappyLiteral(data); !bytes.Equal(got, want) {
		t.Error("snappy encoding of a 76800-byte input differs")
	}
}

func TestQueryAndPush(t *testing.T) {
	var pushed []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Scope-OrgID") != "anonymous" {
			t.Errorf("org id %q", r.Header.Get("X-Scope-OrgID"))
		}
		switch r.URL.Path {
		case "/prometheus/api/v1/query":
			if q := r.URL.Query().Get("query"); q != `sum by (tenant) (x)` {
				t.Errorf("query %q", q)
			}
			_, _ = io.WriteString(w, `{"data":{"result":[
				{"metric":{"tenant":"a"},"value":[1,"1.5"]},
				{"metric":{"tenant":"a"},"value":[1,"2"]},
				{"metric":{"tenant":"b"},"value":[1,"NaN"]},
				{"metric":{},"value":[1,"9"]}]}}`)
		case "/api/v1/push":
			if r.Header.Get("Content-Encoding") != "snappy" {
				t.Error("missing snappy encoding")
			}
			pushed, _ = io.ReadAll(r.Body)
			w.WriteHeader(http.StatusNoContent)
		}
	}))
	defer srv.Close()
	c := New(srv.URL, "anonymous")
	got, err := c.Query(context.Background(), "sum by (tenant) (x)", "tenant")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got["a"] != 3.5 {
		t.Errorf("query result %v", got)
	}
	if err := c.Push(context.Background(), []Row{{Metric: "m", Value: 1}}); err != nil {
		t.Fatal(err)
	}
	if len(pushed) == 0 {
		t.Error("nothing pushed")
	}
}
