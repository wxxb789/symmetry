import { expect, it } from "vitest";
import { page } from "vitest/browser";
import { stubFetch } from "../test-support/http.ts";
import { inbox } from "../test-support/portal.ts";
import { renderAtRoute } from "../test-support/render.tsx";
import InboxPage from "./inbox-page.tsx";

it("renders the member's inbox items as links", async () => {
  stubFetch({
    "GET /portal/api/inbox": inbox([
      { id: "i1", kind: "thread_reply", title: "Alice replied", detail: "about the lock", href: "/portal/workrooms/w1", workroom_id: null, severity: "info", occurred_at: null },
    ]),
  });
  renderAtRoute("/portal/inbox", () => <InboxPage />);
  await expect.element(page.getByRole("link", { name: /Alice replied/ })).toHaveAttribute("href", "/portal/workrooms/w1");
});
