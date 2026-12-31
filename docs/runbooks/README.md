# Runbooks

Operator procedures and opt-in verification recipes for the delivered Symmetry v2
system. A runbook states what to run on the current tree, what the result means, and
what it does not prove. When a runbook disagrees with the code, the code is the current
behavior: do not follow the stale line, and do not work around the conflict silently —
record the exact conflict and the smallest correction the runbook needs (root
`AGENTS.md`, *Non-negotiable boundaries*) and fix or delete the stale instruction.

These documents are not contracts. The wire contract is `contracts/spec/*.tsp`, the fixed
architecture is [`../design/README.md`](../design/README.md), goal contracts are
[`../goals/`](../goals/README.md), dated evidence records are
[`../evidence/`](../evidence/), and the required checks live under *Risk Routing* in
[`../design/quality.md`](../design/quality.md).

## Operate

- [Production deployment](deployment.md) — Entra App Registration, TLS edge,
  `compose.production.yaml`, migration, health checks, new releases and Cloak key rotation.
- [Kubernetes (Helm)](kubernetes.md) — AKS, EKS, GKE and ACK installs, external Secrets,
  migration Job, probes, clustering, and Traefik/BYO Ingress.
- [symmetryd onboarding](symmetryd-onboarding.md) — release archive verification,
  install, enroll, serve, recovery and troubleshooting.

## Verify

- `bun run .harness/check.ts --group containers` — resolves the solo, bundled-PG and
  external-PG Compose modes, builds the production control, daemon and `symmetry-solo`
  images (or boots `SYMMETRY_CONTROL_IMAGE` / `SYMMETRY_DAEMON_IMAGE` with
  `SYMMETRY_SMOKE_SKIP_BUILD=1`), runs the solo supervisor Go tests, the solo lifecycle
  smoke (one volume, `/healthz` version from `control/mix.exs`, `/portal` asset MIME types,
  loopback-only PostgreSQL, restart/recreate persistence and
  fail-closed crash exits), migrates a fresh PostgreSQL 18 database, and asserts the
  production auth surface.
- [`../design/quality.md`](../design/quality.md) — required checks per risk surface.
