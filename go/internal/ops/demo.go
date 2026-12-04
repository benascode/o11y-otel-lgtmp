package ops

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"

	"github.com/benascode/o11y-otel-lgtmp/go/internal/demo"
)

// Scripts that run ON the demo VMs through `az vm run-command` - payload
// for the VM, not part of the pipeline.
const (
	uc1Break = `rm -f /tmp/demo-uc1-cpu.pids
for i in 1 2; do
  nohup nice -n 19 bash -c 'while :; do :; done' >/dev/null 2>&1 &
  echo $! >> /tmp/demo-uc1-cpu.pids
done
echo "started:"; cat /tmp/demo-uc1-cpu.pids`

	uc1Fix = `if [ -f /tmp/demo-uc1-cpu.pids ]; then
  while read -r pid; do kill "$pid" 2>/dev/null || true; done < /tmp/demo-uc1-cpu.pids
  rm -f /tmp/demo-uc1-cpu.pids
fi
pkill -f 'while :; do :; done' 2>/dev/null || true
sleep 1
if pgrep -f 'while :; do :; done' >/dev/null; then
  echo "WARNING: a CPU-spin loop is still running after kill attempts"
  pgrep -af 'while :; do :; done'
  exit 1
fi
echo "stopped - verified no CPU-spin loop remains"`

	uc2Break = `sc.exe failure Spooler reset= 20 actions= restart/5000
$loopScript = @'
while ($true) {
  Get-CimInstance Win32_Service | Where-Object { $_.Name -eq "Spooler" -and $_.State -eq "Running" } | ForEach-Object { Stop-Process -Id $_.ProcessId -Force }
  Start-Sleep -Seconds 30
}
'@
Set-Content -Path C:\demo-uc2-kill-loop.ps1 -Value $loopScript
Start-Process -FilePath "powershell.exe" -ArgumentList "-NoProfile -WindowStyle Hidden -ExecutionPolicy Bypass -File C:\demo-uc2-kill-loop.ps1" -WindowStyle Hidden`

	uc2Fix = `Get-CimInstance Win32_Process -Filter "Name='powershell.exe'" | Where-Object { $_.CommandLine -like '*demo-uc2-kill-loop.ps1*' } | ForEach-Object { Stop-Process -Id $_.ProcessId -Force }
Remove-Item -Path C:\demo-uc2-kill-loop.ps1 -ErrorAction SilentlyContinue`
)

// Scenarios lists the demo use cases (README "Demo").
var Scenarios = []string{"uc1-break", "uc1-fix", "uc2-break", "uc2-fix", "uc3-break", "uc3-fix", "uc4-break", "uc4-fix"}

// Demo breaks or fixes one of the four demo use cases.
func (r *Runner) Demo(ctx context.Context, scenario string) error {
	switch scenario {
	case "uc1-break":
		if err := r.vmRun(ctx, "vm-rocky-demo", "RunShellScript", uc1Break); err != nil {
			return err
		}
		r.logf("2 CPU-spin loops started on vm-rocky-demo - '1286 Linux Basis - host CPU > 80%%' should fire in ~1-2 min.")
	case "uc1-fix":
		if err := r.vmRun(ctx, "vm-rocky-demo", "RunShellScript", uc1Fix); err != nil {
			return err
		}
		r.logf("CPU-spin loops killed. The alert clears on its next evaluation (~1 min).")
	case "uc2-break":
		if err := r.vmRun(ctx, "vm-windows-demo", "RunPowerShellScript", uc2Break); err != nil {
			return err
		}
		r.logf("Print Spooler crash loop started (killed every 30s) - '1229 Windows Server Basis - Print Spooler service crashed' should fire in ~1-2 min.")
	case "uc2-fix":
		if err := r.vmRun(ctx, "vm-windows-demo", "RunPowerShellScript", uc2Fix); err != nil {
			return err
		}
		r.logf("Crash loop stopped. The alert clears once no new errors appear within its lookback window (~2 min).")
	case "uc3-break":
		if err := r.flagdSlowdown(ctx, "5sec"); err != nil {
			return err
		}
		r.logf("flagd intlShippingSlowdown -> 5sec - '4720 OTel Astronomy Shop Demo - p95 latency high' should fire in ~1-2 min.")
	case "uc3-fix":
		if err := r.flagdSlowdown(ctx, "off"); err != nil {
			return err
		}
		r.logf("flagd intlShippingSlowdown -> off. The alert clears on its next evaluation.")
	case "uc4-break":
		return r.uc4Break(ctx)
	case "uc4-fix":
		return r.uc4Fix(ctx)
	default:
		return fmt.Errorf("unknown scenario %q (%s)", scenario, strings.Join(Scenarios, ", "))
	}
	return nil
}

