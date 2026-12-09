// The real Workroom page inside the real shell, fed by the deterministic fixture
// source and a memory router. Stories, browser tests and the perf harness mount
// this; the production app mounts WorkroomRoute instead.
import type { JSX } from "@solidjs/web";
import { createRouter, memoryHistory } from "@solidjs/router";
import { AppShell } from "../shell/app-shell.tsx";
import type { SessionUser } from "../lib/wire-schemas.ts";
import type { WorkroomSource } from "./source.ts";
import { WorkroomPage } from "./workroom-page.tsx";

export const FIXTURE_USER: SessionUser = { user_id: "u-han", display_name: "Han", email: null, csrf_token: "fixture" };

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
              <WorkroomPage source={source} meta={{ repo: "symmetry", reference: "SYM-142", title: "Enforce host filesystem worktree writer lock" }} userId={FIXTURE_USER.user_id} />
            </AppShell>
          );
        },
      },
    ],
  });
  return <Router>{(routed) => routed.children}</Router>;
}
