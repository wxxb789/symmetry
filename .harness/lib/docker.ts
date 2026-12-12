import { MissingToolError } from "./process.ts";
import type { HarnessContext } from "./types.ts";

const cache = new WeakMap<HarnessContext, Promise<string | null>>();

/** Returns a human reason when the Docker daemon cannot be used, otherwise null. */
export function dockerProblem(context: HarnessContext): Promise<string | null> {
  const cached = cache.get(context);
  if (cached) return cached;
  const pending = (async (): Promise<string | null> => {
    try {
      const result = await context.run("docker", ["info", "--format", "{{.ServerVersion}}"], { timeoutMs: 30000 });
      if (result.timedOut) return "docker daemon did not answer docker info";
      if (result.code !== 0) return "docker daemon unavailable";
      return null;
    } catch (error) {
      if (error instanceof MissingToolError) return "docker CLI not found";
      throw error;
    }
  })();
  cache.set(context, pending);
  return pending;
}
