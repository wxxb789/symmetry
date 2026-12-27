import { runFormal } from "../lib/formal.ts";
import type { Check } from "../lib/types.ts";

const checks: Check[] = [{
  id: "formal.run-fence",
  title: "Run Fence and release seam safety, reachability, liveness and controls",
  group: "formal",
  async run(context) {
    const results: string[] = [];
    await runFormal(context, (result) => results.push(result));
    return { status: "PASS", detail: results.join("; ") };
  },
}];

export default checks;
