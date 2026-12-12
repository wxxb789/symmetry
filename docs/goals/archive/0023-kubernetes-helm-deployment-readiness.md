# Goal 0023 — Cloud-Agnostic Kubernetes & Helm Deployment Readiness

Status: **archived 2026-12-12** — implemented as `deploy/helm/symmetry/` (chart `0.2.0`),
the split `/healthz/live` `/healthz/ready` probes, opt-in `DNSCluster` peering and the
`release.helm` audit on `wxxb789/goal-0023-k8s-helm` (PR #409). The independent Opus 5.5
Stage 3 review requested one P1 and five P2 changes (also flagged by Codex): the fresh-install
migration deadlock, EKS IRSA/Goal 0020 auth mismatch, ACK RRSA annotation contract, GKE
Ingress class, nullable security contexts and HPA CPU requests. All were fixed on the same
branch and covered by `release.helm`.

## Context & Purpose

Symmetry v2's `0020`–`0022` milestones establish cloud-managed PostgreSQL 18 TLS/IAM auth,
multi-mode container packaging, and a production Traefik v3 / BYO gateway for Docker Compose hosts.
Teams operating on managed Kubernetes — **Azure AKS**, **AWS EKS**, **Google GKE**, and **Alibaba
Cloud ACK** — need a production-ready Helm chart that works cleanly across all four clouds without
vendor lock-in or operator/CRD bloat.

At the application boundary, `control` exposed only a single `GET /healthz` endpoint
(`control/lib/symmetry_control_web/controllers/health_controller.ex`, returning
`{"status":"ok","version":"0.2.0"}` without checking database readiness) and declared
`{:dns_cluster, "~> 0.3.1"}` in `control/mix.exs` without wiring `DNSCluster` into
`SymmetryControl.Application` or `control/config/runtime.exs`.

This goal closes both gaps: it adds minimal Kubernetes-readiness primitives to `control` (distinct
`/healthz/live` and `/healthz/ready` probes plus opt-in `DNS_CLUSTER_QUERY` wiring), ships one
lightweight, cloud-agnostic Helm chart under `deploy/helm/symmetry/`, and verifies the chart
100% automatically in `.harness/` and CI via `helm lint`, `helm template` across all four cloud
fixtures, `values.schema.json`, and manifest policy checks.

**Prerequisite:** Goals `0021` and `0022` accepted (and consumes Goal `0020`'s cloud PG 18 TLS and
IAM/workload-identity authentication contract).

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
     (`{0, 0, 0, 0}`) so kubelet probes and Service traffic reach pods cleanly.
   - **`dns_cluster` headless Service:** wire `DNSCluster` into `control` when `DNS_CLUSTER_QUERY`
     is configured (disabled/`:ignore` by default outside Kubernetes) and include a headless
     `Service` (`clusterIP: None`) plus Erlang distribution runtime plumbing
     (`RELEASE_DISTRIBUTION=name`, `RELEASE_NODE` derived via Kubernetes Downward API
     `status.podIP`, and Secret-backed `RELEASE_COOKIE`) in the chart for
     multi-replica Phoenix `PubSub` / `Presence` discovery.
   - **Standard `Ingress` + optional Traefik annotations:** render standard
     `networking.k8s.io/v1` `Ingress` with configurable `ingressClassName`, TLS secret refs, and
     pluggable annotations (including optional Traefik v3 annotations consistent with Goal `0022`),
     plus clean opt-out (`ingress.enabled: false`) for clusters using external gateways.
   - **Pluggable cloud workload identity & optional sidecar hook:** expose
     `serviceAccount.annotations`, `podLabels`, `podAnnotations`, `extraEnv` / `envFrom`,
     `extraVolumes` / `extraVolumeMounts`, and native sidecar entries (`sidecars` render as
     `initContainers` with `restartPolicy: Always`) so all four clouds work with values overrides
     alone:
     - **AKS:** Workload Identity (`azure.workload.identity/client-id` SA annotation +
       `azure.workload.identity/use: "true"` pod label + Goal `0020` Entra MI DB auth);
     - **EKS:** IRSA (`eks.amazonaws.com/role-arn` SA annotation + Goal `0020` AWS RDS IAM auth);
     - **GKE:** Workload Identity (`iam.gke.io/gcp-service-account` SA annotation + Goal `0020` GCP
       auth or the Cloud SQL Auth Proxy as a native sidecar);
     - **ACK:** RRSA (ServiceAccount annotation + projected OIDC token volume + pod labels for
       Alibaba Cloud RDS/PG 18).
3. **PostgreSQL 18 strictly preserved & PGlite dropped:** Chart targets external cloud-managed
   PostgreSQL 18 via Goal `0020`'s TLS/IAM contract; never downgrade PG or add PGlite.
4. **Zero-human automated verification & harness conventions:**
   - Chart correctness is verified 100% automatically in `.harness/` and CI via `helm lint`,
     `helm template` across AKS/EKS/GKE/ACK/Traefik-cluster value fixtures, `values.schema.json`,
     and structured YAML policy assertions — zero live cloud cluster or manual click-through
     required.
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

## Resolved Design Decisions

1. **Goal `0020` env contract:** the chart renders exactly the variables
   `control/config/runtime.exs` reads: `PGHOST`, `PGPORT`, `PGDATABASE`, `PGUSER`, `PGPASSWORD`
   (only for `static`), `PGSSLMODE`, `PGSSLROOTCERT`, `SYMMETRY_DB_AUTH_PROVIDER`,
   `SYMMETRY_DB_TOKEN_FILE` / `SYMMETRY_DB_TOKEN_URL`, `SYMMETRY_DB_AZURE_*`, `AWS_REGION`,
   `SYMMETRY_DB_GCP_*`. No invented `SYMMETRY_DB_HOST`-style aliases.
2. **Goal `0022` Traefik parity:** optional annotations are operator-supplied
   (`traefik.ingress.kubernetes.io/router.entrypoints`, `...router.tls`), matching the Goal `0022`
   `web`/`websecure` entrypoint names; the chart never references Traefik CRDs.
   `SYMMETRY_WEBHOOK_TRUSTED_PROXIES` stays a chart value rendered into the same env var Compose
   uses.
3. **Harness placement:** the chart audits join `--group release` as `release.helm`; the existing
   `release` CI job installs Helm 3.22.2 through SHA-pinned `azure/setup-helm`, keeping 1:1
   `hygiene.ci-parity` without a new job.
4. **Multi-replica and distribution details:** Oban 2.24 `peer: Oban.Peers.Database` is set
   explicitly (database election needs no distributed Erlang); Bandit binds `{0, 0, 0, 0}`;
   clustering renders `RELEASE_DISTRIBUTION=name`, `RELEASE_NODE=<node>@$(POD_IP)` (Downward API
   `status.podIP` declared first), a fixed distribution port through `ERL_FLAGS`, and
   `RELEASE_COOKIE` from the external Secret. Clustering disabled renders
   `RELEASE_DISTRIBUTION=none` (Goal `0021` hardening: no epmd).
5. **Chart distribution scope:** `deploy/helm/symmetry/` stays in-repo; operators install with
   `helm install ./deploy/helm/symmetry`. `release.yml` does not push an OCI chart yet — publishing
   can be enabled later without changing the chart.
6. **Migration Job sidecars:** native Kubernetes sidecars (`initContainers` with
   `restartPolicy: Always`, Kubernetes `>= 1.29`) are used in the Job and the Deployment from one
   template each, so Cloud SQL Auth Proxy terminates when the migration container finishes instead
   of hanging the Job. Sidecars that gate dependent containers (Cloud SQL Auth Proxy, the RDS IAM
   token refresher) carry a `startupProbe`.
7. **EKS IRSA vs Goal `0020` `aws`:** `authProvider: aws` reads static `AWS_ACCESS_KEY_ID` /
   `AWS_SECRET_ACCESS_KEY`; IRSA provides web-identity token files instead. The EKS overlay uses
   `authProvider: token_file` with an `amazon/aws-cli` native sidecar that calls
   `aws rds generate-db-auth-token` into a shared `emptyDir` file, and the runbook states the
   static-credential limitation of the `aws` provider explicitly.
8. **Migration ServiceAccount lifecycle:** Helm creates release resources only after pre-install
   hooks finish, so the ServiceAccount is itself a `pre-install,pre-upgrade` hook at weight `-10`
   (Job `-5`) with `before-hook-creation` and no `hook-succeeded` policy. `helm uninstall` leaves
   hook resources behind; the runbook says to delete it when reusing the namespace.
9. **Cloud selector corrections and schema hardening:** ACK uses
   `pod-identity.alibabacloud.com/role-name` with the `pod-identity.alibabacloud.com/injection`
   label and the `sts.aliyuncs.com` audience; GKE selects its Ingress with
   `kubernetes.io/ingress.class: gce` instead of `ingressClassName`; `values.schema.json` requires
   every pinned security-context key (nulls rejected) and `resources.requests.cpu` whenever the
   CPU HPA is enabled.

## Done when

1. **`control` probes and clustering are proven by ExUnit.** `mix test` covers:
   - `GET /healthz` keeps `{"status":"ok","version":"<vsn>"}`;
   - `GET /healthz/live` returns `200` without running the readiness check;
   - `GET /healthz/ready` returns `200 {"status":"ready",...}` on a live PostgreSQL 18 query and
     `503 {"status":"unavailable",...}` when the check fails, and `SymmetryControl.Health.ready?/0`
     returns `{:error, _}` instead of raising when the connection is unavailable;
   - `DNS_CLUSTER_QUERY` unset/blank yields `:ignore`, a set value is trimmed, the test boot starts
     no `DNSCluster` process, and the endpoint binds `{0, 0, 0, 0}`.
2. **Chart, schema, and fixtures exist and stay in sync.** `deploy/helm/symmetry/` contains
   `Chart.yaml` (`version`/`appVersion` equal to `control/mix.exs`), `values.yaml`, strict
   `values.schema.json`, templates, and `examples/` with AKS, EKS, GKE (Cloud SQL Auth Proxy native
   sidecar), ACK, Traefik-cluster, and rejected invalid fixtures. `helm lint --strict` passes for
   defaults and every valid fixture; invalid fixtures fail on `values.schema.json`.
3. **Automated manifest policy checks pass.** `release.helm` renders every fixture, parses every
   document with `Bun.YAML.parse`, and asserts: standard API versions only; migration Job hook,
   command, env/Secret/ServiceAccount/volume/initContainer parity with the Deployment; probes and
   `65532:65532` non-root security context; clustering polarity including headless Service,
   Downward-API node name and Secret cookie; `networking.k8s.io/v1` Ingress with/without Traefik
   annotations and clean absence when disabled; cloud identity annotations, labels, env, volumes
   and projected-token audiences per fixture; ServiceAccount hook ordering; sidecar startup
   probes; `ERL_FLAGS`/dist-port parity; and an HPA CPU request.
4. **CI parity and operator docs.** `.github/workflows/ci.yml` `release` job installs pinned Helm
   and runs `--group release`; `docs/runbooks/kubernetes.md` (linked from
   `docs/runbooks/README.md`) documents AKS, EKS, GKE, ACK, external Secrets,
   `SYMMETRY_WEBHOOK_TRUSTED_PROXIES`, migrations, clustering, and Traefik/BYO Ingress.
5. **Repository gates green.** `bun run .harness/check.ts --group control`, `--group release`,
   `--group hygiene`, `bun x tsc --noEmit -p tsconfig.harness.json`, `bun test ./.harness/tests`,
   and `git diff --check` pass with no maintained source file over 1,000 LOC.
