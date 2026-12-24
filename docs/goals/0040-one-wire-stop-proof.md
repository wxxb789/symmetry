# Goal 0040 (M5) — One StopProof on the Wire

Status: provisional — refine before activation

**Prerequisite:** [M4](0039-immutable-run-stops.md) accepted and the next planned wire bump authorized. No new wire cutover is authorized by this file.

## Done when

- `git grep -nE '^\s*model \w*StopProof' -- contracts/spec` returns exactly one declaration. All release, switch receipt, switch completion, and room event references use it; every field is required (`wait_stopped`, `os_mechanism`, `run_id`, `claim_id`, `generation`, `runtime_epoch`, `owner_session_id`, `launch_id`, `receipt_id`). Receipt identity is generated once as UUIDv7. The grep for synthetic `(session|launch|rcpt)-` concatenation identifies no stop-identity defaults in Control or daemon.
- Must-fail: the same fixture minus `receipt_id` is rejected by Elixir, Go, and Bun/TypeScript validators; the otherwise identical full fixture is accepted. Judge typed validator outcomes and gate exit statuses. The `contracts`, `control`, and `daemon` groups exit `0` on the exact revision.
