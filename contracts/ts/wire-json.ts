export type WireFailureCode =
  | "invalid_utf8"
  | "invalid_json"
  | "duplicate_key"
  | "unsafe_integer"
  | "trailing_data"
  | "payload_too_large";

export type WireScanResult =
  | { ok: true }
  | { ok: false; code: WireFailureCode; message: string; offset: number };

const utf8Decoder = new TextDecoder("utf-8", { fatal: true, ignoreBOM: true });
const maxInputBytes = 1_048_576;
const maxDepth = 256;
const maxSafeIntegerDigits = "9007199254740991";
const simpleEscapes: Record<string, string> = {
  '"': '"',
  "\\": "\\",
  "/": "/",
  b: "\b",
  f: "\f",
  n: "\n",
  r: "\r",
  t: "\t",
};
const numberPattern = /-?(?:0|[1-9][0-9]*)(?:\.[0-9]+)?(?:[eE][+-]?[0-9]+)?/y;
const integerPattern = /^-?[0-9]+$/;

class WireFailure extends Error {
  readonly code: WireFailureCode;
  readonly offset: number;

  constructor(code: WireFailureCode, offset: number, message: string) {
    super(message);
    this.name = "WireFailure";
    this.code = code;
    this.offset = offset;
  }
}

const isUnsafeIntegerLexeme = (lexeme: string): boolean => {
  const digits = lexeme.startsWith("-") ? lexeme.slice(1) : lexeme;
  if (digits.length !== maxSafeIntegerDigits.length) {
    return digits.length > maxSafeIntegerDigits.length;
  }
  return digits > maxSafeIntegerDigits;
};

const hexValue = (code: number): number => {
  if (code >= 0x30 && code <= 0x39) return code - 0x30;
  if (code >= 0x41 && code <= 0x46) return code - 0x41 + 10;
  if (code >= 0x61 && code <= 0x66) return code - 0x61 + 10;
  return -1;
};

class JsonScanner {
  private index = 0;
  private readonly text: string;

  constructor(text: string) {
    this.text = text;
  }

  scanDocument(): void {
    this.skipWhitespace();
    this.scanValue(0);
    this.skipWhitespace();
    if (this.index !== this.text.length) {
      throw new WireFailure("trailing_data", this.index, "JSON document has trailing data");
    }
  }

  private fail(code: WireFailureCode, message: string): never {
    throw new WireFailure(code, this.index, message);
  }

  private skipWhitespace(): void {
    while (this.index < this.text.length) {
      const code = this.text.charCodeAt(this.index);
      if (code !== 0x20 && code !== 0x09 && code !== 0x0a && code !== 0x0d) return;
      this.index += 1;
    }
  }

  private scanValue(depth: number): void {
    if (depth > maxDepth) this.fail("invalid_json", "JSON nesting exceeds the supported depth");
    if (this.index >= this.text.length) this.fail("invalid_json", "unexpected end of JSON document");
    const character = this.text[this.index];
    if (character === "{") return this.scanObject(depth);
    if (character === "[") return this.scanArray(depth);
    if (character === '"') {
      this.scanString();
      return;
    }
    if (character === "-" || (character !== undefined && character >= "0" && character <= "9")) {
      this.scanNumber();
      return;
    }
    if (this.text.startsWith("true", this.index)) {
      this.index += 4;
      return;
    }
    if (this.text.startsWith("false", this.index)) {
      this.index += 5;
      return;
    }
    if (this.text.startsWith("null", this.index)) {
      this.index += 4;
      return;
    }
    this.fail("invalid_json", "invalid JSON value");
  }

  private scanObject(depth: number): void {
    this.index += 1;
    this.skipWhitespace();
    if (this.text[this.index] === "}") {
      this.index += 1;
      return;
    }
    const seen = new Set<string>();
    for (;;) {
      this.skipWhitespace();
      if (this.text[this.index] !== '"') this.fail("invalid_json", "object member name must be a string");
      const name = this.scanString();
      if (seen.has(name)) this.fail("duplicate_key", `duplicate JSON object member ${JSON.stringify(name)}`);
      seen.add(name);
      this.skipWhitespace();
      if (this.text[this.index] !== ":") this.fail("invalid_json", "expected ':' after object member name");
      this.index += 1;
      this.skipWhitespace();
      this.scanValue(depth + 1);
      this.skipWhitespace();
      const separator = this.text[this.index];
      if (separator === ",") {
        this.index += 1;
        continue;
      }
      if (separator === "}") {
        this.index += 1;
        return;
      }
      this.fail("invalid_json", "expected ',' or '}' in object");
    }
  }

  private scanArray(depth: number): void {
    this.index += 1;
    this.skipWhitespace();
    if (this.text[this.index] === "]") {
      this.index += 1;
      return;
    }
    for (;;) {
      this.skipWhitespace();
      this.scanValue(depth + 1);
      this.skipWhitespace();
      const separator = this.text[this.index];
      if (separator === ",") {
        this.index += 1;
        continue;
      }
      if (separator === "]") {
        this.index += 1;
        return;
      }
      this.fail("invalid_json", "expected ',' or ']' in array");
    }
  }

