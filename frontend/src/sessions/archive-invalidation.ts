/**
 * Shared route-lifetime invalidation owner for `/portal/sessions` and `/portal/archive/:sessionId` (P1-04).
 *
 * `@solidjs/router` mounts distinct `SessionsPage` component roots for `/sessions` and
 * `/archive/:sessionId`, disposing the previous root on route transitions. Keeping the
 * quarantine epoch, redacted revision/turn sets, and subscriber notifications at module
 * scope guarantees that a quarantine receipt arriving AFTER the user navigated Back still
 * evicts stale notes, proposals, turns, and cached/in-flight revision histories on the
 * newly mounted route root and triggers a fresh readback.
 */

export interface QuarantineCommitEvent {
  readonly epoch: number;
  readonly redactedRevisions: ReadonlySet<string>;
  readonly quarantinedTurnIds: ReadonlySet<string>;
}

type QuarantineListener = (event: QuarantineCommitEvent) => void;

let archiveReadEpoch = 0;
const redactedRevisions = new Set<string>();
const quarantinedTurnIds = new Set<string>();
const listeners = new Set<QuarantineListener>();

export function currentArchiveReadEpoch(): number {
  return archiveReadEpoch;
}

export function currentRedactedRevisionIds(): ReadonlySet<string> {
  return new Set(redactedRevisions);
}

export function currentQuarantinedTurnIds(): ReadonlySet<string> {
  return new Set(quarantinedTurnIds);
}

/**
 * Records an authoritative quarantine receipt, bumps the global `archiveReadEpoch`,
 * merges all `redacted_revisions` + `turn_ids`, and synchronously notifies every
 * mounted archive/memory route instance.
 */
export function notifyQuarantineCommitted(
  newRedactedRevisions: Iterable<string>,
  newQuarantinedTurnIds: Iterable<string>,
): QuarantineCommitEvent {
  archiveReadEpoch += 1;
  for (const id of newRedactedRevisions) {
    if (typeof id === "string" && id !== "") redactedRevisions.add(id);
  }
  for (const id of newQuarantinedTurnIds) {
    if (typeof id === "string" && id !== "") quarantinedTurnIds.add(id);
  }
  const event: QuarantineCommitEvent = {
    epoch: archiveReadEpoch,
    redactedRevisions: new Set(redactedRevisions),
    quarantinedTurnIds: new Set(quarantinedTurnIds),
  };
  const snapshot = Array.from(listeners);
  for (const listener of snapshot) {
    listener(event);
  }
  return event;
}

export function subscribeQuarantineCommitted(listener: QuarantineListener): () => void {
  listeners.add(listener);
  return () => {
    listeners.delete(listener);
  };
}

/** Test-only reset for isolated test runs. */
export function resetArchiveInvalidationBusForTests(): void {
  archiveReadEpoch = 0;
  redactedRevisions.clear();
  quarantinedTurnIds.clear();
  listeners.clear();
}
