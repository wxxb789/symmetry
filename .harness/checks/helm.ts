import { readFileSync } from "node:fs";
import path from "node:path";
import { MissingToolError } from "../lib/process.ts";
import { at, isRecord, records, strings, text } from "../lib/shape.ts";
import type { Check, HarnessContext, ProcessResult, RunOptions } from "../lib/types.ts";

const CHART_DIR = path.join("deploy", "helm", "symmetry");
const EXAMPLES_DIR = path.join(CHART_DIR, "examples");
const RELEASE = "symmetry";
const NAMESPACE = "symmetry";

const ALLOWED_API_VERSIONS: Record<string, true> = {
  "v1": true,
  "apps/v1": true,
  "batch/v1": true,
  "networking.k8s.io/v1": true,
  "policy/v1": true,
  "autoscaling/v2": true,
};

export interface HelmRunner {
  run(command: string, args?: readonly string[], options?: RunOptions): Promise<ProcessResult>;
}

export interface HelmFixture {
  name: string;
  file: string | null;
  ingress: { enabled: boolean; className?: string; annotations?: Record<string, string> };
  clustering: boolean;
  pdb: boolean;
  hpa: boolean;
  serviceAccountAnnotations: Record<string, string>;
  podLabels: Record<string, string>;
  env: Record<string, string>;
  absentEnv: string[];
  secretEnv: string[];
  nativeSidecar?: {
    name: string;
    imageIncludes: string;
    arguments?: readonly string[];
    startupProbe?: { kind: "tcpSocket" | "exec"; port?: number; contains?: string } | { kind: "httpGet"; path: string; port: number };
  };
  projectedTokenAudiences?: Array<{ volume: string; audience: string }>;
  cpuRequest?: string;
  volumeNames: string[];
  volumeMountPaths: string[];
}

export const FIXTURES: readonly HelmFixture[] = [
  {
    name: "defaults",
    file: null,
    ingress: { enabled: false },
    clustering: false,
    pdb: false,
    hpa: false,
    serviceAccountAnnotations: {},
    podLabels: {},
    env: {},
    absentEnv: [],
    secretEnv: ["SECRET_KEY_BASE", "PGPASSWORD", "SYMMETRY_CLOAK_PRIMARY_KEY"],
    volumeNames: [],
    volumeMountPaths: [],
  },
  {
    name: "aks",
    file: "values-aks.yaml",
    ingress: { enabled: true, className: "nginx" },
    clustering: true,
    pdb: false,
    hpa: false,
    serviceAccountAnnotations: {
      "azure.workload.identity/client-id": "66666666-7777-8888-9999-000000000000",
    },
    podLabels: { "azure.workload.identity/use": "true" },
    env: {
      SYMMETRY_DB_AUTH_PROVIDER: "azure",
      SYMMETRY_DB_AZURE_TENANT_ID: "11111111-2222-3333-4444-555555555555",
      SYMMETRY_DB_AZURE_CLIENT_ID: "66666666-7777-8888-9999-000000000000",
      SYMMETRY_DB_AZURE_FEDERATED_TOKEN_FILE: "/var/run/secrets/azure/tokens/azure-identity-token",
      PGSSLMODE: "verify-full",
      PGSSLROOTCERT: "/etc/symmetry/postgres-ca/azure-root-ca.pem",
    },
    absentEnv: ["PGPASSWORD"],
    secretEnv: ["SECRET_KEY_BASE", "SYMMETRY_CLOAK_PRIMARY_KEY", "RELEASE_COOKIE"],
    volumeNames: ["postgres-ca"],
    volumeMountPaths: ["/etc/symmetry/postgres-ca"],
  },
  {
    name: "eks",
    file: "values-eks.yaml",
    ingress: { enabled: true, className: "alb" },
    clustering: true,
    pdb: false,
    hpa: false,
    serviceAccountAnnotations: {
      "eks.amazonaws.com/role-arn": "arn:aws:iam::111111111111:role/symmetry-control",
    },
    podLabels: {},
    env: {
      SYMMETRY_DB_AUTH_PROVIDER: "token_file",
      SYMMETRY_DB_TOKEN_FILE: "/var/run/secrets/aws/rds-token",
      PGHOST: "symmetry.abc123xyz.us-east-1.rds.amazonaws.com",
      PGSSLMODE: "verify-full",
    },
    absentEnv: ["PGPASSWORD"],
    secretEnv: ["SECRET_KEY_BASE", "SYMMETRY_CLOAK_PRIMARY_KEY", "RELEASE_COOKIE"],
    nativeSidecar: {
      name: "rds-iam-token",
      imageIncludes: "aws-cli",
      startupProbe: { kind: "exec", contains: "/var/run/secrets/aws/rds-token" },
    },
    volumeNames: ["postgres-ca", "rds-iam-token"],
    volumeMountPaths: ["/etc/symmetry/postgres-ca", "/var/run/secrets/aws"],
  },
  {
    name: "gke",
    file: "values-gke.yaml",
    ingress: { enabled: true, annotations: { "kubernetes.io/ingress.class": "gce" } },
    clustering: true,
    pdb: false,
    hpa: false,
    serviceAccountAnnotations: {
      "iam.gke.io/gcp-service-account": "symmetry-control@example-project.iam.gserviceaccount.com",
    },
    podLabels: {},
    env: {
      PGHOST: "127.0.0.1",
      PGSSLMODE: "disable",
      SYMMETRY_DB_AUTH_PROVIDER: "static",
    },
    absentEnv: [],
    secretEnv: ["SECRET_KEY_BASE", "PGPASSWORD", "SYMMETRY_CLOAK_PRIMARY_KEY", "RELEASE_COOKIE"],
    nativeSidecar: {
      name: "cloud-sql-proxy",
      imageIncludes: "cloud-sql-proxy",
      arguments: ["--health-check", "--http-address=0.0.0.0", "--http-port=9090", "--port=5432"],
      startupProbe: { kind: "httpGet", path: "/startup", port: 9090 },
    },
    volumeNames: [],
    volumeMountPaths: [],
  },
  {
    name: "ack",
    file: "values-ack.yaml",
    ingress: { enabled: true, className: "nginx" },
    clustering: true,
    pdb: false,
    hpa: false,
    serviceAccountAnnotations: {
      "pod-identity.alibabacloud.com/role-name": "symmetry-control",
    },
    podLabels: {
      "pod-identity.alibabacloud.com/injection": "on",
    },
    env: {
      PGHOST: "pgm-example.pg.rds.aliyuncs.com",
      SYMMETRY_DB_AUTH_PROVIDER: "static",
    },
    absentEnv: [],
    secretEnv: ["SECRET_KEY_BASE", "PGPASSWORD", "SYMMETRY_CLOAK_PRIMARY_KEY", "RELEASE_COOKIE"],
    projectedTokenAudiences: [{ volume: "alibabacloud-oidc", audience: "sts.aliyuncs.com" }],
    volumeNames: ["alibabacloud-oidc"],
    volumeMountPaths: ["/var/run/secrets/tokens/alibabacloud"],
  },
  {
    name: "traefik-cluster",
    file: "values-traefik-cluster.yaml",
    ingress: {
      enabled: true,
      className: "traefik",
      annotations: {
        "traefik.ingress.kubernetes.io/router.entrypoints": "websecure",
        "traefik.ingress.kubernetes.io/router.tls": "true",
      },
    },
    clustering: true,
    pdb: true,
    hpa: true,
    serviceAccountAnnotations: {},
    podLabels: {},
    env: { SYMMETRY_DB_AUTH_PROVIDER: "static" },
    absentEnv: [],
    secretEnv: ["SECRET_KEY_BASE", "PGPASSWORD", "SYMMETRY_CLOAK_PRIMARY_KEY", "RELEASE_COOKIE"],
    cpuRequest: "500m",
    volumeNames: ["postgres-ca"],
    volumeMountPaths: ["/etc/symmetry/postgres-ca"],
  },
];

