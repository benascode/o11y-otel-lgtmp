package cli

import (
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/demo"
	"github.com/benascode/o11y-otel-lgtmp/go/internal/ops"
)

func (a *app) demoCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "demo", Short: "Demo use case helpers"}

	var url string
	uc3 := &cobra.Command{
		Use:   "uc3-request",
		Short: "Send one shop request with a correlation.transaction_id baggage entry",
		Args:  cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			return demo.UC3(c.Context(), url, a.out)
		},
	}
	uc3.Flags().StringVar(&url, "url", "", "the shop's public URL, e.g. https://astronomy-shop.<dns-zone>/")
	_ = uc3.MarkFlagRequired("url")

	o := demo.FloodOptions{}
	var port int
	uc4 := &cobra.Command{
		Use:   "uc4-flood",
		Short: "Flood a tenant's Loki ingestion past its daily budget",
		Long: `uc4-flood pushes synthetic log lines to Loki through
` + "`kubectl -n observability port-forward svc/loki-gateway <port>:80`" + `. The defaults
(~8.5 MB/s for 150 s) take 4711-prod past its 1 GiB/day budget.`,
		Args: cobra.NoArgs,
		RunE: func(c *cobra.Command, _ []string) error {
			o.URL = fmt.Sprintf("http://localhost:%d/loki/api/v1/push", port)
			return demo.Flood(c.Context(), o, a.out, a.errOut)
		},
	}
	f := uc4.Flags()
	f.IntVar(&port, "port", 3100, "local port of the Loki gateway port-forward")
	f.StringVar(&o.Tenant, "tenant", "4711-prod", "tenant to flood")
	f.DurationVar(&o.Duration, "duration", 150*time.Second, "how long to flood")
	f.IntVar(&o.LineBytes, "line-bytes", 8000, "bytes per log line")
	f.IntVar(&o.LinesPerPush, "lines-per-batch", 100, "log lines per push")
	f.IntVar(&o.Workers, "workers", 8, "concurrent pushers (no gain past ~8)")

	cmd.AddCommand(uc3, uc4)
	for _, sc := range ops.Scenarios {
		cmd.AddCommand(&cobra.Command{
			Use:   sc,
			Short: "Demo use case " + strings.ToUpper(sc[:3]) + ": " + strings.TrimPrefix(sc[3:], "-"),
			Args:  cobra.NoArgs,
			RunE: func(c *cobra.Command, _ []string) error {
				r, err := a.runner()
				if err != nil {
					return err
				}
				return r.Demo(c.Context(), sc)
			},
		})
	}
	return cmd
}
