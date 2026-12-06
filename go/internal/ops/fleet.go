package ops

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

// Fleet actions.
const (
	Provision  = "provision"  // the system without telemetry
	Instrument = "instrument" // add the OTel collector/agent/SDK config
	Destroy    = "destroy"    // tear it down
)

// system is one demo system and how each action reaches it.
type system struct {
	name string
	// tfEnv: a Terraform-only system with an instrument toggle.
	tfEnv string
	// host: an application on a base VM (4711 on 1286, 4722 on 1229).
	host string
	// image: the CI image (ci/images/Dockerfile target) per action.
	image func(action string) string
}

func tfImage(string) string { return "terraform" }

func ansibleImage(kind string) func(string) string {
	return func(action string) string {
		if action == Instrument {
			return "ansible-" + kind
		}
		return "terraform"
	}
}

// platformSystems is the base tier (needs only the observability stack),
// appSystems the application tier on a base VM. Order = matrix order.
var (
	platformSystems = []system{
		{name: "1229-windows-basis", image: ansibleImage("windows")},
		{name: "1286-linux-basis", image: ansibleImage("linux")},
		{name: "1294-netzwerk-basis", tfEnv: "fleet-1294-netzwerk-basis", image: tfImage},
		{name: "4015-filestorage", tfEnv: "fleet-4015-filestorage", image: tfImage},
		{name: "4720-otel-astronomy-shop", tfEnv: "fleet-4720-otel-astronomy-shop", image: tfImage},
		{name: "4721-kundenverwaltung", image: tfImage},
	}
	appSystems = []system{
		{name: "4711-mitarbeiterverzeichnis", host: "1286-linux-basis", image: func(string) string { return "ansible-linux" }},
		{name: "4722-spesenabrechnung", host: "1229-windows-basis", image: func(string) string { return "ansible-windows" }},
	}
)

func sameID(a, b string) bool {
	return strings.SplitN(a, "-", 2)[0] == strings.SplitN(b, "-", 2)[0]
}

// MatrixEntry is one job of the fleet matrices.
type MatrixEntry struct {
	System string `json:"system"`
	Image  string `json:"image"`
}

// SelectSystems builds the fleet job matrices for action from selection
// ("all" or comma-separated IDs such as "1286,4711").
func SelectSystems(action, selection string) (platform, apps []MatrixEntry, err error) {
	switch action {
	case Provision, Instrument, Destroy:
	default:
		return nil, nil, fmt.Errorf("unknown action %q", action)
	}
	// Only the exact word "all" selects everything - never an empty or
	// malformed input (a destroy!).
	selection = strings.TrimSpace(selection)
	if selection == "" {
		return nil, nil, errors.New(`no systems selected (use "all" or IDs such as "1286,4711")`)
	}
	var ids []string
	if selection != "all" {
		for _, id := range strings.Split(selection, ",") {
			id = strings.TrimSpace(id)
			if id == "" || strings.ContainsAny(id, " \t") {
				return nil, nil, fmt.Errorf("invalid systems %q (use \"all\" or IDs such as \"1286,4711\")", selection)
			}
			ids = append(ids, id)
		}
	}
	for _, id := range ids {
		if action == Destroy && (sameID(id, "4711") || sameID(id, "4722")) {
			return nil, nil, fmt.Errorf("%s runs on a fleet VM (4711 on 1286, 4722 on 1229) and is destroyed with it - select that system instead", id)
		}
		known := false
		for _, s := range append(append([]system{}, platformSystems...), appSystems...) {
			known = known || sameID(s.name, id)
		}
		if !known {
			return nil, nil, fmt.Errorf("unknown system: %s", id)
		}
	}
	pick := func(list []system) []MatrixEntry {
		out := []MatrixEntry{}
		for _, s := range list {
			sel := len(ids) == 0
			for _, id := range ids {
				sel = sel || sameID(s.name, id)
			}
			if sel {
				out = append(out, MatrixEntry{System: s.name, Image: s.image(action)})
			}
		}
		return out
	}
	platform = pick(platformSystems)
	apps = pick(appSystems)
	if action == Destroy {
		apps = []MatrixEntry{} // destroyed with their VMs
	}
	return platform, apps, nil
}

// WriteMatrices writes the matrices as the outputs platform and apps.
func (r *Runner) WriteMatrices(platform, apps []MatrixEntry) error {
	p, err := json.Marshal(platform)
	if err != nil {
		return err
	}
	a, err := json.Marshal(apps)
	if err != nil {
		return err
	}
	return r.setOutputs([][2]string{{"platform", string(p)}, {"apps", string(a)}})
}

