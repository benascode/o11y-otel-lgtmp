<p align="center">
  <img src=".github/assets/banner.svg" alt="o11y-otel-lgtmp - multi-tenant observability platform on AKS with OpenTelemetry and the Grafana LGTM+P stack" width="100%">
</p>

<p align="center">
  <a href="https://github.com/benascode/o11y-otel-lgtmp/actions/workflows/ci.yml"><img src="https://github.com/benascode/o11y-otel-lgtmp/actions/workflows/ci.yml/badge.svg" alt="CI"></a>
  <a href="LICENSE"><img src="https://img.shields.io/badge/license-MIT-blue" alt="License: MIT"></a>
  <a href="https://github.com/benascode/o11y-otel-lgtmp/releases/latest"><img src="https://img.shields.io/github/v/release/benascode/o11y-otel-lgtmp?sort=semver" alt="Latest release"></a>
  <a href="https://go.dev/"><img src="https://img.shields.io/badge/go-1.27.4-00ADD8?logo=go&logoColor=white" alt="Go 1.27.4"></a>
  <a href="https://developer.hashicorp.com/terraform"><img src="https://img.shields.io/badge/terraform-1.17.3-844FBA?logo=terraform&logoColor=white" alt="Terraform 1.17.3"></a>
  <a href="https://docs.ansible.com/ansible-core/"><img src="https://img.shields.io/badge/ansible-fleets-1A1A1A?logo=ansible&logoColor=white" alt="Ansible"></a>
</p>

<p align="center">
  <a href="https://azure.microsoft.com/en-us/products/kubernetes-service"><img src="https://img.shields.io/badge/azure-AKS-0078D4?logo=kubernetes&logoColor=white" alt="Azure Kubernetes Service"></a>
  <a href="https://opentelemetry.io/"><img src="https://img.shields.io/badge/opentelemetry-collector-425CC7?logo=opentelemetry&logoColor=white" alt="OpenTelemetry Collector"></a>
  <a href="https://grafana.com/oss/grafana/"><img src="https://img.shields.io/badge/grafana-OSS-F46800?logo=grafana&logoColor=white" alt="Grafana OSS"></a>
  <a href="https://grafana.com/oss/loki/"><img src="https://img.shields.io/badge/loki-logs-F46800?logo=grafana&logoColor=white" alt="Loki logs"></a>
  <a href="https://grafana.com/oss/tempo/"><img src="https://img.shields.io/badge/tempo-traces-F46800?logo=grafana&logoColor=white" alt="Tempo traces"></a>
  <a href="https://grafana.com/oss/mimir/"><img src="https://img.shields.io/badge/mimir-metrics-F46800?logo=grafana&logoColor=white" alt="Mimir metrics"></a>
  <a href="https://grafana.com/oss/pyroscope/"><img src="https://img.shields.io/badge/pyroscope-profiles-F46800?logo=grafana&logoColor=white" alt="Pyroscope profiles"></a>
  <a href="https://gateway.envoyproxy.io/"><img src="https://img.shields.io/badge/envoy%20gateway-Gateway%20API-AC6199?logo=envoyproxy&logoColor=white" alt="Envoy Gateway"></a>
  <a href="https://linkerd.io/"><img src="https://img.shields.io/badge/linkerd-mTLS-2BEDA7?logo=linkerd&logoColor=black" alt="Linkerd"></a>
  <a href="https://cert-manager.io/"><img src="https://img.shields.io/badge/cert--manager-TLS-326CE5?logo=kubernetes&logoColor=white" alt="cert-manager"></a>
  <a href="https://github.com/features/actions"><img src="https://img.shields.io/badge/github%20actions-CI%2FCD-2088FF?logo=githubactions&logoColor=white" alt="GitHub Actions"></a>
  <a href="https://docs.gitlab.com/ci/"><img src="https://img.shields.io/badge/gitlab%20ci-fallback-FC6D26?logo=gitlab&logoColor=white" alt="GitLab CI"></a>
</p>

# o11y-otel-lgtmp

