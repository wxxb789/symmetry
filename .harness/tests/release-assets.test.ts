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

test("must-fail: runtime toolchain audit rejects a JVM runtime image selected through a top-level ARG", () => {
  const withArgImage = {
    ...BASE,
    dockerfiles: {
      ...BASE.dockerfiles,
      "docker/arg-image.Dockerfile": [
        "ARG RUNTIME_IMAGE=eclipse-temurin:25-jre",
        "FROM ${RUNTIME_IMAGE} AS runtime",
        "RUN true",
      ].join("\n"),
      "docker/arg-image-bare.Dockerfile": [
        "ARG RUNTIME_IMAGE=openjdk:25-jre",
        "FROM $RUNTIME_IMAGE AS runtime",
        "RUN true",
      ].join("\n"),
    },
  };
  const failures = auditRuntimeToolchain(withArgImage);
  assert.ok(
    failures.some((failure) => /docker\/arg-image\.Dockerfile runtime stage runtime depends on (?:temurin|jre|java)/i.test(failure)),
  );
  assert.ok(
    failures.some((failure) => /docker\/arg-image-bare\.Dockerfile runtime stage runtime depends on (?:openjdk|jre|java)/i.test(failure)),
  );
});

test("must-fail: runtime toolchain audit follows FROM <stage> inheritance into an ancestor that installs a JDK", () => {
  const withAncestorJdk = {
    ...BASE,
    dockerfiles: {
      ...BASE.dockerfiles,
      "docker/inherited.Dockerfile": [
        "FROM eclipse-temurin:25 AS base",
        "RUN apt-get update && apt-get install -y default-jdk",
        "FROM base AS runtime",
        "COPY --from=base /opt /opt",
      ].join("\n"),
    },
  };
  const failures = auditRuntimeToolchain(withAncestorJdk);
  assert.ok(
    failures.some((failure) => /docker\/inherited\.Dockerfile runtime stage runtime depends on (?:temurin|jdk)/i.test(failure)),
  );
});

test("must-fail: runtime toolchain audit follows COPY --from into a stage that installs a JDK or Quint", () => {
  const withCopiedJdk = {
    ...BASE,
    dockerfiles: {
      ...BASE.dockerfiles,
      "docker/copied-jdk.Dockerfile": [
        "FROM debian:trixie-slim AS build",
        "RUN apt-get update && apt-get install -y default-jdk",
        "FROM debian:trixie-slim AS runtime",
        "COPY --from=build /opt/app /opt/app",
        "ENTRYPOINT [\"/app/bin/app\"]",
      ].join("\n"),
      "docker/copied-quint.Dockerfile": [
        "FROM oven/bun:1.4.5 AS build",
        "RUN pnpm install --frozen-lockfile @informalsystems/quint@0.35.0",
        "FROM debian:trixie-slim AS runtime",
        "COPY --from=0 /opt/app /opt/app",
        "ENTRYPOINT [\"/app/bin/app\"]",
      ].join("\n"),
      "docker/transitive-jdk.Dockerfile": [
        "FROM debian:trixie-slim AS toolchain",
        "RUN apt-get update && apt-get install -y default-jdk",
        "FROM debian:trixie-slim AS build",
        "COPY --from=toolchain /opt/tools /opt/tools",
        "FROM debian:trixie-slim AS runtime",
        "COPY --from=build /opt/tools /opt/tools",
      ].join("\n"),
    },
  };
  const failures = auditRuntimeToolchain(withCopiedJdk);
  assert.ok(
    failures.some((failure) => /docker\/copied-jdk\.Dockerfile runtime stage runtime depends on jdk/i.test(failure)),
  );
  assert.ok(
    failures.some((failure) => /docker\/copied-quint\.Dockerfile runtime stage runtime depends on quint/i.test(failure)),
  );
  assert.ok(
    failures.some((failure) => /docker\/transitive-jdk\.Dockerfile runtime stage runtime depends on jdk/i.test(failure)),
  );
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
