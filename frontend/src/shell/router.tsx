import type { JSX } from "@solidjs/web";
import { createRouter } from "@solidjs/router";
import { lazy } from "solid-js";
import { AppShell } from "./app-shell.tsx";
import { AuthCallbackPage, LoginPage } from "./login.tsx";
import { SessionGate } from "./session.tsx";
import { SurfaceUnavailable } from "./unavailable.tsx";

const WorkroomRoute = lazy(() => import("../workroom/workroom-route.tsx"));

function Authenticated(props: { readonly children?: JSX.Element }): JSX.Element {
  return <SessionGate>{(user) => <AppShell user={user}>{props.children}</AppShell>}</SessionGate>;
}

export const Router = createRouter({
  base: "/portal",
  routes: [
    { path: "/login", component: LoginPage },
    { path: "/auth/callback", component: AuthCallbackPage },
    {
      path: "/",
      component: Authenticated,
      children: [
        { path: "/", component: () => <SurfaceUnavailable title="Inbox" /> },
        { path: "/inbox", component: () => <SurfaceUnavailable title="Inbox" /> },
        { path: "/workrooms", component: () => <SurfaceUnavailable title="Workrooms" /> },
        { path: "/workrooms/:id", component: WorkroomRoute },
        { path: "/projects", component: () => <SurfaceUnavailable title="Projects & Tasks" /> },
        { path: "/sessions", component: () => <SurfaceUnavailable title="Sessions & Memory" /> },
        { path: "/instances", component: () => <SurfaceUnavailable title="Instances & Harness" /> },
        { path: "*404", component: () => <SurfaceUnavailable title="Not found" /> },
      ],
    },
  ],
});
