import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { artifactRoot } from "./config.ts";
import { endpointsFor, resolvePorts } from "./ports.ts";
import { E2eStack } from "./stack.ts";
import { runFullStackJourneys } from "./tests/full-stack.spec.ts";

/** One-command zero-human full-stack E2E: boot the isolated stack, run J1-J6, always tear down. */
async function main(): Promise<void> {
  const started = Date.now();
  const endpoints = endpointsFor(await resolvePorts());
  const temporaryRoot = mkdtempSync(join(tmpdir(), "symmetry-e2e-"));
  const stack = new E2eStack(`symmetry-e2e-${String(process.pid)}`, temporaryRoot, endpoints);
  const onSignal = (): void => {
    void stack.stop().finally(() => process.exit(130));
  };
  process.on("SIGINT", onSignal);
  try {
    process.stdout.write(
      `[e2e] project ${stack.projectName}, control :${String(endpoints.control)}, mock control :${String(endpoints.mockControl)}, ` +
        `proxy :${String(endpoints.mockProxy)}, artifacts ${artifactRoot()}\n`,
    );
    await stack.preflight();
    await stack.start();
    await stack.bootstrapRepository();
    await runFullStackJourneys(stack);
    process.stdout.write(`[e2e] PASS in ${String(Date.now() - started)}ms\n`);
  } catch (error) {
    const detail = error instanceof Error ? (error.stack ?? error.message) : String(error);
    process.stderr.write(`[e2e] FAIL: ${detail}\n`);
    await stack.collectArtifacts("failure").catch(() => undefined);
    process.exitCode = 1;
  } finally {
    process.off("SIGINT", onSignal);
    await stack.stop().catch(() => undefined);
    rmSync(temporaryRoot, { recursive: true, force: true });
  }
}

await main();
