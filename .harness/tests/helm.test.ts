import assert from "node:assert/strict";
import { test } from "bun:test";
import {
  chartVersionFromMixExs,
  disallowedApiVersions,
  environmentEntries,
  environmentParityFailures,
  parseRenderedDocuments,
  serviceAccountHookFailures,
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

test("environmentParityFailures accepts matching app env when Job disables Erlang distribution", () => {
  const shared = [
    { name: "PHX_SERVER", value: "true" },
    { name: "SECRET_KEY_BASE", valueFrom: { secretKeyRef: { name: "symmetry-control", key: "SECRET_KEY_BASE" } } },
  ];
  const deploymentEnv = [
    ...shared,
    { name: "POD_IP", valueFrom: { fieldRef: { fieldPath: "status.podIP" } } },
    { name: "RELEASE_DISTRIBUTION", value: "name" },
    { name: "RELEASE_NODE", value: "symmetry_control@$(POD_IP)" },
    { name: "RELEASE_COOKIE", valueFrom: { secretKeyRef: { name: "symmetry-control", key: "RELEASE_COOKIE" } } },
    { name: "DNS_CLUSTER_QUERY", value: "symmetry-headless.symmetry.svc.cluster.local" },
    { name: "ERL_FLAGS", value: "-kernel inet_dist_listen_min 9100 inet_dist_listen_max 9100" },
  ];
  const jobEnv = [...shared, { name: "RELEASE_DISTRIBUTION", value: "none" }];

  assert.deepEqual(environmentParityFailures(controlContainer(deploymentEnv), migrateContainer(jobEnv)), []);
});

test("environmentParityFailures reports a variable the Job does not inherit", () => {
  const shared = [
    { name: "PHX_SERVER", value: "true" },
    { name: "SECRET_KEY_BASE", valueFrom: { secretKeyRef: { name: "symmetry-control", key: "SECRET_KEY_BASE" } } },
  ];
  const failures = environmentParityFailures(
    controlContainer([...shared, { name: "PGPASSWORD", valueFrom: { secretKeyRef: { name: "symmetry-control", key: "PGPASSWORD" } } }]),
    migrateContainer([...shared, { name: "RELEASE_DISTRIBUTION", value: "none" }]),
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
      { name: "RELEASE_DISTRIBUTION", value: "none" },
    ]),
  );

  assert.match(failures[0] ?? "", /different values or Secret references/);
});

test("environmentParityFailures rejects clustering variables leaked onto the migration Job", () => {
  const shared = [{ name: "PHX_SERVER", value: "true" }];
  const failures = environmentParityFailures(
    controlContainer([...shared, { name: "RELEASE_DISTRIBUTION", value: "name" }]),
    migrateContainer([
      ...shared,
      { name: "RELEASE_DISTRIBUTION", value: "name" },
      { name: "DNS_CLUSTER_QUERY", value: "symmetry-headless.symmetry.svc.cluster.local" },
    ]),
  );

  assert.ok(failures.some((message) => /RELEASE_DISTRIBUTION=none/.test(message)));
  assert.ok(failures.some((message) => /DNS_CLUSTER_QUERY/.test(message)));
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

const hookedDocument = (kind: string, annotations: Record<string, string>): Record<string, unknown> => ({
  kind,
  metadata: { name: kind.toLowerCase(), annotations },
});

test("serviceAccountHookFailures accepts a pre-install ServiceAccount that runs before the migration Job", () => {
  const account = hookedDocument("ServiceAccount", {
    "helm.sh/hook": "pre-install,pre-upgrade",
    "helm.sh/hook-weight": "-10",
    "helm.sh/hook-delete-policy": "before-hook-creation",
  });
  const job = hookedDocument("Job", {
    "helm.sh/hook": "pre-install,pre-upgrade",
    "helm.sh/hook-weight": "-5",
    "helm.sh/hook-delete-policy": "before-hook-creation,hook-succeeded",
  });

  assert.deepEqual(serviceAccountHookFailures(account, job), []);
});

test("serviceAccountHookFailures rejects a non-hook or late ServiceAccount", () => {
  const job = hookedDocument("Job", { "helm.sh/hook": "pre-install,pre-upgrade", "helm.sh/hook-weight": "-5" });

  const missing = serviceAccountHookFailures(hookedDocument("ServiceAccount", {}), job);
  assert.ok(missing.some((message) => /must be pre-install,pre-upgrade/.test(message)));
  assert.ok(missing.some((message) => /numeric helm.sh\/hook-weight/.test(message)));

  const late = serviceAccountHookFailures(
    hookedDocument("ServiceAccount", {
      "helm.sh/hook": "pre-install,pre-upgrade",
      "helm.sh/hook-weight": "0",
    }),
    job,
  );
  assert.ok(late.some((message) => /must run before the migration Job/.test(message)));
});

test("serviceAccountHookFailures rejects deleting the ServiceAccount after a successful hook", () => {
  const failures = serviceAccountHookFailures(
    hookedDocument("ServiceAccount", {
      "helm.sh/hook": "pre-install,pre-upgrade",
      "helm.sh/hook-weight": "-10",
      "helm.sh/hook-delete-policy": "hook-succeeded",
    }),
    hookedDocument("Job", { "helm.sh/hook": "pre-install,pre-upgrade", "helm.sh/hook-weight": "-5" }),
  );

  assert.ok(failures.some((message) => /must not use hook-succeeded/.test(message)));
});
