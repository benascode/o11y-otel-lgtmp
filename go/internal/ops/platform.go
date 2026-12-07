package ops

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"strings"
	"time"
)

// Platform plans, applies or destroys one platform component:
// infra, observability-stack, aiops or tenants (destroy only).
func (r *Runner) Platform(ctx context.Context, component, action string) error {
	if action == Destroy {
		if err := r.confirmDestroy(); err != nil {
			return err
		}
	}
	switch component {
	case "infra":
		if action == Destroy {
			return r.destroyInfra(ctx)
		}
		return r.TF(ctx, "demo", action)
	case "aiops":
		return r.TF(ctx, "aiops", action)
	case "observability-stack":
		return r.observabilityStack(ctx, action)
	case "tenants":
		if action != "destroy" {
			return fmt.Errorf("tenants: use o11yctl tenants rollout for %s", action)
		}
		return r.TF(ctx, "tenants", "destroy")
	}
	return fmt.Errorf("unknown component %q (infra, observability-stack, aiops, tenants)", component)
}

// observabilityStack handles its two states: the CRs need the CRDs the
// stack's Helm releases install, so apply stack -> crs and destroy in
// reverse.
func (r *Runner) observabilityStack(ctx context.Context, action string) error {
	if action == "destroy" {
		if err := r.TF(ctx, "observability-stack-crs", "destroy"); err != nil {
			return err
		}
		return r.TF(ctx, "observability-stack", "destroy")
	}
	if err := r.TF(ctx, "observability-stack", action); err != nil {
		return err
	}
	// The crs plan needs the stack's CRDs - skip it on a plan-only run
	// against an empty cluster.
	if action == "plan" {
		if _, _, err := r.outputErr(ctx, Cmd{Name: "kubectl", Args: []string{"get", "crd", "certificates.cert-manager.io"}}); err != nil {
			r.logf("observability-stack-crs: plan skipped, cert-manager CRDs not installed yet")
			return nil
		}
	}
	return r.TF(ctx, "observability-stack-crs", action)
}

// Azure blocks deleting the AKS cluster while it runs a platform
// maintenance (a rolling upgrade of the node pool's scale set, started by
// Azure at any time): the node resource group cannot be deleted then.
// destroyInfra retries only that cause - after a pause, at most
// infraDestroyRetries times; any other error (also another reason for
// ResourceGroupDeletionBlocked) stops at once.
var (
	infraDestroyRetries = 3
	infraDestroyWait    = 10 * time.Minute
)

func (r *Runner) destroyInfra(ctx context.Context) error {
	for attempt := 0; ; attempt++ {
		var stderr bytes.Buffer
		err := r.tf(ctx, "demo", Destroy, io.MultiWriter(r.ErrOut, &stderr))
		if err == nil || attempt == infraDestroyRetries || !azureBusy(stderr.String()) {
			return err
		}
		r.warn(fmt.Sprintf("Azure is maintaining the AKS node pool - retrying the destroy in %s (%d/%d)",
			infraDestroyWait, attempt+1, infraDestroyRetries))
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(infraDestroyWait):
		}
	}
}

func azureBusy(stderr string) bool {
	return strings.Contains(stderr, "Rolling Upgrade in progress")
}
