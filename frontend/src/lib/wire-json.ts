import * as v from "valibot";
import { utf8ByteLength } from "./lru.ts";

export type WireErrorCode =
  | "invalid_utf8"
  | "syntax"
  | "duplicate_key"
  | "unsafe_integer"
  | "non_finite_number"
  | "unpaired_surrogate"
  | "too_deep"
  | "too_large"
  | "schema";

export interface WireError {
  readonly code: WireErrorCode;
  readonly message: string;
  /** JSON path (`$.events[3].seq`) of the offending value when known. */
  readonly path: string;
}

export type WireResult<T> = { readonly ok: true; readonly data: T } | { readonly ok: false; readonly error: WireError };

const MAX_DEPTH = 128;
/** Largest accepted wire document in UTF-8 bytes (HTTP body or WS text frame alike), checked before scanning. */
export const WIRE_MAX_BYTES = 16 * 1024 * 1024;
const MAX_SAFE_DIGITS = "9007199254740991";
const utf8 = new TextDecoder("utf-8", { fatal: true });

class ScanFailure extends Error {
  constructor(
    readonly code: WireErrorCode,
    message: string,
    readonly path: string,
  ) {
    super(message);
  }
}

const isDigit = (c: number): boolean => c >= 48 && c <= 57;

const exceedsSafeInteger = (digits: string): boolean =>
  digits.length > MAX_SAFE_DIGITS.length || (digits.length === MAX_SAFE_DIGITS.length && digits > MAX_SAFE_DIGITS);

class Scanner {
  private i = 0;

  constructor(private readonly src: string) {}

  parseDocument(): unknown {
    this.ws();
    const value = this.value("$", 0);
    this.ws();
    if (this.i !== this.src.length) this.fail("syntax", "trailing characters after JSON value", "$");
    return value;
  }

  private fail(code: WireErrorCode, message: string, path: string): never {
    throw new ScanFailure(code, `${message} at offset ${String(this.i)}`, path);
  }

  private ws(): void {
    const s = this.src;
    while (this.i < s.length) {
      const c = s.charCodeAt(this.i);
      if (c === 32 || c === 9 || c === 10 || c === 13) this.i += 1;
      else break;
    }
  }

  private value(path: string, depth: number): unknown {
    if (depth > MAX_DEPTH) this.fail("too_deep", "nesting exceeds 128 levels", path);
    const c = this.src.charCodeAt(this.i);
    if (c === 123) return this.object(path, depth);
    if (c === 91) return this.array(path, depth);
    if (c === 34) return this.string(path);
    if (c === 45 || isDigit(c)) return this.number(path);
    if (this.src.startsWith("true", this.i)) return this.literal(4, true);
    if (this.src.startsWith("false", this.i)) return this.literal(5, false);
    if (this.src.startsWith("null", this.i)) return this.literal(4, null);
    return this.fail("syntax", "unexpected character", path);
  }

  private literal<T>(length: number, value: T): T {
    this.i += length;
    return value;
  }

  private object(path: string, depth: number): Record<string, unknown> {
    this.i += 1;
    const out = Object.create(null) as Record<string, unknown>;
    const seen = new Set<string>();
    this.ws();
    if (this.src.charCodeAt(this.i) === 125) {
      this.i += 1;
      return out;
    }
    for (;;) {
      this.ws();
      if (this.src.charCodeAt(this.i) !== 34) this.fail("syntax", "expected object key", path);
      const key = this.string(path);
      const childPath = `${path}.${key}`;
      if (seen.has(key)) this.fail("duplicate_key", `duplicate key "${key}"`, childPath);
      seen.add(key);
      this.ws();
      if (this.src.charCodeAt(this.i) !== 58) this.fail("syntax", "expected ':'", childPath);
      this.i += 1;
      this.ws();
      out[key] = this.value(childPath, depth + 1);
      this.ws();
      const sep = this.src.charCodeAt(this.i);
      this.i += 1;
      if (sep === 125) return out;
      if (sep !== 44) this.fail("syntax", "expected ',' or '}'", path);
    }
  }

  private array(path: string, depth: number): unknown[] {
    this.i += 1;
    const out: unknown[] = [];
    this.ws();
    if (this.src.charCodeAt(this.i) === 93) {
      this.i += 1;
      return out;
    }
    for (;;) {
      this.ws();
      out.push(this.value(`${path}[${String(out.length)}]`, depth + 1));
      this.ws();
      const sep = this.src.charCodeAt(this.i);
      this.i += 1;
      if (sep === 93) return out;
      if (sep !== 44) this.fail("syntax", "expected ',' or ']'", path);
    }
  }

  private string(path: string): string {
    const s = this.src;
    this.i += 1;
    let out = "";
    let runStart = this.i;
    for (;;) {
      if (this.i >= s.length) this.fail("syntax", "unterminated string", path);
      const c = s.charCodeAt(this.i);
      if (c === 34) {
        out += s.slice(runStart, this.i);
        this.i += 1;
        return out;
      }
      if (c < 0x20) this.fail("syntax", "control character in string", path);
      if (c >= 0xd800 && c <= 0xdfff) {
        const next = s.charCodeAt(this.i + 1);
        if (c <= 0xdbff && next >= 0xdc00 && next <= 0xdfff) {
          this.i += 2;
          continue;
        }
        this.fail("unpaired_surrogate", "unpaired surrogate in string", path);
      }
      if (c !== 92) {
        this.i += 1;
        continue;
      }
      out += s.slice(runStart, this.i);
      this.i += 1;
      const esc = s.charCodeAt(this.i);
      this.i += 1;
      switch (esc) {
        case 34:
          out += '"';
          break;
        case 92:
          out += "\\";
          break;
        case 47:
          out += "/";
          break;
        case 98:
          out += "\b";
          break;
        case 102:
          out += "\f";
          break;
        case 110:
          out += "\n";
          break;
        case 114:
          out += "\r";
          break;
        case 116:
          out += "\t";
          break;
        case 117:
          out += this.unicodeEscape(path);
          break;
        default:
          this.fail("syntax", "invalid escape", path);
      }
      runStart = this.i;
    }
  }