// Fleet provisions, instruments or destroys one demo system.
func (r *Runner) Fleet(ctx context.Context, name, action string) error {
	switch action {
	case Provision, Instrument, Destroy:
	default:
		return fmt.Errorf("unknown action %q (provision, instrument, destroy)", action)
	}
	if action == Destroy {
		if err := r.confirmDestroy(); err != nil {
			return err
		}
	}
	for _, s := range platformSystems {
		if s.name == name && s.tfEnv != "" {
			switch action {
			case Destroy:
				return r.TF(ctx, s.tfEnv, Destroy)
			case Instrument:
				return r.TF(ctx, s.tfEnv, "apply", "-var", "instrument=true")
			}
			instrument, err := r.currentInstrument(ctx, s.tfEnv)
			if err != nil {
				return err
			}
			return r.TF(ctx, s.tfEnv, "apply", "-var", fmt.Sprintf("instrument=%t", instrument))
		}
	}
	switch name {
	case "1229-windows-basis", "1286-linux-basis":
		env := "fleet-" + name
		switch action {
		case Provision:
			return r.TF(ctx, env, "apply")
		case Destroy:
			return r.TF(ctx, env, Destroy)
		}
		tenant := strings.SplitN(name, "-", 2)[0] + "-prod"
		if name == "1286-linux-basis" {
			if _, err := r.linuxInventory(ctx); err != nil {
				return err
			}
			return r.playbookWithStack(ctx, "onboard-platform-linux.yml", false, nil, "tenant_id="+tenant, "deployment_environment=prod")
		}
		if _, err := r.windowsInventory(ctx); err != nil {
			return err
		}
		return r.playbookWithStack(ctx, "onboard-platform-windows.yml", false, nil, "tenant_id="+tenant, "deployment_environment=prod")
	case "4721-kundenverwaltung":
		return r.kundenverwaltung(ctx, action)
	case "4711-mitarbeiterverzeichnis":
		return r.tomcat(ctx, action)
	case "4722-spesenabrechnung":
		return r.dotnet(ctx, action)
	}
	return fmt.Errorf("unknown system %q", name)
}

// currentInstrument is the instrumentation a re-provision keeps: the
// state's output instrument; false for an empty state (first
// provision); true for a state from before that output existed (every
// deploy instruments after provisioning). A state that cannot be read
// stops the run - guessing could switch telemetry off.
func (r *Runner) currentInstrument(ctx context.Context, env string) (bool, error) {
	if err := r.initQuiet(ctx, env); err != nil {
		return false, err
	}
	dir, err := r.envDir(env)
	if err != nil {
		return false, err
	}
	list, stderr, err := r.outputErr(ctx, Cmd{Name: "terraform", Args: []string{"-chdir=" + dir, "state", "list"}, Env: r.httpEnv(env)})
	if err != nil && !strings.Contains(stderr, "No state file was found") {
		fmt.Fprint(r.ErrOut, stderr)
		return false, fmt.Errorf("%s: reading the state: %w", env, err)
	}
	if strings.TrimSpace(list) == "" {
		r.logf("instrument=false (no state yet)")
		return false, nil
	}
	raw, err := r.output(ctx, Cmd{Name: "terraform", Args: []string{"-chdir=" + dir, "output", "-json"}, Env: r.httpEnv(env)})
	if err != nil {
		return false, fmt.Errorf("%s: reading the outputs: %w", env, err)
	}
	var outputs map[string]struct {
		Value any `json:"value"`
	}
	if err := json.Unmarshal([]byte(raw), &outputs); err != nil {
		return false, fmt.Errorf("%s: outputs: %w", env, err)
	}
	o, ok := outputs["instrument"]
	if !ok {
		r.warn(fmt.Sprintf("%s: state has no output instrument yet - assuming instrumented", env))
		return true, nil
	}
	v, ok := o.Value.(bool)
	if !ok {
		return false, fmt.Errorf("%s: output instrument is %v, want a bool", env, o.Value)
	}
	r.logf("instrument=%t (kept from current state)", v)
	return v, nil
}

