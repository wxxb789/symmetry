# Elixir / Phoenix control plane

Follow the root contract, [design decisions](../docs/design/README.md),
[auth and architecture](../docs/design/architecture-and-auth.md), and
[quality gates](../docs/design/quality.md).

- Keep public contexts thin and stable. `Accounts` owns Entra verification, browser login
  transactions, sessions, instances, recall tokens, and use-time credential checks.
  Later goals add `Projects`, `Tasks`, `Workrooms`, `Orchestration`, `Archive`, `Memory`, and
  `Harnesses`; do not create generic service/repository wrappers ahead of those consumers.
- PostgreSQL rows and constraints own invariants. `lock_version`, lease fences, unique partial
  indexes, and check constraints are the authority; process memory is never durable truth.
- Never call a provider, model, or harness inside an open database transaction. Commit state and
  durable wakeups together; publish notifications after commit.
- The v2 wire contracts (`contracts/spec/*.tsp` compiling to Draft 2020-12, validated by `jsv`
  with format assertions) plus
  `SymmetryControl.Contracts.RawJson` are the wire boundary. Scan raw bytes before decoding:
  duplicate members, invalid UTF-8, and unsafe integers are `400 malformed_wire_json`. Never add
  a lenient decoder path.
- Authentication is zero-secret Entra: browser-bound PKCE login transactions and delegated
  `Instance.Enroll` device tokens. The two token classes are not interchangeable. Dev-only login
  modules compile under `MIX_ENV in [:dev, :test]` only; production builds must not contain them.
- Use Ecto changesets and named database constraints. Never create atoms from untrusted input.
  Use tagged results for expected failures; never rescue arbitrary exceptions into success.
- Use `Req` for outbound HTTP with `redirect: false` on credential-bearing calls. `joken_jwks`
  owns JWKS polling; do not add a second poller. `cloak_ecto` owns team-secret encryption with the
  ordered `[primary, ...retired]` key ring.
- Extend `/api/v2/*` and the `/socket` channels.
- No compatibility before 1.0 ([ADR 0006](../docs/adr/0006-pre-1-0-no-compatibility.md)): a schema
  change edits the baseline in `priv/repo/migrations/` and needs `mix ecto.reset`; delete old
  shapes instead of tolerating them.

From `control/`: `mix format --check-formatted`, `mix compile --warnings-as-errors`,
`mix test` against PostgreSQL 18, and `MIX_ENV=prod mix compile --warnings-as-errors` when
compile-time auth surfaces change.
