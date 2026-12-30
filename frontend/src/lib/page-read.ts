import { createSignal, onSettled } from "solid-js";
import type { ApiResult } from "./api.ts";
import { createLatest } from "./latest.ts";

/**
 * The state of a page backed by one read: loads on mount, `reload` supersedes any read in flight,
 * and unmount cancels it. A failed reload keeps the last data next to its error.
 */
export function createPageRead<T extends object>(context: string, read: (signal: AbortSignal) => Promise<ApiResult<T>>) {
  const [data, setData] = createSignal<T | null>(null);
  const [loading, setLoading] = createSignal(true);
  const [error, setError] = createSignal<string | null>(null);
  const latest = createLatest();

  const reload = (): void => {
    setLoading(true);
    setError(null);
    void latest.run(context, read, (res) => {
      setLoading(false);
      if (res.ok) setData(() => res.data);
      else setError(res.message);
    });
  };

  onSettled(() => {
    reload();
    return () => latest.cancel();
  });

  return { data, loading, error, reload };
}