export const INVALID_FIXTURES: readonly string[] = [
  "invalid-inline-database-password.yaml",
  "invalid-run-as-root.yaml",
  "invalid-sidecar-restart-policy.yaml",
  "invalid-clustering-no-cookie.yaml",
  "invalid-null-security-context.yaml",
  "invalid-hpa-no-cpu-request.yaml",
];

/**
 * Helm renders one document per template, separated by `---` lines. Bun.YAML.parse reads a
 * single document, so split on the separator first and parse each document structurally.
 */
export function parseRenderedDocuments(source: string): Array<Record<string, unknown>> {
  const documents: Array<Record<string, unknown>> = [];
  let index = 0;
  for (const chunk of source.split(/^---[ \t]*$/m)) {
    index += 1;
    if (chunk.trim().length === 0) continue;
    let parsed: unknown;
    try {
      parsed = Bun.YAML.parse(chunk);
    } catch (error) {
      throw new Error(`rendered document ${index} is not valid YAML: ${error instanceof Error ? error.message : String(error)}`);
    }
    if (parsed === null || parsed === undefined) continue;
    if (!isRecord(parsed)) throw new Error(`rendered document ${index} is not a YAML mapping`);
    documents.push(parsed);
  }
  return documents;
}

export function chartVersionFromMixExs(source: string): string {
  const match = /^\s*version:\s*"(\d+\.\d+\.\d+)"\s*,?\s*$/m.exec(source);
  if (!match || !match[1]) throw new Error("control/mix.exs declares no MAJOR.MINOR.PATCH version");
  return match[1];
}

export function disallowedApiVersions(documents: readonly Record<string, unknown>[]): string[] {
  const failures: string[] = [];
  for (const document of documents) {
    const apiVersion = text(document.apiVersion);
    if (!Object.hasOwn(ALLOWED_API_VERSIONS, apiVersion)) {
      failures.push(`${text(document.kind) || "document"} uses apiVersion ${JSON.stringify(apiVersion)} outside the standard Kubernetes allowlist`);
    }
  }
  return failures;
}

interface EnvironmentEntry {
  name: string;
  value: string | null;
  secretName: string | null;
  secretKey: string | null;
}

const CLUSTERING_ONLY_ENV: Record<string, true> = {
  POD_IP: true,
  RELEASE_DISTRIBUTION: true,
  RELEASE_NODE: true,
  RELEASE_COOKIE: true,
  DNS_CLUSTER_QUERY: true,
  ERL_FLAGS: true,
};

export function environmentEntries(container: unknown): EnvironmentEntry[] {
  return records(at(container, "env")).map((entry) => {
    const secretRef = at(entry, "valueFrom", "secretKeyRef");
    return {
      name: text(entry.name),
      value: typeof entry.value === "string" ? entry.value : null,
      secretName: text(at(secretRef, "name")) || null,
      secretKey: text(at(secretRef, "key")) || null,
    };
  });
}

function environmentSignature(entries: readonly EnvironmentEntry[]): string {
  return JSON.stringify(entries.map((entry) => [entry.name, entry.value, entry.secretName, entry.secretKey]));
}

/**
 * The migration Job must inherit every app/database variable from the Deployment while
 * pinning RELEASE_DISTRIBUTION=none and excluding Erlang clustering variables so one-shot
 * migration pods never open epmd or join the cluster.
 */
