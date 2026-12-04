package workload

import (
	"context"
	"crypto/rand"
	"fmt"
	"io"
	"math/big"
	"strings"
	"time"
)

// Config is read from the Deployment's environment.
type Config struct {
	Endpoint       string // OTEL_EXPORTER_OTLP_ENDPOINT
	TenantID       string // TENANT_ID, sent as the tenant_id header
	Account        string // STORAGE_ACCOUNT_NAME
	Key            string // STORAGE_ACCOUNT_KEY
	Container      string // STORAGE_CONTAINER
	Interval       time.Duration
	MetricInterval time.Duration
	// FaultMode is read on every iteration: FAULT_MODE=1 (kubectl set
	// env) sends about every second operation to a container that never
	// exists, producing real storage errors; unset it to stop.
	FaultMode func() bool
}

// faultContainer never exists: every operation against it fails with a
// real 404 ContainerNotFound.
const faultContainer = "demo-fault-nonexistent"

func randInt(n int) int {
	v, err := rand.Int(rand.Reader, big.NewInt(int64(n)))
	if err != nil {
		return 0
	}
	return int(v.Int64())
}

// Filestorage runs the workload until ctx ends or an unexpected storage
// error occurs (the Deployment restarts it, fail-fast).
func Filestorage(ctx context.Context, cfg Config, out, errOut io.Writer) error {
	for _, v := range [][2]string{{"OTEL_EXPORTER_OTLP_ENDPOINT", cfg.Endpoint}, {"STORAGE_ACCOUNT_NAME", cfg.Account}, {"STORAGE_ACCOUNT_KEY", cfg.Key}} {
		if v[1] == "" {
			return fmt.Errorf("%s is not set", v[0])
		}
	}
	client, err := newBlobClient(cfg.Account, cfg.Key)
	if err != nil {
		return err
	}
	return run(ctx, cfg, client, out, errOut)
}

// maxKnown bounds the names kept for downloads (the pod's memory limit).
const maxKnown = 1000

func run(ctx context.Context, cfg Config, client *blobClient, out, errOut io.Writer) error {
	// Core Schema (observability/instrumentation/schema/core.yml):
	// platform.type is static for this platform template.
	t := newTelemetry(cfg.Endpoint, map[string]string{"tenant_id": cfg.TenantID}, []kv{
		str("service.name", "filestorage-demo"),
		str("service.namespace", "filestorage-demo"),
		str("platform.type", "object-storage"),
		str("telemetry.sdk.name", "o11yctl"),
		str("telemetry.sdk.language", "go"),
	}, "filestorage-demo")
	t.describe("storage.operations", "Blob storage operations performed", "")
	t.describe("storage.operation.bytes", "Bytes transferred per operation", "By")
	// Snapshot gauges of the container, updated on every list: blobs are
	// only ever added, so they trend upward (dashboard growth/anomaly).
	t.describe("storage.container.bytes", "Total bytes currently stored in the container", "By")
	t.describe("storage.container.blob_count", "Total number of blobs currently in the container", "")

	stop := t.startExporter(context.WithoutCancel(ctx), errOut)
	defer func() {
		t.flushSignals(errOut)
		t.flushMetrics(errOut)
		stop(5 * time.Second)
	}()
	t.log(out, nil, "INFO", "Connected to storage account %s, container %s", cfg.Account, cfg.Container)

	var known []string
	lastMetrics := time.Now()
	ops := []string{"upload", "download", "list", "upload", "download"}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(cfg.Interval):
		}
		fault := cfg.FaultMode != nil && cfg.FaultMode()
		container := cfg.Container
		if fault && randInt(2) == 0 {
			container = faultContainer
		}
		op := ops[randInt(len(ops))]
		if len(known) == 0 {
			op = "upload"
		}
		s := t.startSpan("blob." + op)
		var err error
		switch op {
		case "upload":
			name := "demo-" + randomHex(4) + ".txt"
			payload := make([]byte, 512+randInt(8192-512+1))
			_, _ = rand.Read(payload)
			if err = client.upload(ctx, container, name, payload); err == nil {
				// The download candidates: the last maxKnown uploads.
				known = append(known, name)
				if len(known) > maxKnown {
					known = known[len(known)-maxKnown:]
				}
				s.set(str("blob.name", name), integer("blob.size_bytes", int64(len(payload))))
				t.add("storage.operations", 1, str("operation", "upload"))
				t.record("storage.operation.bytes", float64(len(payload)), str("operation", "upload"))
				t.log(out, s, "INFO", "Uploaded blob %s (%d bytes)", name, len(payload))
			}
		case "download":
			name := known[randInt(len(known))]
			var data []byte
			if data, err = client.download(ctx, container, name); err == nil {
				s.set(str("blob.name", name), integer("blob.size_bytes", int64(len(data))))
				t.add("storage.operations", 1, str("operation", "download"))
				t.record("storage.operation.bytes", float64(len(data)), str("operation", "download"))
				t.log(out, s, "INFO", "Downloaded blob %s (%d bytes)", name, len(data))
			}
		case "list":
			var count, total int64
			if count, total, err = client.list(ctx, container); err == nil {
				s.set(integer("blob.count", count), integer("blob.total_bytes", total))
				t.add("storage.operations", 1, str("operation", "list"))
				t.gauge("storage.container.bytes", total)
				t.gauge("storage.container.blob_count", count)
				t.log(out, s, "INFO", "Listed container: %d blobs, %d bytes total", count, total)
			}
		}
		if err != nil {
			// The caller's cancel/deadline ends the run cleanly; a client
			// timeout of a request still counts as a storage failure.
			if ctx.Err() != nil {
				return nil
			}
			s.fail(err)
			t.log(out, s, "ERROR", "Blob operation %s failed: %v", op, err)
			t.add("storage.operations", 1, str("operation", op), str("result", "error"))
		}
		s.end()
		t.flushSignals(errOut)
		if time.Since(lastMetrics) >= cfg.MetricInterval {
			t.flushMetrics(errOut)
			lastMetrics = time.Now()
		}
		// Outside fault mode a failure is unexpected: stop (fail-fast,
		// the Deployment restarts the pod). In fault mode it is
		// deliberate - keep running through the break window.
		if err != nil && !fault {
			return fmt.Errorf("blob operation %s: %w", op, err)
		}
	}
}

// FaultModeFromEnv reads FAULT_MODE through getenv on every call.
func FaultModeFromEnv(getenv func(string) string) func() bool {
	return func() bool {
		switch strings.ToLower(getenv("FAULT_MODE")) {
		case "1", "true", "on":
			return true
		}
		return false
	}
}
