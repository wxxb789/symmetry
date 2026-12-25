# Goal 0048c — Forfeit Occupancy on a Revoked or Lost Instance

Status: provisional — revalidate before activation
Cycle Budget: 4-8h (max 24h full cycle)

**Prerequisite:** [0048b](0048b-renew-and-expire-runs.md) accepted.
**Core Design:** [D3/D4](../adr/0005-control-daemon-execution-lifecycle.md) and `contracts/protocol.md` Forfeit transition.

## Purpose and scope

Authorized operator loss/revoke can settle an instance's remaining Runs and relinquish its
unstopped writers' occupancy without fabricating physical evidence. Use existing authorized
instance custody and revocation fences, with idempotency bound to the instance and revoke epoch.
Write an immutable administrative stop for each affected writer and End as forfeited if not already
ended; preserve existing terminal receipts and real stops. Timeout, normal lease expiry or heartbeat
divergence are not authority to forfeit. No switch seeding based on a forfeiture or new role model.
This independent operator path does not require the wire cutover or derived pause projection.

## Done when

- Authorized instance loss/revoke leaves no live affected Runs and no unaccounted writer occupancy;
  the existing Task binding is not silently changed. Affected unended Requests settle without
  requeue. Replaying the same command, or a race with an already-ended Run (including Expire),
  yields one administrative fact and never overwrites a real stop or terminal. Other instances and
  any successor occupancy are unchanged. Old scoped credentials cannot resume authority.
- Must-fail (P-C2/P-K residual-occupancy class, extended to instance loss): fall back to expiry
  without administrative Stop and the stuck-occupancy assertion fails. Treat forfeiture as
  `WaitStopped`, allow an unauthorized/active instance to be forfeited without a loss declaration,
  or overwrite an already committed terminal: switch/fence/replay assertions reject each regression.
- `bun run .harness/check.ts --group control --json` exits `0` on exact head; retain structured
  authority/readback evidence. Stop if safe recovery cannot fit existing authority, on a missing
  owner input, or at 24h active; report external wait separately.
