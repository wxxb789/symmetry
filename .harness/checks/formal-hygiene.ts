import { readdirSync } from "node:fs";
import path from "node:path";
import type { Node } from "typescript/unstable/ast";
import type { Check } from "../lib/types.ts";

const forbiddenNames = { stdout: true, stderr: true, RegExp: true };
const forbiddenMethods = { match: true, matchAll: true, exec: true, test: true };

export async function checkFormalEvidenceSource(root: string) {
  // Other gate groups do not install the TypeScript compiler.
  const [{ API }, ast] = await Promise.all([import("typescript/unstable/async"), import("typescript/unstable/ast")]);
  const paths = readdirSync(path.join(root, ".harness/lib"))
    .filter((name) => name.startsWith("formal") && name.endsWith(".ts"))
    .map((name) => `.harness/lib/${name}`);
  paths.push(".harness/checks/formal.ts");
  const config = path.join(root, "tsconfig.harness.json");
  const api = new API({ cwd: root });
  try {
    const snapshot = await api.updateSnapshot({ openProjects: [config] });
    try {
      const program = snapshot.getProject(config)?.program;
      if (!program) throw new Error("formal hygiene: TypeScript did not open the harness project");
      const violations: string[] = [];
      for (const relative of paths) {
        const file = await program.getSourceFile(path.join(root, relative));
        if (!file) throw new Error(`formal hygiene: compiler did not load ${relative}`);
        const visit = (node: Node): void => {
          let forbidden: string | undefined;
          if (node.kind === ast.SyntaxKind.RegularExpressionLiteral) forbidden = "regular expression";
          if (ast.isIdentifier(node) && Object.hasOwn(forbiddenNames, node.text)) forbidden = node.text;
          if (ast.isPropertyAccessExpression(node) && Object.hasOwn(forbiddenMethods, node.name.text)) forbidden = node.name.text;
          if (ast.isElementAccessExpression(node) && ast.isStringLiteralLikeNode(node.argumentExpression)) {
            const name = node.argumentExpression.text;
            if (Object.hasOwn(forbiddenNames, name) || Object.hasOwn(forbiddenMethods, name)) forbidden = name;
          }
          if (ast.isBindingElement(node) && node.propertyName && ast.isStringLiteralLikeNode(node.propertyName)) {
            const name = node.propertyName.text;
            if (Object.hasOwn(forbiddenNames, name) || Object.hasOwn(forbiddenMethods, name)) forbidden = name;
          }
          if (forbidden) violations.push(`${relative}: ${forbidden} is not allowed in formal verdict code`);
          node.forEachChild(visit);
        };
        visit(file);
      }
      return violations;
    } finally {
      await snapshot.dispose();
    }
  } finally {
    await api.close();
  }
}

const formalHygiene: Check = {
  id: "hygiene.formal-verdict-source",
  title: "formal verdicts do not inspect console streams or use regular expressions",
  group: "hygiene",
  async run({ root }) {
    const violations = await checkFormalEvidenceSource(root);
    if (violations.length) return { status: "FAIL", detail: violations.join("\n") };
    return { status: "PASS" };
  },
};

export default formalHygiene;