  private scanString(): string {
    this.index += 1;
    let value = "";
    let chunkStart = this.index;
    for (;;) {
      if (this.index >= this.text.length) this.fail("invalid_json", "unterminated JSON string");
      const code = this.text.charCodeAt(this.index);
      if (code === 0x22) {
        value += this.text.slice(chunkStart, this.index);
        this.index += 1;
        return value;
      }
      if (code < 0x20) this.fail("invalid_json", "unescaped control character in JSON string");
      if (code !== 0x5c) {
        this.index += 1;
        continue;
      }
      value += this.text.slice(chunkStart, this.index);
      this.index += 1;
      const escape = this.text[this.index];
      if (escape === undefined) this.fail("invalid_json", "unterminated JSON escape");
      const mapped = simpleEscapes[escape];
      if (mapped !== undefined) {
        value += mapped;
        this.index += 1;
        chunkStart = this.index;
        continue;
      }
      if (escape !== "u") this.fail("invalid_json", "invalid JSON escape");
      this.index += 1;
      const unit = this.readHexUnit();
      if (unit >= 0xd800 && unit <= 0xdbff) {
        if (this.text[this.index] !== "\\" || this.text[this.index + 1] !== "u") {
          this.fail("invalid_utf8", "lone UTF-16 high surrogate escape");
        }
        this.index += 2;
        const low = this.readHexUnit();
        if (low < 0xdc00 || low > 0xdfff) this.fail("invalid_utf8", "invalid UTF-16 surrogate pair escape");
        value += String.fromCharCode(unit, low);
      } else if (unit >= 0xdc00 && unit <= 0xdfff) {
        this.fail("invalid_utf8", "lone UTF-16 low surrogate escape");
      } else {
        value += String.fromCharCode(unit);
      }
      chunkStart = this.index;
    }
  }

  private readHexUnit(): number {
    const digits = this.text.slice(this.index, this.index + 4);
    if (digits.length !== 4) this.fail("invalid_json", "truncated \\u escape");
    let unit = 0;
    for (let position = 0; position < 4; position += 1) {
      const digit = hexValue(digits.charCodeAt(position));
      if (digit < 0) this.fail("invalid_json", "invalid \\u escape hex digit");
      unit = unit * 16 + digit;
    }
    this.index += 4;
    return unit;
  }

  private scanNumber(): void {
    const start = this.index;
    if (this.text[this.index] === "-") this.index += 1;
    if (this.text[this.index] === "0") {
      const next = this.text[this.index + 1];
      if (next !== undefined && next >= "0" && next <= "9") {
        this.fail("invalid_json", "leading zeros are not allowed in JSON numbers");
      }
    }
    this.index = start;
    numberPattern.lastIndex = this.index;
    const match = numberPattern.exec(this.text);
    if (match === null) this.fail("invalid_json", "invalid JSON number");
    const lexeme = match[0];
    this.index += lexeme.length;
    if (integerPattern.test(lexeme) && isUnsafeIntegerLexeme(lexeme)) {
      this.fail("unsafe_integer", "integer exceeds the JSON safe-integer range");
    }
    if (!integerPattern.test(lexeme) && !Number.isFinite(Number(lexeme))) {
      this.fail("invalid_json", "number exceeds the finite double range");
    }
  }
}

const scanDecodedText = (text: string): WireScanResult => {
  try {
    new JsonScanner(text).scanDocument();
    return { ok: true };
  } catch (error) {
    if (error instanceof WireFailure) {
      return { ok: false, code: error.code, message: error.message, offset: error.offset };
    }
    throw error;
  }
};

const decodeUtf8 = (bytes: Uint8Array): string | null => {
  try {
    return utf8Decoder.decode(bytes);
  } catch {
    return null;
  }
};

const invalidUtf8Failure: Extract<WireScanResult, { ok: false }> = {
  ok: false,
  code: "invalid_utf8",
  message: "payload is not valid UTF-8",
  offset: 0,
};

const tooLargeFailure: Extract<WireScanResult, { ok: false }> = {
  ok: false,
  code: "payload_too_large",
  message: "payload exceeds the 1 MiB wire cap",
  offset: 0,
};

export const scanWireJson = (bytes: Uint8Array): WireScanResult => {
  if (bytes.length > maxInputBytes) return tooLargeFailure;
  const text = decodeUtf8(bytes);
  if (text === null) return invalidUtf8Failure;
  return scanDecodedText(text);
};

export const parseWireJson = (bytes: Uint8Array): { ok: true; value: unknown } | Extract<WireScanResult, { ok: false }> => {
  if (bytes.length > maxInputBytes) return tooLargeFailure;
  const text = decodeUtf8(bytes);
  if (text === null) return invalidUtf8Failure;
  const scan = scanDecodedText(text);
  if (!scan.ok) return scan;
  return { ok: true, value: JSON.parse(text) };
};

export const isWireObject = (value: unknown): value is Record<string, unknown> =>
  value !== null && typeof value === "object" && !Array.isArray(value);
