import type { Check } from "../lib/types.ts";

const checks: Check[] = [
  {
    id: "release.assets",
    title: "release workflows, artifact matrix and production env parity",
    group: "release",
    async run(context) {
      // Dynamic import keeps yaml optional for groups that run without node_modules.
      const { auditRelease } = await import("./release-assets.ts");
      const { failures, summary } = auditRelease(context.root);
      if (failures.length > 0) throw new Error(failures.join("\n"));
      return { status: "PASS", detail: summary };
    },
  },
];

export default checks;
