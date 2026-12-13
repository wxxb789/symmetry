import fs from "node:fs";
import path from "node:path";
import process from "node:process";
import { fileURLToPath } from "node:url";

const SCRIPT_DIR = path.dirname(fileURLToPath(import.meta.url));
const ROOT_DIR = path.resolve(SCRIPT_DIR, "../..");
const SOURCE_DIR = path.join(ROOT_DIR, "contracts", "v2");
const TARGET_DIR = path.join(ROOT_DIR, "daemon", "internal", "contracts", "schemas");

const schemaNames = fs
  .readdirSync(SOURCE_DIR)
  .filter((name) => name.endsWith(".schema.json"))
  .sort();

const checkOnly = process.argv.includes("--check");
let drift = 0;

fs.mkdirSync(TARGET_DIR, { recursive: true });
const existing = new Set(fs.readdirSync(TARGET_DIR).filter((name) => name.endsWith(".json")));

for (const name of schemaNames) {
  const source = fs.readFileSync(path.join(SOURCE_DIR, name));
  const target = path.join(TARGET_DIR, name);
  if (checkOnly) {
    const current = fs.existsSync(target) ? fs.readFileSync(target) : null;
    if (current === null || !current.equals(source)) {
      console.error(`drift: ${path.relative(ROOT_DIR, target)} is not the committed contracts/v2 schema`);
      drift += 1;
    }
    continue;
  }
  fs.writeFileSync(target, source);
  console.log(`copied ${name}`);
}

for (const name of existing) {
  if (!schemaNames.includes(name)) {
    if (checkOnly) {
      console.error(`drift: ${path.relative(ROOT_DIR, path.join(TARGET_DIR, name))} has no contracts/v2 source`);
      drift += 1;
    } else {
      fs.rmSync(path.join(TARGET_DIR, name));
    }
  }
}

if (drift > 0) process.exit(1);
if (checkOnly) console.log(`schemas in sync (${String(schemaNames.length)})`);
