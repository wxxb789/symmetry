/** Insertion-ordered set that evicts its least recently touched key beyond `capacity`. */
export class LruSet<K> {
  private readonly keys = new Map<K, true>();

  constructor(readonly capacity: number) {}

  get size(): number {
    return this.keys.size;
  }

  has(key: K): boolean {
    return this.keys.has(key);
  }

  add(key: K): void {
    this.keys.delete(key);
    this.keys.set(key, true);
    if (this.keys.size > this.capacity) {
      const oldest = this.keys.keys().next();
      if (!oldest.done) this.keys.delete(oldest.value);
    }
  }
}

const isLowSurrogate = (c: number): boolean => c >= 0xdc00 && c <= 0xdfff;

/** Number of bytes `value` occupies as UTF-8, without allocating an encoded copy. */
export function utf8ByteLength(value: string): number {
  let bytes = 0;
  for (let i = 0; i < value.length; i += 1) {
    const c = value.charCodeAt(i);
    if (c < 0x80) bytes += 1;
    else if (c < 0x800) bytes += 2;
    else if (c >= 0xd800 && c <= 0xdbff && isLowSurrogate(value.charCodeAt(i + 1))) {
      bytes += 4;
      i += 1;
    } else bytes += 3;
  }
  return bytes;
}

/** Characters whose JSON/UTF-8 form is not exactly one byte. */
// eslint-disable-next-line no-control-regex -- JSON escapes control characters, so they must be matched.
const NOT_ONE_BYTE = /["\\\u0000-\u001f\u0080-\uffff]/g;

/** UTF-8 length of `value` as a JSON string literal (quotes and escapes included); visits only multi-byte characters. */
function jsonStringBytes(value: string): number {
  let bytes = value.length + 2;
  NOT_ONE_BYTE.lastIndex = 0;
  for (let match = NOT_ONE_BYTE.exec(value); match !== null; match = NOT_ONE_BYTE.exec(value)) {
    const i = match.index;
    const c = value.charCodeAt(i);
    if (c === 34 || c === 92 || c === 8 || c === 9 || c === 10 || c === 12 || c === 13) bytes += 1;
    else if (c < 0x20) bytes += 5;
    else if (c < 0x800) bytes += 1;
    else if (c >= 0xd800 && c <= 0xdbff && isLowSurrogate(value.charCodeAt(i + 1))) {
      bytes += 2;
      NOT_ONE_BYTE.lastIndex = i + 2;
    } else if (c >= 0xd800 && c <= 0xdfff) bytes += 5;
    else bytes += 2;
  }
  return bytes;
}

/** Serialized JSON size (UTF-8 bytes) of a decoded wire value; every nested field counts. */
export function jsonByteSize(value: unknown): number {
  let bytes = 0;
  const stack: unknown[] = [value];
  while (stack.length > 0) {
    const item = stack.pop();
    if (typeof item === "string") bytes += jsonStringBytes(item);
    else if (typeof item === "number") bytes += String(item).length;
    else if (Array.isArray(item)) {
      bytes += item.length === 0 ? 2 : 1 + item.length;
      for (const child of item) stack.push(child);
    } else if (typeof item === "object" && item !== null) {
      const entries = Object.entries(item);
      bytes += entries.length === 0 ? 2 : 1;
      for (const [key, child] of entries) {
        bytes += jsonStringBytes(key) + 2;
        stack.push(child);
      }
    } else bytes += item === false ? 5 : 4;
  }
  return bytes;
}