export function environmentParityFailures(deployment: unknown, job: unknown): string[] {
  const deploymentEntries = environmentEntries(deployment).filter((entry) => !Object.hasOwn(CLUSTERING_ONLY_ENV, entry.name));
  const jobEntries = environmentEntries(job);
  const failures: string[] = [];

  const jobByName = new Map(jobEntries.map((entry) => [entry.name, entry]));
  if (jobByName.get("RELEASE_DISTRIBUTION")?.value !== "none") {
    failures.push("the migration Job must set RELEASE_DISTRIBUTION=none");
  }
  for (const name of Object.keys(CLUSTERING_ONLY_ENV)) {
    if (name !== "RELEASE_DISTRIBUTION" && jobByName.has(name)) {
      failures.push(`the migration Job must not render clustering variable ${name}`);
    }
  }

  const jobShared = jobEntries.filter((entry) => !Object.hasOwn(CLUSTERING_ONLY_ENV, entry.name));
  if (environmentSignature(deploymentEntries) === environmentSignature(jobShared)) return failures;
  const deploymentNames = new Set(deploymentEntries.map((entry) => entry.name));
  const jobNames = new Set(jobShared.map((entry) => entry.name));
  const missing = [...deploymentNames].filter((name) => !jobNames.has(name));
  const extra = [...jobNames].filter((name) => !deploymentNames.has(name));
  const details = missing.length > 0 || extra.length > 0
    ? `missing in Job: ${missing.join(", ") || "none"}; only in Job: ${extra.join(", ") || "none"}`
    : "the same variable names carry different values or Secret references";
  failures.push(`the migration Job environment differs from the Deployment: ${details}`);
  return failures;
}

export interface HookMetadata {
  events: string[];
  weight: number | null;
  deletePolicies: string[];
}

function hookMetadata(document: unknown): HookMetadata {
  const annotations = at(document, "metadata", "annotations");
  const rawWeight = text(at(annotations, "helm.sh/hook-weight")).trim();
  const weight = rawWeight === "" ? Number.NaN : Number(rawWeight);
  return {
    events: text(at(annotations, "helm.sh/hook"))
      .split(",")
      .map((entry) => entry.trim())
      .filter((entry) => entry.length > 0)
      .sort(),
    weight: Number.isFinite(weight) ? weight : null,
    deletePolicies: text(at(annotations, "helm.sh/hook-delete-policy"))
      .split(",")
      .map((entry) => entry.trim())
      .filter((entry) => entry.length > 0),
  };
}

/**
 * Helm creates release resources only after pre-install hooks finish, so the ServiceAccount the
 * migration Job uses must itself be a `pre-install,pre-upgrade` hook that runs first. It must not
 * carry `hook-succeeded`: the Deployment needs the account after the migration completes.
 */
export function serviceAccountHookFailures(serviceAccount: unknown, job: unknown): string[] {
  const failures: string[] = [];
  const account = hookMetadata(serviceAccount);
  const migration = hookMetadata(job);
  const expected = "pre-install,pre-upgrade";
  if (account.events.join(",") !== expected) {
    failures.push(`the ServiceAccount hook must be ${expected}, found ${account.events.join(",") || "none"}`);
  }
  if (account.weight === null) failures.push("the ServiceAccount needs a numeric helm.sh/hook-weight");
  if (migration.weight === null) failures.push("the migration Job needs a numeric helm.sh/hook-weight");
  if (account.weight !== null && migration.weight !== null && account.weight >= migration.weight) {
    failures.push(
      `the ServiceAccount hook weight ${account.weight} must run before the migration Job weight ${migration.weight}`,
    );
  }
  if (account.deletePolicies.includes("hook-succeeded")) {
    failures.push("the ServiceAccount must not use hook-succeeded; the Deployment needs it after the migration hook");
  }
  return failures;
}

function labels(node: unknown): Record<string, string> {
  const raw = at(node, "metadata", "labels");
  if (!isRecord(raw)) return {};
  const result: Record<string, string> = {};
  for (const [key, value] of Object.entries(raw)) result[key] = text(value);
  return result;
}

function podSpec(document: Record<string, unknown>): Record<string, unknown> {
  const spec = at(document, "spec", "template", "spec");
  return isRecord(spec) ? spec : {};
}

function containerByName(document: Record<string, unknown>, name: string): Record<string, unknown> | null {
  const containers = records(at(podSpec(document), "containers"));
  return containers.find((container) => text(container.name) === name) ?? null;
}

function countKind(documents: readonly Record<string, unknown>[], kind: string): number {
  return documents.filter((document) => text(document.kind) === kind).length;
}

function expectEnv(failures: string[], fixture: HelmFixture, container: Record<string, unknown> | null): void {
  if (!container) {
    failures.push(`${fixture.name}: Deployment has no control container`);
    return;
  }
  const entries = environmentEntries(container);
  const byName = new Map(entries.map((entry) => [entry.name, entry]));
  const duplicates = entries.map((entry) => entry.name).filter((name, index, all) => all.indexOf(name) !== index);
  if (duplicates.length > 0) failures.push(`${fixture.name}: duplicate environment variable names: ${[...new Set(duplicates)].join(", ")}`);
  for (const [name, value] of Object.entries(fixture.env)) {
    const entry = byName.get(name);
    if (!entry) failures.push(`${fixture.name}: environment is missing ${name}`);
    else if (entry.value !== value) failures.push(`${fixture.name}: ${name} is ${JSON.stringify(entry.value)}, want ${JSON.stringify(value)}`);
  }
  for (const name of fixture.absentEnv) {
    if (byName.has(name)) failures.push(`${fixture.name}: ${name} must not be rendered for this authentication provider`);
  }
  for (const name of fixture.secretEnv) {
    const entry = byName.get(name);
    if (!entry) failures.push(`${fixture.name}: environment is missing secret-backed ${name}`);
    else if (entry.value !== null || entry.secretName !== "symmetry-control" || entry.secretKey === null || entry.secretKey.length === 0) {
      failures.push(`${fixture.name}: ${name} must reference a key of the external Secret, not an inline value`);
    }
  }
  for (const entry of entries) {
    if (entry.value !== null && /change-me|BEGIN [A-Z ]*PRIVATE KEY/i.test(entry.value)) {
      failures.push(`${fixture.name}: ${entry.name} carries what looks like a raw credential in values`);
    }
  }
}

