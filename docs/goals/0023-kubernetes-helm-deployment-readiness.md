# Goal 0023 — Cloud-Agnostic Kubernetes & Helm Deployment Readiness

Status: provisional — refine before activation

## Context & Purpose

Symmetry v2's `0020`–`0022` milestones establish cloud-managed PostgreSQL 18 TLS/IAM auth,
multi-mode container packaging, and a production Traefik v3 / BYO gateway for Docker Compose hosts.
Teams operating on managed Kubernetes — **Azure AKS**, **AWS EKS**, **Google GKE**, and **Alibaba
Cloud ACK** — need a production-ready Helm chart that works cleanly across all four clouds without
vendor lock-in or operator/CRD bloat.

At the application boundary, `control` currently exposes only a single `GET /healthz` endpoint
(`control/lib/symmetry_control_web/controllers/health_controller.ex`, returning
`{"status":"ok","version":"0.2.0"}` without checking database readiness) and declares
`{:dns_cluster, "~> 0.3.1"}` in `control/mix.exs` without wiring `DNSCluster` into
`SymmetryControl.Application` or `control/config/runtime.exs`.

This goal closes both gaps: it adds minimal Kubernetes-readiness primitives to `control` (distinct
`/healthz/live` and `/healthz/ready` probes plus opt-in `DNS_CLUSTER_QUERY` wiring), ships one
lightweight, cloud-agnostic Helm chart under `deploy/helm/symmetry/`, and verifies the chart
100% automatically in `.harness/` and CI via `helm lint`, `helm template` across all four cloud
fixtures, `values.schema.json`, and manifest policy checks.

**Prerequisite:** Goals `0021` and `0022` accepted (and consumes Goal `0020`'s cloud PG 18 TLS and
IAM/workload-identity authentication contract). Refine this document against the accepted outputs
of `0020`–`0022` and update `Status:` to `ready` before activation.

## Confirmed Owner Decisions & Material Bounds

1. **One lightweight, cloud-agnostic Helm chart at `deploy/helm/symmetry/` — zero vendor CRD
   bloat:**
   - Use standard Kubernetes APIs only (`Deployment`, `Service`, headless `Service`, `Job`,
     `ServiceAccount`, `Ingress`, `ConfigMap`/`Secret` refs, and standard optional
     `PodDisruptionBudget` / `HorizontalPodAutoscaler`).
   - Do **not** depend on or emit vendor CRDs (no Traefik `IngressRoute`, no cert-manager CRDs, no
     cloud-provider operator CRDs, and no bundled database operator subcharts).
2. **Required chart capabilities covering AKS, EKS, GKE, and ACK:**
   - **Pre-install / Pre-upgrade migration Job:** Helm hook (`pre-install,pre-upgrade`) running
     `SymmetryControl.Release.migrate()` with the same database TLS/IAM config, Secret refs,
     `serviceAccountName`, `podLabels`, volumes, and optional sidecar/init hooks as the `control`
     Deployment, gating rollout on migration success.
   - **Distinct `/healthz/live` & `/healthz/ready` probes:** ensure `control` exposes
     `GET /healthz/live` (process/VM liveness, independent of DB availability) and
     `GET /healthz/ready` (verifying PostgreSQL 18 readiness), while preserving backward-compatible
     `GET /healthz` for Compose, `e2e/`, and existing monitors; wire `livenessProbe` and
     `readinessProbe` in the chart, and confirm Bandit/Phoenix binds on all interfaces
     (`{0, 0, 0, 0}` / dual-stack as configured) so kubelet probes and Service traffic reach pods
     cleanly.
   - **`dns_cluster` headless Service:** wire `DNSCluster` into `control` when `DNS_CLUSTER_QUERY`
     is configured (disabled/`:ignore` by default outside Kubernetes) and include a headless
     `Service` (`clusterIP: None`) plus Erlang distribution runtime plumbing
     (`RELEASE_DISTRIBUTION=name`, `RELEASE_NODE` derived via Kubernetes Downward API
     `status.podIP` or pod FQDN, and Secret-backed `RELEASE_COOKIE`) in the chart for
     multi-replica Phoenix `PubSub` / `Presence` discovery.
   - **Standard `Ingress` + optional Traefik annotations:** render standard
     `networking.k8s.io/v1` `Ingress` with configurable `ingressClassName`, TLS secret refs, and
     pluggable annotations (including optional Traefik v3 annotations consistent with Goal `0022`),
     plus clean opt-out (`ingress.enabled: false`) for clusters using external gateways.
   - **Pluggable cloud workload identity & optional sidecar hook:** expose
     `serviceAccount.annotations`, `podLabels`, `podAnnotations`, `extraEnv` / `envFrom`,
     `extraVolumes` / `extraVolumeMounts`, and an optional `extraContainers` / sidecar hook so all
     four clouds work with values overrides alone:
     - **AKS:** Workload Identity (`azure.workload.identity/client-id` SA annotation +
       `azure.workload.identity/use: "true"` pod label + Goal `0020` Entra MI DB auth);
     - **EKS:** IRSA (`eks.amazonaws.com/role-arn` SA annotation + Goal `0020` AWS RDS IAM auth);
     - **GKE:** Workload Identity (`iam.gke.io/gcp-service-account` SA annotation + Goal `0020` GCP
       auth or optional Cloud SQL Auth Proxy sidecar via the sidecar hook);
     - **ACK:** RRSA (ServiceAccount / projected OIDC token volume + pod labels / env for Alibaba
       Cloud RDS).
