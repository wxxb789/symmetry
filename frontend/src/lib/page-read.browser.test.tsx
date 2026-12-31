import { render } from "@solidjs/testing-library";
import { flush } from "solid-js";
import { describe, expect, it } from "vitest";
import type { ApiResult } from "./api.ts";
import { createPageRead } from "./page-read.ts";

type Page = { readonly name: string };

/** Mounts a page over reads the test answers by hand. */
function mountPage() {
  const reads: { readonly signal: AbortSignal; readonly reply: (result: ApiResult<Page>) => Promise<void> }[] = [];
  let page!: ReturnType<typeof createPageRead<Page>>;
  const view = render(() => {
    page = createPageRead<Page>("Load page", (signal) => {
      const held = Promise.withResolvers<ApiResult<Page>>();
      reads.push({
        signal,
        reply: async (result) => {
          held.resolve(result);
          await held.promise;
          await Promise.resolve();
          flush();
        },
      });
      return held.promise;
    });
    return <div />;
  });
  flush();
  const state = () => ({ data: page.data()?.name ?? null, loading: page.loading(), error: page.error() });
  const reload = () => {
    page.reload();
    flush();
  };
  return { reads, state, reload, unmount: view.unmount };
}

const loaded = (name: string): ApiResult<Page> => ({ ok: true, data: { name } });

describe("createPageRead", () => {
  it("loads on mount and keeps the last data next to a reload error", async () => {
    const { reads, state, reload } = mountPage();
    expect(state()).toEqual({ data: null, loading: true, error: null });
    await reads[0]?.reply(loaded("first"));
    expect(state()).toEqual({ data: "first", loading: false, error: null });

    reload();
    await reads[1]?.reply({ ok: false, error: { kind: "network" } });
    expect(state()).toEqual({ data: "first", loading: false, error: "Control is unreachable." });
  });

  it("applies only the latest reload", async () => {
    const { reads, state, reload } = mountPage();
    reload();
    await reads[1]?.reply(loaded("newer"));
    await reads[0]?.reply(loaded("older"));
    expect(state()).toEqual({ data: "newer", loading: false, error: null });
  });

  it("cancels the read in flight on unmount", async () => {
    const { reads, state, unmount } = mountPage();
    unmount();
    expect(reads[0]?.signal.aborted).toBe(true);
    await reads[0]?.reply(loaded("late"));
    expect(state().data).toBeNull();
  });
});
