import { appendFileSync, mkdirSync, writeFileSync } from "node:fs";
import { join, relative } from "node:path";
import { assertOk, runProcess } from "../.harness/lib/process.ts";
import type { ProcessResult, RunOptions } from "../.harness/lib/types.ts";
import { assertHexId, assertUuid, check, isRecord } from "./assert.ts";
import {
  COMPOSE_FILE,
  CONTROL_IMAGE,
  DAEMON_AGENT_COMMAND,
  DAEMON_BARE_REMOTE,
  DAEMON_CONTROL_URL,
  DAEMON_HOSTNAME,
  DAEMON_IMAGE,
  DAEMON_RUNTIME_IMAGE,
  DAEMON_WORKTREE,
  E2E_PROJECT_ID,
  ENTRA_CLIENT_ID,
  ENTRA_REQUIRED_GROUP_ID,
  ENTRA_TENANT_ID,
  INITIAL_APP_FILE_CONTENT,
  MIN_LINUX_KERNEL,
  POSTGRES_DB,
  POSTGRES_USER,
  REPO_ROOT,
  E2E_ROOT,
  artifactRoot,
} from "./config.ts";
import { ensureE2eCerts } from "./certs.ts";
import { MockEntraControl, type Persona } from "./mock-control.ts";
import { allowedLoopbackPorts, type E2eEndpoints } from "./ports.ts";
import { pollUntil } from "./poll.ts";

export interface WorktreeRegistration {
  readonly localWorktreeId: string;
}

type CommandOptions = Pick<RunOptions, "cwd" | "env" | "input" | "outputFile" | "timeoutMs" | "signal">;

/** The harness keeps the last bytes of each captured stream. */
const MAX_OUTPUT_BYTES = 2 * 1024 * 1024;

const runCommand = (command: string, args: readonly string[], options: CommandOptions = {}): Promise<ProcessResult> =>
  runProcess(command, args, { maxOutputBytes: MAX_OUTPUT_BYTES, ...options });

const runChecked = async (command: string, args: readonly string[], options: CommandOptions = {}): Promise<ProcessResult> =>
  assertOk(await runCommand(command, args, options));

interface KernelVersion {
  readonly major: number;
  readonly minor: number;
  readonly raw: string;
}

function parseKernelVersion(raw: string): KernelVersion | null {
  const head = raw.trim().split("-")[0] ?? "";
  const parts = head.split(".");
  const major = Number.parseInt(parts[0] ?? "", 10);
  const minor = Number.parseInt(parts[1] ?? "", 10);
  if (!Number.isInteger(major) || !Number.isInteger(minor)) return null;
  return { major, minor, raw: raw.trim() };
}

function parseWorktreeAck(stdout: string): WorktreeRegistration {
  const text = stdout.trim();
  let parsed: unknown;
  try {
    parsed = JSON.parse(text);
  } catch (error) {
    throw new Error(`symmetryd worktree register did not print a JSON ack: ${text}\n${String(error)}`);
  }
  check(isRecord(parsed), "worktree register ack is not an object");
  const localWorktreeId = parsed["WorktreeID"];
  check(typeof localWorktreeId === "string" && localWorktreeId !== "", "worktree register ack has no WorktreeID");
  return { localWorktreeId: assertHexId(localWorktreeId, "worktree WorktreeID", 64) };
}

/**
 * Owns one isolated E2E Compose project: ephemeral TLS material, the production control and
 * daemon images, the deterministic fake agent, the shared git worktree, and artifact capture.
 */
export class E2eStack {
  readonly projectName: string;
  readonly temporaryRoot: string;
  readonly artifactDir: string;
  readonly mock: MockEntraControl;
  private readonly certificateDir: string;
  private readonly composeEnv: NodeJS.ProcessEnv;
  /** Long-running daemon commands; teardown aborts them, which kills their process trees. */
  private readonly background: Array<Promise<unknown>> = [];
  private readonly backgroundAbort = new AbortController();
  private readonly endpoints: E2eEndpoints;
  private instanceId = "";
  private serveStarted = false;
  private stopping: Promise<void> | undefined;

