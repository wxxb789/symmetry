import type { JSX } from "@solidjs/web";
import { createRouter, memoryHistory } from "@solidjs/router";
import { AppShell } from "../shell/app-shell.tsx";
import type { LiveWorkroom } from "../lib/live-workroom.ts";
import type { SessionUser } from "../lib/contract.ts";
import { WorkroomPage } from "./workroom-page.tsx";

export const FIXTURE_USER: SessionUser = { id: "0193ad10-0000-7000-8000-0000000000ff", display_name: "Han" };

export function FixtureWorkroom(props: { readonly room: () => LiveWorkroom }): JSX.Element {
  const Router = createRouter({
    history: memoryHistory("/portal/workrooms/fixture"),
    base: "/portal",
    routes: [
      {
        path: "*rest",
        component: () => {
          const room = props.room();
          return (
            <AppShell user={FIXTURE_USER}>
              <WorkroomPage room={room} meta={{ repo: "symmetry", reference: "SYM-142", title: "Enforce host filesystem worktree writer lock" }} userId={FIXTURE_USER.id} />
            </AppShell>
          );
        },
      },
    ],
  });
  return <Router>{(routed) => routed.children}</Router>;
}
