# Go execution daemon

Follow the root contract, [design decisions](../docs/design/README.md),
[daemon harness and automation](../docs/design/daemon-harness-and-automation.md), and
[quality gates](../docs/design/quality.md).

- `symmetryd` supervises local coding-agent CLIs, syncs team harness bundles, and streams scrubbed
  events. It is never an LLM agent runtime. v2 retires exact executable SHA-256 promotion gates:
  probes report an honest Capability Matrix and `--help`/semver is discovery, not proof.
- `internal/state` is a single-writer SQLite WAL store at
  `$XDG_STATE_HOME/symmetry/v2/state.db` (or the configured path). Journal launch intent before
  launch; persist enrollment, outbox effects, stop receipts, and cursors before acknowledging.
  Do not reintroduce temp-file JSON journals or rename-based locking.
- Enrollment is Entra Device Code Flow redeeming only a delegated v2 API access token with the
  exact client-ID audience, `azp`, and `Instance.Enroll` scope. Store the durable `instance_token`;
  never authenticate restart recovery with an in-memory `run_token`.
- Propagate context cancellation through blocking IO. Every goroutine has an owner and exit path.
  Drain/close pipes, wait for the child, and bound shutdown; never leave an unowned process.
- Process-tree termination uses Windows Job Objects and Unix process groups (`internal/proc`).
  Preserve `WaitStopped` proof before releasing a physical worktree claim.
- `internal/contracts` embeds the canonical generated v2 schemas (`contracts/generated/schemas/`
  compiled from `contracts/spec/*.tsp` in Goal `0024`, replacing `contracts/v2/`) synced by
  `pnpm contracts:generate`. Keep the copies byte-identical, enable Draft 2020-12 format
  assertions (`jsonschema/v6` `AssertFormat()`), and scan raw JSON before decoding.
- Decode external data at the boundary. Unknown control fields fail closed. A native session,
  worktree, and model are different identities.

From `daemon/`: `gofmt` on changed files, `go vet ./...`, `go test ./...`, and
`go test -race ./...` for concurrency or execution changes.
