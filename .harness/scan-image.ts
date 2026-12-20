import { inspectSavedImageTarFile } from "./lib/image-scan.ts";

const tarPaths = process.argv.slice(2);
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
