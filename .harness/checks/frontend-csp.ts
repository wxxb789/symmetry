import path from "node:path";
import { bundleScripts, scanBundleSource, type BundleFinding } from "../lib/csp-bundle.ts";
import type { Check } from "../lib/types.ts";

const checks: Check[] = [
  {
    id: "frontend.zero-eval-bundle",
    title: "the built SPA ships no ajv, no new Function and no eval",
    group: "frontend",
    run(context) {
      const scripts = bundleScripts(path.join(context.root, "frontend", "dist"));
      if (scripts.length === 0) throw new Error("frontend/dist has no built JavaScript; run the frontend build first");
      const findings: BundleFinding[] = scripts.flatMap((script) => scanBundleSource(script.file, script.source));
      if (findings.length > 0) {
        throw new Error(
          `strict CSP forbids runtime schema codegen in the SPA bundle:\n${findings
            .map((entry) => `${path.relative(context.root, entry.file)}: ${entry.finding}`)
            .join("\n")}`,
        );
      }
      return { status: "PASS", detail: `${String(scripts.length)} scripts, 0 codegen sites` };
    },
  },
];

export default checks;
