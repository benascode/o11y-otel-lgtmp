# CI/CD with GitHub Actions

The repository runs on **GitHub Actions** (primary) and still carries the
original **GitLab CI** pipeline (`ci/gitlab/gitlab-ci.yml`). Both drive the same
Terraform code and Ansible roles; every step calls `o11yctl` (`go/`,
built from the checked-out commit by `.github/actions/o11yctl`), so the
workflow files stay thin and hold no shell or Python logic. Only the
linters run as their own tools.

## Workflows

| Workflow | Trigger | Runner | Does |
|---|---|---|---|
| [CI](../.github/workflows/ci.yml) | pull request, push to `main` | GitHub-hosted | actionlint + zizmor, yamllint, Go (o11yctl: vet, tests, golangci-lint, image build), ansible-lint, manifest schema + generated-file check, alert/SLO rule tests, gateway masking test, `terraform fmt`/`validate`, hadolint, kubeconform, gitleaks, trivy config + vulnerability scan of the ansible-lint pins |
| [CI images](../.github/workflows/ci-images.yml) | change under `ci/images/`, manual | GitHub-hosted | builds the 4 CI tool images, pushes them to GHCR with SBOM + build provenance attestation, scans them |
| [Infra plan](../.github/workflows/infra-plan.yml) | push to `main` touching AKS/network Terraform | GitHub-hosted | `terraform plan` of the infra environment |
| [Deploy](../.github/workflows/deploy.yml) | manual | self-hosted | `everything` = rebuild from zero: infra → observability stack → tenants → fleets → instrumentations → aiops; every step can also run alone, optionally `plan_only` |
| [Destroy](../.github/workflows/destroy.yml) | manual, type `destroy` | self-hosted | reverse order: aiops → fleets + tenants → observability stack → infra |
| [Tenants](../.github/workflows/tenants.yml) | merge to `main` touching tenant config, manual | hosted + self-hosted | verifies the generated files, rolls out tenant overrides, datasources, dashboards, gateway CR, rules |
| [Self-service request](../.github/workflows/onboarding.yml) | issue from the self-service form, manual | GitHub-hosted | turns an onboarding/update/offboarding request into a pull request |
| [Demo](../.github/workflows/demo.yml) | manual | self-hosted | break/fix of the four demo use cases |
| [Pages](../.github/workflows/pages.yml) | change under `observability/onboarding-form/` | GitHub-hosted | publishes the self-service form |
| [Release](../.github/workflows/release.yml) | tag `v*.*.*` | GitHub-hosted | `o11yctl` binaries (Linux, macOS, Windows) + `SHA256SUMS` as a GitHub release, used by the one-time setup |
| [Security scans](../.github/workflows/security-scans.yml) | weekly, manual | GitHub-hosted | trivy on the CI images and the ansible-lint pins (new CVEs without a repo change) |

### GitLab job → GitHub workflow

| GitLab CI | GitHub Actions |
|---|---|
| `validate:*` | CI |
| `build:ci-image-*`, `build:ci-image-scan` | CI images (+ Security scans) |
| `build:terraform-plan` | Infra plan (or Deploy, scope `infra`, `plan_only`) |
| `deploy:infra`, `deploy:observability-stack`, `deploy-aiops:aiops` | Deploy, scope `infra` / `observability-stack` / `aiops` |
| `deploy-fleets:*` | Deploy, scope `fleets` (+ `systems`) |
| `deploy-instrumentations:*` | Deploy, scope `instrumentations` (+ `systems`) |
| `tenants:apply` + `tenants:rollout` | Tenants |
| `tenants:create-mr` / `update-mr` / `offboarding-mr` | Self-service request |
| `pages` | Pages |
| `demo:*` | Demo |
| `destroy:*` | Destroy |

## Design

- **No stored cloud credentials.** Azure sign-in is GitHub OIDC
  (`azure/login`, Terraform `ARM_USE_OIDC`) against a user-assigned
  managed identity whose federated credential only trusts the GitHub
  environment `demo`. Terraform state lives in an Azure Storage Account
  with shared-key access disabled (Entra ID auth only), versioning and
  soft delete.
- **Least privilege.** Every workflow starts with `permissions: {}`;
  jobs get only what they need (`id-token: write` only where Azure is
  used). The identity is Contributor on the resource group only; it may
  grant exactly one role (Network Contributor) on exactly one scope
  (`aks-vnet`), enforced by an ABAC condition.
