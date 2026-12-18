import { readFileSync } from "node:fs";
import { dirname, resolve } from "node:path";
import { fileURLToPath } from "node:url";

/** Absolute path of the `e2e/` directory (import.meta based so the harness is cwd independent). */
export const E2E_ROOT = dirname(fileURLToPath(import.meta.url));
export const REPO_ROOT = resolve(E2E_ROOT, "..");

/** One generated protocol version for every journey header; never a hardcoded literal. */
export const PROTOCOL_VERSION: string = ((): string => {
  const parsed: unknown = JSON.parse(readFileSync(resolve(REPO_ROOT, "contracts/generated/protocol-manifest.json"), "utf8"));
  const version = typeof parsed === "object" && parsed !== null && !Array.isArray(parsed) ? (parsed as Record<string, unknown>)["protocol_version"] : undefined;
  if (typeof version !== "string" || version === "") throw new Error("contracts/generated/protocol-manifest.json has no protocol_version");
  return version;
})();

/** The pinned Entra authority host the production stack refuses to replace. */
export const ENTRA_HOST = "login.microsoftonline.com";
export const ENTRA_TENANT_ID = "11111111-1111-1111-1111-111111111111";
export const ENTRA_CLIENT_ID = "22222222-2222-2222-2222-222222222222";
export const ENTRA_REQUIRED_GROUP_ID = "33333333-3333-3333-3333-333333333333";

export const CONTROL_IMAGE = process.env["SYMMETRY_CONTROL_IMAGE"] ?? "symmetry-control:ci";
export const DAEMON_IMAGE = process.env["SYMMETRY_DAEMON_IMAGE"] ?? "symmetryd:ci";
export const DAEMON_RUNTIME_IMAGE = process.env["E2E_DAEMON_RUNTIME_IMAGE"] ?? "symmetry-e2e-daemon:local";

export const POSTGRES_DB = "symmetry_e2e";
export const POSTGRES_USER = "symmetry";
/** Fixed id for the default team project the portal requires before any task can be created. */
export const E2E_PROJECT_ID = "44444444-4444-4444-8444-444444444444";

/** Paths inside the E2E daemon container. */
export const DAEMON_WORKTREE = "/srv/e2e/repo";
export const DAEMON_BARE_REMOTE = "/srv/e2e/remote.git";
export const DAEMON_AGENT_COMMAND: readonly string[] = ["/usr/local/bin/bun", "/opt/e2e/fake-agent.ts"];
export const DAEMON_CONTROL_URL = "http://127.0.0.1:4000";
export const DAEMON_HOSTNAME = "e2e-daemon";
export const DAEMON_STATE_DB = "/var/lib/symmetry/state.db";

export const COMPOSE_FILE = resolve(E2E_ROOT, "compose.e2e.yaml");

/** Deterministic synthetic credential the fake agent prints and the daemon must scrub. */
export const SYNTHETIC_SECRET = "ghp_123456789012345678901234567890123456";
export const REPLY_MARKER = "E2E turn complete: app.txt updated.";
export const APP_FILE_CONTENT = "updated by fake agent\n";
export const INITIAL_APP_FILE_CONTENT = "initial e2e content\n";

/** Floor for the Linux kernel of the Docker VM that supervises daemon process trees. */
export const MIN_LINUX_KERNEL = { major: 6, minor: 9 } as const;

export function artifactRoot(): string {
  const configured = process.env["E2E_ARTIFACT_DIR"];
  return configured === undefined || configured.trim() === "" ? resolve(E2E_ROOT, "artifacts") : resolve(configured);
}
