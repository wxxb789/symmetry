import { describe, expect, it } from "vitest";
import { page } from "vitest/browser";
import { requestVoid } from "../lib/api.ts";
import { json, stubFetch, type Route } from "../test-support/http.ts";
import { authSession } from "../test-support/portal.ts";
import { renderAtRoute } from "../test-support/render.tsx";
import { SessionGate } from "./session.tsx";

const RETURN = "/portal/projects?view=board&q=lock";
const revalidation = (): Response => json({ error: "group_revalidation_required" }, 403);

function mount(session: Route) {
  stubFetch({ "GET /portal/api/session": session, "POST /portal/api/later": revalidation });
  return renderAtRoute(RETURN, () => null, {
    routes: [
      { path: "/login", component: () => <p>login page</p> },
      { path: "/projects", component: () => <SessionGate>{() => <p>signed-in surface</p>}</SessionGate> },
    ],
  });
}

const redirected = `/portal/login?return_to=${encodeURIComponent(RETURN)}`;

describe("group revalidation", () => {
  it.each([
    { from: "the session's flag", session: authSession({ group_revalidation_required: true }) },
    { from: "a 403 while loading the session", session: revalidation },
  ])("redirects to sign-in with the return path on $from", async ({ session }) => {
    const view = mount(session);
    await expect.element(page.getByText("login page")).toBeVisible();
    expect(view.location()).toBe(redirected);
  });

  it("stays mounted while not required, and redirects on a 403 from a later API call", async () => {
    const view = mount(authSession({ group_revalidation_required: false }));
    await expect.element(page.getByText("signed-in surface")).toBeVisible();
    expect(view.location()).toBe(RETURN);
    await requestVoid("/portal/api/later");
    await expect.element(page.getByText("login page")).toBeVisible();
    expect(view.location()).toBe(redirected);
  });
});