  constructor(projectName: string, temporaryRoot: string, endpoints: E2eEndpoints) {
    this.projectName = projectName;
    this.temporaryRoot = temporaryRoot;
    this.endpoints = endpoints;
    this.artifactDir = artifactRoot();
    this.certificateDir = join(temporaryRoot, "certs");
    this.mock = new MockEntraControl(endpoints.mockControlOrigin);
    this.composeEnv = {
      ...process.env,
      E2E_CERT_DIR: this.certificateDir,
      E2E_CONTROL_PORT: String(endpoints.control),
      E2E_MOCK_CONTROL_PORT: String(endpoints.mockControl),
      E2E_MOCK_PROXY_PORT: String(endpoints.mockProxy),
      E2E_ALLOWED_LOOPBACK_PORTS: allowedLoopbackPorts(endpoints),
      E2E_TENANT_ID: ENTRA_TENANT_ID,
      E2E_CLIENT_ID: ENTRA_CLIENT_ID,
      E2E_REQUIRED_GROUP_ID: ENTRA_REQUIRED_GROUP_ID,
      E2E_REDIRECT_URI: endpoints.redirectUri,
      SYMMETRY_CONTROL_IMAGE: CONTROL_IMAGE,
      SYMMETRY_DAEMON_IMAGE: DAEMON_IMAGE,
      E2E_DAEMON_RUNTIME_IMAGE: DAEMON_RUNTIME_IMAGE,
    };
    mkdirSync(this.artifactDir, { recursive: true });
    mkdirSync(this.certificateDir, { recursive: true });
  }

  get origin(): string {
    return this.endpoints.controlOrigin;
  }

  get proxyServer(): string {
    return this.endpoints.proxyOrigin;
  }

  artifactPath(name: string): string {
    return join(this.artifactDir, name);
  }

  private composeArgs(args: readonly string[]): string[] {
    return ["compose", "-p", this.projectName, "--project-directory", E2E_ROOT, "-f", COMPOSE_FILE, ...args];
  }

  private compose(args: readonly string[], options: CommandOptions = {}): Promise<ProcessResult> {
    return runCommand("docker", this.composeArgs(args), { env: this.composeEnv, ...options });
  }

  private async composeChecked(args: readonly string[], options: CommandOptions = {}): Promise<ProcessResult> {
    return assertOk(await this.compose(args, options), `docker compose ${args.join(" ")}`);
  }

  private startBackground(args: readonly string[], timeoutMs: number): Promise<ProcessResult> {
    const running = this.compose(args, { timeoutMs, signal: this.backgroundAbort.signal });
    // Teardown waits for every command; a failure still reaches whoever awaits `running`.
    this.background.push(running.catch(() => undefined));
    return running;
  }

  /** Verifies the Docker VM kernel floor, then builds (or verifies) the two production images. */
  async preflight(): Promise<void> {
    const info = await runCommand("docker", ["info", "--format", "{{.KernelVersion}}"], { timeoutMs: 60_000 });
    if (info.code !== 0) {
      throw new Error(`the E2E harness needs a running Docker daemon: ${info.stderr.trim()}`);
    }
    const kernel = parseKernelVersion(info.stdout);
    if (kernel === null) {
      throw new Error(`cannot determine the Docker VM Linux kernel version from ${JSON.stringify(info.stdout)}`);
    }
    if (kernel.major < MIN_LINUX_KERNEL.major || (kernel.major === MIN_LINUX_KERNEL.major && kernel.minor < MIN_LINUX_KERNEL.minor)) {
      throw new Error(
        `the E2E daemon container supervises process trees and needs a Linux kernel >= ` +
          `${String(MIN_LINUX_KERNEL.major)}.${String(MIN_LINUX_KERNEL.minor)}; the Docker VM reports ${kernel.raw}. ` +
          "Upgrade Docker Desktop / the runner kernel, or run the E2E suite on a Linux host.",
      );
    }
    await this.ensureImage(CONTROL_IMAGE, join(REPO_ROOT, "docker", "control.Dockerfile"));
    await this.ensureImage(DAEMON_IMAGE, join(REPO_ROOT, "docker", "daemon.Dockerfile"));
  }