function expectSecurity(failures: string[], fixture: HelmFixture, document: Record<string, unknown>, container: Record<string, unknown> | null): void {
  const podSecurity = at(podSpec(document), "securityContext");
  for (const [key, value] of [["runAsNonRoot", true], ["runAsUser", 65532], ["runAsGroup", 65532], ["fsGroup", 65532]] as const) {
    if (at(podSecurity, key) !== value) failures.push(`${fixture.name}: pod securityContext.${key} must be ${JSON.stringify(value)}`);
  }
  if (at(podSecurity, "seccompProfile", "type") !== "RuntimeDefault") {
    failures.push(`${fixture.name}: pod securityContext.seccompProfile.type must be RuntimeDefault`);
  }
  if (!container) return;
  const security = at(container, "securityContext");
  for (const [key, value] of [["runAsNonRoot", true], ["runAsUser", 65532], ["runAsGroup", 65532], ["allowPrivilegeEscalation", false]] as const) {
    if (at(security, key) !== value) failures.push(`${fixture.name}: container securityContext.${key} must be ${JSON.stringify(value)}`);
  }
  if (!strings(at(security, "capabilities", "drop")).includes("ALL")) {
    failures.push(`${fixture.name}: container capabilities must drop ALL`);
  }
  if (at(security, "seccompProfile", "type") !== "RuntimeDefault") {
    failures.push(`${fixture.name}: container seccompProfile.type must be RuntimeDefault`);
  }
}

function expectProbes(failures: string[], fixture: HelmFixture, container: Record<string, unknown> | null): void {
  if (!container) return;
  const liveness = at(container, "livenessProbe", "httpGet");
  const readiness = at(container, "readinessProbe", "httpGet");
  if (at(liveness, "path") !== "/healthz/live") failures.push(`${fixture.name}: livenessProbe must GET /healthz/live`);
  if (at(liveness, "port") !== "http") failures.push(`${fixture.name}: livenessProbe must use the http port`);
  if (at(readiness, "path") !== "/healthz/ready") failures.push(`${fixture.name}: readinessProbe must GET /healthz/ready`);
  if (at(readiness, "port") !== "http") failures.push(`${fixture.name}: readinessProbe must use the http port`);
  const ports = records(at(container, "ports"));
  const http = ports.find((port) => text(port.name) === "http");
  if (at(http, "containerPort") !== 4000) failures.push(`${fixture.name}: the http container port must be 4000`);
}

function expectResources(failures: string[], fixture: HelmFixture, container: Record<string, unknown> | null): void {
  if (fixture.cpuRequest === undefined || !container) return;
  const requests = at(container, "resources", "requests");
  if (text(at(requests, "cpu")) !== fixture.cpuRequest) {
    failures.push(`${fixture.name}: the CPU HPA needs resources.requests.cpu ${fixture.cpuRequest}`);
  }
  if (text(at(requests, "memory")).length === 0) {
    failures.push(`${fixture.name}: the CPU HPA fixture needs resources.requests.memory alongside the CPU request`);
  }
}

function expectClustering(failures: string[], fixture: HelmFixture, documents: readonly Record<string, unknown>[], container: Record<string, unknown> | null): void {
  const entries = container ? environmentEntries(container) : [];
  const byName = new Map(entries.map((entry) => [entry.name, entry]));
  const headless = documents.filter((document) => text(document.kind) === "Service" && at(document, "spec", "clusterIP") === "None");
  if (!fixture.clustering) {
    if (byName.get("RELEASE_DISTRIBUTION")?.value !== "none") failures.push(`${fixture.name}: clustering is disabled, so RELEASE_DISTRIBUTION must be none`);
    for (const name of ["DNS_CLUSTER_QUERY", "RELEASE_NODE", "RELEASE_COOKIE", "POD_IP"]) {
      if (byName.has(name)) failures.push(`${fixture.name}: clustering is disabled, so ${name} must not be rendered`);
    }
    if (headless.length > 0) failures.push(`${fixture.name}: clustering is disabled, so no headless Service may be rendered`);
    return;
  }
  if (byName.get("RELEASE_DISTRIBUTION")?.value !== "name") failures.push(`${fixture.name}: clustering requires RELEASE_DISTRIBUTION=name`);
  const node = byName.get("RELEASE_NODE");
  if (!node || !node.value?.includes("@$(POD_IP)")) failures.push(`${fixture.name}: clustering requires RELEASE_NODE from the Downward API status.podIP`);
  const names = entries.map((entry) => entry.name);
  if (!names.includes("POD_IP") || names.indexOf("POD_IP") > names.indexOf("RELEASE_NODE")) {
    failures.push(`${fixture.name}: POD_IP must be declared before RELEASE_NODE so Kubernetes expands $(POD_IP)`);
  }
  const cookie = byName.get("RELEASE_COOKIE");
  if (!cookie || cookie.secretName !== "symmetry-control" || cookie.secretKey === null) {
    failures.push(`${fixture.name}: clustering requires a Secret-backed RELEASE_COOKIE`);
  }
  const query = byName.get("DNS_CLUSTER_QUERY");
  if (!query || query.value === null || !query.value.endsWith(`.${NAMESPACE}.svc.cluster.local`)) {
    failures.push(`${fixture.name}: clustering requires DNS_CLUSTER_QUERY pointing at the headless Service`);
  }
  if (headless.length !== 1) {
    failures.push(`${fixture.name}: clustering requires exactly one headless Service, found ${headless.length}`);
  } else {
    if (at(headless[0], "spec", "publishNotReadyAddresses") !== true) {
      failures.push(`${fixture.name}: the headless Service must set publishNotReadyAddresses: true`);
    }
    const ports = records(at(headless[0], "spec", "ports"));
    const numbers = ports.map((port) => Number(port.port)).sort((left, right) => left - right);
    for (const port of [4369, 9100]) {
      if (!numbers.includes(port)) failures.push(`${fixture.name}: the headless Service must publish ${port}`);
    }
  }
  const deploymentPorts = records(at(container, "ports")).map((port) => text(port.name));
  for (const name of ["epmd", "dist"]) {
    if (!deploymentPorts.includes(name)) failures.push(`${fixture.name}: the control container must declare the ${name} port`);
  }
  const erlFlags = byName.get("ERL_FLAGS")?.value ?? "";
  const listen = /inet_dist_listen_min (\d+) inet_dist_listen_max (\d+)/.exec(erlFlags);
  const distPort = Number(
    at(records(at(container, "ports")).find((port) => text(port.name) === "dist"), "containerPort"),
  );
  if (!listen) {
    failures.push(`${fixture.name}: ERL_FLAGS must pin the inet_dist listen window`);
  } else {
    const minimum = Number(listen[1]);
    const maximum = Number(listen[2]);
    if (minimum !== maximum) failures.push(`${fixture.name}: ERL_FLAGS listen window ${minimum}-${maximum} must be a single port`);
    if (minimum !== distPort) failures.push(`${fixture.name}: ERL_FLAGS listen port ${minimum} must equal the dist containerPort ${distPort}`);
  }
}