func (r *Runner) vmRun(ctx context.Context, vm, commandID, script string) error {
	if err := r.require("AZURE_RESOURCE_GROUP"); err != nil {
		return err
	}
	return r.run(ctx, Cmd{Name: "az", Args: []string{"vm", "run-command", "invoke", "-g", r.Getenv("AZURE_RESOURCE_GROUP"),
		"-n", vm, "--command-id", commandID, "--scripts", script}})
}

// flagdSlowdown sets the default variant of the intlShippingSlowdown
// feature flag in the Astronomy Shop's flagd ConfigMap and restarts flagd.
func (r *Runner) flagdSlowdown(ctx context.Context, variant string) error {
	const ns = "astronomy-shop"
	raw, err := r.output(ctx, Cmd{Name: "kubectl", Args: []string{"-n", ns, "get", "configmap", "flagd-config", "-o", "json"}})
	if err != nil {
		return err
	}
	updated, err := setFlagdVariant([]byte(raw), "intlShippingSlowdown", variant)
	if err != nil {
		return err
	}
	if err := r.run(ctx, Cmd{Name: "kubectl", Args: []string{"apply", "-f", "-"}, Stdin: strings.NewReader(string(updated))}); err != nil {
		return err
	}
	if err := r.run(ctx, Cmd{Name: "kubectl", Args: []string{"-n", ns, "rollout", "restart", "deployment", "flagd"}}); err != nil {
		return err
	}
	return r.run(ctx, Cmd{Name: "kubectl", Args: []string{"-n", ns, "rollout", "status", "deployment", "flagd", "--timeout=60s"}})
}

// setFlagdVariant edits the demo.flagd.json key of a ConfigMap (JSON)
// and returns the ConfigMap for kubectl apply, server-side fields
// removed.
func setFlagdVariant(cmJSON []byte, flag, variant string) ([]byte, error) {
	var cm map[string]any
	if err := json.Unmarshal(cmJSON, &cm); err != nil {
		return nil, err
	}
	data, _ := cm["data"].(map[string]any)
	raw, _ := data["demo.flagd.json"].(string)
	if raw == "" {
		return nil, fmt.Errorf("flagd-config has no demo.flagd.json")
	}
	var flags map[string]any
	if err := json.Unmarshal([]byte(raw), &flags); err != nil {
		return nil, fmt.Errorf("demo.flagd.json: %w", err)
	}
	all, _ := flags["flags"].(map[string]any)
	f, _ := all[flag].(map[string]any)
	if f == nil {
		return nil, fmt.Errorf("demo.flagd.json has no flag %s", flag)
	}
	if variants, _ := f["variants"].(map[string]any); variants != nil {
		if _, ok := variants[variant]; !ok {
			return nil, fmt.Errorf("flag %s has no variant %q", flag, variant)
		}
	}
	f["defaultVariant"] = variant
	out, err := json.Marshal(flags)
	if err != nil {
		return nil, err
	}
	data["demo.flagd.json"] = string(out)
	meta, _ := cm["metadata"].(map[string]any)
	cm["metadata"] = map[string]any{"name": meta["name"], "namespace": meta["namespace"]}
	if labels, ok := meta["labels"]; ok {
		cm["metadata"].(map[string]any)["labels"] = labels
	}
	return json.Marshal(cm)
}

