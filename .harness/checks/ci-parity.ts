import { readFileSync } from "node:fs";
import path from "node:path";
import { verifyCiParity } from "../lib/ci-parity.ts";
import type { Check } from "../lib/types.ts";

const checks: Check[] = [
  {
    id: "hygiene.ci-parity",
    title: "every ci.yml job calls exactly one harness group and restates no check",
    group: "hygiene",
    async run(context) {
      const file = path.join(context.root, ".github", "workflows", "ci.yml");
      const findings = await verifyCiParity(readFileSync(file, "utf8"), { groups: context.groups });
      if (findings.length > 0) throw new Error(findings.join("\n"));
      return { status: "PASS", detail: `${Object.keys(context.groups).length} jobs` };
    },
  },
];

export default checks;
