import { createRouter, memoryHistory } from "@solidjs/router";
import type { Meta, StoryObj } from "storybook-solidjs-vite";
import { LoginPage } from "../shell/login.tsx";

function LoginShell() {
  const Router = createRouter({ history: memoryHistory("/portal/login"), base: "/portal", routes: [{ path: "/login", component: LoginPage }] });
  return <Router>{(props) => props.children}</Router>;
}

const meta = {
  title: "Shell/Sign in",
  component: LoginShell,
} satisfies Meta<typeof LoginShell>;

export default meta;
export const Entra: StoryObj<typeof meta> = {};
