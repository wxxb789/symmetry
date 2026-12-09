import { describe, expect, it } from "vitest";
import { scanWireJson, type WireErrorCode } from "./wire-json.ts";

// Every rejection path of the wire scanner, with the error code it must report.
const REJECTED: readonly (readonly [string, WireErrorCode])[] = [
  ["", "syntax"],
  ["?", "syntax"],
  ["{1:2}", "syntax"],
  ['{"a" 1}', "syntax"],
  ['{"a":1 "b":2}', "syntax"],
  ["[1 2]", "syntax"],
  ['"abc', "syntax"],
  ['"a\u0001b"', "syntax"],
  ['"\\x"', "syntax"],
  ['"\\u12G4"', "syntax"],
  ['"\\udc00"', "unpaired_surrogate"],
  ['"\\ud800"', "unpaired_surrogate"],
  ['"\\ud800\\u0041"', "unpaired_surrogate"],
  ['"\ud800"', "unpaired_surrogate"],
  ['"\udc00x"', "unpaired_surrogate"],
  ["-", "syntax"],
  ["-a", "syntax"],
  ["1.", "syntax"],
  ["1.e5", "syntax"],
  ["1e", "syntax"],
  ["1e+", "syntax"],
  ["1e400", "non_finite_number"],
  ["-9007199254740992", "unsafe_integer"],
  ["01", "syntax"],
  ["[1,]", "syntax"],
  ["tru", "syntax"],
  [`${"[".repeat(130)}${"]".repeat(130)}`, "too_deep"],
  ['{"a":1,"a":2}', "duplicate_key"],
];

describe("scanWireJson rejections", () => {
  it.each(REJECTED)("rejects %j with %s", (input, code) => {
    const result = scanWireJson(input);
    expect(result.ok ? null : result.error.code).toBe(code);
  });

  it("decodes every escape form and paired surrogates", () => {
    expect(scanWireJson(String.raw`"\"\\\/\b\f\n\r\t\u00e9\ud83d\ude00"`)).toEqual({ ok: true, data: '"\\/\b\f\n\r\t\u00e9\u{1F600}' });
    expect(scanWireJson('"\u{1F600}"')).toEqual({ ok: true, data: "\u{1F600}" });
    expect(scanWireJson(" [ true , false , null , -0.5e-3 , {} , [] ] ")).toEqual({ ok: true, data: [true, false, null, -0.0005, {}, []] });
    expect(scanWireJson("9007199254740991")).toEqual({ ok: true, data: 9007199254740991 });
    expect(scanWireJson("1e21")).toEqual({ ok: true, data: 1e21 });
  });
});
