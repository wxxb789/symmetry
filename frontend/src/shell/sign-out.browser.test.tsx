import { describe, expect, it, vi } from "vitest";
import { page, userEvent } from "vitest/browser";
import type { ApiResult } from "../lib/api.ts";
import { renderAtRoute } from "../test-support/render.tsx";
import { USER } from "../test-support/wire.ts";
import { AppShell } from "./app-shell.tsx";

const FAILED: ApiResult<void> = { ok: false, error: { kind: "network" } };

function mount(displayName = USER.display_name) {
  let answer = Promise.withResolvers<ApiResult<void>>();
  const onLogout = vi.fn(() => (answer = Promise.withResolvers<ApiResult<void>>()).promise);
  renderAtRoute("/portal/inbox", () => <AppShell user={{ ...USER, display_name: displayName }} onLogout={onLogout} />);
  return { onLogout, settle: (result: ApiResult<void>) => answer.resolve(result) };
}

const openAccount = () => page.getByRole("button", { name: /account menu/i }).click();
const railSignOut = () => page.getByRole("button", { name: "Sign out", exact: true });
const paletteSignOut = async (): Promise<void> => {
  await userEvent.keyboard("{Control>}k{/Control}");
  await page.getByRole("option", { name: "Sign out" }).click();
  await expect.poll(() => document.querySelector('[role="dialog"]')).toBeNull();
};

describe("sign-out", () => {
  it.each(["rail", "palette"] as const)("runs once at a time when started from the %s, re-enabling after a failure", async (source) => {
    const { onLogout, settle } = mount();
    if (source === "rail") {
      await openAccount();
      await railSignOut().click();
    } else await paletteSignOut();
    await openAccount();
    await expect.element(railSignOut()).toBeDisabled();
    await userEvent.keyboard("{Escape}");
    await paletteSignOut();
    expect(onLogout).toHaveBeenCalledTimes(1);

    settle(FAILED);
    await expect.element(page.getByRole("alert")).toMatchTextContent("Control is unreachable.");
    await openAccount();
    await expect.element(railSignOut()).toBeEnabled();
  });

  it("stays disabled after success", async () => {
    const { settle } = mount();
    await openAccount();
    await railSignOut().click();
    settle({ ok: true, data: undefined });
    await openAccount();
    await expect.element(railSignOut()).toBeDisabled();
  });

  it("shows an accessible, dismissible failure alert with the rail collapsed", async () => {
    const { settle } = mount();
    await page.getByRole("button", { name: "Collapse navigation rail" }).click();
    await openAccount();
    await railSignOut().click();
    settle(FAILED);
    await expect.element(page.getByRole("alert")).toBeVisible();
    await page.getByRole("button", { name: "Dismiss sign-out error" }).click();
    expect(page.getByRole("alert").query()).toBeNull();
  });
});

it("shows a normal full display name untruncated in the expanded rail", async () => {
  mount("Alexandra Chen");
  await expect.element(page.getByRole("complementary", { name: "Primary navigation" })).toHaveStyle({ width: "224px" });
  const name = page.getByRole("button", { name: /account menu/i }).getByText("Alexandra Chen").element() as HTMLElement;
  expect(name.scrollWidth).toBeLessThanOrEqual(name.clientWidth);
});
