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
  `ghcr.io/wxxb789/symmetry-control:0.3.0`. `image.tag` defaults to the chart `appVersion`.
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
  --values deploy/helm/symmetry/examples/values-aks.yaml \
  --timeout 10m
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

Helm creates release resources only after pre-install hooks finish, so the chart also
renders its `ServiceAccount` as a `pre-install,pre-upgrade` hook at weight `-10` (strictly
before the Job at `-5`). Its `before-hook-creation` policy recreates it on each upgrade, and
the missing `hook-succeeded` policy keeps it after the hook for the Deployment.
Because Helm does not record hook resources in the release, `helm uninstall` leaves that
ServiceAccount behind; delete it manually when reusing the namespace. With
`serviceAccount.create: false` the chart renders no account and the Job uses your
pre-provisioned `serviceAccount.name`.
With `serviceAccount.create: true`, every upgrade deletes and recreates that hook
ServiceAccount, so its UID changes (not just its API object). Tokens or integrations bound
to the old UID — Vault Kubernetes auth roles, Istio/Linkerd `TokenReview` audiences, or any
manual `metadata.uid` reference — can then reject the new identity; pre-provision the
ServiceAccount and set `serviceAccount.create: false` for those clusters.

Large migrations can outlast Helm's default five-minute wait; pass `--timeout 10m` (or
longer) so the pre-upgrade Job is not abandoned mid-schema change.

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
  --values deploy/helm/symmetry/examples/values-gke.yaml \
  | sed 's/name: symmetry-migrate/name: symmetry-migrate-manual/' \
  | kubectl apply -f -
```

The distinct `-manual` name avoids colliding with a failed hook Job that
`hook-succeeded` did not delete.

## Cloud identity

### AKS — Workload Identity + Entra MI database auth

`values-aks.yaml` sets `azure.workload.identity/client-id` on the ServiceAccount,
`azure.workload.identity/use: "true"` on the pods, and
`config.database.authProvider: azure` with the tenant, client, and federated token file
(`/var/run/secrets/azure/tokens/azure-identity-token`). The workload identity webhook
injects the token; no database password is rendered.

### EKS — IRSA + RDS IAM auth

`values-eks.yaml` sets `eks.amazonaws.com/role-arn` and uses `authProvider: token_file`
with `tokenFile: /var/run/secrets/aws/rds-token`. Goal `0020` draws a hard line here:
`authProvider: aws` signs RDS IAM tokens from static `AWS_ACCESS_KEY_ID` and
`AWS_SECRET_ACCESS_KEY` (plus optional `AWS_SESSION_TOKEN`) and does not call STS
`AssumeRoleWithWebIdentity`; IRSA injects only `AWS_WEB_IDENTITY_TOKEN_FILE` and
`AWS_ROLE_ARN`, so `aws` cannot boot on an IRSA-only pod. The fixture instead runs a
native sidecar (an `initContainer` with `restartPolicy: Always`) from
`amazon/aws-cli`, which uses the same IRSA-annotated ServiceAccount to call
`aws rds generate-db-auth-token` and refresh the token file every four minutes. Its
`startupProbe` waits for the first token, so the app and migration containers never read a
missing file. If you must use `authProvider: aws`, inject short-lived static credentials
through `secrets.envFrom` and refresh them yourself.

### GKE — Workload Identity + Cloud SQL Auth Proxy

`values-gke.yaml` sets `iam.gke.io/gcp-service-account` and runs the proxy as a native
sidecar:

```yaml
sidecars:
  - name: cloud-sql-proxy
    image: gcr.io/cloud-sql-connectors/cloud-sql-proxy:2.14.1
    restartPolicy: Always
    args:
      - --port=5432
      - --health-check
      - --http-address=0.0.0.0
      - --http-port=9090
    securityContext:
      runAsNonRoot: true
      allowPrivilegeEscalation: false
      capabilities:
        drop: ["ALL"]
    startupProbe:
      httpGet:
        path: /startup
        port: 9090
