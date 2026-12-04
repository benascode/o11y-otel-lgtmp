// Package redaction tests the gateway's generated transform/redact
// processor (G02, FR-05) in a local OpenTelemetry Collector.
package redaction

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"time"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/repo"

	"go.yaml.in/yaml/v3"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/provision"
	. "github.com/benascode/o11y-otel-lgtmp/go/internal/yamlx"
)

type sample struct {
	Input        any               `yaml:"input"`
	Expect       any               `yaml:"expect"`
	Tenant       string            `yaml:"tenant"`
	Attributes   map[string]string `yaml:"attributes"`
	ExpectAbsent []string          `yaml:"expect_absent"`
}

// anyValue is an OTLP JSON AnyValue (string and kvlist values only).
type anyValue struct {
	StringValue *string `json:"stringValue"`
	KvlistValue *struct {
		Values []keyValue `json:"values"`
	} `json:"kvlistValue"`
}

type keyValue struct {
	Key   string   `json:"key"`
	Value anyValue `json:"value"`
}

func (v anyValue) plain() any {
	if v.KvlistValue != nil {
		m := map[string]any{}
		for _, kv := range v.KvlistValue.Values {
			m[kv.Key] = kv.Value.plain()
		}
		return m
	}
	if v.StringValue != nil {
		return *v.StringValue
	}
	return nil
}

type result struct {
	body, msg any
	attrs     map[string]any
}

