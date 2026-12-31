/**
 * Latest-wins reads: one slot per view that a newer read supersedes. Starting a read aborts the
 * previous one, and only the current read ever settles, so stale responses cannot reach the page.
 */
import type { ApiResult } from "./api.ts";
import { formatApiError } from "./portal-api.ts";

export type Settled<T> = { readonly ok: true; readonly data: T } | { readonly ok: false; readonly message: string };

export interface Latest {
  /**
   * Supersedes the slot's previous read and starts `read`. `settle` runs in the same tick as the
   * currency check, and not at all when the read was superseded or cancelled; `context` prefixes the
   * failure message. The promise resolves after the read finishes either way.
   */
  run<T>(context: string, read: (signal: AbortSignal) => Promise<ApiResult<T>>, settle: (result: Settled<T>) => void): Promise<void>;
  /** Supersedes the in-flight read without starting another. */
  cancel(): void;
}

/**
 * `stamp` names an external generation (such as a redaction epoch): a response also goes stale when
 * the stamp differs from its value at the start of the read.
 */
export function createLatest(stamp: () => unknown = () => null): Latest {
  let current: AbortController | null = null;
  return {
    async run(context, read, settle) {
      current?.abort();
      const controller = new AbortController();
      current = controller;
      const startedStamp = stamp();
      const result = await read(controller.signal);
      if (controller.signal.aborted || stamp() !== startedStamp) return;
      settle(result.ok ? result : { ok: false, message: formatApiError(result.error, context) });
    },
    cancel() {
      current?.abort();
    },
  };
}
