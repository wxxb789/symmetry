import { mkdtempSync, rmSync } from "node:fs";
import { tmpdir } from "node:os";
import path from "node:path";
import { inspectSavedImageTarFile } from "./lib/image-scan.ts";
import { assertOk, runProcess } from "./lib/process.ts";

const args = process.argv.slice(2);
if (args[0] === "--images") {
  const images = args.slice(1);
  if (images.length === 0) {
    console.error("usage: bun run .harness/scan-image.ts --images <image:tag> [...]");
    process.exit(2);
  }
  const scratch = mkdtempSync(path.join(tmpdir(), "symmetry-release-image-scan-"));
  let failed = false;
  try {
    for (let index = 0; index < images.length; index += 1) {
      const image = images[index] ?? "";
      const tarPath = path.join(scratch, `image-${index}.tar`);
      assertOk(await runProcess("docker", ["save", "-o", tarPath, image], { timeoutMs: 300_000 }), `save ${image}`);
      const violations = inspectSavedImageTarFile(tarPath);
      rmSync(tarPath, { force: true });
      if (violations.length > 0) {
        console.error(
          `${image} contains forbidden runtime toolchain: ` +
            violations.map((v) => `${v.kind} ${v.path} (${v.reason})`).join("; "),
        );
        failed = true;
        break;
      }
      console.log(`PASS: ${image} layers free of java/JVM and Quint`);
    }
  } finally {
    rmSync(scratch, { recursive: true, force: true });
  }
  process.exit(failed ? 1 : 0);
}

const tarPaths = args;
if (tarPaths.length === 0) {
  console.error("usage: bun run .harness/scan-image.ts <saved-image.tar> [...]");
  process.exit(2);
}

for (const tarPath of tarPaths) {
  const violations = inspectSavedImageTarFile(tarPath);
  if (violations.length > 0) {
    console.error(
      `${tarPath} contains forbidden runtime toolchain: ` +
        violations.map((v) => `${v.kind} ${v.path} (${v.reason})`).join("; "),
    );
    process.exit(1);
  }
  console.log(`PASS: ${tarPath} layers free of java/JVM and Quint`);
}