3. **PostgreSQL 18 strictly preserved & PGlite dropped:** Chart targets external cloud-managed
   PostgreSQL 18 via Goal `0020`'s TLS/IAM contract; never downgrade PG or add PGlite.
4. **Zero-human automated verification & harness conventions:**
   - Chart correctness is verified 100% automatically in `.harness/` and CI via `helm lint`,
     `helm template` across AKS/EKS/GKE/ACK value fixtures, `values.schema.json`, and structured
     YAML policy assertions — zero live cloud cluster or manual click-through required.
   - All `.harness/` verification code MUST be strict TypeScript on Bun (`bun test` /
     `bun run .harness/check.ts` with `tsconfig.harness.json`; structured `Bun.YAML.parse`, no
     brittle regex YAML parsing); add no new `.sh`, `.js`, or `.mjs` scripts. Every hand-written
     maintained source file MUST stay `<= 1,000 LOC`.

## Intended Advance

1. **Kubernetes-ready `control` runtime:** `control` separates liveness (`/healthz/live`) from
   database-backed readiness (`/healthz/ready`), keeps `/healthz` intact, and enables opt-in Erlang
   distribution / `DNSCluster` peering via `DNS_CLUSTER_QUERY` when deployed with multiple
   replicas.
2. **Production-hardened, cloud-agnostic Helm chart (`deploy/helm/symmetry/`):** Operators on AKS,
   EKS, GKE, or ACK deploy Symmetry using `helm install` / `helm upgrade` with external Secrets
   (never forcing raw secrets into Helm values), non-root `65532:65532` security contexts matching
   `docker/control.Dockerfile`, automated pre-upgrade migrations, and documented values overlays
   for each cloud's identity and ingress model.
3. **Continuous Helm verification in `.harness/` and CI:** Chart drift, broken templates, schema
   regressions, missing probe/security settings, or accidental vendor CRD bloat fail automatically
   on every PR.

## Provisional Basis for Acceptance

Before activation, tighten these provisional criteria into a standalone `Done when` section:

1. **Liveness, readiness & `dns_cluster` verified in `control`.** Automated `control` tests prove:
   - `GET /healthz/live` returns `200` with version/status payload without requiring a DB roundtrip;
   - `GET /healthz/ready` returns `200` when PostgreSQL 18 is healthy and fails closed (`503`) when
     the database check fails;
   - `GET /healthz` preserves the existing `{"status":"ok","version":"..."}` contract;
   - `DNS_CLUSTER_QUERY` cleanly configures `DNSCluster` when set and stays `:ignore` when unset,
     without breaking single-node Compose or local dev/test boots.
