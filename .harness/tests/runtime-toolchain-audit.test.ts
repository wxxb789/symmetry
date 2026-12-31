import assert from "node:assert/strict";
import { test } from "bun:test";
import { auditRuntimeToolchain } from "../checks/release-assets.ts";

const audit = (dockerfile: string, mixExs = "", goMod = ""): string[] =>
  auditRuntimeToolchain({ dockerfiles: { Dockerfile: dockerfile }, mixExs, goMod });

test("a toolchain used only to build never reaches the runtime", () => {
  const dockerfile = "FROM eclipse-temurin:25 AS formal\nRUN quint test\nFROM alpine AS build\nRUN make\nFROM alpine\nCOPY --from=build /out /out\n";
  assert.deepEqual(audit(dockerfile, 'version: "1.0.0"', "module daemon"), []);
});

test("Java or Quint in anything a runtime stage is made of is rejected", () => {
  const cases: Array<[string, string]> = [
    ["its own instructions", "FROM alpine\nRUN apk add openjdk\n"],
    ["a continued instruction", "FROM alpine\nRUN apk add \\\n  openjdk\n"],
    ["an ARG base image", "ARG BASE=eclipse-temurin:25\nFROM ${BASE}\n"],
    ["an inherited stage", "FROM alpine AS base\nRUN apk add openjdk\nFROM base AS middle\nFROM middle\n"],
    ["a transitive COPY --from by name", "FROM alpine AS tools\nRUN add quint\nFROM alpine AS mid\nCOPY --from=tools /a /a\nFROM alpine\nCOPY --from=mid /a /a\n"],
    ["a COPY --from by index", "FROM alpine\nRUN apk add openjdk\nFROM alpine\nCOPY --from=0 /a /a\n"],
    ["a stage named runtime that is not last", "FROM alpine AS runtime\nRUN apk add openjdk\nFROM alpine AS extra\n"],
  ];
  for (const [label, dockerfile] of cases) assert.equal(audit(dockerfile).length, 1, label);
  assert.match(audit("FROM alpine\n", '{:quint, "~> 1.0"}').join(), /mix\.exs declares quint/);
  assert.match(audit("FROM alpine\n", "", "require tlc v1.0.0").join(), /go\.mod declares tlc/);
});