  /**
   * Builds the production image from this checkout by default so the suite never validates a
   * stale build. `E2E_SKIP_BUILD=1` opts into reusing prebuilt images (the `containers` gate sets
   * it after building them from the same checkout) and fails fast when either image is missing.
   */
  private async ensureImage(image: string, dockerfile: string): Promise<void> {
    if (process.env["E2E_SKIP_BUILD"] === "1") {
      const inspect = await runCommand("docker", ["image", "inspect", image], { timeoutMs: 60_000 });
      if (inspect.code === 0) return;
      throw new Error(
        `E2E_SKIP_BUILD=1 requires the prebuilt image ${JSON.stringify(image)} but docker image inspect failed; ` +
          `build it with "docker build --file ${relative(REPO_ROOT, dockerfile)} --tag ${image} ." ` +
          "or unset E2E_SKIP_BUILD to let the harness build it",
      );
    }
    process.stdout.write(`[e2e] building ${image} from ${relative(REPO_ROOT, dockerfile)}\n`);
    await runChecked("docker", ["build", "--file", dockerfile, "--tag", image, "."], {
      cwd: REPO_ROOT,
      timeoutMs: 1_800_000,
    });
  }

  async start(): Promise<void> {
    const baseBundle = await runChecked("docker", ["run", "--rm", "--entrypoint", "cat", CONTROL_IMAGE, "/etc/ssl/certs/ca-certificates.crt"], {
      timeoutMs: 120_000,
    });
    await ensureE2eCerts(this.certificateDir, baseBundle.stdout);

    // E2E_SKIP_BUILD=1 only reuses the two production images; the thin e2e wrapper always
    // rebuilds so it layers on the current symmetryd:ci and e2e/fake-agent.ts.
    const upArgs = ["up", "--detach", "--remove-orphans", "--build"];
    await this.composeChecked(upArgs, { timeoutMs: 1_200_000 });
    await this.mock.health().catch((error: unknown) => {
      throw new Error(`mock-entra never became healthy on ${this.endpoints.mockControlOrigin}: ${String(error)}`);
    });
    await this.waitForHttp(`${this.endpoints.controlOrigin}/healthz`, "the control release /healthz", 180_000);
    await this.assertMigrationsApplied();
  }

  private async assertMigrationsApplied(): Promise<void> {
    const listed = await this.composeChecked(["ps", "-aq", "control-migrate"], { timeoutMs: 60_000 });
    const containerId = listed.stdout.trim();
    check(containerId !== "", "control-migrate container was not created");
    const exitCode = await runChecked("docker", ["inspect", "--format", "{{.State.ExitCode}}", containerId], { timeoutMs: 60_000 });
    check(exitCode.stdout.trim() === "0", `SymmetryControl.Release.migrate() exited ${exitCode.stdout.trim()}`);
  }

  private async waitForHttp(url: string, what: string, timeoutMs: number): Promise<void> {
    await pollUntil({
      what,
      timeoutMs,
      intervalMs: 250,
      probe: async () => {
        const response = await fetch(url, { signal: AbortSignal.timeout(5_000) });
        await response.arrayBuffer();
        return response.ok ? true : null;
      },
    });
  }

  private async daemonCommand(args: readonly string[], options: CommandOptions = {}): Promise<ProcessResult> {
    return this.compose(["exec", "-T", "daemon", ...args], options);
  }

  private async daemonChecked(args: readonly string[], options: CommandOptions = {}): Promise<ProcessResult> {
    return assertOk(await this.daemonCommand(args, options), `docker compose exec daemon ${args.join(" ")}`);
  }

