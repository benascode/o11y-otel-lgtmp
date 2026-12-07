package ops

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

// fakeExec records commands and answers from a table keyed by the
// command line prefix.
type fakeExec struct {
	calls   []Cmd
	outputs map[string]string
	fail    map[string]error
}

func (f *fakeExec) Run(_ context.Context, c Cmd, stdout, _ io.Writer) error {
	f.calls = append(f.calls, c)
	line := c.Name + " " + strings.Join(c.Args, " ")
	for prefix, err := range f.fail {
		if strings.HasPrefix(line, prefix) {
			return err
		}
	}
	best := ""
	for prefix := range f.outputs {
		if strings.HasPrefix(line, prefix) && len(prefix) > len(best) {
			best = prefix
		}
	}
	if best != "" {
		_, _ = io.WriteString(stdout, f.outputs[best])
	}
	return nil
}

func (f *fakeExec) lines() []string {
	var out []string
	for _, c := range f.calls {
		out = append(out, c.Name+" "+strings.Join(c.Args, " "))
	}
	return out
}

func testRepo(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	for _, d := range []string{"ansible/inventory", "observability/onboarding-form"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, e := range []string{"demo", "observability-stack", "observability-stack-crs", "tenants", "aiops",
		"fleet-1286-linux-basis", "fleet-1229-windows-basis", "fleet-1294-netzwerk-basis", "fleet-4139-postgresql"} {
		if err := os.MkdirAll(filepath.Join(root, "terraform", "environments", e), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

func testRunner(t *testing.T, env map[string]string) (*Runner, *fakeExec, *bytes.Buffer) {
	t.Helper()
	f := &fakeExec{outputs: map[string]string{}, fail: map[string]error{}}
	var out bytes.Buffer
	if env == nil {
		env = map[string]string{}
	}
	env["RUNNER_TEMP"] = t.TempDir()
	r := &Runner{Root: testRepo(t), Out: &out, ErrOut: &out, Exec: f, Getenv: func(k string) string { return env[k] }}
	r.Env = r.mappedEnv()
	return r, f, &out
}

var azureEnv = map[string]string{
	"TFSTATE_RESOURCE_GROUP": "rg", "TFSTATE_STORAGE_ACCOUNT": "sa", "TFSTATE_CONTAINER": "tfstate",
	"TF_VAR_resource_group_name": "rg", "TF_VAR_dns_zone_name": "example.com", "AZURE_RESOURCE_GROUP": "rg",
}

func TestSelectSystems(t *testing.T) {
	p, a, err := SelectSystems(Instrument, "1286, 4711")
	if err != nil {
		t.Fatal(err)
	}
	if len(p) != 1 || p[0] != (MatrixEntry{"1286-linux-basis", "ansible-linux"}) {
		t.Fatalf("platform %v", p)
	}
	if len(a) != 1 || a[0] != (MatrixEntry{"4711-mitarbeiterverzeichnis", "ansible-linux"}) {
		t.Fatalf("apps %v", a)
	}
	p, a, err = SelectSystems(Destroy, "all")
	if err != nil || len(p) != 6 || len(a) != 0 {
		t.Fatalf("destroy all: %v %v %v", p, a, err)
	}
	if p[0].Image != "terraform" {
		t.Fatalf("destroy image %v", p[0])
	}
	if _, _, err := SelectSystems(Destroy, "4722"); err == nil {
		t.Fatal("4722 destroy accepted")
	}
	if _, _, err := SelectSystems(Provision, "9999"); err == nil {
		t.Fatal("unknown system accepted")
	}
}

func TestPlanRunWritesOutputs(t *testing.T) {
	r, f, _ := testRunner(t, nil)
	out := filepath.Join(t.TempDir(), "out")
	r.Getenv = func(k string) string {
		if k == "GITHUB_OUTPUT" {
			return out
		}
		return ""
	}
	f.outputs["git -C"] = "42\n"
	if err := r.PlanRun(context.Background(), "deploy", "fleets", "4711", false, ""); err != nil {
		t.Fatal(err)
	}
	data, _ := os.ReadFile(out)
	for _, want := range []string{"infra=false", "tenants=false", `fleets_apps=[{"system":"4711-mitarbeiterverzeichnis","image":"ansible-linux"}]`, "fleets_platform=[]", "instr_platform=[]", "commit_order=42"} {
		if !strings.Contains(string(data), want+"\n") {
			t.Errorf("missing %q in\n%s", want, data)
		}
	}
	if err := r.PlanRun(context.Background(), "deploy", "tenants", "all", true, ""); err == nil {
		t.Fatal("plan_only accepted for tenants")
	}
	if err := r.PlanRun(context.Background(), "destroy", "infra", "all", false, "nope"); err == nil {
		t.Fatal("destroy without confirmation accepted")
	}
	if err := r.PlanRun(context.Background(), "destroy", "everything", "1286", false, "destroy"); err == nil {
		t.Fatal("partial everything destroy accepted")
	}
}

func TestTFInitAzure(t *testing.T) {
	r, f, _ := testRunner(t, azureEnv)
	if err := r.TFInit(context.Background(), "tenants"); err != nil {
		t.Fatal(err)
	}
	l := f.lines()[0]
	for _, want := range []string{"init -input=false", "-backend-config=container_name=tfstate", "-backend-config=key=tenants.tfstate"} {
		if !strings.Contains(l, want) {
			t.Errorf("%q not in %q", want, l)
		}
	}
	if err := r.TFInit(context.Background(), "../etc"); err == nil {
		t.Fatal("path traversal accepted")
	}
	r2, _, _ := testRunner(t, map[string]string{"TFSTATE_RESOURCE_GROUP": "rg"})
	if err := r2.TFInit(context.Background(), "tenants"); err == nil {
		t.Fatal("missing backend settings accepted")
	}
}

func TestTFGitLabBackendKeepsTokenOffCommandLine(t *testing.T) {
	r, f, _ := testRunner(t, map[string]string{
		"GITLAB_CI": "true", "CI_API_V4_URL": "https://gitlab.example.com/api/v4", "CI_PROJECT_ID": "7", "CI_JOB_TOKEN": "secret-job-token",
		"AZURE_CLIENT_ID": "cid", "AZURE_CLIENT_SECRET": "csecret", "AZURE_TENANT_ID": "t", "AZURE_SUBSCRIPTION_ID": "s",
		"GRAFANA_ADMIN_PASSWORD": "pw", "CONFIRM_DESTROY": "yes",
	})
	if err := r.TF(context.Background(), "aiops", "destroy"); err != nil {
		t.Fatal(err)
	}
	for _, c := range f.calls {
		if strings.Contains(strings.Join(c.Args, " "), "secret-job-token") {
			t.Fatalf("token on the command line: %v", c.Args)
		}
		env := strings.Join(c.Env, "\n")
		for _, want := range []string{"TF_HTTP_ADDRESS=https://gitlab.example.com/api/v4/projects/7/terraform/state/aiops", "TF_HTTP_PASSWORD=secret-job-token", "ARM_CLIENT_SECRET=csecret", "TF_VAR_grafana_admin_password=pw", "TF_VAR_cert_manager_client_id="} {
			if !strings.Contains(env, want) {
				t.Errorf("%q missing from env of %s %v", want, c.Name, c.Args)
			}
		}
	}
	if _, err := os.Stat(filepath.Join(r.Root, "terraform/environments/aiops/backend_override.tf")); err != nil {
		t.Fatal("no backend override written")
	}
}

func TestGitLabDestroyNeedsConfirmation(t *testing.T) {
	r, f, _ := testRunner(t, map[string]string{"GITLAB_CI": "true"})
	if err := r.Platform(context.Background(), "infra", "destroy"); err == nil || !strings.Contains(err.Error(), "CONFIRM_DESTROY") {
		t.Fatalf("got %v", err)
	}
	if len(f.calls) != 0 {
		t.Fatal("commands ran without confirmation")
	}
}

func TestObservabilityStackOrder(t *testing.T) {
	r, f, _ := testRunner(t, azureEnv)
	if err := r.Platform(context.Background(), "observability-stack", "destroy"); err != nil {
		t.Fatal(err)
	}
	var order []string
	for _, c := range f.calls {
		if len(c.Args) > 1 && c.Args[1] == "destroy" {
			order = append(order, filepath.Base(strings.TrimPrefix(c.Args[0], "-chdir=")))
			if !strings.Contains(strings.Join(c.Env, " "), "TF_VAR_o11yctl_image=") {
				t.Error("destroy without placeholder image")
			}
		}
	}
	if strings.Join(order, ",") != "observability-stack-crs,observability-stack" {
		t.Fatalf("destroy order %v", order)
	}
}

func TestFleetInstrumentLinux(t *testing.T) {
	r, f, _ := testRunner(t, azureEnv)
	f.outputs["terraform -chdir="+r.Root+"/terraform/environments/fleet-1286-linux-basis output -raw public_ip_address"] = "192.0.2.10"
	f.outputs["terraform -chdir="+r.Root+"/terraform/environments/fleet-1286-linux-basis output -raw admin_username"] = "azureuser"
	f.outputs["terraform -chdir="+r.Root+"/terraform/environments/observability-stack output -raw otlp_mtls_ip"] = "10.0.0.5"
	f.outputs["terraform -chdir="+r.Root+"/terraform/environments/observability-stack output -raw pyroscope_internal_ip"] = "10.0.0.6"
	if err := r.Fleet(context.Background(), "4711-mitarbeiterverzeichnis", Instrument); err != nil {
		t.Fatal(err)
	}
	last := f.calls[len(f.calls)-1]
	if last.Name != "ansible-playbook" {
		t.Fatalf("last call %s", last.Name)
	}
	var vars map[string]string
	if err := json.Unmarshal([]byte(last.Args[len(last.Args)-1]), &vars); err != nil {
		t.Fatal(err)
	}
	if vars["otlp_mtls_ip"] != "10.0.0.5" || vars["pyroscope_internal_ip"] != "10.0.0.6" || vars["app_owner"] != "Web App Team" || vars["tenant_id"] != "4711-prod" {
		t.Fatalf("vars %v", vars)
	}
	inv, _ := os.ReadFile(filepath.Join(r.Root, "ansible/inventory/generated.ini"))
	if !strings.Contains(string(inv), "vm-rocky-demo ansible_host=192.0.2.10 ansible_user=azureuser") || !strings.Contains(string(inv), "StrictHostKeyChecking=yes") {
		t.Fatalf("inventory:\n%s", inv)
	}
}

func TestFleetWindowsMasksPassword(t *testing.T) {
	env := map[string]string{"GITHUB_ACTIONS": "true"}
	for k, v := range azureEnv {
		env[k] = v
	}
	r, f, out := testRunner(t, env)
	f.outputs["terraform -chdir="+r.Root+"/terraform/environments/fleet-1229-windows-basis output -raw admin_password"] = "S3cret!pw"
	if err := r.Fleet(context.Background(), "1229-windows-basis", Instrument); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "::add-mask::S3cret!pw") {
		t.Fatalf("password not masked:\n%s", out)
	}
	f.outputs["terraform -chdir="+r.Root+"/terraform/environments/fleet-1229-windows-basis output -raw admin_password"] = "a#b"
	if err := r.Fleet(context.Background(), "1229-windows-basis", Instrument); err == nil {
		t.Fatal("INI-breaking password accepted")
	}
}

func TestKundenverwaltungKeepsInstrumentation(t *testing.T) {
	r, f, _ := testRunner(t, azureEnv)
	f.outputs["terraform -chdir="+r.Root+"/terraform/environments/fleet-4139-postgresql state list"] = "azurerm_x.y\nkubernetes_manifest.postgres_otel_collector[0]\n"
	if err := r.Fleet(context.Background(), "4721-kundenverwaltung", Provision); err != nil {
		t.Fatal(err)
	}
	l := f.lines()
	if !strings.HasSuffix(l[len(l)-1], "-var instrument=true") {
		t.Fatalf("got %s", l[len(l)-1])
	}
}

func TestSetFlagdVariant(t *testing.T) {
	cm := `{"apiVersion":"v1","kind":"ConfigMap","metadata":{"name":"flagd-config","namespace":"astronomy-shop","resourceVersion":"9","labels":{"a":"b"}},
	"data":{"demo.flagd.json":"{\"flags\":{\"intlShippingSlowdown\":{\"defaultVariant\":\"off\",\"variants\":{\"off\":0,\"5sec\":5}}}}"}}`
	out, err := setFlagdVariant([]byte(cm), "intlShippingSlowdown", "5sec")
	if err != nil {
		t.Fatal(err)
	}
	s := string(out)
	if !strings.Contains(s, `\"defaultVariant\":\"5sec\"`) || strings.Contains(s, "resourceVersion") || !strings.Contains(s, `"labels":{"a":"b"}`) {
		t.Fatalf("got %s", s)
	}
	if _, err := setFlagdVariant([]byte(cm), "intlShippingSlowdown", "10sec"); err == nil {
		t.Fatal("unknown variant accepted")
	}
}

func TestImageTagIgnoresTests(t *testing.T) {
	root := t.TempDir()
	write := func(p, s string) {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(root, p)), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(root, p), []byte(s), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write("go/go.mod", "module x\n")
	write("go/a.go", "package a\n")
	t1, err := ImageTag(root)
	if err != nil || !strings.HasPrefix(t1, "src-") || len(t1) != 20 {
		t.Fatalf("%q %v", t1, err)
	}
	write("go/a_test.go", "package a\n")
	write("go/testdata/x.go", "x")
	if t2, _ := ImageTag(root); t2 != t1 {
		t.Fatal("tests changed the tag")
	}
	write("go/a.go", "package a // changed\n")
	if t3, _ := ImageTag(root); t3 == t1 {
		t.Fatal("source change kept the tag")
	}
}

func tarGz(t *testing.T, entries []tar.Header) string {
	t.Helper()
	var buf bytes.Buffer
	gz := gzip.NewWriter(&buf)
	tw := tar.NewWriter(gz)
	for _, h := range entries {
		h.Size = int64(len("data"))
		if h.Typeflag != tar.TypeReg {
			h.Size = 0
		}
		if err := tw.WriteHeader(&h); err != nil {
			t.Fatal(err)
		}
		if h.Typeflag == tar.TypeReg {
			_, _ = tw.Write([]byte("data"))
		}
	}
	_ = tw.Close()
	_ = gz.Close()
	p := filepath.Join(t.TempDir(), "a.tar.gz")
	if err := os.WriteFile(p, buf.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestExtractTarGz(t *testing.T) {
	dir := t.TempDir()
	ok := tarGz(t, []tar.Header{{Name: "a/b.txt", Typeflag: tar.TypeReg, Mode: 0o644}, {Name: "a/c", Typeflag: tar.TypeSymlink, Linkname: "b.txt"}})
	if err := ExtractTarGz(ok, dir); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(dir, "a", "c")); string(data) != "data" {
		t.Fatalf("got %q", data)
	}
	for _, bad := range [][]tar.Header{
		{{Name: "../evil", Typeflag: tar.TypeReg, Mode: 0o644}},
		{{Name: "x", Typeflag: tar.TypeSymlink, Linkname: "/etc/passwd"}},
		{{Name: "x", Typeflag: tar.TypeSymlink, Linkname: "../../etc"}},
	} {
		if err := ExtractTarGz(tarGz(t, bad), t.TempDir()); err == nil {
			t.Errorf("accepted %v", bad[0].Name)
		}
	}
}

func TestPagesRendersRepoURL(t *testing.T) {
	r, _, _ := testRunner(t, map[string]string{"GITHUB_ACTIONS": "true", "GITHUB_SERVER_URL": "https://github.com", "GITHUB_REPOSITORY": "o/r"})
	if err := os.WriteFile(filepath.Join(r.Root, "observability/onboarding-form/index.html"), []byte(`<a href="__REPO_URL__/issues">`), 0o600); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(t.TempDir(), "public")
	if err := r.Pages(out, ""); err != nil {
		t.Fatal(err)
	}
	if data, _ := os.ReadFile(filepath.Join(out, "index.html")); string(data) != `<a href="https://github.com/o/r/issues">` {
		t.Fatalf("got %s", data)
	}
	if err := r.Pages(out, `https://x"><script>`); err == nil {
		t.Fatal("unsafe URL accepted")
	}
}

func TestRolloutSkipsOlderCommit(t *testing.T) {
	r, f, out := testRunner(t, azureEnv)
	f.outputs["kubectl -n observability get configmap tenants-rollout-state --ignore-not-found -o jsonpath={.data.commit_order}"] = "10"
	f.outputs["kubectl -n observability get configmap tenants-rollout-state --ignore-not-found -o jsonpath={.data.commit_sha}"] = "newer"
	if err := r.TenantsRollout(context.Background(), "older", 9); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(out.String(), "Skipping: older is older than newer") {
		t.Fatalf("got %s", out)
	}
	for _, l := range f.lines() {
		if strings.HasPrefix(l, "kubectl apply") || strings.HasPrefix(l, "helm") {
			t.Fatalf("changed something: %s", l)
		}
	}
}

func TestReleaseBuildsAllPlatformsAndChecksums(t *testing.T) {
	r, f, _ := testRunner(t, nil)
	out := t.TempDir()
	// The fake go build writes nothing: provide the binaries.
	for _, n := range []string{"linux_amd64", "linux_arm64", "darwin_arm64", "windows_amd64.exe"} {
		if err := os.WriteFile(filepath.Join(out, "o11yctl_1.2.3_"+n), []byte(n), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := r.Release(context.Background(), "v1.2.3", out, true); err != nil {
		t.Fatal(err)
	}
	sums, err := os.ReadFile(filepath.Join(out, "SHA256SUMS"))
	if err != nil {
		t.Fatal(err)
	}
	if n := strings.Count(string(sums), "\n"); n != len(ReleasePlatforms) || !strings.Contains(string(sums), "  o11yctl_1.2.3_windows_amd64.exe\n") {
		t.Fatalf("SHA256SUMS:\n%s", sums)
	}
	last := f.calls[len(f.calls)-1]
	if last.Name != "gh" || last.Args[2] != "v1.2.3" {
		t.Fatalf("publish: %v", f.lines())
	}
	if err := r.Release(context.Background(), "1.2.3; rm", out, false); err == nil {
		t.Fatal("accepted an invalid version")
	}
}

// buildah: the registry password only on stdin, cache flags with
// --layers, push with a digest file.
func TestBuildKeepsPasswordOffTheCommandLine(t *testing.T) {
	r, f, _ := testRunner(t, map[string]string{"CI_REGISTRY": "registry.example.com", "CI_REGISTRY_USER": "gitlab-ci-token", "CI_REGISTRY_PASSWORD": "s3cret"})
	if err := r.Build(context.Background(), "ci/images", "ci/images/Dockerfile", "base", "registry.example.com/p/ci-tools/base:v1",
		"registry.example.com/p/ci-tools/cache", "", "K", "", false); err != nil {
		t.Fatal(err)
	}
	lines := f.lines()
	if len(lines) != 3 || !strings.HasPrefix(lines[0], "buildah login") || !strings.HasPrefix(lines[1], "buildah build") || !strings.HasPrefix(lines[2], "buildah push --digestfile") {
		t.Fatalf("commands: %v", lines)
	}
	for _, l := range lines {
		if strings.Contains(l, "s3cret") {
			t.Fatalf("password on the command line: %s", l)
		}
	}
	if !strings.Contains(lines[1], "--target base") || !strings.Contains(lines[1], "--layers --cache-from registry.example.com/p/ci-tools/cache --cache-to registry.example.com/p/ci-tools/cache") {
		t.Fatalf("build: %s", lines[1])
	}
	stdin, _ := io.ReadAll(f.calls[0].Stdin)
	if string(stdin) != "s3cret" {
		t.Fatalf("stdin %q", stdin)
	}
	if !strings.HasPrefix(f.calls[0].Env[len(f.calls[0].Env)-1], "REGISTRY_AUTH_FILE=") {
		t.Fatalf("env: %v", f.calls[0].Env)
	}
}

func TestBuildExistingOnlyWritesDotenv(t *testing.T) {
	r, f, _ := testRunner(t, nil)
	dotenv := filepath.Join(t.TempDir(), "img.env")
	if err := r.Build(context.Background(), "go", "go/Dockerfile", "", "x", "", dotenv, "TF_VAR_o11yctl_image", "r.example.com/o:t@sha256:abc", true); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(dotenv)
	if string(got) != "TF_VAR_o11yctl_image=r.example.com/o:t@sha256:abc\n" || len(f.calls) != 0 {
		t.Fatalf("dotenv %q, calls %v", got, f.lines())
	}
}

// The VM fleets provision with terraform apply (not "provision").
func TestFleetProvisionVMAppliesTerraform(t *testing.T) {
	for _, name := range []string{"1286-linux-basis", "1229-windows-basis"} {
		r, f, _ := testRunner(t, map[string]string{"TF_BACKEND": "azurerm", "TFSTATE_RESOURCE_GROUP": "g", "TFSTATE_STORAGE_ACCOUNT": "s",
			"TFSTATE_CONTAINER": "c", "TF_VAR_resource_group_name": "rg", "TF_VAR_dns_zone_name": "z"})
		if err := r.Fleet(context.Background(), name, Provision); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		last := f.lines()[len(f.lines())-1]
		if !strings.Contains(last, " apply -input=false") {
			t.Fatalf("%s: %s", name, last)
		}
	}
}

func TestSelectSystemsRejectsBlank(t *testing.T) {
	for _, sel := range []string{"", "  ", "a ll", "1286,", "12 86"} {
		if _, _, err := SelectSystems(Destroy, sel); err == nil {
			t.Fatalf("%q selected systems for a destroy", sel)
		}
	}
}

func TestAzLoginSecretOnStdin(t *testing.T) {
	r, f, _ := testRunner(t, map[string]string{"AZURE_CLIENT_ID": "id", "AZURE_CLIENT_SECRET": "s3cret", "AZURE_TENANT_ID": "t", "AZURE_SUBSCRIPTION_ID": "sub"})
	if err := r.AzLogin(context.Background()); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.Join(f.lines(), "\n"), "s3cret") {
		t.Fatalf("secret on the command line: %v", f.lines())
	}
	in, _ := io.ReadAll(f.calls[0].Stdin)
	if string(in) != "s3cret" || !strings.Contains(f.lines()[0], "--password=@-") {
		t.Fatalf("login: %v, stdin %q", f.lines()[0], in)
	}
}

// The image manifest of the platform is pinned, not the index (whose
// attestation manifests change on every build).
func TestPlatformImagePicksTheImageManifest(t *testing.T) {
	r, f, out := testRunner(t, nil)
	f.outputs["docker buildx imagetools inspect --raw"] = `{"manifests":[
		{"digest":"sha256:img","platform":{"os":"linux","architecture":"amd64"}},
		{"digest":"sha256:att","platform":{"os":"unknown","architecture":"unknown"},
		 "annotations":{"vnd.docker.reference.type":"attestation-manifest"}}]}`
	if err := r.PlatformImage(context.Background(), "ghcr.io/o/r/o11yctl:src-1@sha256:index", "linux/amd64"); err != nil {
		t.Fatal(err)
	}
	if got := out.String(); got != "image=ghcr.io/o/r/o11yctl:src-1@sha256:img\ndigest=sha256:img\n" {
		t.Fatalf("output %q", got)
	}
	if err := r.PlatformImage(context.Background(), "ghcr.io/o/r/o11yctl:src-1@sha256:index", "linux/arm64"); err == nil {
		t.Fatal("missing platform accepted")
	}
	if err := r.PlatformImage(context.Background(), "ghcr.io/o/r/o11yctl:src-1", "linux/amd64"); err == nil {
		t.Fatal("unpinned image accepted")
	}
}

// Re-provisioning a Terraform fleet keeps its current instrumentation;
// only an empty state starts without telemetry, an unreadable one stops.
func TestFleetProvisionKeepsInstrumentation(t *testing.T) {
	env := map[string]string{"TF_BACKEND": "azurerm", "TFSTATE_RESOURCE_GROUP": "g", "TFSTATE_STORAGE_ACCOUNT": "s",
		"TFSTATE_CONTAINER": "c", "TF_VAR_resource_group_name": "rg", "TF_VAR_dns_zone_name": "z"}
	for _, tc := range []struct {
		name, list, outputs string
		listErr             bool
		want                string // "" = must fail
	}{
		{"output true", "kubernetes_config_map_v1.x", `{"instrument":{"value":true}}`, false, "instrument=true"},
		{"output false", "kubernetes_config_map_v1.x", `{"instrument":{"value":false}}`, false, "instrument=false"},
		{"first provision", "", "", false, "instrument=false"},
		{"state before the output", "kubernetes_config_map_v1.x", `{}`, false, "instrument=true"},
		{"unreadable state", "", "", true, ""},
	} {
		r, f, _ := testRunner(t, env)
		tf := "terraform -chdir=" + r.Root + "/terraform/environments/fleet-1294-netzwerk-basis "
		f.outputs[tf+"state list"] = tc.list
		f.outputs[tf+"output -json"] = tc.outputs
		if tc.listErr {
			f.fail[tf+"state list"] = errors.New("backend unreachable")
		}
		err := r.Fleet(context.Background(), "1294-netzwerk-basis", Provision)
		if tc.want == "" {
			if err == nil {
				t.Fatalf("%s: no error", tc.name)
			}
			for _, l := range f.lines() {
				if strings.Contains(l, " apply") {
					t.Fatalf("%s: applied anyway: %s", tc.name, l)
				}
			}
			continue
		}
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		last := f.lines()[len(f.lines())-1]
		if !strings.Contains(last, " apply") || !strings.HasSuffix(last, "-var "+tc.want) {
			t.Fatalf("%s: %s", tc.name, last)
		}
	}
}

// busyExec fails the first `busy` terraform destroys with the given
// stderr, then succeeds; every other command succeeds.
type busyExec struct {
	busy     int
	stderr   string
	destroys int
}

func (b *busyExec) Run(_ context.Context, c Cmd, _, stderr io.Writer) error {
	if c.Name != "terraform" || !slices.Contains(c.Args, "destroy") {
		return nil
	}
	b.destroys++
	if b.destroys <= b.busy {
		_, _ = io.WriteString(stderr, b.stderr)
		return errors.New("exit status 1")
	}
	return nil
}

// The infra destroy retries while Azure maintains the node pool, gives up
// after infraDestroyRetries, and stops at once on any other error.
func TestDestroyInfraRetriesOnlyAzureMaintenance(t *testing.T) {
	defer func(w time.Duration) { infraDestroyWait = w }(infraDestroyWait)
	infraDestroyWait = time.Millisecond
	env := map[string]string{"TF_BACKEND": "azurerm", "TFSTATE_RESOURCE_GROUP": "g", "TFSTATE_STORAGE_ACCOUNT": "s",
		"TFSTATE_CONTAINER": "c", "TF_VAR_resource_group_name": "rg", "TF_VAR_dns_zone_name": "z"}
	busy := `Status: "ResourceGroupDeletionBlocked" ... Virtual Machine Scale Set updates are not allowed while there is a Rolling Upgrade in progress.`
	for _, tc := range []struct {
		name         string
		busy         int
		stderr       string
		wantErr      bool
		wantDestroys int
	}{
		{"maintenance, then gone", 2, busy, false, 3},
		{"maintenance throughout", 99, busy, true, infraDestroyRetries + 1},
		{"other error", 99, "Error: AuthorizationFailed", true, 1},
		{"other deletion blocker", 99, `Status: "ResourceGroupDeletionBlocked" ... resource lock`, true, 1},
	} {
		r, _, _ := testRunner(t, env)
		b := &busyExec{busy: tc.busy, stderr: tc.stderr}
		r.Exec = b
		err := r.Platform(context.Background(), "infra", Destroy)
		if (err != nil) != tc.wantErr || b.destroys != tc.wantDestroys {
			t.Fatalf("%s: err=%v destroys=%d, want err=%t destroys=%d", tc.name, err, b.destroys, tc.wantErr, tc.wantDestroys)
		}
	}
}
