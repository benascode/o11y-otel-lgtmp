package provision

import (
	"io"
	"reflect"
	"testing"

	. "github.com/benascode/o11y-otel-lgtmp/go/internal/yamlx"
)

func TestRedactionInsertedBeforeBatchOnly(t *testing.T) {
	g := &gateway{
		processors: Map(KV("batch", EmptyMap())),
		pipelines: Map(
			KV("logs/a", Map(KV("processors", Strs("memory_limiter", "batch")))),
			// Hand-written without batch: left exactly as it is.
			KV("traces/b", Map(KV("processors", Strs(RedactionProcessor, "x")))),
			KV("metrics/c", Map(KV("processors", Strs("batch")))),
			KV("logs/d", Map(KV("processors", Strs(RedactionProcessor, "batch")))),
		),
	}
	r := &run{log: io.Discard}
	if err := r.gatewayRedaction(g); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string][]string{
		"logs/a":    {"memory_limiter", RedactionProcessor, "batch"},
		"traces/b":  {RedactionProcessor, "x"},
		"metrics/c": {"batch"},
		"logs/d":    {RedactionProcessor, "batch"},
	} {
		if got := StringValues(Get(Get(g.pipelines, name), "processors")); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: %v, want %v", name, got, want)
		}
	}
}