  /** Initializes the bare remote and the physical git worktree shared with the daemon. */
  async bootstrapRepository(): Promise<void> {
    const git = async (args: readonly string[]): Promise<void> => {
      await this.daemonChecked(["git", ...args], { timeoutMs: 120_000 });
    };
    await git(["init", "--bare", "--initial-branch=main", DAEMON_BARE_REMOTE]);
    await git(["clone", DAEMON_BARE_REMOTE, DAEMON_WORKTREE]);
    await git(["-C", DAEMON_WORKTREE, "config", "user.email", "e2e@symmetry.test"]);
    await git(["-C", DAEMON_WORKTREE, "config", "user.name", "Symmetry E2E"]);
    const write = await this.daemonCommand(["tee", `${DAEMON_WORKTREE}/app.txt`], { input: INITIAL_APP_FILE_CONTENT });
    check(write.code === 0, `writing app.txt into the daemon worktree failed: ${write.stderr.trim()}`);
    await git(["-C", DAEMON_WORKTREE, "add", "-A"]);
    await git(["-C", DAEMON_WORKTREE, "commit", "-m", "e2e: seed worktree"]);
    await git(["-C", DAEMON_WORKTREE, "push", "origin", "HEAD:main"]);
  }

  /** Runs the real `symmetryd enroll` RFC 8628 flow and approves the device code through the mock IdP. */
  async enrollDaemon(persona: Persona = "alice"): Promise<ProcessResult> {
    await this.mock.setPersona(persona);
    const enroll = this.startBackground(
      ["exec", "-T", "daemon", "symmetryd", "enroll", "--control", DAEMON_CONTROL_URL, "--hostname", DAEMON_HOSTNAME],
      300_000,
    );
    await this.mock.waitForPendingDeviceCode(120_000);
    await this.mock.approveDeviceCode(persona);
    const result = await enroll;
    check(result.code === 0, `symmetryd enroll exited ${String(result.code)}: ${result.stderr.trim()}`);
    check(result.stdout.includes("Enrolled instance"), `symmetryd enroll did not confirm enrollment: ${result.stdout.trim()}`);
    return result;
  }

  /**
   * Starts the resident daemon that owns the unified state database and serves every runtime
   * subcommand over its 0600 Unix domain socket. Readiness is proven through `status`, which
   * stays usable without a resident process and prints `resident: running` once serve is live.
   */
  async startServe(): Promise<void> {
    if (this.serveStarted) return;
    this.serveStarted = true;
    // Lives until teardown; the bound matches the gate's budget for the whole E2E run.
    void this.startBackground(["exec", "-T", "daemon", "symmetryd", "serve", "--interval", "5s"], 1_800_000);
    await pollUntil({
      what: "symmetryd serve to own the daemon state database",
      timeoutMs: 120_000,
      intervalMs: 250,
      probe: async () => {
        const status = await this.daemonCommand(["symmetryd", "status"], { timeoutMs: 30_000 });
        return status.code === 0 && status.stdout.includes("resident: running") ? true : null;
      },
    });
  }

  async registerWorktree(): Promise<WorktreeRegistration> {
    const result = await this.daemonChecked(["symmetryd", "worktree", "register", "--path", DAEMON_WORKTREE], { timeoutMs: 120_000 });
    return parseWorktreeAck(result.stdout);
  }

  private async psql(sql: string): Promise<string> {
    const result = await this.composeChecked(
      ["exec", "-T", "postgres", "psql", "-U", POSTGRES_USER, "-d", POSTGRES_DB, "-v", "ON_ERROR_STOP=1", "-q", "-t", "-A", "-c", sql],
      { timeoutMs: 60_000 },
    );
    return result.stdout.trim();
  }

  async controlInstanceId(): Promise<string> {
    if (this.instanceId !== "") return this.instanceId;
    const raw = await this.psql("SELECT id::text FROM instances");
    const rows = raw.split("\n").filter((line) => line.trim() !== "");
    check(rows.length === 1, `expected exactly one enrolled instance row, found ${String(rows.length)}: ${raw}`);
    this.instanceId = assertUuid(rows[0] ?? "", "instances.id");
    return this.instanceId;
  }

