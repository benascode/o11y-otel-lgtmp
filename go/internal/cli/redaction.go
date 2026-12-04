package cli

import (
	"github.com/spf13/cobra"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/redaction"
)

func (a *app) redactionCommand() *cobra.Command {
	cmd := &cobra.Command{Use: "redaction", Short: "Gateway masking rules (G02)"}
	cmd.AddCommand(&cobra.Command{
		Use:   "test",
		Short: "Run the gateway's transform/redact processor over the test samples",
		Long: `test runs the generated transform/redact processor of
platform/collector-gateway/otel-gateway-collector.yml in a local collector (the
gateway's own image, via docker) over go/internal/redaction/testdata/redaction-samples.yml,
as log body and as log attribute, and compares every result.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			root, err := a.root()
			if err != nil {
				return err
			}
			ok, err := redaction.Test(cmd.Context(), root, a.out)
			if err != nil {
				return err
			}
			if !ok {
				return exitCode{code: 1}
			}
			return nil
		},
	})
	return cmd
}
