# No compatibility guarantees before 1.0

**Accepted:** 2026-12-30, owner decision.

Until Symmetry 1.0, nothing about its schema, features, prototype, wire protocol, or API behaviour is guaranteed. Code moves forward in one step: there are no backward-compatibility paths, legacy aliases, retired-endpoint shims, data backfills, or schema upgrade chains.

- **PostgreSQL:** the schema is one baseline migration that describes the current tables. A schema change edits that baseline. Developers and test environments drop the database and run setup again. Old databases are not upgraded.
- **Daemon `state.db`:** the store creates the current schema. If it finds a schema it does not know, it fails closed with an actionable message telling the operator to delete the state directory. It never migrates old files, renames legacy tables, or imports retired databases.
- **Wire protocol:** TypeSpec remains the single source of truth ([ADR-0001](0001-typespec-protocol-seam.md)). A contract may change whenever that simplifies the system. Control, daemon and frontend change together in the same commit, and the old shape is deleted rather than kept as `legacy`. Retired routes get no special handling, so they fall through to the ordinary not-found behaviour.
- **Unchanged:** within the current version, fences, idempotency, transaction boundaries, credential locality, and append-only evidence still hold.

## Consequences

- Compatibility code is deleted when found. Examples include the `run_stops_legacy` reads, the `legacy_replay` branches, `collector.db` import, state.db enrollment and harness-kind rewrites, `/api/v1` retirement handling, and "backwards-compatible alias" functions.
- Restating a design decision for compatibility reasons alone is not a reason to keep code.
- This ADR is revisited at 1.0, when a versioning and migration policy replaces it.
