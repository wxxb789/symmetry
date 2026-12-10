import type { JSX } from "@solidjs/web";
import { createRouter } from "@solidjs/router";
import { lazy } from "solid-js";
import { AppShell } from "./app-shell.tsx";
import { AuthCallbackPage, LoginPage } from "./login.tsx";
import { SessionGate } from "./session.tsx";
import { SurfaceUnavailable } from "./unavailable.tsx";

const WorkroomRoute = lazy(() => import("../workroom/workroom-route.tsx"));
const InboxPage = lazy(() => import("../inbox/inbox-page.tsx"));
const BoardPage = lazy(() => import("../board/board-page.tsx"));
const SessionsPage = lazy(() => import("../sessions/sessions-page.tsx"));
const InstancesPage = lazy(() => import("../instances/instances-page.tsx"));

function Authenticated(props: { readonly children?: JSX.Element }): JSX.Element {
  return <SessionGate>{(user) => <AppShell user={user} hydrate>{props.children}</AppShell>}</SessionGate>;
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
        { path: "/", component: InboxPage },
        { path: "/inbox", component: InboxPage },
        { path: "/workrooms", component: () => <BoardPage title="Workrooms" /> },
        { path: "/workrooms/:id", component: WorkroomRoute },
        { path: "/projects", component: () => <BoardPage title="Projects & Tasks" /> },
        { path: "/sessions", component: SessionsPage },
        { path: "/archive/:sessionId", component: SessionsPage },
        { path: "/instances", component: InstancesPage },
        { path: "*404", component: () => <SurfaceUnavailable title="Not found" /> },
      ],
    },
  ],
});
