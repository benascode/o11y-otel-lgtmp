// Command o11yctl operates the observability platform: onboarding
// manifests, generated tenant configuration, rules, self-service requests,
// the ingestion budget enforcer and the demo use cases.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/cli"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := cli.Execute(ctx)
	stop()
	os.Exit(code)
}
