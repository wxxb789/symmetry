import { MOCK_CONTROL_ORIGIN } from "./config.ts";
import { check, isRecord } from "./assert.ts";
import { pollUntil } from "./poll.ts";

/** Personas the ephemeral mock Entra tenant can mint claims for. */
export type Persona = "alice" | "carol" | "overage";

export interface MockEntraState {
  readonly persona: Persona;
  readonly pendingDeviceCodes: readonly string[];
}

function isPersona(value: unknown): value is Persona {
  return value === "alice" || value === "carol" || value === "overage";
}

async function requestJson(origin: string, path: string, init: RequestInit = {}): Promise<unknown> {
  const response = await fetch(`${origin}${path}`, { ...init, signal: AbortSignal.timeout(10_000) });
  const text = await response.text();
  check(response.ok, `${init.method ?? "GET"} ${path} returned ${String(response.status)}: ${text}`);
  return text === "" ? null : (JSON.parse(text) as unknown);
}

function parseState(raw: unknown): MockEntraState {
  check(isRecord(raw), "mock-entra state is not an object");
  const persona = raw["persona"];
  const pending = raw["pending_device_codes"];
  check(isPersona(persona), "mock-entra state has no valid persona");
  check(Array.isArray(pending) && pending.every((entry) => typeof entry === "string"), "mock-entra state pending_device_codes is malformed");
  return { persona, pendingDeviceCodes: pending };
}

/** Thin client for the mock IdP's test-only HTTP control plane. */
export class MockEntraControl {
  private readonly origin: string;

  constructor(origin: string = MOCK_CONTROL_ORIGIN) {
    this.origin = origin;
  }

  async health(): Promise<void> {
    const body = await requestJson(this.origin, "/__e2e/healthz");
    check(isRecord(body) && body["status"] === "ok", "mock-entra healthz did not report ok");
  }

  async state(): Promise<MockEntraState> {
    return parseState(await requestJson(this.origin, "/__e2e/state"));
  }

  async setPersona(persona: Persona): Promise<void> {
    const body = await requestJson(this.origin, "/__e2e/persona", {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ persona }),
    });
    check(isRecord(body) && body["persona"] === persona, `mock-entra refused persona ${persona}`);
  }

  async waitForPendingDeviceCode(timeoutMs = 60_000): Promise<void> {
    await pollUntil({
      what: "the daemon to request an Entra device code",
      timeoutMs,
      intervalMs: 100,
      probe: async () => ((await this.state()).pendingDeviceCodes.length > 0 ? true : null),
    });
  }

  async approveDeviceCode(persona: Persona): Promise<string> {
    const body = await requestJson(this.origin, "/__e2e/device/approve", {
      method: "POST",
      headers: { "content-type": "application/json" },
      body: JSON.stringify({ persona }),
    });
    check(isRecord(body), "mock-entra device approval returned a non-object");
    const userCode = body["user_code"];
    check(typeof userCode === "string" && userCode !== "", "mock-entra device approval returned no user_code");
    check(body["persona"] === persona, `mock-entra approved the device code for the wrong persona (${String(body["persona"])})`);
    return userCode;
  }
}