function expectIngress(failures: string[], fixture: HelmFixture, documents: readonly Record<string, unknown>[]): void {
  const ingresses = documents.filter((document) => text(document.kind) === "Ingress");
  if (!fixture.ingress.enabled) {
    if (ingresses.length > 0) failures.push(`${fixture.name}: ingress.enabled=false must omit the Ingress`);
    return;
  }
  if (ingresses.length !== 1) {
    failures.push(`${fixture.name}: expected exactly one Ingress, found ${ingresses.length}`);
    return;
  }
  const ingress = ingresses[0] as Record<string, unknown>;
  if (ingress.apiVersion !== "networking.k8s.io/v1") failures.push(`${fixture.name}: Ingress must use networking.k8s.io/v1`);
  if (fixture.ingress.className && at(ingress, "spec", "ingressClassName") !== fixture.ingress.className) {
    failures.push(`${fixture.name}: Ingress ingressClassName must be ${fixture.ingress.className}`);
  }
  if (fixture.ingress.className === undefined && at(ingress, "spec", "ingressClassName") !== undefined) {
    failures.push(`${fixture.name}: Ingress must omit ingressClassName and rely on the controller class annotation`);
  }
  const annotations = at(ingress, "metadata", "annotations");
  for (const [key, value] of Object.entries(fixture.ingress.annotations ?? {})) {
    if (at(annotations, key) !== value) failures.push(`${fixture.name}: Ingress annotation ${key} must be ${JSON.stringify(value)}`);
  }
  const rules = records(at(ingress, "spec", "rules"));
  if (rules.length === 0) failures.push(`${fixture.name}: Ingress renders no rules`);
  for (const rule of rules) {
    const paths = records(at(rule, "http", "paths"));
    if (paths.length === 0) failures.push(`${fixture.name}: Ingress host renders no paths`);
    for (const entry of paths) {
      if (at(entry, "backend", "service", "name") !== RELEASE) failures.push(`${fixture.name}: Ingress backend must target the ${RELEASE} Service`);
      if (at(entry, "backend", "service", "port", "name") !== "http") failures.push(`${fixture.name}: Ingress backend must use the http port`);
    }
  }
}

function expectOptionalResources(failures: string[], fixture: HelmFixture, documents: readonly Record<string, unknown>[], deployment: Record<string, unknown>): void {
  const pdb = countKind(documents, "PodDisruptionBudget");
  const hpa = countKind(documents, "HorizontalPodAutoscaler");
  if (fixture.pdb !== (pdb === 1)) failures.push(`${fixture.name}: expected ${fixture.pdb ? "one" : "no"} PodDisruptionBudget, found ${pdb}`);
  if (fixture.hpa !== (hpa === 1)) failures.push(`${fixture.name}: expected ${fixture.hpa ? "one" : "no"} HorizontalPodAutoscaler, found ${hpa}`);
  for (const document of documents) {
    if (text(document.kind) === "PodDisruptionBudget" && document.apiVersion !== "policy/v1") {
      failures.push(`${fixture.name}: PodDisruptionBudget must use policy/v1`);
    }
    if (text(document.kind) === "HorizontalPodAutoscaler" && document.apiVersion !== "autoscaling/v2") {
      failures.push(`${fixture.name}: HorizontalPodAutoscaler must use autoscaling/v2`);
    }
    if (text(document.kind) === "PodDisruptionBudget") {
      const selector = at(document, "spec", "selector", "matchLabels");
      if (JSON.stringify(selector) !== JSON.stringify(at(deployment, "spec", "selector", "matchLabels"))) {
        failures.push(`${fixture.name}: PodDisruptionBudget selector must match the Deployment selector`);
      }
    }
    if (text(document.kind) === "HorizontalPodAutoscaler" && at(document, "spec", "scaleTargetRef", "name") !== at(deployment, "metadata", "name")) {
      failures.push(`${fixture.name}: HorizontalPodAutoscaler must scale the rendered Deployment`);
    }
  }
  if (fixture.hpa && at(deployment, "spec", "replicas") !== undefined) {
    failures.push(`${fixture.name}: Deployment must omit spec.replicas when autoscaling.enabled is true`);
  }
}

