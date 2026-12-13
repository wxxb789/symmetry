import fs from "node:fs";
import path from "node:path";
import openapiTS, { astToString } from "openapi-typescript";

const [, , input, output] = process.argv;
if (input === undefined || output === undefined) {
  throw new Error("usage: openapi-types.ts <openapi.json> <openapi.d.ts>");
}

const document = JSON.parse(fs.readFileSync(input, "utf8")) as Record<string, unknown>;
const ast = await openapiTS(document as Parameters<typeof openapiTS>[0], {
  alphabetize: true,
  immutable: true,
  exportType: true,
});
fs.mkdirSync(path.dirname(output), { recursive: true });
fs.writeFileSync(output, astToString(ast));
