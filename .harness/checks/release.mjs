import path from "node:path";
import { assertOk } from "../lib/process.mjs";

export default [
  {
    id: "release.assets",
    title: "release workflows, artifact matrix and production env parity",
    group: "release",
    async run(context) {
      const script = path.join(context.root, ".harness", "checks", "release-assets.mjs");
      const result = assertOk(await context.run(context.node, [script], { cwd: context.root, timeoutMs: 120000 }), "release assets");
      return { status: "PASS", detail: result.stdout.trim().split("\n").at(-1) ?? "" };
    },
  },
];
