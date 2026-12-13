import path from "node:path";
import process from "node:process";
import { spawnSync } from "node:child_process";
import { fileURLToPath } from "node:url";

const SCRIPT_DIR = path.dirname(fileURLToPath(import.meta.url));
const ROOT_DIR = path.resolve(SCRIPT_DIR, "../..");

const shellQuote = (value: string): string => (/^[A-Za-z0-9_./:\\-]+$/.test(value) ? value : `"${value.replaceAll('"', '\\"')}"`);

const run = (label: string, command: string, args: readonly string[], cwd: string, env: NodeJS.ProcessEnv = {}, shell = process.platform === "win32"): void => {
  console.log(`\n== ${label}: ${command} ${args.join(" ")}`);
  const result = shell
    ? spawnSync(`${shellQuote(command)} ${args.map(shellQuote).join(" ")}`, {
        cwd,
        env: { ...process.env, ...env },
        stdio: "inherit",
        shell: true,
      })
    : spawnSync(command, [...args], {
        cwd,
        env: { ...process.env, ...env },
        stdio: "inherit",
      });
  if (result.error) {
    console.error(`${label}: failed to start ${command}: ${result.error.message}`);
    process.exit(1);
  }
  if (result.status !== 0) {
    console.error(`${label}: exit ${String(result.status)}`);
    process.exit(result.status ?? 1);
  }
};

const goEnv: NodeJS.ProcessEnv = { ...process.env };
delete goEnv["GOROOT"];
run("schema sync", process.execPath, [path.join(SCRIPT_DIR, "generate.ts"), "--check"], ROOT_DIR, {}, false);
run("go contracts", process.env["SYMMETRY_GO"] ?? "go", ["test", "./internal/contracts", "-count=1"], path.join(ROOT_DIR, "daemon"), goEnv);
run("elixir contracts", process.env["SYMMETRY_MIX"] ?? "mix", ["run", "--no-start", path.join(SCRIPT_DIR, "elixir_check.exs")], path.join(ROOT_DIR, "control"), {
  SYMMETRY_CONTRACTS_DIR: path.join(ROOT_DIR, "contracts"),
});
console.log("\ncontracts:check passed");
