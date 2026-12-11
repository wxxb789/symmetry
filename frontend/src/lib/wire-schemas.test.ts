import { describe, expect, it } from "vitest";
import * as v from "valibot";
import { WsGrant } from "./wire-schemas.ts";

const EXPIRES_AT = "2026-12-11T14:19:44.095835Z";

/** Shape Control's `Accounts.create_ws_grant/1` actually emits: `sym_ws_<payload>.<signature>`. */
const REAL_TOKEN = "sym_ws_MzdlMDliZGUtYTdjMC00MTBkLTkzOTMtMDQwMzJmM2E0MDQyLjE3OTY5OTg3ODQ.jIecN5-JFaKg2D11esnXkYMOQzbYZEswWjSbgAQCdsw";

function accepts(token: string): boolean {
  return v.safeParse(WsGrant, { token, expires_at: EXPIRES_AT }).success;
}

describe("WsGrant", () => {
  it("accepts the signed two-segment token Control issues", () => {
    expect(accepts(REAL_TOKEN)).toBe(true);
  });

  it("rejects tokens without the signature segment", () => {
    expect(accepts("sym_ws_MzdlMDliZGUtYTdjMC00MTBkLTkzOTMtMDQwMzJmM2E0MDQyLjE3OTY5OTg3ODQ")).toBe(false);
  });

  it("rejects tokens with an empty or short signature segment", () => {
    expect(accepts("sym_ws_payload8.")).toBe(false);
    expect(accepts("sym_ws_payload8.0123456789abcde")).toBe(false);
  });

  it("rejects tokens without the sym_ws_ prefix or with extra segments", () => {
    expect(accepts("bearer_MzdlMDliZGUtYTdjMC5zaWduYXR1cmU")).toBe(false);
    expect(accepts(`${REAL_TOKEN}.extra`)).toBe(false);
  });

  it("rejects tokens carrying characters outside the base64url segments", () => {
    expect(accepts("sym_ws_payload8.with+plus/and=padding")).toBe(false);
    expect(accepts("sym_ws_payload8.with spacey signature")).toBe(false);
  });
});