- **Supply chain.** All actions are pinned to a full commit SHA; CI
  images carry SBOM and SLSA build provenance attestations
  (`gh attestation verify oci://ghcr.io/<owner>/<repo>/ci-tools/terraform:v1 --repo <owner>/<repo>`).
  zizmor audits the workflows themselves.
- **Public repository, self-hosted runner.** Pull requests (including
  from forks) only ever run on GitHub-hosted runners without secrets.
  The self-hosted runner is used only by workflows a maintainer starts
  (`workflow_dispatch`, push to `main`) and by jobs bound to the `demo`
  environment, which only accepts `main`. Jobs run as containers from
  the CI images and remove the sensitive files they created
  (keys, inventory, kubeconfigs) at the end.
- **Serialized changes.** Deploy and Destroy share one concurrency group
  (never two at once against the environment); tenant rollouts have
  their own group plus the newest-wins guard of
  `o11yctl tenants rollout`.

### Accepted risks (demo trade-offs)

- **Self-hosted runner on a public repository.** A personal account has
  no runner groups, so the runner cannot be restricted to the deploy
  workflows on `main`. A pull request that changes a workflow could
  target it once a maintainer approves the run - with Docker access on
  the management VM and the IP the fleet VMs trust. Mitigation:
  "Require approval for all external contributors", and **never approve
  a fork run that changes anything under `.github/`**. Production: an
  organization with a runner group limited to selected workflows, or a
  separate private deploy repository.
- **Deploy identity inside its own scope.** The playground subscription
  allows only the one resource group, so `id-otel-demo-deploy` lives in
  the group it is Contributor on and could add federated credentials to
  itself. Production: the identity in a separately administered
  resource group.

Why a self-hosted runner at all: the fleet VMs accept SSH/WinRM only from
the management VM's public IP (`mgmt-gitlab-runner-pip`, see
`terraform/environments/fleet-*`). GitHub-hosted runners have changing
IPs - opening the NSGs to them would undo that restriction.

## Setup

One-time, in this order.

1. **Repository.** Create the GitHub repository (public) and push `main`.
   Settings → General: enable "Automatically delete head branches".
   Settings → Actions → General: "Require approval for all external
   contributors"; workflow permissions "Read repository contents" and
   "Allow GitHub Actions to create and approve pull requests" (the
   self-service workflow opens pull requests).
2. **Azure prerequisites.** Anywhere with the Azure CLI and a login that
   is Contributor on the resource group, e.g. Azure Cloud Shell (portal →
   `>_` → Bash). Paste one line at a time - the Cloud Shell breaks long
   lines, also inside quotes. Both stay when the demo is torn down:

   ```bash
   RG=<resource-group>
   az network dns zone create -g $RG -n sre.example.com
   az network dns zone show -g $RG -n sre.example.com --query nameServers -o tsv
   az network vnet create -g $RG -n aks-vnet --address-prefix 10.0.0.0/16 --subnet-name aks-subnet --subnet-prefix 10.0.1.0/24
   ```

   Enter the four name servers as `NS` records for the subdomain at the
   parent zone's DNS provider and check the delegation with
   `dig +short NS sre.example.com @1.1.1.1`. A recreated zone gets new
   name servers - update the records then.
