/** Throws with an actionable message when a full-stack E2E expectation does not hold. */
export function check(condition: unknown, message: string): asserts condition {
  if (!condition) throw new Error(`E2E assertion failed: ${message}`);
}

export function isRecord(value: unknown): value is Record<string, unknown> {
  return typeof value === "object" && value !== null && !Array.isArray(value);
}

/** Rejects values that are not canonical lowercase 8-4-4-4-12 UUIDs before they reach SQL. */
export function assertUuid(value: string, label: string): string {
  const groups = [8, 4, 4, 4, 12];
  if (value.length !== 36) throw new Error(`${label} is not a UUID: ${JSON.stringify(value)}`);
  let offset = 0;
  for (const [index, size] of groups.entries()) {
    if (index > 0) {
      if (value[offset] !== "-") throw new Error(`${label} is not a UUID: ${JSON.stringify(value)}`);
      offset += 1;
    }
    for (let position = 0; position < size; position += 1) {
      const character = value[offset];
      offset += 1;
      if (character === undefined || !isLowerHex(character)) {
        throw new Error(`${label} is not a UUID: ${JSON.stringify(value)}`);
      }
    }
  }
  return value;
}

/** Rejects anything that is not an exact-length lowercase hex identity before it reaches SQL. */
export function assertHexId(value: string, label: string, length: number): string {
  if (value.length !== length) throw new Error(`${label} is not a ${String(length)}-character hex id: ${JSON.stringify(value)}`);
  for (const character of value) {
    if (!isLowerHex(character)) throw new Error(`${label} is not a lowercase hex id: ${JSON.stringify(value)}`);
  }
  return value;
}

function isLowerHex(character: string): boolean {
  return (character >= "0" && character <= "9") || (character >= "a" && character <= "f");
}
