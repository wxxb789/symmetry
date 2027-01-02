# Goal 0051 — Project Context: PROJECT.md and Layered Memory

Status: proposed (not started)
Cycle Budget: delivered as the slices below, each at most 24h and one PR, all tiers together

**Prerequisite:** [ADR-0008](../adr/0008-project-context-and-memory.md) accepted (2027-01-03).
It runs in parallel with [0050](0050-decouple-gdd-and-plugins.md); the two touch different code.
**Core Design:** ADR-0008 C1–C7.

## Purpose and scope

Give every agent session the project's brief and memory at the moment it starts, from one
transactional store that the whole team shares.

Slices, in order:

1. **0051a — projects and repositories can be created.**
   - TypeSpec operations, Control transitions and portal forms to create, rename and archive a
     project and to register a repository (provider, full name, Azure organization and project).
   - The e2e stack creates its project through the API instead of SQL.
2. **0051b — `PROJECT.md`.**
   - `project_brief_revisions` with compare-and-set writes and a 16 KB cap.
   - Portal editing with revision history and restore.
3. **0051c — layered memory and the `MEMORY.md` render.**
   - Team and project layers on memory notes, with project-overrides-team by slug.
   - The rendered index (C3) and expiry.
   - `symmetry_remember`, which appends an active, attributed note (C4).
   - The memory maintainer (C7) as Team Dreaming's scheduled Consolidate and Prune pass.
4. **0051d — delivery frozen per native session.**
   - Record the context snapshot on a Run that starts a new native session, and reuse it on
     resume.
   - Materialize the files and pass them through each launchable adapter's native mechanism.

Out of scope:

- the project Overview page and condition wakeups (later proposals);
- any project-level assistant (a plugin, if ever);
- adapters that cannot launch today.

## Done when

1. An operator can create a project and register a repository through the API and the portal
   on a fresh PostgreSQL 18 database, and the e2e journeys run without SQL seeding.
2. `PROJECT.md` tests on PostgreSQL 18 prove:
   - compare-and-set refuses a stale revision and changes nothing;
   - the 16 KB cap is enforced;
   - restore creates a new revision;
   - every revision records its author.
3. Memory tests prove:
   - a project note overrides a team note with the same slug in the render;
   - quarantined, archived and expired notes never appear;
   - the render is deterministic, with a stable digest for the same state, and stays within 200
     lines and 16 KB;
   - a `symmetry_remember` note is active at once and records its Run and turn;
   - the maintainer merges a duplicate and expires a stale note as new revisions that keep the
     old ones, never changes a pinned note, and runs no model when nothing changed;
   - one committed change is visible to the next render from another connection.
4. Delivery tests with a contract-validating fake Control and real processes prove:
   - a new native session receives the current `PROJECT.md` and `MEMORY.md` through its
     adapter's native mechanism;
   - a resumed session receives byte-identical files with the recorded digests, even after a
     colleague edits both in between;
   - the next new session receives the new state.

   These are proven for Claude Code, Codex and Copilot.
5. Each guarded mutation is recorded in the PR and fails its named test:
   - refresh on resume;
   - skip the cap;
   - drop the layer override;
   - let the maintainer edit a pinned note.
6. `contracts/protocol.md` lists the new operations, and the protocol version is bumped.
7. On the exact final head of each slice:
   - `bun run .harness/check.ts` groups control, daemon, contracts, frontend and hygiene exit `0`;
   - the daemon race tests pass in a Linux container.

Stop and report if an owner input is missing, if a fixed decision outside ADR-0008 must change,
or if a slice reaches 24h.