3. **Management VM.** Hosts the self-hosted runners; the fleet VMs accept
   SSH/WinRM only from its public IP, looked up by the name
   `mgmt-gitlab-runner-pip` (`ci_runner_public_ip_name` in
   `terraform/environments/fleet-*`). Shared with the GitLab runner
   ([gitlab-ci.md](gitlab-ci.md)) if both are used. SSH only from your own
   IP:

   ```bash
   az network vnet create -g $RG -n mgmt-vnet --address-prefix 10.2.0.0/16 --subnet-name mgmt-gitlab-runner-subnet --subnet-prefix 10.2.1.0/24
   az network public-ip create -g $RG -n mgmt-gitlab-runner-pip --sku Standard
   az network nsg create -g $RG -n mgmt-gitlab-runner-nsg
   az network nsg rule create -g $RG --nsg-name mgmt-gitlab-runner-nsg -n AllowSSHInbound --priority 100 --access Allow --direction Inbound --source-address-prefixes <your-ip>/32 --destination-port-ranges 22 --protocol Tcp
   az vm create -g $RG -n vm-gitlab-runner --image Canonical:ubuntu-26_04-lts:server:latest --size Standard_B2s --os-disk-size-gb 64 --admin-username azureuser --ssh-key-values <path-to-pubkey> --vnet-name mgmt-vnet --subnet mgmt-gitlab-runner-subnet --public-ip-address mgmt-gitlab-runner-pip --nsg mgmt-gitlab-runner-nsg
   ```

   On the VM (over SSH): Docker from the Ubuntu archive and `o11yctl`
   from the latest [release](https://github.com/<owner>/<repo>/releases),
   verified against `SHA256SUMS`:

   ```bash
   sudo apt-get update && sudo apt-get install -y --no-install-recommends docker.io
   curl -fsSLO https://github.com/<owner>/<repo>/releases/download/<version>/SHA256SUMS
   curl -fsSLO https://github.com/<owner>/<repo>/releases/download/<version>/o11yctl_<version without v>_linux_amd64
   sha256sum --ignore-missing -c SHA256SUMS && install -m 0755 o11yctl_*_linux_amd64 o11yctl
   ```
4. **cert-manager service principal** (DNS-01 challenge, scoped to the
   zone). Needs a login that may register applications in Entra ID. The
   role is given by its ID (DNS Zone Contributor), so no quoted name can
   break; the secret is printed once - put it straight into GitHub
   (step 6), never into a chat, ticket or file:

   ```bash
   ZONE_ID=$(az network dns zone show -g $RG -n sre.example.com --query id -o tsv)
   az ad sp create-for-rbac --name sp-cert-manager-<repo> --role befefa01-2a29-4197-83a8-272ff33ce314 --scopes $ZONE_ID --query "{id:appId,secret:password}" -o json
   ```

   `Insufficient privileges` with "Found an existing application
   instance": an app of that name exists and belongs to someone else -
   use another name. If the role assignment failed after the app was
   created, finish it by hand (`--query secret` prints only the new
   secret; a reset also replaces a leaked one):

   ```bash
   APP=$(az ad sp list --display-name sp-cert-manager-<repo> --query [0].appId -o tsv)
   az role assignment create --assignee $APP --role befefa01-2a29-4197-83a8-272ff33ce314 --scope $ZONE_ID -o none
   az ad app credential reset --id $APP --query secret -o tsv
   ```
5. **Azure bootstrap (as Owner of the resource group).** Needs the Azure
   CLI signed in with an account that may create role assignments - a
   pipeline service principal with Contributor is not enough - and the
   `aks-vnet` from step 2. In Azure Cloud Shell, with `o11yctl` downloaded
   and verified as in step 3:

   ```bash
   ./o11yctl bootstrap azure --resource-group <resource-group> --github-repo <owner>/<repo>
   ```

   Elsewhere, keep an existing `az` login untouched with a separate
   profile first: `export AZURE_CONFIG_DIR=~/.azure-owner` and
   `az login --use-device-code`.

   The command is idempotent. It creates the state storage account
   (`stotelstate<hash>`, container `tfstate`, no shared-key access), the
   managed identity `id-otel-demo-deploy` with federated credentials for
   the environment `demo` (classic and immutable-ID subject) and three
   role assignments: Contributor on the resource group, Storage Blob Data
   Contributor on the state account, and Role Based Access Control
   Administrator on `aks-vnet`, limited to granting Network Contributor.
   It ends with the values for the next step.
6. **Settings and secrets.** Every setting can be a repository variable
   or a secret of the environment `demo` (masked in logs) - the workflows
   read `vars.<NAME> || secrets.<NAME>`. Only `CI_IMAGE_PREFIX` and
   `SELF_SERVICE_APP_ID` must be variables.

   | Setting | Value |
   |---|---|
   | `AZURE_RESOURCE_GROUP` | the resource group (same as `--resource-group` above) |
   | `DNS_ZONE` | the zone from step 2, e.g. `sre.example.com` |
   | `AZURE_TENANT_ID`, `AZURE_SUBSCRIPTION_ID`, `AZURE_CLIENT_ID` | from bootstrap |
   | `TFSTATE_RESOURCE_GROUP`, `TFSTATE_STORAGE_ACCOUNT`, `TFSTATE_CONTAINER` | from bootstrap |
   | `CERT_MANAGER_CLIENT_ID` | `appId` of the cert-manager service principal (step 4) |
   | optional: `OPENCLAW_MODEL`, `AGENT_NAME`, `ORGANISATION_NAME`, `OPERATOR_NAME` | OpenClaw overrides ([setup A7](setup.md#a7-claude-subscription-setup-token--openclaw-gateway-token)) |
   | optional: `ACME_EMAIL` | Let's Encrypt contact address |
   | optional, variable: `CI_IMAGE_PREFIX` | default `ghcr.io/<owner>/<repo>/ci-tools` - set it (lowercase) if the repository name has capitals |
   | optional, variable: `O11YCTL_IMAGE` | image name of the CronJob image, default `ghcr.io/<owner>/<repo>/o11yctl` |

   Settings → Environments → **`demo`**: deployment branches "Selected
   branches" → `main` only. Environment **secrets** (always secrets):

   | Secret | Value | Used by |
   |---|---|---|
   | `CERT_MANAGER_CLIENT_SECRET` | secret of the cert-manager service principal (step 4) | observability stack |
   | `GRAFANA_ADMIN_PASSWORD` | a strong password | observability stack |
   | `OPENCLAW_HOOKS_TOKEN` | `openssl rand -hex 32` | observability stack, aiops |
   | `OPENCLAW_GATEWAY_TOKEN` | `openssl rand -hex 32`, a different value | tenants, aiops |
   | `ANTHROPIC_SETUP_TOKEN` | `claude setup-token` ([setup A7](setup.md#a7-claude-subscription-setup-token--openclaw-gateway-token)) | aiops |

7. **Self-hosted runners.** On the management VM, with a registration
   token from Settings → Actions → Runners → New self-hosted runner (the
   value after `--token`, valid for one hour; remove offline runners of
   an earlier VM there as well):

   ```bash
   read -rs RUNNER_TOKEN && export RUNNER_TOKEN   # paste the token, Enter
   sudo --preserve-env=RUNNER_TOKEN ./o11yctl bootstrap runner --github-repo <owner>/<repo> --count 2
   ```

   The token is read from the environment only and handed to the
   runner's `config.sh` the same way - never a command-line argument, so
   it stays out of the process list and the shell history. The runners
   run as systemd services (`actions.runner.*`) under a non-login user in
   the `docker` group; `systemctl status 'actions.runner.*'` should show
   both "Listening for Jobs".

8. **CI images.** Run the *CI images* workflow once (it also runs on
   every change under `ci/images/`). Then Packages → each `ci-tools/*`
   package → Package settings → change visibility to **public**. The
   first *Deploy* with the observability stack pushes the `o11yctl`
   package (the in-cluster CronJobs' image, built from `go/`); set it
   to **public** as well - the cluster pulls it without credentials.
9. **Pages.** Settings → Pages → Source "GitHub Actions"; run the
   *Pages* workflow once. Create the label `self-service`.
10. **Optional: GitHub App for self-service pull requests.** Pull
   requests opened with the workflow's own `GITHUB_TOKEN` do not trigger
   other workflows, so CI does not run on them automatically (close and
   reopen the PR to start it). To avoid that, create a GitHub App with
   Contents + Pull requests write, install it on the repository and set
   variable `SELF_SERVICE_APP_ID` and secret `SELF_SERVICE_APP_PRIVATE_KEY`.
   If a request fails after its branch was created, delete the branch
   before re-running it.
11. **Check, then rebuild.** The *Infra plan* workflow runs on pushes
    only - re-run its last run (Actions → Infra plan → Re-run jobs; a
    re-run reads the current secrets): green means OIDC login, state
    backend and runner work. Then Actions → *Deploy* → Run workflow →
    scope `everything`.

## Local Terraform

```bash
az login
export ARM_USE_AZUREAD=true TFSTATE_RESOURCE_GROUP=... TFSTATE_STORAGE_ACCOUNT=... TFSTATE_CONTAINER=tfstate
export TF_VAR_resource_group_name=<resource-group> TF_VAR_dns_zone_name=<dns-zone>
o11yctl tf init demo && terraform -chdir=terraform/environments/demo plan
# or in one step: o11yctl platform infra plan
```

Your user needs "Storage Blob Data Contributor" on the state storage
account (bootstrap grants it to whoever runs it).

## Known differences to the GitLab pipeline

- GitLab shows a manual button per job; GitHub has no manual jobs, so
  Deploy/Destroy take a `scope` (and `systems`) input instead.
- Separate Terraform states: GitHub keeps state in Azure Storage, GitLab
  in its own HTTP state backend (`o11yctl` selects it inside GitLab CI,
  or with `TF_BACKEND=gitlab`).
  Use one platform per environment at a time - both would otherwise
  manage the same Azure resources from different states.
- The Key Vault of the observability stack is only soft-deleted on
  destroy (`purge_soft_delete_on_destroy = false`): purging needs a
  subscription-level permission neither pipeline identity has. It
  expires after 7 days; a rebuild uses a new name.
- Tenant rollouts (push to `main`) are serialized with each other, not
  with Deploy/Destroy: don't merge tenant changes while a Destroy runs.
