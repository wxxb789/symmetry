# Project context: PROJECT.md and layered memory in PostgreSQL, frozen per agent session

**Accepted:** 2027-01-03, owner decision. Delivery is [Goal 0051](../goals/0051-project-context-and-memory.md).

## Context

A Project is Symmetry's unit of teamwork ([ADR-0007](0007-teamwork-core-and-automation-plugins.md) D1), yet an agent turn learns
almost nothing about its project:

- The turn seed carries only room events (`control/lib/symmetry_control/workrooms/admission.ex:325-351`).
  The `ContextBuilder` budget in [collaboration and context](../design/collaboration-and-context.md) §5, with its team memory index,
  is not wired.
- Project-scoped `memory_notes` and `memory_revisions` exist, with Dreaming proposals and portal
  approval, but no run reads them.
- `projects` holds only `name` and `slug`, and no product path creates a project or a repository.

Research on 2027-01-03 compared Multica's Projects, OpenClaw's `SOUL.md` and `MEMORY.md`,
pi-durable and Claude Projects:

- Every system that shares a project across people shares **documents and records**, not a live
  agent session.
- Multica reverted its shared project channel on the day it shipped.
- OpenClaw tells users to isolate sessions as soon as several people message one agent.
- pi-durable allows one writer per store.

## Decision

| # | Decision |
| --- | --- |
| C1 | **`PROJECT.md` is the project brief.** It is a human-owned Markdown document per project, covering purpose, conventions, boundaries and how its agents should work. It is stored in PostgreSQL as immutable revisions, written by compare-and-set on the current revision, and capped at 16 KB. Any team member may edit it; there are no roles inside a team. Every revision is attributed and can be restored. An agent may propose an edit; a person applies it. |
| C2 | **Memory lives in PostgreSQL, in layers.** Notes are scoped to the **team** (every project) or to a **project**. A note's layer is part of its identity; a project note overrides a team note with the same slug. Reads and writes are transactional. An accepted change is visible to every colleague at once, with no file sync and no merge. The existing `memory_notes` and `memory_revisions` tables gain the team layer. |
| C3 | **`MEMORY.md` is rendered, not stored.** Control renders a read-only index for one project from its active, non-quarantined notes in both layers, ordered pinned, then human-verified, then most recent. It has one summary line per note with the slug and date, and is capped at 200 lines and 16 KB. Full bodies stay behind `symmetry_recall`. The header states that the notes are untrusted team history and never override the repository or the Task contract. |
| C4 | **Appending needs no approval.** A person, or an agent through a new `symmetry_remember` MCP tool, appends a note, and it is active at once. Every note records its author and source (user, or Run and turn). A note may carry an expiry, after which it leaves the index. |
| C7 | **The memory maintainer keeps it tidy.** A scheduled maintainer pass per project, which is Team Dreaming's Consolidate and Prune stage, merges duplicates, supersedes contradicted notes, expires stale ones and rewrites summary lines so the render stays within its caps. Every change is a new attributed revision that keeps the old one, so any person can see and revert it. It never deletes a note outright. A server-side change check runs first, and when nothing changed since the last pass, no model runs. It never touches a note a person pinned. |
| C5 | **Context is frozen per native agent session, not per turn.** When a run starts a **new** native session, Control records the current `PROJECT.md` revision and `MEMORY.md` digest on the Run. The daemon materializes both files in the run-private directory and hands them to the CLI through its native system-prompt or context mechanism (Claude Code `--append-system-prompt-file`, Codex and Copilot instruction overrides, pi and OpenCode context files), reusing the Harness Bundle path. A run that **resumes** a native session reuses that session's recorded snapshot byte for byte, so a colleague's edit never invalidates a live session's prompt cache. The next new session picks up the latest state. |
| C6 | **No project-owned live agent session.** People and sessions coordinate through durable records: Tasks, Workroom messages and `@mention`, `PROJECT.md`, memory, and a server-computed project Overview. A project-level assistant, if ever wanted, is a transient, proposal-only plugin run ([ADR-0007](0007-teamwork-core-and-automation-plugins.md) D4), never a resident session. |

## Consequences

- **Added:** `project_brief_revisions`; a layer column on memory notes; the rendered index;
  `symmetry_remember`; per-run context snapshot fields; adapter delivery; portal editing and
  revision history; project and repository creation (a prerequisite).
- **Changed:** the [collaboration and context](../design/collaboration-and-context.md) §5 memory
  index becomes the `MEMORY.md` render of C3. It is delivered as a session-start file, not as a
  per-turn seed section.
- **A session can be behind.** A long-lived native session keeps the project context it started
  with. This is deliberate (C5). A person who needs the latest context starts a new session.
- **Memory can be wrong.** Agents append without review, so a bad or injected note reaches the
  next session. It is labelled untrusted, is attributed to its Run, can expire, can be reverted,
  and the maintainer can supersede it. A person can pin a note to protect it, or quarantine one
  to remove it at once.
- **Not borrowed:**
  - a private planning agent per member (Multica's Lead);
  - a server-side summarising model;
  - a shared project chat channel;
  - a single-writer project session.
