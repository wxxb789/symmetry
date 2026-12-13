import type { JSX } from "@solidjs/web";
import { createRouter, memoryHistory } from "@solidjs/router";
import { AppShell } from "../shell/app-shell.tsx";
import type { SessionUser } from "../lib/wire-schemas.ts";
import type { WorkroomSource } from "./source.ts";
import { WorkroomPage } from "./workroom-page.tsx";

export const FIXTURE_USER: SessionUser = { id: "0193ad10-0000-7000-8000-0000000000ff", display_name: "Han" };

export function FixtureWorkroom(props: { readonly source: () => WorkroomSource }): JSX.Element {
  const Router = createRouter({
    history: memoryHistory("/portal/workrooms/fixture"),
    base: "/portal",
    routes: [
      {
        path: "*rest",
        component: () => {
          const source = props.source();
          return (
            <AppShell user={FIXTURE_USER}>
              <WorkroomPage source={source} meta={{ repo: "symmetry", reference: "SYM-142", title: "Enforce host filesystem worktree writer lock" }} userId={FIXTURE_USER.id} />
            </AppShell>
          );
        },
      },
    ],
  });
  return <Router>{(routed) => routed.children}</Router>;
}
