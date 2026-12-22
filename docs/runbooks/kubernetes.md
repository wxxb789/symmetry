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
  offline, unknown, or mutated host), and only then `helm upgrade` to the envelope-format image
  and verify the rollout **positively** before calling `POST /api/v2/cutover/drain/exit`.
  Do not use an unqualified label-selected `kubectl rollout status` (which can exit `0` when no
  Deployment matches, and checks Deployment counters while terminating bridge Pods may still serve
  draining traffic) or rely on an ambient kubeconfig context or an unverified standalone Control URL
  (which can verify a green staging rollout while exiting drain against production). Bind the
  `helm upgrade`, every `kubectl` check, and the `POST /api/v2/cutover/drain/exit` call to the
  **same** explicit Kubernetes context (`KUBE_CONTEXT`), namespace (`NAMESPACE`), release
  (`RELEASE`), named Deployment (`DEPLOYMENT_NAME`, `<fullname>` from `symmetry.fullname`), and
  expected Control public origin (`CONTROL_ORIGIN`, verified against the target Deployment's
  `SYMMETRY_PUBLIC_ORIGIN` / `PHX_HOST` env and matching Service selector) before exiting drain:

  ```sh
  # Execute in an isolated subshell so every command is fail-closed regardless of the caller's
  # interactive shell options. Every helm, kubectl, and drain-exit API command is pinned to the
  # same explicit target (KUBE_CONTEXT, NAMESPACE, RELEASE, DEPLOYMENT_NAME, CONTROL_ORIGIN).
  (
    set -eu

    KUBE_CONTEXT="<KUBE_CONTEXT>"
    NAMESPACE="<NAMESPACE>"
    RELEASE="<RELEASE>"
    DEPLOYMENT_NAME="<DEPLOYMENT_NAME>"
    VALUES_FILE="<VALUES_FILE>"
    ENVELOPE_IMAGE_TAG="<ENVELOPE_IMAGE_TAG>"
    EXPECTED_ENVELOPE_DIGEST="<EXPECTED_ENVELOPE_DIGEST>"
    CONTROL_ORIGIN="https://<PHX_HOST>"
    DRAIN_ID="<DRAIN_ID>"
    CSRF_TOKEN="<CSRF_TOKEN>"
    SESSION_COOKIE="<SESSION_COOKIE>"

    # 0. Fail closed unless the explicit target context exists in kubeconfig and resolves to a
    #    concrete cluster entry (never fall back to the ambient current-context).
    test -n "$KUBE_CONTEXT" || exit 1
    KUBECONFIG_JSON="$(kubectl config view -o json)" || exit 1
    printf '%s\n' "$KUBECONFIG_JSON" | jq -e --arg ctx "$KUBE_CONTEXT" '
      [.contexts[]? | select(.name == $ctx) | .context.cluster] as $matched |
      ($matched | length) == 1 and
      ($matched[0] | type == "string" and length > 0) and
      any(.clusters[]?; .name == $matched[0] and (.cluster.server | type == "string" and length > 0))
    ' >/dev/null || exit 1

    # 1. Verify the pinned cluster/namespace/release already matches CONTROL_ORIGIN BEFORE
    #    upgrading, upgrade that exact release in the pinned context and namespace, and wait for
    #    the named Deployment rollout (fails if absent, mismatched, or stalled).
    PRE_DEPLOYMENT_JSON="$(kubectl --context "$KUBE_CONTEXT" -n "$NAMESPACE" get \
      "deployment/$DEPLOYMENT_NAME" -o json)" || exit 1
    printf '%s\n' "$PRE_DEPLOYMENT_JSON" | jq -e \
      --arg release "$RELEASE" \
      --arg origin "$CONTROL_ORIGIN" '
        def env_val($name):
          ([.spec.template.spec.containers[]? | select(.name == "control") | .env[]? | select(.name == $name) | .value] | first);
        ((env_val("SYMMETRY_PUBLIC_ORIGIN") // "") | rtrimstr("/")) as $o |
        (env_val("PHX_HOST") // "") as $h |
        ($origin | test("^https://[^/]+$")) and
        (($o != "" and $o == $origin) or ($o == "" and $h != "" and ("https://" + $h) == $origin)) and
        (.spec.selector.matchLabels?["app.kubernetes.io/instance"] == $release) and
        (.spec.selector.matchLabels?["app.kubernetes.io/component"] == "control")
      ' >/dev/null || exit 1

    helm --kube-context "$KUBE_CONTEXT" --namespace "$NAMESPACE" upgrade "$RELEASE" \
      deploy/helm/symmetry --values "$VALUES_FILE" \
      --set "image.tag=$ENVELOPE_IMAGE_TAG" --timeout 10m || exit 1
    kubectl --context "$KUBE_CONTEXT" -n "$NAMESPACE" rollout status \
      "deployment/$DEPLOYMENT_NAME" --timeout=10m || exit 1

    # 2. Capture complete Deployment and Service JSON before parsing so any non-zero kubectl exit
    #    aborts immediately (even after partial JSON). Fail closed unless:
    #    - the Deployment is bound to this Helm release's control selector and has >=1 desired
    #      replica at the current generation with all replicas updated and ready;
    #    - the Deployment's control container SYMMETRY_PUBLIC_ORIGIN (or https://PHX_HOST) matches
    #      CONTROL_ORIGIN verbatim, binding the verified rollout to the drain-exit Control endpoint;
    #    - the named Service exists in the same context/namespace with the same release/control
    #      selector and http port targeting the verified Deployment.
    DEPLOYMENT_JSON="$(kubectl --context "$KUBE_CONTEXT" -n "$NAMESPACE" get \
      "deployment/$DEPLOYMENT_NAME" -o json)" || exit 1
    EXPECTED_REPLICAS="$(printf '%s\n' "$DEPLOYMENT_JSON" | jq -er \
      --arg release "$RELEASE" \
      --arg origin "$CONTROL_ORIGIN" '
        def env_val($name):
          ([.spec.template.spec.containers[]? | select(.name == "control") | .env[]? | select(.name == $name) | .value] | first);
        ($origin | test("^https://[^/]+$")) as $valid_origin |
        ((env_val("SYMMETRY_PUBLIC_ORIGIN") // "") | rtrimstr("/")) as $dep_origin |
        (env_val("PHX_HOST") // "") as $dep_host |
        (($dep_origin != "" and $dep_origin == $origin) or ($dep_origin == "" and $dep_host != "" and ("https://" + $dep_host) == $origin)) as $origin_bound |
        (.spec.replicas // 1) as $want |
        if $valid_origin and $origin_bound and
           (.spec.selector.matchLabels?["app.kubernetes.io/instance"] == $release) and
           (.spec.selector.matchLabels?["app.kubernetes.io/component"] == "control") and
           ($want | type == "number") and $want >= 1 and
           (.metadata.generation | type == "number") and
           .status.observedGeneration == .metadata.generation and
           (.status.updatedReplicas // 0) == $want and
           (.status.readyReplicas // 0) == $want and
           (.status.replicas // 0) == $want
        then $want else empty end
    ')" || exit 1
    test -n "$EXPECTED_REPLICAS" || exit 1

    SERVICE_JSON="$(kubectl --context "$KUBE_CONTEXT" -n "$NAMESPACE" get \
      "service/$DEPLOYMENT_NAME" -o json)" || exit 1
    printf '%s\n' "$SERVICE_JSON" | jq -e --arg release "$RELEASE" '
      (.spec.selector?["app.kubernetes.io/instance"] == $release) and
      (.spec.selector?["app.kubernetes.io/component"] == "control") and
      any(.spec.ports[]?; .name == "http" and (.targetPort == "http" or .targetPort == 4000))
    ' >/dev/null || exit 1

    # 3. Capture the complete release-wide control Pod list in the pinned context/namespace before
    #    parsing so a failed paginated kubectl list that emitted partial JSON still aborts before jq.
    #    Fail closed unless every control Pod in the release is Running+Ready (not terminating) on
    #    the exact envelope digest, observed Pods equal the Deployment's readyReplicas, and ZERO
    #    bridge or terminating Pods remain.
    PODS_JSON="$(kubectl --context "$KUBE_CONTEXT" -n "$NAMESPACE" get pods \
      -l "app.kubernetes.io/instance=$RELEASE,app.kubernetes.io/component=control" -o json)" || exit 1
    printf '%s\n' "$PODS_JSON" | jq -e \
      --arg digest "$EXPECTED_ENVELOPE_DIGEST" \
      --argjson expected "$EXPECTED_REPLICAS" '
        ($digest | test("^sha256:[0-9a-f]{64}$")) and
        ($expected >= 1) and
        (.items | length) == $expected and
        all(.items[];
          .metadata.deletionTimestamp == null and
          .status.phase == "Running" and
          any(.status.conditions[]?; .type == "Ready" and .status == "True") and
          (([.status.containerStatuses[]? | select(.name == "control")] | length) == 1) and
          all(.status.containerStatuses[]? | select(.name == "control");
            .ready == true and
            (.imageID | type == "string" and endswith("@" + $digest))
          )
        )
      ' >/dev/null || exit 1

    # 4. Derive the drain-exit endpoint directly from the verified Deployment's Control origin
    #    (not an unverified standalone URL), confirm DRAIN_ID is still active, and exit drain.
    VERIFIED_ORIGIN="$(printf '%s\n' "$DEPLOYMENT_JSON" | jq -er '
      def env_val($name):
        ([.spec.template.spec.containers[]? | select(.name == "control") | .env[]? | select(.name == $name) | .value] | first);
      ((env_val("SYMMETRY_PUBLIC_ORIGIN") // "") | rtrimstr("/")) as $o |
      (env_val("PHX_HOST") // "") as $h |
      if $o != "" then (if ($o | test("^https://[^/]+$")) then $o else empty end)
      elif ($h != "" and (("https://" + $h) | test("^https://[^/]+$"))) then ("https://" + $h)
      else empty end
    ')" || exit 1
    test "$VERIFIED_ORIGIN" = "$CONTROL_ORIGIN" || exit 1

    STATUS_JSON="$(curl -fsS "${VERIFIED_ORIGIN}/api/v2/cutover/drain" \
      -H "x-symmetry-protocol-version: 2.1.0" \
      -b "__Host-sym_sess=${SESSION_COOKIE}")" || exit 1
    printf '%s\n' "$STATUS_JSON" | jq -e --arg drain_id "$DRAIN_ID" '
      (.state == "draining") and (.drain_id == $drain_id)
    ' >/dev/null || exit 1

    curl -fsS -X POST "${VERIFIED_ORIGIN}/api/v2/cutover/drain/exit" \
      -H "x-symmetry-protocol-version: 2.1.0" \
      -H "origin: ${VERIFIED_ORIGIN}" \
      -H "x-symmetry-csrf: ${CSRF_TOKEN}" \
      -b "__Host-sym_sess=${SESSION_COOKIE}" \
      -H "content-type: application/json" \
      -d "{\"drain_id\":\"${DRAIN_ID}\"}" >/dev/null || exit 1

    printf '%s\n' "ROLLOUT_VERIFIED_AND_DRAIN_EXITED"
  )
  ```

  An absent/unresolved `KUBE_CONTEXT`, a failed `helm` or `kubectl` command (even after partial
  JSON output), a Deployment or Service selector mismatch, a `CONTROL_ORIGIN` mismatch against the
  verified Deployment's `SYMMETRY_PUBLIC_ORIGIN`/`PHX_HOST`, a `DRAIN_ID` mismatch on the target
  Control endpoint, a missing Deployment/Service, zero observed ready envelope replicas, an
  empty/unknown/mismatched `imageID` digest, or any remaining bridge or terminating control Pod
  fails closed (`exit != 0`) and never calls `POST /api/v2/cutover/drain/exit`.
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