// kundenverwaltung (4721) lives in the fleet-4139-postgresql state.
func (r *Runner) kundenverwaltung(ctx context.Context, action string) error {
	const env = "fleet-4139-postgresql"
	switch action {
	case Destroy:
		return r.TF(ctx, env, Destroy)
	case Instrument:
		return r.TF(ctx, env, "apply", "-var", "instrument=true")
	}
	// Re-provisioning must not switch telemetry off again: keep what the
	// current state has (PostgreSQL collector present = instrumented).
	if err := r.TFInit(ctx, env); err != nil {
		return err
	}
	dir, _ := r.envDir(env)
	list, stderr, err := r.outputErr(ctx, Cmd{Name: "terraform", Args: []string{"-chdir=" + dir, "state", "list"}, Env: r.httpEnv(env)})
	if err != nil {
		if !strings.Contains(stderr, "No state file was found") {
			fmt.Fprint(r.ErrOut, stderr)
			return err
		}
		list = ""
	}
	instrument := false
	for _, l := range strings.Split(list, "\n") {
		instrument = instrument || strings.HasPrefix(l, "kubernetes_manifest.postgres_otel_collector")
	}
	r.logf("instrument=%t (kept from current state)", instrument)
	return r.TF(ctx, env, "apply", "-var", fmt.Sprintf("instrument=%t", instrument))
}

func (r *Runner) tomcat(ctx context.Context, action string) error {
	switch action {
	case Destroy:
		r.logf("4711-mitarbeiterverzeichnis runs on vm-rocky-demo and is removed together with it - nothing to do.")
		return nil
	case Provision:
		ip, err := r.linuxInventory(ctx)
		if err != nil {
			return err
		}
		if err := r.playbook(ctx, "onboard-middleware-tomcat.yml", "--tags", "install"); err != nil {
			return err
		}
		if err := r.open8080(ctx, "vm-rocky-demoNSG", "AllowTomcat8080Inbound"); err != nil {
			return err
		}
		r.logf("4711 provisioned on vm-rocky-demo (no telemetry yet) - http://%s:8080/examples/servlets/servlet/HelloWorldExample", ip)
		return nil
	}
	if _, err := r.linuxInventory(ctx); err != nil {
		return err
	}
	return r.playbookWithStack(ctx, "onboard-middleware-tomcat.yml", true, []string{"--tags", "instrument"},
		"tenant_id=4711-prod", "service_name=tomcat-demo-app", "service_namespace=mitarbeiterverzeichnis",
		"deployment_environment=prod", "app_owner=Web App Team", "app_cost_center=CC-4711", "app_size_class=M")
}

func (r *Runner) dotnet(ctx context.Context, action string) error {
	switch action {
	case Destroy:
		r.logf("4722-spesenabrechnung runs on vm-windows-demo and is removed together with it - nothing to do.")
		return nil
	case Provision:
		ip, err := r.windowsInventory(ctx)
		if err != nil {
			return err
		}
		if err := r.playbook(ctx, "onboard-middleware-dotnet.yml", "--tags", "install"); err != nil {
			return err
		}
		if err := r.open8080(ctx, "vm-windows-demoNSG", "AllowSpesenabrechnung8080Inbound"); err != nil {
			return err
		}
		r.logf("4722 provisioned (no telemetry yet) - http://%s:8080/", ip)
		return nil
	}
	if _, err := r.windowsInventory(ctx); err != nil {
		return err
	}
	return r.playbookWithStack(ctx, "onboard-middleware-dotnet.yml", true, []string{"--tags", "instrument"},
		"tenant_id=4722-prod", "service_namespace=spesenabrechnung", "deployment_environment=prod",
		"app_owner=Platform Engineering", "app_cost_center=CC-4722", "app_size_class=S")
}

// linuxInventory writes the Ansible inventory for vm-rocky-demo (SSH key
// and pinned host key from the Terraform state) and returns its IP.
func (r *Runner) linuxInventory(ctx context.Context) (string, error) {
	const env = "fleet-1286-linux-basis"
	if err := r.initQuiet(ctx, env); err != nil {
		return "", err
	}
	tmp, err := r.tmpDir()
	if err != nil {
		return "", err
	}
	out := map[string]string{}
	for _, k := range []string{"ssh_private_key", "public_ip_address", "admin_username", "ssh_host_public_key"} {
		if out[k], err = r.tfOutput(ctx, env, k); err != nil {
			return "", err
		}
	}
	key := filepath.Join(tmp, "vm-rocky-demo.pem")
	if err := os.WriteFile(key, []byte(out["ssh_private_key"]+"\n"), 0o600); err != nil {
		return "", err
	}
	known := filepath.Join(tmp, "known_hosts")
	if err := os.WriteFile(known, []byte(out["public_ip_address"]+" "+out["ssh_host_public_key"]+"\n"), 0o600); err != nil {
		return "", err
	}
	inv := fmt.Sprintf("[platform_linux]\nvm-rocky-demo ansible_host=%s ansible_user=%s ansible_ssh_private_key_file=%s ansible_python_interpreter=/usr/bin/python3 ansible_ssh_common_args='-o StrictHostKeyChecking=yes -o UserKnownHostsFile=%s'\n[platform_windows]\n",
		out["public_ip_address"], out["admin_username"], key, known)
	return out["public_ip_address"], r.writeInventory(inv)
}

