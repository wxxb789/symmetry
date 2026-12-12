# Kubernetes (Helm)

`deploy/helm/symmetry/` installs the Symmetry control plane on managed Kubernetes —
**Azure AKS**, **AWS EKS**, **Google GKE**, or **Alibaba Cloud ACK** — with one
cloud-agnostic chart. It renders only standard Kubernetes APIs (`v1`, `apps/v1`,
`batch/v1`, `networking.k8s.io/v1`, `policy/v1`, `autoscaling/v2`), so no vendor CRD,
operator, or database subchart is installed.

This runbook states what to run on the current tree and what it does not prove. The chart
is verified statically (lint, schema, rendered-manifest policy) by `release.helm`; no live
cloud cluster is contacted by any repository check.

## Before you install

- Kubernetes **>= 1.29** (native sidecar support) and Helm **3.22**.
- PostgreSQL **18** from Goal `0020`: cloud TLS (`PGSSLMODE=verify-full` and a root CA
  bundle) or cloud IAM authentication. PGlite and bundled databases are not supported.
- A container image tag from the release workflow, for example
  `ghcr.io/wxxb789/symmetry-control:0.2.0`. `image.tag` defaults to the chart `appVersion`.
- One externally managed Secret (External Secrets Operator, Secrets Store CSI driver,
  Sealed Secrets, SOPS, or a cloud secret manager). The chart never accepts inline secrets
  and `values.schema.json` rejects them.

Create the Secret with at least these keys:

| Key | Used for |
| --- | --- |
| `SECRET_KEY_BASE` | Phoenix session signing |
| `SYMMETRY_CLOAK_PRIMARY_KEY` | base64 of exactly 32 bytes; Cloak key ring |
| `PGPASSWORD` | only when `config.database.authProvider: static` |
| `RELEASE_COOKIE` | only when `clustering.enabled`; shared by every replica |

Optional keys: `SYMMETRY_CLOAK_RETIRED_KEYS`, `SYMMETRY_DREAM_MODEL_API_KEY`,
`SYMMETRY_PR_REVIEW_API_KEY`, `SYMMETRY_PR_REVIEW_GITHUB_TOKEN`,
`SYMMETRY_PR_REVIEW_AZURE_TOKEN`. Set each key name under `secrets.*`; an empty value
omits that variable. Entra IDs are non-secret and live under `config.entra`, unless
`secrets.entraTenantId` / `secrets.entraClientId` name Secret keys instead.

## Install

The chart is distributed in-repo:

```sh
helm lint --strict deploy/helm/symmetry
helm upgrade --install symmetry deploy/helm/symmetry \
  --namespace symmetry --create-namespace \
  --values deploy/helm/symmetry/examples/values-aks.yaml
```

Every `examples/values-*.yaml` file is a complete overlay; copy the one for your cloud and
replace hosts, IDs, and Secret names. The pre-install/pre-upgrade Job
`<release>-migrate` runs `/app/bin/symmetry_control eval
SymmetryControl.Release.migrate()` with the Deployment's app/database env, Secret
references, ServiceAccount, pod labels, volumes, and init containers — while pinning
`RELEASE_DISTRIBUTION=none` and excluding Erlang clustering variables so one-shot
migration pods never open `epmd` or join the cluster. A failed migration blocks the
rollout. `helm.sh/hook-delete-policy: before-hook-creation,hook-succeeded` keeps failed Job
pods available for `kubectl logs`.

Probes:

- `livenessProbe` → `GET /healthz/live` on the `http` port: the VM answers, independent of
  PostgreSQL.
- `readinessProbe` → `GET /healthz/ready`: issues `SELECT 1` against PostgreSQL 18 with a
  2s timeout. It fails closed with `503 {"status":"unavailable",...}` when the database is
  unreachable, so the pod leaves the Service endpoints.
- `GET /healthz` is unchanged (`{"status":"ok","version":"..."}`) for Compose and existing
  monitors.

Run the migration separately for a break-glass upgrade:

```sh
helm template symmetry deploy/helm/symmetry --show-only templates/migration-job.yaml \
  --values deploy/helm/symmetry/examples/values-gke.yaml | kubectl apply -f -
```

## Cloud identity

### AKS — Workload Identity + Entra MI database auth

`values-aks.yaml` sets `azure.workload.identity/client-id` on the ServiceAccount,
`azure.workload.identity/use: "true"` on the pods, and
`config.database.authProvider: azure` with the tenant, client, and federated token file
(`/var/run/secrets/azure/tokens/azure-identity-token`). The workload identity webhook
injects the token; no database password is rendered.

### EKS — IRSA + RDS IAM auth

`values-eks.yaml` sets `eks.amazonaws.com/role-arn`, `config.database.authProvider: aws`,
and `config.database.awsRegion`. Goal `0020`'s `aws` provider signs RDS IAM tokens using
`AWS_ACCESS_KEY_ID` and `AWS_SECRET_ACCESS_KEY` (plus optional `AWS_SESSION_TOKEN`); it
does not call STS `AssumeRoleWithWebIdentity` directly. Pair the IRSA ServiceAccount with
a credential-refresh sidecar or Secret-injected temporary credentials via `secrets.envFrom`
(or use `authProvider: token_file` with a sidecar that refreshes the RDS auth token on
disk).

### GKE — Workload Identity + Cloud SQL Auth Proxy

`values-gke.yaml` sets `iam.gke.io/gcp-service-account` and runs the proxy as a native
sidecar:

