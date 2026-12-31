import { ERROR_RETRY, protocolValidators } from "@symmetry/contracts/browser";
import { describe, expect, it } from "vitest";
import { harnessLabel, retryDisposition } from "./protocol.ts";

describe("harness labels", () => {
  it("labels every contract HarnessKind with a display name", () => {
    for (const kind of protocolValidators["harness-kind"].options) expect(harnessLabel(kind), kind).not.toBe(kind);
  });

  it.each([
    [null, "Agent"],
    [undefined, "Agent"],
    ["historical_kind", "historical_kind"],
    ["toString", "toString"],
  ])("renders %s as %s", (kind, label) => {
    expect(harnessLabel(kind)).toBe(label);
  });
});

describe("retry disposition", () => {
  it("is the catalog's value for every known wire error", () => {
    for (const [error, retry] of Object.entries(ERROR_RETRY)) expect(retryDisposition({ error }), error).toBe(retry);
  });

  it.each([{ error: "not_in_the_catalog" }, { error: "toString" }, { detail: "no code" }, "head_advanced", ["head_advanced"], null])(
    "is null for %j",
    (body) => {
      expect(retryDisposition(body)).toBeNull();
    },
  );
});
