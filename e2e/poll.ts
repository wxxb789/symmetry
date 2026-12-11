export function sleep(milliseconds: number): Promise<void> {
  const { promise, resolve } = Promise.withResolvers<void>();
  setTimeout(resolve, milliseconds);
  return promise;
}

export interface PollOptions<T> {
  readonly what: string;
  readonly timeoutMs: number;
  readonly intervalMs?: number;
  /** Returns the settled value, or null while the condition is still pending. Throwing retries. */
  readonly probe: () => Promise<T | null>;
}

/** Polls an asynchronous condition until it settles, keeping the last probe error in the timeout. */
export async function pollUntil<T>(options: PollOptions<T>): Promise<T> {
  const interval = options.intervalMs ?? 150;
  const deadline = Date.now() + options.timeoutMs;
  let lastError: unknown = null;
  for (;;) {
    try {
      const value = await options.probe();
      if (value !== null) return value;
      lastError = null;
    } catch (error) {
      lastError = error;
    }
    if (Date.now() >= deadline) {
      const detail = lastError === null ? "" : `: ${lastError instanceof Error ? lastError.message : String(lastError)}`;
      throw new Error(`timed out after ${String(options.timeoutMs)}ms waiting for ${options.what}${detail}`);
    }
    await sleep(interval);
  }
}