```yaml
sidecars:
  - name: cloud-sql-proxy
    image: gcr.io/cloud-sql-connectors/cloud-sql-proxy:2.14.1
    restartPolicy: Always
```

The proxy listens on `127.0.0.1:5432`, so the fixture connects with `PGHOST=127.0.0.1` and
`PGSSLMODE=disable`; TLS ends at the proxy. Because Kubernetes 1.29 native sidecars
(`initContainers` with `restartPolicy: Always`) stop after the migration container exits,
the pre-upgrade Job does not hang. The chart schema rejects any other `restartPolicy`.

### ACK — RRSA + projected OIDC token

`values-ack.yaml` sets the RRSA `ram.alibabacloud.com/role-arn` ServiceAccount annotation,
the `alibabacloud.com/ram-oidc-provider-arn` pod label, and a projected
`serviceAccountToken` volume (`audience: sts.alibabacloud.com`) mounted at
`/var/run/secrets/tokens/alibabacloud`. ApsaraDB RDS PostgreSQL 18 uses a static password
from the external Secret with a verified cloud root CA.

## Ingress, TLS, and webhooks

The chart renders a standard `networking.k8s.io/v1` Ingress when `ingress.enabled: true`:
`ingress.className`, `ingress.annotations`, `ingress.hosts[].paths[]`, and `ingress.tls[]`.
Automatic certificates are the ingress controller's job (cert-manager, cloud load-balancer
controller, or Traefik ACME); the chart never creates certificate CRDs.

Traefik v3 (Goal `0022` parity) uses the `web`/`websecure` entrypoint names:

```yaml
ingress:
  enabled: true
  className: traefik
  annotations:
    traefik.ingress.kubernetes.io/router.entrypoints: websecure
    traefik.ingress.kubernetes.io/router.tls: "true"
```

For a BYO gateway (Nginx, Envoy, an external load balancer, or an existing
Ingress/Gateway), set `ingress.enabled: false` and route to the chart's `Service`
(`kubectl get service -l app.kubernetes.io/instance=<release>`) yourself.

Azure DevOps webhook acceptance requires the proxy address in
`SYMMETRY_WEBHOOK_TRUSTED_PROXIES` (the chart value `config.webhooks.trustedProxies`).
Use the ingress controller pod CIDR or node network, never `0.0.0.0/0`.

## Multiple replicas and clustering

`clustering.enabled: true` renders:

- a headless `Service` (`clusterIP: None`, `publishNotReadyAddresses: true`) on epmd `4369`
  and the distribution port;
- `RELEASE_DISTRIBUTION=name`, `RELEASE_NODE=<clustering.nodeName>@$(POD_IP)` from the
  Downward API (`status.podIP` is declared before `RELEASE_NODE` so Kubernetes expands it),
  `RELEASE_COOKIE` from the external Secret, and `DNS_CLUSTER_QUERY` set to
  `<fullname>-headless.<namespace>.svc.cluster.local` (override with `clustering.query`);
- `ERL_FLAGS=-kernel inet_dist_listen_min <port> inet_dist_listen_max <port>` so every
  replica uses one reachable distribution port (`clustering.distPort`, default `9100`).

`replicaCount: 1` plus `clustering.enabled: false` renders
`RELEASE_DISTRIBUTION=none`: no epmd, no distributed Erlang, matching `symmetry-solo` and
Goal `0021`. Do not run several replicas without clustering — Phoenix `PubSub` and
`Presence` would not reach the other pods. Oban uses `Oban.Peers.Database`, which elects a
leader through PostgreSQL and does not need Erlang distribution.

`podDisruptionBudget.enabled` (default `minAvailable: 1`) and `autoscaling.enabled`
(`autoscaling/v2` CPU target) are optional and demonstrated together in
`examples/values-traefik-cluster.yaml`.

## Operations

- **Image updates:** bump `image.tag` (or the chart version) and run `helm upgrade`;
  the migration Job runs first.
- **Secret rotation:** rotate the external Secret, then restart pods
  (`kubectl rollout restart deployment -l app.kubernetes.io/instance=<release>`). Cloak
  rotation follows the Compose procedure: keep the retired id/key and assign a new
  `config.cloaking.primaryKeyId`.
- **Database TLS:** mount the cloud root CA from a Secret
  (`config.database.caSecretName` + `caSecretKey`) and point
  `config.database.sslCaFile` at the in-pod path (the chart mounts the Secret at
  `dir(sslCaFile)`). Production requires `sslMode: verify-full` unless a proxy terminates
  TLS (GKE proxy).
- **Adding env or volumes:** `extraEnv`, `extraEnvFrom`, `extraVolumes`,
  `extraVolumeMounts`, and `extraInitContainers` apply to both the Deployment and the
  migration Job.

## Verification

```sh
bun run .harness/check.ts --group release   # includes release.helm
bun test ./.harness/tests
```

`release.helm` asserts version parity with `control/mix.exs`, `helm lint --strict` for
defaults and the AKS/EKS/GKE/ACK/Traefik fixtures, rejection of invalid fixtures by
`values.schema.json`, standard API versions only, migration Job/Deployment parity, probes,
non-root `65532:65532`, clustering polarity, Ingress behavior, and each cloud's identity
contract. It does not prove a live cluster accepts the manifests, that a cloud identity
provider issues tokens, or that a specific ingress controller terminates TLS.