```

The proxy's database listener stays on `127.0.0.1:5432` (do not set `--address=0.0.0.0`,
which would expose PostgreSQL to the pod network), so the fixture connects with
`PGHOST=127.0.0.1` and `PGSSLMODE=disable`; TLS ends at the proxy. Its health server must
listen on `0.0.0.0:9090` because kubelet sends probes to the pod IP, not loopback: a
`tcpSocket` probe on `5432` is refused and the native sidecar never starts. `--health-check`
enables `/startup`, which the `startupProbe` calls until the proxy can reach the instance;
the app and migration containers then start. Because Kubernetes 1.29 native sidecars
(`initContainers` with `restartPolicy: Always`) stop after the migration container exits,
the pre-upgrade Job does not hang. The chart schema rejects any other `restartPolicy`.

### ACK — RRSA + projected OIDC token

`values-ack.yaml` sets the RRSA `pod-identity.alibabacloud.com/role-name` ServiceAccount
annotation (the role *name*, not an ARN), opts the pods in with
`pod-identity.alibabacloud.com/injection: "on"`, and projects a `serviceAccountToken` volume
with `audience: sts.aliyuncs.com` at `/var/run/secrets/tokens/alibabacloud`. ApsaraDB RDS
PostgreSQL 18 uses a static password from the external Secret with a verified cloud root CA.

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

GKE's built-in GCE controller selects Ingresses with the
`kubernetes.io/ingress.class: "gce"` annotation, not `spec.ingressClassName`; the GKE
fixture therefore leaves `ingress.className` unset and carries that annotation. Other
controllers (Nginx, ALB, Traefik) use `ingress.className`.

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
`examples/values-traefik-cluster.yaml`. A CPU-utilization HPA needs
`resources.requests.cpu`; the schema rejects `autoscaling.enabled: true` without it because
the metric would stay permanently unknown.

## Operations

- **Image updates:** bump `image.tag` (or the chart version) and run `helm upgrade`;
  the migration Job runs first.
- **Legacy-fleet `last_stop_proof` envelope cutover (Goal `0033c` / `0035a`+`0035b`):**
  Before upgrading across the receipt-envelope format boundary, follow the two-step bridge
  procedure in [`deployment.md` §11.1](deployment.md#111-legacy-fleet-cutover-bridge-last_stop_proof-envelope-upgrade):
  upgrade Control to the compatibility bridge first, enter durable PostgreSQL drain via
  `POST /api/v2/cutover/drain` (shared automatically by all Helm replicas), inspect every
  daemon's SQLite `enrollment.scope` read-only **before** `symmetryd recover` (including
  `launch_state` and `state` on `local_worktree_locks`), pass `symmetryd cutover attest` +
  `symmetryd cutover gate` across 100% of `GET /api/v2/cutover/inventory` (hard-stopping on any
  offline, unknown, or mutated host).

  **Supported Kubernetes cutover topology (single Control installation, exclusive PostgreSQL database):**
  Because `cutover_drain_state` is a single PostgreSQL row (`id = 1`) shared by every Control
  process connected to that database, exiting drain immediately un-drains **every** Control
  workload pointing at that PostgreSQL database. This runbook therefore supports **only a single
  Helm Control installation** (one Deployment, single-replica or multi-replica) with **auditable
  proof of exclusive PostgreSQL database ownership**. Multi-release, blue/green, shadow, or
  cross-cluster Control deployments sharing one PostgreSQL database are **out of scope** for this
  procedure; **if exclusive PostgreSQL database ownership cannot be proven, keep drain enabled and
  do not call `POST /api/v2/cutover/drain/exit`.**

  Execute the upgrade and manual verification checklist step by step against one explicit
  `--kube-context` / `--context` and `--namespace` (do not run an automated one-click un-drain
  script, and do not rely on ambient kubeconfig defaults or `HELM_KUBE*` / `HELM_NAMESPACE`
  environment overrides):

  1. **Prove exclusive PostgreSQL database ownership before upgrading or exiting drain.**
     Record auditable evidence for the target database (`PGHOST`, `PGPORT`, `PGDATABASE`, and
     Control database role `PGUSER`):
     - From PostgreSQL itself, inspect live database sessions (`SELECT pid, usename,
       application_name, client_addr, state, backend_start FROM pg_stat_activity WHERE datname =
       current_database() AND pid <> pg_backend_pid();`) and your database/IAM access policy (roles,
       network ACLs, private endpoints, or cloud IAM bindings) to confirm that **no other Control
       release, cluster, Compose host, or bridge workload** holds credentials or active sessions to
       this database.
     - In the target Kubernetes cluster, confirm across namespaces that only this single Control
       Deployment/release targets this database (no sibling blue/green release, second namespace, or
       standalone migration Job running the bridge image), and confirm `<CONTROL_ORIGIN>` (the
       exact configured `SYMMETRY_PUBLIC_ORIGIN`, including any non-default port) routes
       exclusively to this single Deployment's Service.
     - **Operational change freeze (must hold from Step 1 through Step 4 exit readback):** pause
       and freeze every GitOps reconciler (Argo CD / Flux auto-sync), third-party or out-of-band
       Helm mutation, HPA/manual scaling, rollback automation, ingress/routing change, and
       PostgreSQL role/ACL/IAM change affecting this installation or database until Step 4 confirms
       HTTP `200` with `"state":"inactive"` and the exact `<DRAIN_ID>` on authenticated readback.
       The **only** permitted workload mutation during this freeze is the single audited Step 2
       `helm upgrade` and its expected rollout to `<EXPECTED_ENVELOPE_DIGEST>`; if any other
       deployment, routing, or database-access change occurs before drain exit readback completes,
       treat the rollout proof as expired, **keep drain active**, and restart from Step 1.
     - **Hard stop:** if any other Control workload could connect to this PostgreSQL database — or
       if you cannot positively audit all database clients — **stop here, leave drain active, and
       do not exit drain.**

  2. **Bind `<VALUES_FILE>` to the exact audited database and upgrade using an immutable digest-pinned image reference.**
     Confirm no inherited `HELM_KUBE*` or `HELM_NAMESPACE` variables are set in your shell, confirm
     the target Deployment `<DEPLOYMENT_NAME>` (`<fullname>` from `symmetry.fullname`) in
     `<KUBE_CONTEXT>` / `<NAMESPACE>` matches the expected `SYMMETRY_PUBLIC_ORIGIN` / `PHX_HOST`
     and release selector (`app.kubernetes.io/instance=<RELEASE>`,
     `app.kubernetes.io/component=control`), and render the upgrade manifest first so you verify
     **before** mutating the cluster that both the pre-upgrade migration Job and the Deployment in
     `<VALUES_FILE>` target the **exact** audited PostgreSQL database (`PGHOST`, `PGPORT`,
     `PGDATABASE`, `PGUSER`, and any proxy sidecar instance target such as Cloud SQL Auth Proxy
     arguments) and the exact `<CONTROL_ORIGIN>` of the live Deployment that passed the cutover
     gate:

     ```sh
     helm template "<RELEASE>" deploy/helm/symmetry --namespace "<NAMESPACE>" \
       --values "<VALUES_FILE>" \
       --set-string "image.tag=<ENVELOPE_IMAGE_TAG>@<EXPECTED_ENVELOPE_DIGEST>" \
       --show-only templates/migration-job.yaml --show-only templates/deployment.yaml
     helm --kube-context "<KUBE_CONTEXT>" --namespace "<NAMESPACE>" upgrade "<RELEASE>" \
       deploy/helm/symmetry --values "<VALUES_FILE>" \
       --set-string "image.tag=<ENVELOPE_IMAGE_TAG>@<EXPECTED_ENVELOPE_DIGEST>" --timeout 10m
     kubectl --context "<KUBE_CONTEXT>" -n "<NAMESPACE>" rollout status \
       "deployment/<DEPLOYMENT_NAME>" --timeout=10m
     ```

     Passing `<ENVELOPE_IMAGE_TAG>@<EXPECTED_ENVELOPE_DIGEST>` (for example
     `0.4.0@sha256:...`) pins both the pre-upgrade migration Job and the Deployment to an immutable
     OCI digest (never upgrade across a cutover boundary with a mutable tag alone).
     Do not use an unqualified label-selected `kubectl rollout status` (which can exit `0` when no
     Deployment matches and does not verify terminating Pods or container image digests).

  3. **Verify positively that every serving Control Pod is Ready on the exact envelope digest and
     zero bridge or terminating Pods remain.**
     Inspect the Deployment, ReplicaSets, and all Pods for the release in the same explicit context
     and namespace:

     ```sh
     kubectl --context "<KUBE_CONTEXT>" -n "<NAMESPACE>" get "deployment/<DEPLOYMENT_NAME>" \
       -o jsonpath='generation={.metadata.generation} observed={.status.observedGeneration} revision={.metadata.annotations.deployment\.kubernetes\.io/revision} desired={.spec.replicas} replicas={.status.replicas} updated={.status.updatedReplicas} ready={.status.readyReplicas}' && echo
     kubectl --context "<KUBE_CONTEXT>" -n "<NAMESPACE>" get replicasets \
       -l "app.kubernetes.io/instance=<RELEASE>,app.kubernetes.io/component=control" \
       -o custom-columns="NAME:.metadata.name,REVISION:.metadata.annotations.deployment\.kubernetes\.io/revision,DESIRED:.spec.replicas,CURRENT:.status.replicas,READY:.status.readyReplicas"
     kubectl --context "<KUBE_CONTEXT>" -n "<NAMESPACE>" get pods \
       -l "app.kubernetes.io/instance=<RELEASE>,app.kubernetes.io/component=control" \
       -o custom-columns="NAME:.metadata.name,NODE:.spec.nodeName,OWNER:.metadata.ownerReferences[0].name,PHASE:.status.phase,DELETING:.metadata.deletionTimestamp,READY:.status.containerStatuses[?(@.name=='control')].ready,SPEC_IMAGE:.spec.containers[?(@.name=='control')].image,CONTAINER_ID:.status.containerStatuses[?(@.name=='control')].containerID,IMAGE_ID:.status.containerStatuses[?(@.name=='control')].imageID"
     ```

     Verify every item before proceeding (if any check fails, **keep drain active**):
     - `deployment/<DEPLOYMENT_NAME>` has `observed == generation`, `desired == replicas ==
       updated == ready >= 1` (note: `desired` defaults to `1` if omitted), and no concurrent
       rollback or scale-up in progress. Record the audited `revision` (`<AUDITED_REVISION>`) and
       the exact set of serving Pod names (`<AUDITED_PODS>`).
     - Only the active ReplicaSet whose `REVISION` matches the Deployment's `revision` has
       `DESIRED == CURRENT == READY == desired` (all older bridge ReplicaSets have `DESIRED ==
       CURRENT == 0` and `READY` is `0` or `<none>`, because Kubernetes omits zero
       `status.readyReplicas` and `kubectl custom-columns` prints `<none>` for omitted fields).
     - Every listed Pod has `OWNER` equal to that active ReplicaSet, `PHASE=Running`,
       `DELETING=<none>`, `READY=true`, and portable immutable digest proof for the `control`
       container:
       - `SPEC_IMAGE` on the live Pod ends with `@<EXPECTED_ENVELOPE_DIGEST>` (`@sha256:...`; a
         tag-only `SPEC_IMAGE` without `@sha256:...` is a hard stop).
       - `IMAGE_ID` and `CONTAINER_ID` are non-empty (not `<none>`) and positively prove that the
         actual running container executes the exact pinned `<EXPECTED_ENVELOPE_DIGEST>` image:
         - **Direct manifest-digest match (e.g. containerd):** if `IMAGE_ID` ends with
           `@<EXPECTED_ENVELOPE_DIGEST>`, the runtime already reports the exact pinned manifest
           digest.
         - **CRI-reconciled match (required when `IMAGE_ID` does not end with
           `@<EXPECTED_ENVELOPE_DIGEST>`, e.g. CRI-O / Kubernetes 1.34 where kubelet publishes CRI
           `ImageRef` as the first locally known repo digest or a platform manifest digest, and
           `status.containerStatuses[].image` may show a cached tag):** do **not** trust a tag
           string, do **not** look up by `imageRef`/name, and do **not** require `@sha256:...` in
           `status.containerStatuses[].image`. On `NODE`, run
           `crictl inspect <CONTAINER_ID_WITHOUT_SCHEME>` and extract the running container's
           immutable storage image ID (`status.imageId`, non-empty; fail closed if missing or
           tag-only). Then run `crictl inspecti <STATUS_IMAGE_ID>` **by that exact immutable
           `status.imageId`** and positively prove `inspecti.status.id == inspect.status.imageId`
           (if `inspecti` fails or returns a different `status.id`, stop and keep drain active —
           a name/`imageRef` cache lookup with a mismatched ID proves nothing about the running
           container). Only after `inspecti.status.id == inspect.status.imageId` is proven,
           reconcile that exact image object against `<ENVELOPE_IMAGE_REPO>@<EXPECTED_ENVELOPE_DIGEST>`
           by verifying either (a) its `status.repoDigests` contains
           `<ENVELOPE_IMAGE_REPO>@<EXPECTED_ENVELOPE_DIGEST>` or the exact platform manifest digest
           selected from the pinned multi-arch index `<ENVELOPE_IMAGE_REPO>@<EXPECTED_ENVELOPE_DIGEST>`
           for `NODE`'s OS/arch, **or** (b) its immutable `status.id` matches the authoritative OCI
           image config digest of `<ENVELOPE_IMAGE_REPO>@<EXPECTED_ENVELOPE_DIGEST>` for `NODE`'s
           OS/arch (computed from the pinned manifest via
           `crane config --platform <OS/ARCH> <REPO>@<EXPECTED_ENVELOPE_DIGEST> | sha256sum` or
           `skopeo inspect --raw`). Reject tag-only references, ID mismatches, and unknown runtime
           mappings — **if the running container's immutable `imageId` cannot be proven to match
           `<EXPECTED_ENVELOPE_DIGEST>`, keep drain active.**
     - The number of observed Pods equals the Deployment's `ready` count — zero bridge Pods and
       zero terminating Pods remain.
     - Re-check PostgreSQL `pg_stat_activity` (Step 1) and confirm only sessions from the verified
       envelope-format Control Pods (and your audit session) are connected — no unexpected or
       non-envelope Control client appeared during the rollout.

  4. **Exit drain manually and confirm the response only after Steps 1–3 are all proven.**
     For Kubernetes/Helm deployments, this step is the **sole** procedure that authorizes and sends
     `POST /api/v2/cutover/drain/exit` (do not run the Compose exit step in `deployment.md` §11.1
     independently). Keep the Step 1 operational change freeze in place and keep `symmetryd serve`
     stopped on every host through exit readback.
     - Re-run the live `symmetryd cutover gate` check against `<CONTROL_ORIGIN>` with fresh
       per-host `symmetryd cutover attest` receipts and `--prior-verdict` (matching
     [`deployment.md` §11.1 Step 3](deployment.md#step-3--verify-zero-control-residuals-and-run-the-fail-closed-cutover-gate))
     to prove no daemon restarted, no SQLite state mutated, and the live drain epoch `<DRAIN_ID>`
       did not drift during the Helm rollout.
     - **Immediately before sending `POST /api/v2/cutover/drain/exit`** (because the fleet
       re-attestation above can take time and `POST /api/v2/cutover/drain/exit` clears the shared
       PostgreSQL row without binding to a Deployment revision), re-run the Step 3 Deployment,
       ReplicaSet, Pod, and PostgreSQL `pg_stat_activity` checks and confirm:
       - `deployment/<DEPLOYMENT_NAME>` is still at the exact `<AUDITED_REVISION>` with
         `observed == generation` and `desired == replicas == updated == ready >= 1`;
       - the serving Pods match `<AUDITED_PODS>` (or every Pod still passes the full Step 3 active
         ReplicaSet + portable digest proof with zero bridge/terminating Pods);
       - PostgreSQL `pg_stat_activity` still shows no unexpected Control client;
       - **Fail closed on any drift:** if the Deployment revision changed, any Pod drifted or
         restarted onto an unproven image, any new/unknown DB client appeared, or the freeze was
         broken, **abort drain exit, keep drain active**, and re-verify from Step 1.
     - Confirm `GET <CONTROL_ORIGIN>/api/v2/cutover/drain` (with `-b "__Host-sym_sess=<SESSION_COOKIE>"`
       and `-H "x-symmetry-protocol-version: 2.1.0"`) still reports `HTTP_STATUS:200` with
       `"state":"draining"` and the expected `<DRAIN_ID>`, then send the operator drain-exit request
       (no trailing slash on `<CONTROL_ORIGIN>`, matching the exact configured
       `SYMMETRY_PUBLIC_ORIGIN` including any non-default port):

       ```sh
       curl -sS --max-redirs 0 -w '\nHTTP_STATUS:%{http_code}\n' -X POST \
         "<CONTROL_ORIGIN>/api/v2/cutover/drain/exit" \
         -H "x-symmetry-protocol-version: 2.1.0" \
         -H "origin: <CONTROL_ORIGIN>" \
         -H "x-symmetry-csrf: <CSRF_TOKEN>" \
         -b "__Host-sym_sess=<SESSION_COOKIE>" \
         -H "content-type: application/json" \
         -d '{"drain_id":"<DRAIN_ID>"}'
       ```

       Verify `HTTP_STATUS:200` with a JSON body reporting `"state":"inactive"` and the exact
       `"drain_id":"<DRAIN_ID>"`. Because `POST /api/v2/cutover/drain/exit` commits in PostgreSQL
       before the HTTP response traverses proxies or gateways, treat any non-`200`, redirect,
       timeout, or malformed response as **unknown** (never assume drain stayed active or exited).
     - **Mandatory authenticated readback (required even after HTTP `200` on the `POST`):** before
       lifting the Step 1 operational change freeze or restarting `symmetryd serve`, execute:

       ```sh
       curl -sS --max-redirs 0 -w '\nHTTP_STATUS:%{http_code}\n' \
         "<CONTROL_ORIGIN>/api/v2/cutover/drain" \
         -H "x-symmetry-protocol-version: 2.1.0" \
         -b "__Host-sym_sess=<SESSION_COOKIE>"
       ```

       Confirm `HTTP_STATUS:200` with `"state":"inactive"` and the exact `"drain_id":"<DRAIN_ID>"`
       (and resolve any anomaly before lifting the operational freeze or restarting `symmetryd serve`
       across the fleet).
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
`values.schema.json` (inline credentials, nulled security contexts, HPA without a CPU
request), standard API versions only, migration Job/Deployment parity (env, `envFrom`,
Secret refs, volumes, volumeMounts, native sidecars), the ServiceAccount hook running
before the Job, probes and startup probes, non-root `65532:65532`, clustering polarity and
`ERL_FLAGS`/dist-port parity, Ingress behavior, and each cloud's identity contract. It
does not prove a live cluster accepts the manifests, that a cloud identity provider issues
tokens, or that a specific ingress controller terminates TLS.