function expectFixtureIdentity(failures: string[], fixture: HelmFixture, documents: readonly Record<string, unknown>[], deployment: Record<string, unknown>): void {
  const serviceAccounts = documents.filter((document) => text(document.kind) === "ServiceAccount");
  if (serviceAccounts.length !== 1) {
    failures.push(`${fixture.name}: expected exactly one ServiceAccount, found ${serviceAccounts.length}`);
  } else {
    const annotations = at(serviceAccounts[0], "metadata", "annotations");
    for (const [key, value] of Object.entries(fixture.serviceAccountAnnotations)) {
      if (at(annotations, key) !== value) failures.push(`${fixture.name}: ServiceAccount annotation ${key} must be ${JSON.stringify(value)}`);
    }
  }
  const identityLabels = labels(at(deployment, "spec", "template"));
  for (const [key, value] of Object.entries(fixture.podLabels)) {
    if (identityLabels[key] !== value) failures.push(`${fixture.name}: pod label ${key} must be ${JSON.stringify(value)}`);
  }
  const volumes = records(at(podSpec(deployment), "volumes"));
  const volumeNames = volumes.map((volume) => text(volume.name));
  for (const name of fixture.volumeNames) {
    if (!volumeNames.includes(name)) failures.push(`${fixture.name}: pod is missing the ${name} volume`);
  }
  const caVolume = volumes.find((volume) => text(volume.name) === "postgres-ca");
  if (caVolume) {
    if (text(at(caVolume, "secret", "secretName")).length === 0) failures.push(`${fixture.name}: postgres-ca volume must mount a Secret`);
    if (records(at(caVolume, "secret", "items")).length === 0) failures.push(`${fixture.name}: postgres-ca volume must project the CA bundle item`);
  }
  const control = containerByName(deployment, "control");
  const mounts = records(at(control, "volumeMounts"));
  const mountPaths = mounts.map((mount) => text(mount.mountPath));
  for (const mountPath of fixture.volumeMountPaths) {
    if (!mountPaths.includes(mountPath)) failures.push(`${fixture.name}: the control container is missing the ${mountPath} mount`);
  }
  const rootCertificate = environmentEntries(control).find((entry) => entry.name === "PGSSLROOTCERT")?.value;
  if (rootCertificate) {
    const mounted = mountPaths.some((mountPath) => rootCertificate.startsWith(`${mountPath}/`));
    if (!mounted) failures.push(`${fixture.name}: PGSSLROOTCERT ${rootCertificate} is not under a mounted volume`);
  }
  if (fixture.nativeSidecar) {
    const initContainers = records(at(podSpec(deployment), "initContainers"));
    const sidecar = initContainers.find((container) => text(container.name) === fixture.nativeSidecar?.name);
    if (!sidecar) {
      failures.push(`${fixture.name}: missing the ${fixture.nativeSidecar.name} native sidecar`);
    } else {
      if (sidecar.restartPolicy !== "Always") failures.push(`${fixture.name}: ${fixture.nativeSidecar.name} must set restartPolicy: Always`);
      if (!text(sidecar.image).includes(fixture.nativeSidecar.imageIncludes)) {
        failures.push(`${fixture.name}: ${fixture.nativeSidecar.name} image must include ${fixture.nativeSidecar.imageIncludes}`);
      }
      const sidecarArguments = strings(sidecar.args);
      for (const argument of fixture.nativeSidecar.arguments ?? []) {
        if (!sidecarArguments.includes(argument)) {
          failures.push(`${fixture.name}: ${fixture.nativeSidecar.name} args must include ${argument}`);
        }
      }
      const sidecarSecurity = at(sidecar, "securityContext");
      if (at(sidecarSecurity, "runAsNonRoot") !== true) {
        failures.push(`${fixture.name}: ${fixture.nativeSidecar.name} securityContext must set runAsNonRoot: true for PSA restricted`);
      }
      if (at(sidecarSecurity, "allowPrivilegeEscalation") !== false) {
        failures.push(`${fixture.name}: ${fixture.nativeSidecar.name} securityContext must set allowPrivilegeEscalation: false for PSA restricted`);
      }
      if (!strings(at(sidecarSecurity, "capabilities", "drop")).includes("ALL")) {
        failures.push(`${fixture.name}: ${fixture.nativeSidecar.name} securityContext must drop ALL capabilities for PSA restricted`);
      }
      const expectedProbe = fixture.nativeSidecar.startupProbe;
      if (expectedProbe) {
        const probe = at(sidecar, "startupProbe");
        if (!isRecord(probe)) {
          failures.push(`${fixture.name}: ${fixture.nativeSidecar.name} needs a startupProbe so dependent containers wait for it`);
        } else if (expectedProbe.kind === "tcpSocket") {
          if (at(probe, "tcpSocket", "port") !== expectedProbe.port) {
            failures.push(`${fixture.name}: ${fixture.nativeSidecar.name} startupProbe must probe tcp ${expectedProbe.port}`);
          }
        } else if (expectedProbe.kind === "httpGet") {
          if (at(probe, "httpGet", "path") !== expectedProbe.path || at(probe, "httpGet", "port") !== expectedProbe.port) {
            failures.push(`${fixture.name}: ${fixture.nativeSidecar.name} startupProbe must GET ${expectedProbe.path} on port ${expectedProbe.port} through the pod IP`);
          }
        } else if (!JSON.stringify(at(probe, "exec", "command")).includes(expectedProbe.contains ?? "")) {
          failures.push(`${fixture.name}: ${fixture.nativeSidecar.name} startupProbe must exec ${expectedProbe.contains}`);
        }
      }
    }
  }
  for (const expectation of fixture.projectedTokenAudiences ?? []) {
    const volume = volumes.find((entry) => text(entry.name) === expectation.volume);
    const audiences = records(at(volume, "projected", "sources"))
      .map((source) => text(at(source, "serviceAccountToken", "audience")))
      .filter((audience) => audience.length > 0);
    if (!audiences.includes(expectation.audience)) {
      failures.push(`${fixture.name}: volume ${expectation.volume} must project a serviceAccountToken with audience ${expectation.audience}`);
    }
  }
}