  /**
   * Seeds the team's default project.
   *
   * The portal creates tasks only under an existing project and no bootstrap path provisions
   * one, so a fresh deployment's "New Task" dialog answers `project_not_found`. This inserts the
   * same row an operator-side project bootstrap would; control code and authorization are untouched.
   */
  async ensureDefaultProject(): Promise<void> {
    const project = assertUuid(E2E_PROJECT_ID, "projects.id");
    await this.psql(
      "INSERT INTO projects (id, team_id, name, slug, lock_version, inserted_at, updated_at) " +
        `SELECT '${project}'::uuid, t.id, 'Symmetry E2E', 'e2e', 1, now(), now() FROM teams t ` +
        "WHERE NOT EXISTS (SELECT 1 FROM projects p WHERE p.team_id = t.id)",
    );
    const count = await this.psql("SELECT count(*)::text FROM projects");
    check(count.trim() !== "" && count.trim() !== "0", `default team project is missing: ${count}`);
  }

  /** Runs one daemon CLI command inside the daemon container (revocation proof, diagnostics). */
  daemonExec(args: readonly string[], options: CommandOptions = {}): Promise<ProcessResult> {
    return this.daemonCommand(args, options);
  }

  /**
   * Backdates one user's `group_verified_at` past the 24h revalidation window.
   *
   * The production `CredentialAuth` object is read from this row on every request, so the
   * next privileged call fails closed with `group_revalidation_required` without any app change.
   */
  async backdateGroupVerification(userId: string): Promise<void> {
    const user = assertUuid(userId, "users.id");
    const updated = await this.psql(
      `UPDATE users SET group_verified_at = now() - interval '2 days', updated_at = now() WHERE id = '${user}' RETURNING id::text`,
    );
    check(updated !== "", `backdating users.group_verified_at for ${user} updated no row`);
  }

  /** Reads `users.group_verified_at` as epoch seconds. */
  async groupVerifiedAtSeconds(userId: string): Promise<number> {
    const user = assertUuid(userId, "users.id");
    const raw = (
      await this.psql(`SELECT floor(extract(epoch from group_verified_at))::bigint::text FROM users WHERE id = '${user}'`)
    ).trim();
    const seconds = Number.parseInt(raw, 10);
    check(Number.isInteger(seconds) && seconds > 0, `users.group_verified_at for ${user} is ${JSON.stringify(raw)}`);
    return seconds;
  }

  /** Whether Control marked the enrolled instance revoked. */
  async instanceRevoked(instanceId: string): Promise<boolean> {
    const instance = assertUuid(instanceId, "instances.id");
    const raw = (
      await this.psql(`SELECT CASE WHEN revoked_at IS NULL THEN 'f' ELSE 't' END FROM instances WHERE id = '${instance}'`)
    ).trim();
    check(raw === "t" || raw === "f", `instances.revoked_at for ${instance} is ${JSON.stringify(raw)}`);
    return raw === "t";
  }

  /** Supervises one admitted Workroom turn with the deterministic fake agent. */
  admitWorkroom(workroomId: string): Promise<ProcessResult> {
    const workroom = assertUuid(workroomId, "workroom_id");
    return this.startBackground(
      [
        "exec",
        "-T",
        "daemon",
        "symmetryd",
        "workroom",
        "admit",
        "--workroom",
        workroom,
        "--path",
        DAEMON_WORKTREE,
        "--",
        ...DAEMON_AGENT_COMMAND,
      ],
      300_000,
    );
  }

  async collectArtifacts(tag: string): Promise<void> {
    const stamp = new Date().toISOString().replaceAll(":", "-");
    const logsPath = this.artifactPath(`${tag}-${stamp}-compose.log`);
    // Written straight to the artifact so a long log is never cut to the capture bound.
    const logs = await this.compose(["logs", "--no-color", "--timestamps"], { timeoutMs: 120_000, outputFile: logsPath });
    appendFileSync(logsPath, logs.stderr);
    const ps = await this.compose(["ps", "-a"], { timeoutMs: 60_000 });
    writeFileSync(this.artifactPath(`${tag}-${stamp}-compose-ps.log`), `${ps.stdout}\n${ps.stderr}`);
    process.stdout.write(`[e2e] captured container logs at ${logsPath}\n`);
  }

  stop(): Promise<void> {
    return (this.stopping ??= this.tearDown());
  }

  private async tearDown(): Promise<void> {
    this.backgroundAbort.abort();
    await Promise.all(this.background);
    await this.compose(["down", "--volumes", "--remove-orphans"], { timeoutMs: 180_000 });
  }
}
