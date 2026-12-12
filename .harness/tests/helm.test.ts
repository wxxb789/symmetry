import assert from "node:assert/strict";
import { test } from "bun:test";
import {
  chartVersionFromMixExs,
  disallowedApiVersions,
  environmentEntries,
  environmentParityFailures,
  parseRenderedDocuments,
} from "../checks/helm.ts";

const controlContainer = (env: unknown[]): Record<string, unknown> => ({ name: "control", env });
const migrateContainer = (env: unknown[]): Record<string, unknown> => ({ name: "migrate", env });

test("parseRenderedDocuments splits Helm document separators and skips empty chunks", () => {
  const documents = parseRenderedDocuments([
    "---",
    "# Source: symmetry/templates/service.yaml",
    "apiVersion: v1",
    "kind: Service",
    "metadata:",
    "  name: symmetry",
    "---",
    "apiVersion: apps/v1",
    "kind: Deployment",
    "metadata:",
    "  name: symmetry",
    "---",
    "",
  ].join("\n"));

  assert.deepEqual(documents.map((document) => document.kind), ["Service", "Deployment"]);
  assert.equal(documents[1]?.apiVersion, "apps/v1");
});

test("parseRenderedDocuments rejects documents that are not mappings", () => {
  assert.throws(() => parseRenderedDocuments("---\n- one\n- two\n"), /not a YAML mapping/);
});

test("chartVersionFromMixExs reads the project version regardless of a trailing comma", () => {
  assert.equal(chartVersionFromMixExs('version: "0.2.0",\n'), "0.2.0");
});

test("chartVersionFromMixExs fails when the project version is not semantic", () => {
  assert.throws(() => chartVersionFromMixExs("app: :symmetry_control\n"), /MAJOR.MINOR.PATCH/);
});

test("disallowedApiVersions accepts the standard Kubernetes API groups", () => {
  const documents = [
    { apiVersion: "apps/v1", kind: "Deployment" },
    { apiVersion: "batch/v1", kind: "Job" },
    { apiVersion: "policy/v1", kind: "PodDisruptionBudget" },
    { apiVersion: "autoscaling/v2", kind: "HorizontalPodAutoscaler" },
  ];

  assert.deepEqual(disallowedApiVersions(documents), []);
});

test("disallowedApiVersions reports vendor CRDs and unknown API groups", () => {
  const failures = disallowedApiVersions([
    { apiVersion: "traefik.io/v1alpha1", kind: "IngressRoute" },
    { apiVersion: "apiextensions.k8s.io/v1", kind: "CustomResourceDefinition" },
  ]);

  assert.equal(failures.length, 2);
  assert.match(failures[0] ?? "", /IngressRoute/);
});

test("environmentParityFailures accepts identical Deployment and Job environments", () => {
  const shared = [
    { name: "PHX_SERVER", value: "true" },
    { name: "SECRET_KEY_BASE", valueFrom: { secretKeyRef: { name: "symmetry-control", key: "SECRET_KEY_BASE" } } },
  ];

  assert.deepEqual(environmentParityFailures(controlContainer(shared), migrateContainer(shared)), []);
});

test("environmentParityFailures reports a variable the Job does not inherit", () => {
  const shared = [
    { name: "PHX_SERVER", value: "true" },
    { name: "SECRET_KEY_BASE", valueFrom: { secretKeyRef: { name: "symmetry-control", key: "SECRET_KEY_BASE" } } },
  ];
  const failures = environmentParityFailures(
    controlContainer([...shared, { name: "PGPASSWORD", valueFrom: { secretKeyRef: { name: "symmetry-control", key: "PGPASSWORD" } } }]),
    migrateContainer(shared),
  );

  assert.equal(failures.length, 1);
  assert.match(failures[0] ?? "", /PGPASSWORD/);
});

test("environmentParityFailures reports the same name carrying a different Secret key", () => {
  const failures = environmentParityFailures(
    controlContainer([
      { name: "SECRET_KEY_BASE", valueFrom: { secretKeyRef: { name: "symmetry-control", key: "SECRET_KEY_BASE" } } },
    ]),
    migrateContainer([
      { name: "SECRET_KEY_BASE", valueFrom: { secretKeyRef: { name: "symmetry-control", key: "STALE" } } },
    ]),
  );

  assert.match(failures[0] ?? "", /different values or Secret references/);
});

test("environmentEntries separates literal values from Secret references", () => {
  const entries = environmentEntries({
    env: [
      { name: "PORT", value: "4000" },
      { name: "RELEASE_COOKIE", valueFrom: { secretKeyRef: { name: "symmetry-control", key: "RELEASE_COOKIE" } } },
    ],
  });

  assert.deepEqual(entries, [
    { name: "PORT", value: "4000", secretName: null, secretKey: null },
    { name: "RELEASE_COOKIE", value: null, secretName: "symmetry-control", secretKey: "RELEASE_COOKIE" },
  ]);
});