function expectMigrationJob(failures: string[], fixture: HelmFixture, documents: readonly Record<string, unknown>[], deployment: Record<string, unknown>): void {
  const jobs = documents.filter((document) => text(document.kind) === "Job");
  if (jobs.length !== 1) {
    failures.push(`${fixture.name}: expected exactly one migration Job, found ${jobs.length}`);
    return;
  }
  const job = jobs[0] as Record<string, unknown>;
  const annotations = at(job, "metadata", "annotations");
  const hook = text(at(annotations, "helm.sh/hook")).split(",").map((entry) => entry.trim()).sort();
  if (hook.join(",") !== "pre-install,pre-upgrade") {
    failures.push(`${fixture.name}: migration Job helm.sh/hook must be pre-install,pre-upgrade (found ${hook.join(",")})`);
  }
  const deletePolicy = text(at(annotations, "helm.sh/hook-delete-policy")).split(",").map((entry) => entry.trim());
  for (const policy of ["before-hook-creation", "hook-succeeded"]) {
    if (!deletePolicy.includes(policy)) failures.push(`${fixture.name}: migration Job hook-delete-policy is missing ${policy}`);
  }
  const serviceAccounts = documents.filter((document) => text(document.kind) === "ServiceAccount");
  if (serviceAccounts.length === 1) failures.push(...serviceAccountHookFailures(serviceAccounts[0], job));
  const migrate = containerByName(job, "migrate");
  if (!migrate) {
    failures.push(`${fixture.name}: migration Job has no migrate container`);
  } else {
    const command = strings(migrate.command);
    const expected = ["/app/bin/symmetry_control", "eval", "SymmetryControl.Release.migrate()"];
    if (command.join(" ") !== expected.join(" ")) failures.push(`${fixture.name}: migration Job command must be ${expected.join(" ")}`);
    failures.push(...environmentParityFailures(containerByName(deployment, "control"), migrate));
    const deploymentSecurity = at(containerByName(deployment, "control"), "securityContext");
    if (JSON.stringify(at(migrate, "securityContext")) !== JSON.stringify(deploymentSecurity)) {
      failures.push(`${fixture.name}: migration Job must run with the Deployment container securityContext`);
    }
    const deploymentControl = containerByName(deployment, "control");
    if (JSON.stringify(at(migrate, "volumeMounts")) !== JSON.stringify(at(deploymentControl, "volumeMounts"))) {
      failures.push(`${fixture.name}: migration Job volumeMounts must match the Deployment control container`);
    }
    if (JSON.stringify(at(migrate, "envFrom")) !== JSON.stringify(at(deploymentControl, "envFrom"))) {
      failures.push(`${fixture.name}: migration Job envFrom must match the Deployment control container`);
    }
  }
  if (at(podSpec(job), "serviceAccountName") !== at(podSpec(deployment), "serviceAccountName")) {
    failures.push(`${fixture.name}: migration Job must use the Deployment serviceAccountName`);
  }
  if (JSON.stringify(at(podSpec(job), "securityContext")) !== JSON.stringify(at(podSpec(deployment), "securityContext"))) {
    failures.push(`${fixture.name}: migration Job must use the Deployment pod securityContext`);
  }
  if (JSON.stringify(at(podSpec(job), "volumes")) !== JSON.stringify(at(podSpec(deployment), "volumes"))) {
    failures.push(`${fixture.name}: migration Job volumes differ from the Deployment`);
  }
  if (JSON.stringify(at(podSpec(job), "initContainers")) !== JSON.stringify(at(podSpec(deployment), "initContainers"))) {
    failures.push(`${fixture.name}: migration Job initContainers differ from the Deployment`);
  }
  const deploymentLabels = labels(at(deployment, "spec", "template"));
  const jobLabels = labels(at(job, "spec", "template"));
  for (const [key, value] of Object.entries(deploymentLabels)) {
    if (key === "app.kubernetes.io/component") continue;
    if (jobLabels[key] !== value) failures.push(`${fixture.name}: migration Job pod label ${key} must inherit ${JSON.stringify(value)}`);
  }
  if (deploymentLabels["app.kubernetes.io/component"] !== "control") {
    failures.push(`${fixture.name}: Deployment pod template must set app.kubernetes.io/component=control`);
  }
  if (jobLabels["app.kubernetes.io/component"] !== "migration") {
    failures.push(`${fixture.name}: migration Job pod template must set app.kubernetes.io/component=migration`);
  }
}

function assertChart(failures: string[], root: string): string {
  const chart = Bun.YAML.parse(readFileSync(path.join(root, CHART_DIR, "Chart.yaml"), "utf8"));
  if (!isRecord(chart)) throw new Error("deploy/helm/symmetry/Chart.yaml is not a mapping");
  const expectedVersion = chartVersionFromMixExs(readFileSync(path.join(root, "control", "mix.exs"), "utf8"));
  if (chart.apiVersion !== "v2") failures.push("Chart.yaml apiVersion must be v2");
  if (chart.name !== "symmetry") failures.push("Chart.yaml name must be symmetry");
  if (chart.type !== "application") failures.push("Chart.yaml type must be application");
  if (chart.version !== expectedVersion) failures.push(`Chart.yaml version ${String(chart.version)} must match control/mix.exs ${expectedVersion}`);
  if (chart.appVersion !== expectedVersion) failures.push(`Chart.yaml appVersion ${String(chart.appVersion)} must match control/mix.exs ${expectedVersion}`);
  if (chart.kubeVersion !== ">=1.29.0-0") failures.push("Chart.yaml kubeVersion must require Kubernetes >=1.29.0-0 for native sidecars");
  const schema = Bun.YAML.parse(readFileSync(path.join(root, CHART_DIR, "values.schema.json"), "utf8"));
  if (!isRecord(schema)) failures.push("values.schema.json is not a JSON object");
  return expectedVersion;
}

