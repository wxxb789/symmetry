import { readFileSync } from "node:fs";
import { resolve } from "node:path";
import { REPO_ROOT } from "../config.ts";

/** One generated protocol version for every journey header; never a hardcoded literal. */
export const PROTOCOL_VERSION: string = ((): string => {
  const parsed: unknown = JSON.parse(readFileSync(resolve(REPO_ROOT, "contracts/generated/protocol-manifest.json"), "utf8"));
  const version =
    typeof parsed === "object" && parsed !== null && !Array.isArray(parsed)
      ? (parsed as Record<string, unknown>)["protocol_version"]
      : undefined;
  if (typeof version !== "string" || version === "") {
    throw new Error("contracts/generated/protocol-manifest.json has no protocol_version");
  }
  return version;
})();
