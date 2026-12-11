# Archived v1 runbooks

These documents are **historical v1 operator records**, moved verbatim from
`docs/runbooks/` when Symmetry v2 retired the v1 wire protocol, React portal,
`browser/` Playwright suite, dual-UID containment stack, native harness packages and
server-side provider broker. They are retained for provenance only.

Contents: control plane/daemon operations, portal, connections, chat and supervisory
control, daemon process stop, OpenCode peer ownership, and goal session-receipt recovery.

They do **not** describe the current tree:

- The binding wire contract is `contracts/v2/`, not
  [`../protocol-v1.md`](../protocol-v1.md).
- `/api/v1/*` answers `410 protocol_retired`; use `/api/v2/*`.
- The portal is Solid 2.0, built from `frontend/`.

Some relative links inside these archived records point at files that v2 deleted
(`../design/harness.md`, `../design/frontend.md`, `../../browser/README.md`). They are
left as written because these are dated records, not current instructions.

Current operations live in [`../runbooks/`](../runbooks/README.md).
