import assert from "node:assert/strict";
import { test } from "bun:test";
import { auditRuntimeToolchain } from "../checks/release-assets.ts";

const BASE = {
  dockerfiles: {
    "docker/control.Dockerfile": [
      "FROM elixir:1.20 AS build",
      "RUN true",
      "FROM debian:trixie-slim AS runtime",
      "COPY --from=build /app /app",
      "ENTRYPOINT [\"/app/bin/app\"]",
    ].join("\n"),
  },
  mixExs: "defmodule Example do\n  defp deps, do: [{:jason, \"~> 1.2\"}]\nend\n",
  goMod: "module example\n\ngo 1.27\n\nrequire modernc.org/sqlite v1.64.0\n",
};

test("runtime toolchain audit accepts clean runtime stages and build inputs", () => {
  assert.deepEqual(auditRuntimeToolchain(BASE), []);
});

test("must-fail: runtime toolchain audit rejects a runtime stage that installs a JDK", () => {
  const withJdk = {
    ...BASE,
    dockerfiles: {
      ...BASE.dockerfiles,
      "docker/bad.Dockerfile": [
        "FROM maven:3.9 AS build",
        "RUN true",
        "FROM debian:trixie-slim AS runtime",
        "RUN apt-get update && apt-get install -y default-jdk",
      ].join("\n"),
    },
  };
  const failures = auditRuntimeToolchain(withJdk);
  assert.ok(failures.some((failure) => /docker\/bad\.Dockerfile runtime stage runtime depends on jdk/i.test(failure)));
});

test("must-fail: runtime toolchain audit rejects Quint or JVM declarations in runtime manifests", () => {
  assert.ok(
    auditRuntimeToolchain({
      ...BASE,
      mixExs: "defp deps, do: [{:quint, \"~> 0.35\"}]\n",
    }).some((failure) => failure.includes("control/mix.exs declares quint")),
  );
  assert.ok(
    auditRuntimeToolchain({
      ...BASE,
      goMod: "module example\n\nrequire github.com/example/java-bridge v1.0.0\n",
    }).some((failure) => failure.includes("daemon/go.mod declares java")),
  );
});