// uc4Break floods 4711-prod's Loki ingestion past its daily budget.
func (r *Runner) uc4Break(ctx context.Context) error {
	base, stop, err := portForward(ctx, "svc/loki-gateway", 80, "")
	if err != nil {
		return err
	}
	defer stop()
	r.logf("Flooding 4711-prod's Loki ingestion for ~2.5 minutes to push it over its daily budget...")
	o := demo.FloodOptions{URL: base + "/loki/api/v1/push", Tenant: "4711-prod", Duration: 150 * time.Second,
		LineBytes: 8000, LinesPerPush: 100, Workers: 8}
	if err := demo.Flood(ctx, o, r.Out, r.ErrOut); err != nil {
		return err
	}
	r.logf("Flood complete. The budget enforcer checks every 2 minutes - allow up to ~2 more minutes for 'Tenant ingestion budget exhausted' to fire for 4711-prod.")
	return nil
}

// uc4Fix un-throttles 4711-prod and resets its daily usage with a
// one-off Job on the enforcer's own image (the same code).
func (r *Runner) uc4Fix(ctx context.Context) error {
	image, err := r.output(ctx, Cmd{Name: "kubectl", Args: []string{"-n", observabilityNS, "get", "cronjob", "ingestion-midnight-snapshot",
		"-o", "jsonpath={.spec.jobTemplate.spec.template.spec.containers[0].image}"}})
	if err != nil {
		return err
	}
	if image == "" {
		return fmt.Errorf("cronjob ingestion-midnight-snapshot has no image")
	}
	job, err := json.Marshal(uc4FixJob(image))
	if err != nil {
		return err
	}
	name, err := r.output(ctx, Cmd{Name: "kubectl", Args: []string{"create", "-f", "-", "-o", "jsonpath={.metadata.name}"}, Stdin: strings.NewReader(string(job))})
	if err != nil {
		return err
	}
	defer func() {
		_ = r.run(context.WithoutCancel(ctx), Cmd{Name: "kubectl", Args: []string{"-n", observabilityNS, "delete", "job", name}})
	}()
	waitErr := r.run(ctx, Cmd{Name: "kubectl", Args: []string{"-n", observabilityNS, "wait", "--for=condition=complete", "job/" + name, "--timeout=60s"}})
	_ = r.run(ctx, Cmd{Name: "kubectl", Args: []string{"-n", observabilityNS, "logs", "job/" + name}})
	if waitErr != nil {
		return waitErr
	}
	r.logf("4711-prod un-throttled and its daily usage reset to 0%% for today. The alert clears on its next evaluation.")
	return nil
}

func uc4FixJob(image string) map[string]any {
	return map[string]any{
		"apiVersion": "batch/v1",
		"kind":       "Job",
		"metadata":   map[string]any{"generateName": "demo-uc4-fix-", "namespace": observabilityNS},
		"spec": map[string]any{
			"backoffLimit": 0,
			"template": map[string]any{
				"metadata": map[string]any{"annotations": map[string]string{"linkerd.io/inject": "disabled"}},
				"spec": map[string]any{
					"restartPolicy":      "Never",
					"serviceAccountName": "ingestion-budget-enforcer",
					"containers": []any{map[string]any{
						"name":  "reset",
						"image": image,
						"args":  []string{"enforcer", "--reset-tenant", "4711-prod"},
						"securityContext": map[string]any{
							"runAsNonRoot": true, "readOnlyRootFilesystem": true, "allowPrivilegeEscalation": false,
							"capabilities": map[string]any{"drop": []string{"ALL"}},
						},
						"volumeMounts": []any{map[string]string{"name": "budgets", "mountPath": "/budgets"}},
					}},
					"volumes": []any{map[string]any{"name": "budgets", "configMap": map[string]string{"name": "tenant-ingestion-budgets"}}},
				},
			},
		},
	}
}