// Test runs every sample of go/internal/redaction/testdata/redaction-samples.yml
// through the processor, as log body and as log attribute "msg", in the
// gateway's own collector image (spec.image) - the exact OTTL version of
// the cluster. Needs docker. Returns false on any mismatch.
func Test(ctx context.Context, root string, log io.Writer) (bool, error) {
	doc, err := Load(filepath.Join(root, repo.CollectorGateway, "otel-gateway-collector.yml"))
	if err != nil {
		return false, err
	}
	image, err := Path(Root(doc), "spec", "image")
	if err != nil {
		return false, err
	}
	processor, err := Path(Root(doc), "spec", "config", "processors", provision.RedactionProcessor)
	if err != nil {
		return false, err
	}
	data, err := os.ReadFile(filepath.Join(root, "go", "internal", "redaction", "testdata", "redaction-samples.yml"))
	if err != nil {
		return false, err
	}
	var file struct {
		Samples []sample `yaml:"samples"`
	}
	if err := yaml.Unmarshal(data, &file); err != nil {
		return false, err
	}
	samples := file.Samples
	if len(samples) == 0 || !SingleDocument(data) {
		return false, fmt.Errorf("no samples in a single YAML document under 'samples:'")
	}

	work, err := os.MkdirTemp("", "o11yctl-redaction-")
	if err != nil {
		return false, err
	}
	defer os.RemoveAll(work)
	// The collector runs as root in the container and writes out.json.
	if err := os.Chmod(work, 0o777); err != nil {
		return false, err
	}
	var in strings.Builder
	for i, s := range samples {
		rec := map[string]any{"id": strconv.Itoa(i), "msg": s.Input, "tenant_id": s.Tenant}
		if s.Tenant == "" {
			rec["tenant_id"] = "0000-test"
		}
		for k, v := range s.Attributes {
			rec[k] = v
		}
		line, err := json.Marshal(rec)
		if err != nil {
			return false, err
		}
		in.Write(line)
		in.WriteByte('\n')
	}
	if err := os.WriteFile(filepath.Join(work, "in.log"), []byte(in.String()), 0o644); err != nil {
		return false, err
	}
	config := Map(
		KV("receivers", Map(KV("filelog", Map(
			KV("include", Strs("/w/in.log")),
			KV("start_at", "beginning"),
			KV("operators", Seq(
				Map(KV("type", "json_parser")),
				Map(KV("type", "copy"), KV("from", "attributes.msg"), KV("to", "body")),
			)),
		)))),
		KV("processors", Map(KV(provision.RedactionProcessor, processor))),
		KV("exporters", Map(KV("file", Map(KV("path", "/w/out.json"))))),
		KV("service", Map(
			KV("telemetry", Map(KV("logs", Map(KV("level", "warn"))))),
			KV("pipelines", Map(KV("logs", Map(
				KV("receivers", Strs("filelog")),
				KV("processors", Strs(provision.RedactionProcessor)),
				KV("exporters", Strs("file")),
			)))),
		)),
	)
	if err := WriteFile(filepath.Join(work, "config.yaml"), "", config); err != nil {
		return false, err
	}
	_ = os.Chmod(filepath.Join(work, "config.yaml"), 0o644)

	name := fmt.Sprintf("test-redaction-%d", time.Now().Unix())
	var stderr strings.Builder
	cmd := exec.CommandContext(ctx, "docker", "run", "--rm", "--name", name, "--user", "0",
		"-v", work+":/w", image.Value, "--config", "/w/config.yaml")
	cmd.Stderr = &stderr
	if err := cmd.Start(); err != nil {
		return false, err
	}
	results := map[string]result{}
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) && len(results) < len(samples) {
		select {
		case <-ctx.Done():
			deadline = time.Now()
		case <-time.After(2 * time.Second):
		}
		readResults(filepath.Join(work, "out.json"), results)
	}
	_ = exec.Command("docker", "stop", name).Run()
	done := make(chan struct{})
	go func() { _ = cmd.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(20 * time.Second):
		_ = cmd.Process.Kill()
	}

	failures := 0
	for i, s := range samples {
		got, ok := results[strconv.Itoa(i)]
		if !ok {
			fmt.Fprintf(log, "MISSING  #%d: %v\n", i, s.Input)
			failures++
			continue
		}
		for _, key := range s.ExpectAbsent {
			if v, present := got.attrs[key]; present {
				fmt.Fprintf(log, "FAIL     #%d: attribute %q not deleted (value %v)\n", i, key, v)
				failures++
			}
		}
		checks := []struct {
			where string
			value any
		}{{"body", got.body}}
		if _, isMap := s.Input.(map[string]any); !isMap {
			checks = append(checks, struct {
				where string
				value any
			}{"attribute", got.msg})
		}
		for _, c := range checks {
			if !reflect.DeepEqual(c.value, s.Expect) {
				fmt.Fprintf(log, "FAIL     #%d (%s): %q\n         got:    %q\n         expect: %q\n", i, c.where, fmt.Sprint(s.Input), fmt.Sprint(c.value), fmt.Sprint(s.Expect))
				failures++
			}
		}
	}
	if failures > 0 {
		if len(results) == 0 {
			e := stderr.String()
			if len(e) > 2000 {
				e = e[len(e)-2000:]
			}
			fmt.Fprintln(log, e)
		}
		fmt.Fprintf(log, "%d failure(s) in %d samples\n", failures, len(samples))
		return false, nil
	}
	fmt.Fprintf(log, "OK: %d samples (body and attribute)\n", len(samples))
	return true, nil
}

func readResults(path string, results map[string]result) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 16<<20)
	for sc.Scan() {
		var out struct {
			ResourceLogs []struct {
				ScopeLogs []struct {
					LogRecords []struct {
						Body       anyValue   `json:"body"`
						Attributes []keyValue `json:"attributes"`
					} `json:"logRecords"`
				} `json:"scopeLogs"`
			} `json:"resourceLogs"`
		}
		if json.Unmarshal(sc.Bytes(), &out) != nil {
			continue
		}
		for _, rl := range out.ResourceLogs {
			for _, sl := range rl.ScopeLogs {
				for _, rec := range sl.LogRecords {
					attrs := map[string]any{}
					for _, a := range rec.Attributes {
						attrs[a.Key] = a.Value.plain()
					}
					id, _ := attrs["id"].(string)
					results[id] = result{body: rec.Body.plain(), msg: attrs["msg"], attrs: attrs}
				}
			}
		}
	}
}
