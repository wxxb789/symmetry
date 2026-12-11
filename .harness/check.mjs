#!/usr/bin/env node
import { realpathSync } from "node:fs";
import path from "node:path";
import process from "node:process";
import { fileURLToPath } from "node:url";
import { makeContext } from "./lib/process.mjs";
import { executeChecks, renderHuman, renderJSON } from "./lib/report.mjs";
import controlChecks from "./checks/control.mjs";
import daemonChecks from "./checks/daemon.mjs";
import containersChecks from "./checks/containers.mjs";
import contractsChecks from "./checks/contracts.mjs";
import frontendChecks from "./checks/frontend.mjs";
import hygieneChecks from "./checks/hygiene.mjs";
import releaseChecks from "./checks/release.mjs";

const SELF = fileURLToPath(import.meta.url);
const REAL_SELF = realpathSync.native(SELF);
const ROOT = path.dirname(path.dirname(REAL_SELF));

const MODULES = [controlChecks, daemonChecks, containersChecks, contractsChecks, frontendChecks, hygieneChecks, releaseChecks];

export const CHECKS = buildChecks(MODULES);
export const GROUPS = buildGroups(CHECKS);
const BY_ID = new Map(CHECKS.map((check) => [check.id, check]));

function buildChecks(modules) {
  const checks = modules.flat();
  const ids = new Set();
  for (const check of checks) {
    if (typeof check.id !== "string" || !/^[a-z0-9]+(?:[.-][a-z0-9]+)*$/.test(check.id)) {
      throw new Error(`invalid check id: ${JSON.stringify(check.id)}`);
    }
    if (ids.has(check.id)) throw new Error(`duplicate check id: ${check.id}`);
    if (typeof check.group !== "string" || check.group.length === 0) throw new Error(`check ${check.id} has no group`);
    if (typeof check.title !== "string" || check.title.length === 0) throw new Error(`check ${check.id} has no title`);
    if (typeof check.run !== "function") throw new Error(`check ${check.id} has no run function`);
    ids.add(check.id);
  }
  return checks;
}

function buildGroups(checks) {
  const groups = {};
  for (const check of checks) {
    (groups[check.group] ??= []).push(check.id);
  }
  return groups;
}

const USAGE = `usage: node .harness/check.mjs [--group <name>] [--list] [--json] [--help]

  --group <name>  run the checks for one CI job group
  --list          print groups and check ids
  --json          machine-readable result ({schema_version: 1, ok, partial, checks})
  --help          print this usage

Groups: ${Object.keys(GROUPS).join(", ")}`;

export function parseArgs(argv) {
  const parsed = { group: null, list: false, json: false, help: false };
  const seen = new Set();
  for (let index = 0; index < argv.length; index += 1) {
    const argument = argv[index];
    const setOnce = (flag) => {
      if (seen.has(flag)) throw new Error(`duplicate argument: --${flag}`);
      seen.add(flag);
    };
    if (argument === "--group" || argument.startsWith("--group=")) {
      setOnce("group");
      const value = argument === "--group" ? argv[index + 1] : argument.slice("--group=".length);
      if (argument === "--group") index += 1;
      if (!value || value.startsWith("--")) throw new Error("--group requires a group name");
      parsed.group = value;
      continue;
    }
    if (argument === "--list") {
      setOnce("list");
      parsed.list = true;
      continue;
    }
    if (argument === "--json") {
      setOnce("json");
      parsed.json = true;
      continue;
    }
    if (argument === "--help" || argument === "-h") {
      setOnce("help");
      parsed.help = true;
      continue;
    }
    throw new Error(`unknown argument: ${argument}`);
  }
  if (parsed.help && seen.size > 1) throw new Error("--help cannot be combined with other arguments");
  if (parsed.list && (parsed.group !== null || parsed.json)) throw new Error("--list cannot be combined with --group or --json");
  return parsed;
}

function listOutput() {
  const lines = ["groups:"];
  for (const [group, ids] of Object.entries(GROUPS)) lines.push(`  ${group.padEnd(16)} ${ids.join(", ")}`);
  lines.push("", "checks:");
  for (const check of CHECKS) lines.push(`  ${check.id.padEnd(28)} ${check.group.padEnd(16)} ${check.title}`);
  return `${lines.join("\n")}\n`;
}

export async function main(argv = process.argv.slice(2), { stdout = process.stdout, stderr = process.stderr } = {}) {
  let parsed;
  try {
    parsed = parseArgs(argv);
  } catch (error) {
    stderr.write(`${error.message}\n\n${USAGE}\n`);
    return 2;
  }
  if (parsed.help) {
    stdout.write(`${USAGE}\n`);
    return 0;
  }
  if (parsed.list) {
    stdout.write(listOutput());
    return 0;
  }
  let selected;
  if (parsed.group === null) {
    selected = CHECKS;
  } else {
    const ids = GROUPS[parsed.group];
    if (!ids) {
      stderr.write(`unknown group: ${parsed.group}\n\n${USAGE}\n`);
      return 2;
    }
    selected = ids.map((id) => BY_ID.get(id));
  }
  const context = makeContext(ROOT);
  context.groups = GROUPS;
  let rendered;
  try {
    rendered = await executeChecks(selected, context);
  } catch (error) {
    stderr.write(`harness could not run: ${error instanceof Error ? error.message : String(error)}\n`);
    return 2;
  }
  if (parsed.json) stdout.write(`${renderJSON(rendered)}\n`);
  else stdout.write(renderHuman({ title: "symmetry gate", ...rendered }));
  return rendered.ok ? 0 : 1;
}

function isDirectRun() {
  if (!process.argv[1]) return false;
  try {
    return realpathSync.native(path.resolve(process.argv[1])) === REAL_SELF;
  } catch {
    return false;
  }
}

if (isDirectRun()) {
  const code = await main();
  process.exitCode = code;
}
