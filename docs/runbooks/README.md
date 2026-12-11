# Runbooks

Operator procedures and opt-in verification recipes for the delivered Symmetry v2
system. A runbook states what to run on the current tree, what the result means, and
what it does not prove. When a runbook disagrees with the code, the code is the current
behavior: do not follow the stale line, and do not work around the conflict silently —
record the exact conflict and the smallest correction the runbook needs (root
`AGENTS.md`, *Non-negotiable boundaries*) and fix or delete the stale instruction.

These documents are not contracts. The wire contract is `contracts/v2/`, the fixed
architecture is [`../design/README.md`](../design/README.md), goal contracts are
[`../goals/`](../goals/README.md), dated evidence records are
[`../evidence/`](../evidence/), and the required checks live under *Risk Routing* in
[`../design/quality.md`](../design/quality.md).

## Operate

- [Production deployment](deployment.md) — Entra App Registration, TLS edge,
  `compose.production.yaml`, migration, health checks, upgrades and Cloak key rotation.
- [symmetryd onboarding](symmetryd-onboarding.md) — release archive verification,
  install, enroll, serve, recovery and troubleshooting.

## Verify

- `bun run .harness/check.ts --group containers` — builds the production control and daemon
  images (or boots `SYMMETRY_CONTROL_IMAGE` / `SYMMETRY_DAEMON_IMAGE` with
  `SYMMETRY_SMOKE_SKIP_BUILD=1`), migrates a fresh PostgreSQL 18 database, and asserts
  `/healthz`, the `/portal` shell with its JavaScript/CSS asset MIME types, the
  `410 protocol_retired` surface and the production auth-surface assertions.
- [`../design/quality.md`](../design/quality.md) — required checks per risk surface.

## History

The v1 operator runbooks (control plane/daemon, portal, connections, chat and
supervisory control, process stop, OpenCode peer ownership, and the goal session-receipt
E2E) were moved verbatim to
[`../v1-runbooks/`](../v1-runbooks/README.md) when v2 retired the v1 protocol, the React
portal and the server-side provider broker. They are provenance records, not current
instructions. A retired protocol record remains at
[`../protocol-v1.md`](../protocol-v1.md).
