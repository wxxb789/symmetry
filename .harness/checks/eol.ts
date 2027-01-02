import { assertOk } from "../lib/process.ts";
import type { Check } from "../lib/types.ts";

// `i/none` is an entry without any line ending (an empty file, one unterminated line, intent-to-add).
const ALLOWED: Record<string, true> = { "i/lf": true, "i/-text": true, "i/none": true };

export interface EolViolation {
  file: string;
  marker: string;
}

export interface EolFindings {
  violations: EolViolation[];
  malformed: string[];
}

export function findEolViolations(output: string): EolFindings {
  const violations: EolViolation[] = [];
  const malformed: string[] = [];
  for (const line of String(output).split("\n")) {
    if (line.trim().length === 0) continue;
    const separator = line.indexOf("\t");
    if (separator === -1) {
      malformed.push(line);
      continue;
    }
    const meta = line.slice(0, separator).trim().split(/\s+/);
    const file = line.slice(separator + 1);
    const marker = meta[0];
    if (!file || !marker?.startsWith("i/")) {
      malformed.push(line);
      continue;
    }
    if (!Object.hasOwn(ALLOWED, marker)) violations.push({ file, marker });
  }
  return { violations, malformed };
}

const checks: Check[] = [
  {
    id: "hygiene.eol",
    title: "tracked text files use LF line endings",
    group: "hygiene",
    async run(context) {
      const result = assertOk(await context.run("git", ["ls-files", "--eol"], { cwd: context.root }), "git ls-files --eol");
      const { violations, malformed } = findEolViolations(result.stdout);
      const tracked = result.stdout.split("\n").filter((line) => line.trim().length > 0).length;
      if (malformed.length > 0) throw new Error(`unparsable git ls-files --eol output:\n${malformed.join("\n")}`);
      if (violations.length > 0) {
        throw new Error(
          `tracked text files must be stored with LF line endings:\n${violations
            .map((entry) => `${entry.file} (${entry.marker})`)
            .join("\n")}`,
        );
      }
      if (tracked === 0) throw new Error("git ls-files --eol returned 0 tracked files");
      return { status: "PASS", detail: `${tracked} tracked paths` };
    },
  },
];

export default checks;