// windowsInventory writes the Ansible inventory for vm-windows-demo
// (WinRM over HTTPS, server certificate pinned) and returns its IP.
func (r *Runner) windowsInventory(ctx context.Context) (string, error) {
	const env = "fleet-1229-windows-basis"
	if err := r.initQuiet(ctx, env); err != nil {
		return "", err
	}
	tmp, err := r.tmpDir()
	if err != nil {
		return "", err
	}
	out := map[string]string{}
	for _, k := range []string{"public_ip_address", "admin_username", "admin_password", "winrm_server_cert_pem"} {
		if out[k], err = r.tfOutput(ctx, env, k); err != nil {
			return "", err
		}
	}
	// Never let the admin password reach the job log.
	r.mask(out["admin_password"])
	if strings.ContainsAny(out["admin_password"], " \t\r\n'\"#;") {
		return "", fmt.Errorf("admin password contains characters the INI inventory cannot carry")
	}
	ca := filepath.Join(tmp, "winrm-server.pem")
	if err := os.WriteFile(ca, []byte(out["winrm_server_cert_pem"]+"\n"), 0o600); err != nil {
		return "", err
	}
	inv := fmt.Sprintf("[platform_linux]\n[platform_windows]\nvm-windows-demo ansible_host=%s ansible_user=%s ansible_password=%s ansible_connection=winrm ansible_winrm_transport=basic ansible_winrm_server_cert_validation=validate ansible_winrm_ca_trust_path=%s ansible_port=5986\n",
		out["public_ip_address"], out["admin_username"], out["admin_password"], ca)
	return out["public_ip_address"], r.writeInventory(inv)
}

func (r *Runner) writeInventory(inv string) error {
	return os.WriteFile(filepath.Join(r.Root, "ansible", "inventory", "generated.ini"), []byte(inv), 0o600)
}

// playbookWithStack runs a playbook with the observability stack's
// internal IPs (OTLP mTLS, optionally Pyroscope) as extra variables.
func (r *Runner) playbookWithStack(ctx context.Context, playbook string, pyroscope bool, args []string, vars ...string) error {
	const env = "observability-stack"
	if err := r.initQuiet(ctx, env); err != nil {
		return err
	}
	ip, err := r.tfOutput(ctx, env, "otlp_mtls_ip")
	if err != nil {
		return err
	}
	r.logf("OTLP mTLS internal IP: %s", ip)
	extra := map[string]string{"otlp_mtls_ip": ip}
	if pyroscope {
		p, err := r.tfOutput(ctx, env, "pyroscope_internal_ip")
		if err != nil {
			return err
		}
		r.logf("Pyroscope internal IP: %s", p)
		extra["pyroscope_internal_ip"] = p
	}
	for _, v := range vars {
		k, val, _ := strings.Cut(v, "=")
		extra[k] = val
	}
	// JSON extra vars: values with spaces need no shell quoting.
	j, err := json.Marshal(extra)
	if err != nil {
		return err
	}
	return r.playbook(ctx, playbook, append(append([]string{}, args...), "-e", string(j))...)
}

// playbook runs ansible-playbook against the generated inventory.
func (r *Runner) playbook(ctx context.Context, playbook string, args ...string) error {
	dir := filepath.Join(r.Root, "ansible")
	// ansible.cfg is ignored in a world-writable directory (checkout umask).
	if fi, err := os.Stat(dir); err == nil {
		if err := os.Chmod(dir, fi.Mode().Perm()&^0o002); err != nil {
			return err
		}
	}
	return r.run(ctx, Cmd{
		Name: "ansible-playbook",
		Args: append([]string{"-i", "inventory/generated.ini", "playbooks/" + playbook}, args...),
		Dir:  dir,
		Env:  []string{"ANSIBLE_HOST_KEY_CHECKING=True", "ANSIBLE_ROLES_PATH=" + filepath.Join(dir, "roles")},
	})
}

// open8080 allows the demo application port on a fleet VM's NSG.
func (r *Runner) open8080(ctx context.Context, nsg, rule string) error {
	if err := r.require("AZURE_RESOURCE_GROUP"); err != nil {
		return err
	}
	return r.run(ctx, Cmd{Name: "az", Args: []string{"network", "nsg", "rule", "create",
		"-g", r.Getenv("AZURE_RESOURCE_GROUP"), "--nsg-name", nsg, "--name", rule,
		"--priority", "200", "--access", "Allow", "--direction", "Inbound",
		"--destination-port-ranges", "8080", "--protocol", "Tcp", "--only-show-errors", "-o", "none"}})
}
