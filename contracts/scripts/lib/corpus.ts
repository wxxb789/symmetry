/**
 * The source of how the shared fixture corpus is classified: the directory layout
 * `fixtures/raw/{valid,invalid}` and `fixtures/schema/<schema>/{valid,invalid}`, plus the file-name
 * prefix that names a raw fixture's rejection class. `generate.ts` writes the result to
 * `generated/corpus-manifest.json`, which the Bun and Elixir runtimes read.
 *
 * The Go corpus test (`daemon/internal/contracts`) is meant to read the manifest as well. Until it
 * does, it walks the fixtures and keeps its own copy of the prefix rule, so this is not yet the only
 * statement; `contracts.parity-go` only requires Go's keys and verdicts to equal Bun's.
 */
import fs from "node:fs";
import path from "node:path";
import type { CorpusEntry } from "../../ts/schemas.ts";
import type { WireFailureCode } from "../../ts/wire-json.ts";

const BUCKETS = ["valid", "invalid"] as const;

/** A raw rejection fixture whose name matches no prefix is `invalid_json`. */
const RAW_CODE_PREFIXES: ReadonlyArray<readonly [prefix: string, code: WireFailureCode]> = [
  ["duplicate-key", "duplicate_key"],
  ["invalid-utf8", "invalid_utf8"],
  ["lone-", "invalid_utf8"],
  ["malformed-surrogate", "invalid_utf8"],
  ["unsafe-", "unsafe_integer"],
  ["trailing-garbage", "trailing_data"],
  ["oversized", "payload_too_large"],
];

const rawRejectionCode = (name: string): WireFailureCode =>
  RAW_CODE_PREFIXES.find(([prefix]) => name.startsWith(prefix))?.[1] ?? "invalid_json";

const names = (directory: string): string[] =>
  fs.existsSync(directory) ? fs.readdirSync(directory).filter((name) => !name.startsWith(".")).sort() : [];

/** Fixtures of one `{valid,invalid}` directory; anything outside that layout would go unjudged, so it throws. */
const bucketFiles = (directory: string): Array<{ bucket: (typeof BUCKETS)[number]; name: string }> => {
  const stray = names(directory).filter((name) => !BUCKETS.some((bucket) => bucket === name));
  if (stray.length > 0) throw new Error(`${directory}: unexpected corpus entries ${stray.join(", ")}`);
  return BUCKETS.flatMap((bucket) =>
    names(path.join(directory, bucket)).map((name) => {
      if (!name.endsWith(".json")) throw new Error(`${path.join(directory, bucket, name)}: fixtures are .json files`);
      return { bucket, name };
    }),
  );
};

export const buildCorpusManifest = (contractsDir: string, schemaNames: ReadonlySet<string>): CorpusEntry[] => {
  const fixtures = path.join(contractsDir, "fixtures");

  const raw = bucketFiles(path.join(fixtures, "raw")).map(({ bucket, name }): CorpusEntry => {
    const key = `raw/${bucket}/${name}`;
    const code = bucket === "valid" ? null : rawRejectionCode(name);
    return { key, path: `fixtures/${key}`, kind: "raw", schema: null, verdict: code ?? "ok", code };
  });

  const schema = names(path.join(fixtures, "schema")).flatMap((schemaName) => {
    if (!schemaNames.has(schemaName)) throw new Error(`fixtures/schema/${schemaName}: no generated schema of that name`);
    return bucketFiles(path.join(fixtures, "schema", schemaName)).map(({ bucket, name }): CorpusEntry => {
      const key = `schema/${schemaName}/${bucket}/${name}`;
      const verdict = bucket === "valid" ? "accepted" : "rejected";
      return { key, path: `fixtures/${key}`, kind: "schema", schema: schemaName, verdict, code: null };
    });
  });

  return [...raw, ...schema];
};
