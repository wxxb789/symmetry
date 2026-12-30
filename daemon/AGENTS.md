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
  Do not reintroduce temp-file JSON journals or rename-based locking. There are no schema
  migrations (ADR 0006): bump `schemaVersion` with any table change; another version fails closed.
- `internal/outbox` owns every receipt row: journal, immediate send, sequence-ordered drain
  (`recover` and the serve tick), settlement and ack. Add a receipt as a kind rule there; do not
  call the store's outbox methods from `cmd`.
- `internal/execution` owns the Supervised Run lifecycle (ADR 0005): admission, lease renewal,
  Stop Proof, evidence, Writer Lock release, the single terminal or `NoLaunchStop`, and their
  replay. Every writer stop, interactive or GDD, owes Diff evidence. A Run's one process tree
  (writer, turn, review or gate command) is launched through `Run.Supervise`; a stage's git and
  provider plumbing goes straight to `internal/supervise`. Commands supply what to launch and what
  success means; they do not call the store's admission or stop methods, or send terminals, from
  `cmd`.
- Enrollment is Entra Device Code Flow redeeming only a delegated v2 API access token with the
  exact client-ID audience, `azp`, and `Instance.Enroll` scope. Store the durable `instance_token`;
  never authenticate restart recovery with an in-memory `run_token`.
- `internal/harness` owns everything per-CLI. A turn command becomes a process only through
  `registry.Default().Plan` (PATH trust, read-only enforcement, seed binding, stream decoding);
  do not resolve harness binaries or branch on a CLI in `cmd`. Harness code never starts a turn
  process: `internal/supervise` is the only process-tree path.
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