function helmArgs(fixture: HelmFixture): string[] {
  return fixture.file === null ? [] : ["-f", path.join(EXAMPLES_DIR, fixture.file)];
}

export async function auditHelm(root: string, runner: HelmRunner): Promise<{ failures: string[]; summary: string }> {
  const failures: string[] = [];
  const appVersion = assertChart(failures, root);
  const chartDir = path.join(root, CHART_DIR);

  for (const fixture of FIXTURES) {
    const values = helmArgs(fixture);
    const lint = await runner.run("helm", ["lint", "--strict", chartDir, ...values], { cwd: root, timeoutMs: 120000 });
    if (lint.code !== 0) {
      failures.push(`${fixture.name}: helm lint --strict failed:\n${(lint.stderr || lint.stdout).trim()}`);
      continue;
    }
    const rendered = await runner.run(
      "helm",
      ["template", RELEASE, chartDir, "--namespace", NAMESPACE, ...values],
      { cwd: root, timeoutMs: 120000 },
    );
    if (rendered.code !== 0) {
      failures.push(`${fixture.name}: helm template failed:\n${(rendered.stderr || rendered.stdout).trim()}`);
      continue;
    }
    const documents = parseRenderedDocuments(rendered.stdout);
    if (documents.length === 0) {
      failures.push(`${fixture.name}: helm template rendered no documents`);
      continue;
    }
    failures.push(...disallowedApiVersions(documents));
    const deployments = documents.filter((document) => text(document.kind) === "Deployment");
    if (deployments.length !== 1) {
      failures.push(`${fixture.name}: expected exactly one Deployment, found ${deployments.length}`);
      continue;
    }
    const deployment = deployments[0] as Record<string, unknown>;
    const control = containerByName(deployment, "control");
    const image = text(at(control, "image"));
    if (!image.startsWith("ghcr.io/wxxb789/symmetry-control:")) failures.push(`${fixture.name}: unexpected control image ${JSON.stringify(image)}`);
    if (image.split(":").at(-1) !== appVersion) failures.push(`${fixture.name}: image tag must default to the chart appVersion ${appVersion}`);
    expectEnv(failures, fixture, control);
    expectSecurity(failures, fixture, deployment, control);
    expectProbes(failures, fixture, control);
    expectResources(failures, fixture, control);
    expectClustering(failures, fixture, documents, control);
    expectIngress(failures, fixture, documents);
    expectOptionalResources(failures, fixture, documents, deployment);
    expectFixtureIdentity(failures, fixture, documents, deployment);
    expectMigrationJob(failures, fixture, documents, deployment);
  }

  for (const file of INVALID_FIXTURES) {
    const fixturePath = path.join(EXAMPLES_DIR, file);
    const result = await runner.run(
      "helm",
      ["template", RELEASE, chartDir, "--namespace", NAMESPACE, "-f", fixturePath],
      { cwd: root, timeoutMs: 120000 },
    );
    const output = `${result.stdout}\n${result.stderr}`;
    if (result.code === 0) failures.push(`${file}: invalid values were accepted by values.schema.json`);
    else if (!/schema/i.test(output)) failures.push(`${file}: rejected without a values.schema.json diagnostic:\n${output.trim()}`);
  }

  const noServiceAccount = await runner.run(
    "helm",
    ["template", RELEASE, chartDir, "--namespace", NAMESPACE, "--set", "serviceAccount.create=false", "--set", "serviceAccount.name=external-sa"],
    { cwd: root, timeoutMs: 120000 },
  );
  if (noServiceAccount.code !== 0) {
    failures.push(`serviceAccount.create=false failed to render:\n${(noServiceAccount.stderr || noServiceAccount.stdout).trim()}`);
  } else {
    const docs = parseRenderedDocuments(noServiceAccount.stdout);
    if (countKind(docs, "ServiceAccount") !== 0) {
      failures.push("serviceAccount.create=false must not render a ServiceAccount resource");
    }
    for (const kind of ["Deployment", "Job"]) {
      const doc = docs.find((entry) => text(entry.kind) === kind);
      if (!doc || at(podSpec(doc), "serviceAccountName") !== "external-sa") {
        failures.push(`serviceAccount.create=false must wire ${kind} serviceAccountName to external-sa`);
      }
    }
  }

  return {
    failures,
    summary: `helm chart ${appVersion}: ${FIXTURES.length} value sets and ${INVALID_FIXTURES.length} rejected fixtures`,
  };
}

const checks: Check[] = [
  {
    id: "release.helm",
    title: "Helm chart lints, renders cloud fixtures and rejects invalid values",
    group: "release",
    optional: true,
    async run(context: HarnessContext) {
      try {
        const { failures, summary } = await auditHelm(context.root, context);
        if (failures.length > 0) throw new Error(failures.join("\n"));
        return { status: "PASS", detail: summary };
      } catch (error) {
        if (error instanceof MissingToolError) {
          if (context.env.CI === "true" || context.env.CI === "1") {
            return { status: "FAIL", detail: "helm is required under CI=true" };
          }
          return { status: "SKIP", detail: "helm not installed" };
        }
        throw error;
      }
    },
  },
];

export default checks;