2. **Helm chart passes strict lint and JSON Schema validation.** `deploy/helm/symmetry/` includes
   `Chart.yaml`, `values.yaml`, `values.schema.json`, and clean templates; `helm lint --strict`
   passes on default values and on AKS, EKS, GKE (including Cloud SQL Auth Proxy sidecar), ACK,
   Traefik-annotated Ingress, and multi-replica `dns_cluster` fixtures; invalid values fixtures are
   rejected by `values.schema.json`.
3. **Automated manifest & policy checks pass in `.harness/` and CI.** A strict TypeScript + Bun
   harness check runs `helm lint` + `helm template` across all cloud fixtures, parses every
   rendered manifest structurally, and asserts:
   - zero vendor CRDs (only standard core/apps/batch/networking/policy/autoscaling API versions);
   - pre-install/pre-upgrade migration `Job` runs `SymmetryControl.Release.migrate()` and inherits
     the Deployment's DB env, Secret refs, ServiceAccount, pod labels, and sidecar/volume hooks;
   - `Deployment` configures `/healthz/live` and `/healthz/ready` probes and non-root `65532:65532`
     security context (`allowPrivilegeEscalation: false`, dropped capabilities);
   - headless `Service` (`clusterIP: None`), `DNS_CLUSTER_QUERY`, and Erlang distribution plumbing
     (`RELEASE_DISTRIBUTION=name`, Downward-API `RELEASE_NODE`, Secret-backed `RELEASE_COOKIE`)
     wire cleanly when clustering is enabled;
   - `Ingress` renders valid `networking.k8s.io/v1` manifests with and without optional Traefik
     annotations, and omits `Ingress` cleanly when disabled.
4. **CI parity & operator documentation.** `.github/workflows/ci.yml` executes the Helm harness
   checks with SHA-pinned actions and exact `hygiene.ci-parity`, and a concise Kubernetes runbook
   (linked from `docs/runbooks/README.md`) documents AKS, EKS, GKE, and ACK setup including
   `SYMMETRY_WEBHOOK_TRUSTED_PROXIES` and external Secret management.
5. **Repository gates green.** `bun run .harness/check.ts --group control`, `--group release`,
   `--group hygiene`, and the Helm check group/checks pass; every hand-written maintained source
   file stays `<= 1,000 LOC`.

## Open Questions & Refinement Needed Before Activation

Resolve these items against the accepted outputs of Goals `0020`–`0022` before flipping `Status:`
to `ready`:

1. **Goal `0020` env contract binding:** Align chart templates, `values.schema.json`, and
   AKS/EKS/GKE/ACK value fixtures to the exact DB TLS and IAM env var names landed in Goal `0020`.
2. **Goal `0022` Traefik & security-header parity:** Align optional Traefik `Ingress` annotations
   and `SYMMETRY_WEBHOOK_TRUSTED_PROXIES` guidance to the exact Traefik v3 conventions landed in
   Goal `0022`.
3. **Harness group placement:** Decide whether the Helm checks join an existing `.harness/check.ts`
   group (such as `release`) or become a dedicated `helm` / `kubernetes` group with its own CI job
   in `.github/workflows/ci.yml` (maintaining 1:1 `hygiene.ci-parity`).
4. **Multi-replica Oban & Erlang distribution details:** Confirm `Oban` peer election behavior
   (`Oban.Peers.Postgres` vs. global), Erlang distribution runtime plumbing
   (`RELEASE_DISTRIBUTION=name`, Downward-API `RELEASE_NODE` via `status.podIP` or pod FQDN,
   Secret-backed `RELEASE_COOKIE`), and Bandit/Phoenix bind IP (`{0, 0, 0, 0}` / dual-stack) for
   kubelet probes when `replicaCount > 1` with `dns_cluster` enabled.
5. **Chart distribution scope:** Decide whether this goal keeps `deploy/helm/symmetry/` in-repo
   only or also extends `.github/workflows/release.yml` to push an OCI Helm chart artifact to
   `oci://ghcr.io/wxxb789/charts/symmetry` on `v*` tags.
6. **Sidecar termination in migration Jobs (GKE Cloud SQL Auth Proxy):** Confirm the native
   Kubernetes sidecar pattern (`initContainers` with `restartPolicy: Always`, Kubernetes `>= 1.29`)
   so pre-upgrade migration Jobs terminate cleanly instead of hanging on a long-running proxy
   sidecar.
