import { once } from "node:events";
import { createServer } from "node:net";

const LOOPBACK = "127.0.0.1";

/** Host ports the E2E stack publishes; all clients on the runner reach them over loopback. */
export interface E2ePorts {
  readonly control: number;
  readonly mockControl: number;
  readonly mockProxy: number;
}

/** Ports plus the loopback origins derived from them. */
export interface E2eEndpoints extends E2ePorts {
  readonly controlOrigin: string;
  readonly mockControlOrigin: string;
  readonly proxyOrigin: string;
  readonly redirectUri: string;
}

function explicitPort(env: NodeJS.ProcessEnv, name: string): number | null {
  const raw = env[name];
  if (raw === undefined || raw.trim() === "") return null;
  const value = Number.parseInt(raw, 10);
  if (!Number.isInteger(value) || value <= 0 || value > 65535) {
    throw new Error(`${name} must be a TCP port 1-65535, got ${JSON.stringify(raw)}`);
  }
  return value;
}

async function closeServer(server: ReturnType<typeof createServer>): Promise<void> {
  const { promise, resolve } = Promise.withResolvers<void>();
  server.close(() => resolve());
  return promise;
}

async function freeLoopbackPort(): Promise<number> {
  const server = createServer();
  server.listen(0, LOOPBACK);
  await once(server, "listening");
  const address = server.address();
  const port = typeof address === "object" && address !== null ? address.port : 0;
  await closeServer(server);
  if (!Number.isInteger(port) || port <= 0) throw new Error("could not allocate an ephemeral loopback port");
  return port;
}

/**
 * Honors explicit `E2E_*_PORT` overrides, otherwise allocates three distinct ephemeral
 * loopback ports so concurrent or shared runs never collide on fixed host ports.
 */
export async function resolvePorts(env: NodeJS.ProcessEnv = process.env): Promise<E2ePorts> {
  const explicit = {
    control: explicitPort(env, "E2E_CONTROL_PORT"),
    mockControl: explicitPort(env, "E2E_MOCK_CONTROL_PORT"),
    mockProxy: explicitPort(env, "E2E_MOCK_PROXY_PORT"),
  };
  const used = new Set<number>();
  for (const port of Object.values(explicit)) {
    if (port !== null) used.add(port);
  }
  const allocate = async (): Promise<number> => {
    for (;;) {
      const port = await freeLoopbackPort();
      if (used.has(port)) continue;
      used.add(port);
      return port;
    }
  };
  return {
    control: explicit.control ?? (await allocate()),
    mockControl: explicit.mockControl ?? (await allocate()),
    mockProxy: explicit.mockProxy ?? (await allocate()),
  };
}

export function endpointsFor(ports: E2ePorts): E2eEndpoints {
  const controlOrigin = `http://${LOOPBACK}:${String(ports.control)}`;
  return {
    ...ports,
    controlOrigin,
    mockControlOrigin: `http://${LOOPBACK}:${String(ports.mockControl)}`,
    proxyOrigin: `http://${LOOPBACK}:${String(ports.mockProxy)}`,
    redirectUri: `${controlOrigin}/portal/auth/callback`,
  };
}

/** Comma-separated loopback ports the mock IdP proxy may tunnel to (the host-published control API). */
export function allowedLoopbackPorts(endpoints: E2eEndpoints): string {
  return `${String(endpoints.control)},${String(endpoints.mockControl)}`;
}