  private hex4(path: string): number {
    const text = this.src.slice(this.i, this.i + 4);
    if (!/^[0-9a-fA-F]{4}$/.test(text)) this.fail("syntax", "invalid \\u escape", path);
    this.i += 4;
    return Number.parseInt(text, 16);
  }

  private unicodeEscape(path: string): string {
    const unit = this.hex4(path);
    if (unit >= 0xdc00 && unit <= 0xdfff) this.fail("unpaired_surrogate", "lone low surrogate escape", path);
    if (unit < 0xd800 || unit > 0xdbff) return String.fromCharCode(unit);
    if (this.src.charCodeAt(this.i) !== 92 || this.src.charCodeAt(this.i + 1) !== 117) {
      this.fail("unpaired_surrogate", "lone high surrogate escape", path);
    }
    this.i += 2;
    const low = this.hex4(path);
    if (low < 0xdc00 || low > 0xdfff) this.fail("unpaired_surrogate", "high surrogate without low pair", path);
    return String.fromCharCode(unit, low);
  }

  private number(path: string): number {
    const s = this.src;
    const start = this.i;
    if (s.charCodeAt(this.i) === 45) this.i += 1;
    const intStart = this.i;
    if (s.charCodeAt(this.i) === 48) this.i += 1;
    else if (isDigit(s.charCodeAt(this.i))) while (isDigit(s.charCodeAt(this.i))) this.i += 1;
    else this.fail("syntax", "invalid number", path);
    const intDigits = s.slice(intStart, this.i);
    let integral = true;
    if (s.charCodeAt(this.i) === 46) {
      integral = false;
      this.i += 1;
      if (!isDigit(s.charCodeAt(this.i))) this.fail("syntax", "invalid fraction", path);
      while (isDigit(s.charCodeAt(this.i))) this.i += 1;
    }
    const e = s.charCodeAt(this.i);
    if (e === 101 || e === 69) {
      integral = false;
      this.i += 1;
      const sign = s.charCodeAt(this.i);
      if (sign === 43 || sign === 45) this.i += 1;
      if (!isDigit(s.charCodeAt(this.i))) this.fail("syntax", "invalid exponent", path);
      while (isDigit(s.charCodeAt(this.i))) this.i += 1;
    }
    if (integral && exceedsSafeInteger(intDigits)) {
      this.fail("unsafe_integer", "integer outside IEEE-754 safe range", path);
    }
    const value = Number(s.slice(start, this.i));
    if (!Number.isFinite(value)) this.fail("non_finite_number", "number overflows to infinity", path);
    return value;
  }
}

/** UTF-8 size of a wire document; a string is measured only when its UTF-16 length leaves the answer open. */
function exceedsWireCap(input: string | Uint8Array): boolean {
  if (typeof input !== "string") return input.byteLength > WIRE_MAX_BYTES;
  // Each UTF-16 unit encodes to 1..3 bytes (a surrogate pair's two units to 4).
  if (input.length > WIRE_MAX_BYTES) return true;
  return input.length * 3 > WIRE_MAX_BYTES && utf8ByteLength(input) > WIRE_MAX_BYTES;
}

/** Parses untrusted JSON (UTF-8 bytes or an already-decoded string) under the wire policy. */
export function scanWireJson(input: string | Uint8Array): WireResult<unknown> {
  if (exceedsWireCap(input)) {
    return { ok: false, error: { code: "too_large", message: `payload exceeds ${String(WIRE_MAX_BYTES)} bytes`, path: "$" } };
  }
  let source: string;
  if (typeof input === "string") {
    source = input;
  } else {
    try {
      source = utf8.decode(input);
    } catch {
      return { ok: false, error: { code: "invalid_utf8", message: "payload is not valid UTF-8", path: "$" } };
    }
  }
  try {
    return { ok: true, data: new Scanner(source).parseDocument() };
  } catch (failure) {
    if (failure instanceof ScanFailure) {
      return { ok: false, error: { code: failure.code, message: failure.message, path: failure.path } };
    }
    throw failure;
  }
}

/** Validates an already wire-scanned value against a valibot schema. */
export function decodeWireValue<S extends v.GenericSchema>(schema: S, value: unknown): WireResult<v.InferOutput<S>> {
  const parsed = v.safeParse(schema, value);
  if (parsed.success) return { ok: true, data: parsed.output };
  const issue = parsed.issues[0];
  const path = issue.path?.map((item) => String(item.key)).join(".") ?? "";
  return {
    ok: false,
    error: { code: "schema", message: issue.message, path: path === "" ? "$" : `$.${path}` },
  };
}

/** Raw wire scan followed by schema validation. */
export function decodeWire<S extends v.GenericSchema>(schema: S, input: string | Uint8Array): WireResult<v.InferOutput<S>> {
  const scanned = scanWireJson(input);
  return scanned.ok ? decodeWireValue(schema, scanned.data) : scanned;
}