A multi-tenant observability platform on Azure Kubernetes Service:
metrics, logs and traces are collected with
[OpenTelemetry](https://opentelemetry.io/), profiles with Pyroscope
agents, and everything is stored in the Grafana LGTM+P stack - Loki,
Grafana, Tempo, Mimir, Pyroscope - in distributed mode.

Systems are onboarded self-service as tenants with their own data,
budgets, dashboards and alerts. An AIOps agent
([OpenClaw](https://openclaw.ai/)) reacts to alerts and remediates known
problems on its own, following versioned runbooks. Everything - cluster,
stack, demo fleet and instrumentation - is built from code by the
pipeline.

## Contents

- [Features](#features)
- [How it works](#how-it-works)
- [Requirements](#requirements)
- [Quick start](#quick-start)
- [Configuration](#configuration)
- [Usage](#usage)
- [Operations](#operations)
- [Security](#security)
- [Design notes](#design-notes)
- [Limitations](#limitations)
- [Development](#development)
- [Documentation](#documentation)
- [License](#license)

## Features

- **All four signals** - OpenTelemetry Collectors on Kubernetes, Linux
  and Windows VMs, network devices (SNMP) and file storage send metrics,
  logs and traces to one gateway (Mimir, Loki, Tempo); Pyroscope agents
  in the Java and .NET apps on the VMs send continuous profiles through
  an authenticating ingest proxy.
- **Real multi-tenancy** - one tenant per system and environment
  (`<system-id>-<eng|at|prod>`), separated in every backend, with its own
  Grafana datasources, dashboards, alert rules and mTLS receiver on the
  gateway.
- **Self-service lifecycle** - onboarding, update and offboarding through
  a web form; the request becomes a pull request with a validated
  manifest and all generated files, and the merge rolls the tenant out.
- **Budgets and showback** - per-tenant retention, ingestion rate limits
  and a daily ingestion budget derived from size class and environment,
  with early warning and storage showback dashboards.
- **SLOs and alerting as code** - OpenSLO definitions and alert rules are
  generated into per-tenant Mimir ruler rules and unit-tested with
  `promtool`.
- **AIOps remediation** - OpenClaw receives Grafana alerts, fixes them
  autonomously when a matching runbook exists in `platform/openclaw/runbooks/`, and asks
  a human otherwise.
- **Rebuild from zero** - one workflow run creates network, AKS, the
  stack, the demo fleet and its instrumentation; one run tears it down.

## How it works

```mermaid
flowchart LR
    subgraph Clients
        K[Kubernetes apps]
        L[Linux VM]
        W[Windows VM]
        N[Network / file storage]
    end
    K & L & W & N -- OTLP, mTLS --> G[OTel gateway<br/>one receiver per tenant]
    G --> LO[Loki]
    G --> MI[Mimir]
    G --> TE[Tempo]
    L & W -- profiles --> PX[Ingest proxy] --> PY[Pyroscope]
    LO & MI & TE & PY --> GR[Grafana<br/>per-tenant datasources]
    GR -- alert webhook --> OC[OpenClaw]
    OC -- runbook: SSH fix --> L
    F[Self-service form] --> PR[Pull request] -- merge --> R[Tenant rollout] --> G
```

1. **Infrastructure** - Terraform creates the network and the AKS cluster
   (`terraform/environments/demo`), then the LGTM+P stack, the OpenTelemetry
   Operator, Envoy Gateway (Gateway API) and cert-manager with Let's
   Encrypt via Azure DNS.
2. **Tenants** - each manifest in `observability/manifests/` describes a system (owner,
   cost center, environments, size class). `o11yctl provision`
   generates the tenant's limits, gateway receiver, datasources,
   dashboards and rules; the tenants workflow applies them.
3. **Fleet** - demo systems run as Kubernetes workloads or as Azure VMs
   (Linux, Windows); Ansible installs and configures the collectors and
   the application-level instrumentation on the VMs.
4. **Ingestion** - clients send OTLP over mTLS through Envoy Gateway (TLS
   passthrough, routed by SNI) to their tenant's receiver on the gateway, which enforces
   the tenant's identity and forwards to Loki, Mimir and Tempo. Profiles
   go to Pyroscope through an ingest proxy with per-tenant credentials.
5. **Alerting and remediation** - per-tenant rules fire in Grafana; the
   webhook hands them to OpenClaw, which looks up a runbook and remediates
   over SSH or escalates.

## Requirements

| Component | Requirement |
|---|---|
| Azure | A subscription with one resource group you are **Owner** of (Contributor for the pipeline identity plus one scoped role assignment, see [setup](docs/github-actions.md#setup)) |
| DNS | An Azure DNS zone for a subdomain (e.g. `sre.example.com`), delegated from your parent domain |
| Management VM | A small Linux VM in the resource group that hosts the self-hosted runner - the fleet VMs only accept SSH/WinRM from its public IP |
| CI | GitHub Actions (primary) or GitLab CI (alternative) |
| AIOps (optional) | A Claude Pro/Max subscription setup token for OpenClaw |

## Quick start

1. **Azure prerequisites** - DNS zone (delegated from the parent zone),
   `aks-vnet`, the management VM (`mgmt-gitlab-runner-pip`, Docker,
   `o11yctl` of the latest
   [release](https://github.com/<owner>/<repo>/releases), checked against
   `SHA256SUMS`) and the cert-manager service principal
   ([steps 2-4](docs/github-actions.md#setup)).
2. **Bootstrap** - as **Owner** of the resource group, e.g. in Azure
   Cloud Shell:
   ```sh
   ./o11yctl bootstrap azure --resource-group <resource-group> --github-repo <owner>/<repo>
   ```
   It creates the Terraform state storage and an OIDC-federated managed
   identity and prints the settings for the next step.
3. **GitHub** - create the environment `demo` (deployment branches:
   `main` only) and add the [settings and secrets](#configuration).
4. **Runners** - on the management VM:
   ```sh
   read -rs RUNNER_TOKEN && export RUNNER_TOKEN   # paste the token, Enter
   sudo --preserve-env=RUNNER_TOKEN ./o11yctl bootstrap runner --github-repo <owner>/<repo> --count 2
   ```
5. **CI images** - run the *CI images* workflow once and make the
   `ci-tools/*` packages public.
6. **Deploy** - re-run the last *Infra plan* as a check, then **Actions →
   Deploy → Run workflow**, scope `everything`; make the `o11yctl`
   package public after the first run. Grafana is then at
   `https://grafana.<dns-zone>`.

Step-by-step details: [docs/github-actions.md](docs/github-actions.md#setup).

## Configuration

Every setting can be a **repository variable** (Settings → Secrets and
variables → Actions → Variables) or a **secret of the `demo` environment**
(Settings → Environments → demo) - the workflows read
`vars.<NAME> || secrets.<NAME>`. Secrets are masked in the public logs,
so resource group, domain and IDs never show up there. Exceptions:
`CI_IMAGE_PREFIX` and `SELF_SERVICE_APP_ID` must be variables (GitHub
does not allow secrets where they are used).

| Setting | Required | Description |
|---|---|---|
| `AZURE_RESOURCE_GROUP` | yes | Resource group everything is deployed into |
| `DNS_ZONE` | yes | Azure DNS zone of the public hostnames, e.g. `sre.example.com` |
| `AZURE_TENANT_ID`, `AZURE_SUBSCRIPTION_ID` | yes | Printed by `o11yctl bootstrap azure` |
| `AZURE_CLIENT_ID` | yes | Client ID of the deploy identity `id-otel-demo-deploy`, printed by `o11yctl bootstrap azure` |
| `TFSTATE_RESOURCE_GROUP`, `TFSTATE_STORAGE_ACCOUNT`, `TFSTATE_CONTAINER` | yes | Terraform state location, printed by `o11yctl bootstrap azure` (container `tfstate`) |
| `CERT_MANAGER_CLIENT_ID` | yes | cert-manager service principal (DNS-01 challenges) |
| `ACME_EMAIL` | no | Let's Encrypt contact address; default none |
| `OPENCLAW_MODEL`, `AGENT_NAME`, `ORGANISATION_NAME`, `OPERATOR_NAME` | no | OpenClaw model and identity strings |
| `CI_IMAGE_PREFIX` | no, variable only | Default `ghcr.io/<owner>/<repo>/ci-tools` |
| `SELF_SERVICE_APP_ID` | no, variable only | GitHub App for self-service pull requests (with secret `SELF_SERVICE_APP_PRIVATE_KEY`) |

**Secrets** (environment `demo`, always secrets):

| Secret | Used by |
|---|---|
| `CERT_MANAGER_CLIENT_SECRET` | observability stack |
| `GRAFANA_ADMIN_PASSWORD` | observability stack |
| `OPENCLAW_HOOKS_TOKEN` | observability stack, aiops |
| `OPENCLAW_GATEWAY_TOKEN` | tenants, aiops |
| `ANTHROPIC_SETUP_TOKEN` | aiops |

## Usage

### GitHub Actions

| Workflow | Trigger | Does |
|---|---|---|
| **CI** | pull request, push to `main` | Lints workflows, YAML, Go (o11yctl, with unit tests), Ansible, Terraform, Dockerfile and Kubernetes manifests; validates manifests and generated files; tests alert/SLO rules and the gateway masking rules; scans for secrets and misconfigurations |
| **Deploy** | manual | `everything` or one scope: infra, observability-stack, tenants, fleets, instrumentations, aiops; optional system filter and plan-only |
| **Destroy** | manual, confirm with `destroy` | Reverse order of Deploy |
| **Tenants** | merge touching tenant config | Verifies the generated files, rolls out tenants |
| **Self-service request** | issue from the form | Turns the request into a pull request |
| **Demo** | manual | Break/fix of the four demo use cases |
| **Infra plan**, **CI images**, **Pages**, **Security scans** | path filters / weekly | Plan of the AKS environment, CI tool images with provenance, form publishing, weekly CVE scans |

Every workflow and the mapping to the GitLab jobs:
[docs/github-actions.md](docs/github-actions.md).

### Self-service

The form (GitHub Pages) collects the request - system ID, type, owner,
cost center, environments, size class, dashboard template - and opens a
prefilled issue. The *Self-service request* workflow validates it and
opens a pull request with the manifest and every generated file; merging
it rolls the tenant out. Details: [docs/self-service.md](docs/self-service.md).

### GitLab CI (alternative)

`ci/gitlab/gitlab-ci.yml` provides the same pipeline with manual jobs per step and
the GitLab-managed Terraform state. Moving the project to GitLab:
[docs/gitlab-ci.md](docs/gitlab-ci.md).

## Operations

- **Teardown** - **Actions → Destroy**, scope `everything`. The DNS zone,
  `aks-vnet` and the management VM stay
  ([details](docs/operations.md#destroy)).
- **Scheduled scans** - weekly Trivy runs catch new CVEs
  without a repository change.
- **Updates** - versions are pinned everywhere (actions by commit SHA,
  charts, images, tools) and updated deliberately; there is no automated
  dependency bot.
- **Demo** - four use cases (Linux CPU saturation, Windows service crash,
  microservice latency, ingestion budget enforcement) with break/fix
  runbook: [docs/demo.md](docs/demo.md).

## Security

- **No stored deployment credentials** - the pipeline signs in to Azure
  via GitHub OIDC to a managed identity that only trusts the `demo`
  environment on `main`; Terraform state in Azure Storage with shared-key
  access disabled. The one remaining long-lived credential is the
  cert-manager service principal secret for DNS-01 challenges, kept as an
  environment secret and a Kubernetes secret.
- **Least privilege** - Contributor on one resource group; the only role
  the identity may grant is Network Contributor on `aks-vnet`, enforced by
  an ABAC condition. Workflows start with `permissions: {}`.
- **mTLS ingestion** - each tenant has its own mTLS receiver on the
  gateway (certificates from the platform's internal CA), and the gateway
  rejects tenants that are not onboarded.
- **Secrets** - pipeline secrets come from GitHub environment secrets;
  in the cluster, secrets are mounted from Azure Key Vault (Secrets Store
  CSI driver) or kept in Kubernetes secrets - never in the repository.
  Sensitive log fields are masked before storage.
- **Network** - fleet VMs accept SSH/WinRM only from the management VM;
  host keys and the WinRM certificate are pinned; OpenClaw's egress is
  limited by network policies.
- **Supply chain** - actions pinned by commit SHA, CI images with SBOM and
  build provenance attestations, workflows audited with zizmor, secret
  scanning with gitleaks.
- **Accepted trade-offs** of this demo setup (self-hosted runner on a
  public repository, identity inside its own scope):
  [docs/github-actions.md](docs/github-actions.md#accepted-risks-demo-trade-offs).

## Design notes

**Tenant per system and environment.** Tenants are named
`<system-id>-<env>`, so retention, budgets and access follow the
environment (Eng 10 days, AT/Prod 30 days) without separate clusters.
The system ID is a four-digit number from the architecture inventory; it
also derives the tenant's receiver port on the gateway.

**Generated, reviewed configuration.** Manifests are the only input.
Limits, gateway receivers, datasources, dashboards and rules are
generated and committed with the request, so every tenant change is a
reviewable diff, and CI fails if generated files drift from their
manifests.

**Rate limit and daily budget are separate.** The ingestion rate limit
protects the backends from bursts; the daily budget (size class × days)
is what the tenant pays for. A tenant that exhausts its budget is
throttled until the daily reset.

**Two CI systems, one code base.** Terraform, Ansible, `o11yctl`
and the CI images are shared; every GitHub workflow step and GitLab job
calls the same `o11yctl` commands, which detect the CI system. Only the
Terraform state backend differs (Azure Storage on GitHub, GitLab-managed
state on GitLab).

**Self-hosted runner for the fleet.** GitHub-hosted runners have changing
IPs; opening the fleet NSGs to them would undo the management-IP
restriction, so deploy jobs run on a runner on the management VM inside
the CI tool images.

## Limitations

- A demo environment: one AKS cluster, sized for cost, not for production
  load or high availability.
- One platform at a time per environment - GitHub Actions and GitLab CI
  keep separate Terraform states.
- Destroy only soft-deletes the Key Vault (the identity cannot purge); the
  name expires after 7 days, a rebuild uses a new name.
- Baggage-based correlation IDs are not copied onto spans by the demo
  shop's services, so they are not searchable in Tempo.
- [docs/known-pitfalls.md](docs/known-pitfalls.md) lists the operational
  pitfalls found while building the platform.

## Development

The platform tooling is one Go CLI, `o11yctl` (`go/`): manifest
validation, provisioning of every generated file, Mimir rules (generate,
test, sync), the gateway masking test, the self-service pull/merge
requests, the in-cluster budget enforcer and storage showback, and the
demo helpers. `o11yctl --help` lists all commands.

```sh
go -C go build -o o11yctl ./cmd/o11yctl && export PATH="$PWD/go:$PATH"
o11yctl manifests validate
o11yctl provision            # regenerate everything derived from observability/manifests/
o11yctl provision --check    # CI: generated files up to date
o11yctl rules generate --check && o11yctl rules test
o11yctl redaction test       # gateway masking rules (docker)
go -C go test -race ./...
(cd go && golangci-lint run ./...)
terraform fmt -check -recursive terraform
```

Rule generation and tests use `sloth` and `promtool` from the PATH (the
CI image has both) or run their pinned images via docker.

| Path | Purpose |
|---|---|
| `terraform/` | Environments (infra, observability stack, tenants, fleets, aiops) and modules |
| `ansible/` | Collector and middleware instrumentation for the VMs |
| `platform/helm/` | LGTM+P, OpenTelemetry Operator values |
| `platform/collector-gateway/`, `observability/instrumentation/` | Gateway and per-system collector configurations |
| `observability/manifests/`, `observability/onboarding-form/` | Tenant manifests (JSON Schema) and the self-service form |
| `go/` | `o11yctl`: provisioning, rules, self-service, budget enforcer, CI/deploy steps, one-time setup, demo |
| `observability/alerting/`, `observability/slo/`, `observability/rules/` | Alert rules, OpenSLO definitions, generated ruler rules |
| `observability/dashboards/`, `observability/datasources/` | Grafana dashboards and per-tenant datasources |
| `platform/openclaw/`, `platform/openclaw/runbooks/` | AIOps agent configuration and its runbooks |
| `apps/` | Source of the demo applications |
| `ci/`, `.github/` | CI images, GitLab pipeline, scanner config, workflows |

## Documentation

| Document | Content |
|---|---|
| [docs/github-actions.md](docs/github-actions.md) | Workflows, design, setup, GitLab mapping |
| [docs/setup.md](docs/setup.md) | Bootstrapping and every deployment step in detail |
| [docs/self-service.md](docs/self-service.md) | Onboarding, update and offboarding |
| [docs/platform-features.md](docs/platform-features.md) | Masking, SLOs, anomalies, showback, tiering, Key Vault, budgets |
| [docs/demo.md](docs/demo.md) | Use cases and presenter runbook |
| [docs/operations.md](docs/operations.md) | Scheduled scans, teardown |
| [docs/gitlab-ci.md](docs/gitlab-ci.md) | Running on GitLab CI |
| [docs/known-pitfalls.md](docs/known-pitfalls.md) | Pitfalls and their fixes |

## License

[MIT](LICENSE)
