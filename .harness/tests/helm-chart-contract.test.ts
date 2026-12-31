import assert from "node:assert/strict";
import { test } from "bun:test";
import {
  chartVersionFromMixExs,
  disallowedApiVersions,
  environmentParityFailures,
  parseRenderedDocuments,
  serviceAccountHookFailures,
} from "../checks/helm.ts";

test("rendered output splits into mapping documents and refuses anything else", () => {
  assert.deepEqual(parseRenderedDocuments("---\nkind: A\n---\n# only a comment\n---\n\n---\nkind: B\n"), [{ kind: "A" }, { kind: "B" }]);
  assert.throws(() => parseRenderedDocuments("- a\n- b\n"), /is not a YAML mapping/);
  assert.throws(() => parseRenderedDocuments("a: [\n"), /is not valid YAML/);
});

test("the chart version is the MAJOR.MINOR.PATCH version of mix.exs", () => {
  assert.equal(chartVersionFromMixExs('  project do\n      version: "1.2.3",\n'), "1.2.3");
  for (const source of ['version: "1.2"', 'version: "1.2.3-rc.1"', "app: :x"]) {
    assert.throws(() => chartVersionFromMixExs(source), /declares no MAJOR\.MINOR\.PATCH version/, source);
  }
});

test("only standard Kubernetes API groups are rendered", () => {
  const allowed = ["v1", "apps/v1", "batch/v1", "networking.k8s.io/v1", "policy/v1", "autoscaling/v2"];
  assert.deepEqual(disallowedApiVersions(allowed.map((apiVersion) => ({ apiVersion }))), []);
  const [failure] = disallowedApiVersions([{ apiVersion: "cert-manager.io/v1", kind: "Certificate" }]);
  assert.match(failure ?? "", /Certificate uses apiVersion "cert-manager\.io\/v1"/);
});

const secret = (name: string, key: string) => ({ name, valueFrom: { secretKeyRef: { name: "app", key } } });
const appEnv = [{ name: "PGHOST", value: "db" }, secret("PGPASSWORD", "password")];
const deployment = { env: [...appEnv, { name: "RELEASE_DISTRIBUTION", value: "name" }, { name: "POD_IP" }] };
const job = (env: unknown[]) => ({ env: [...env, { name: "RELEASE_DISTRIBUTION", value: "none" }] });

test("the migration Job inherits the app environment without joining the cluster", () => {
  assert.deepEqual(environmentParityFailures(deployment, job(appEnv)), []);
  const cases: Array<[unknown, RegExp]> = [
    [job([appEnv[0]]), /missing in Job: PGPASSWORD/],
    [job([...appEnv, { name: "EXTRA", value: "1" }]), /only in Job: EXTRA/],
    [job([{ name: "PGHOST", value: "other" }, appEnv[1]]), /different values or Secret references/],
    [job([appEnv[0], secret("PGPASSWORD", "other")]), /different values or Secret references/],
    [job([...appEnv, { name: "POD_IP" }]), /must not render clustering variable POD_IP/],
    [{ env: appEnv }, /must set RELEASE_DISTRIBUTION=none/],
  ];
  for (const [migration, problem] of cases) assert.match(environmentParityFailures(deployment, migration).join("\n"), problem);
});

const hook = (annotations: Record<string, string>) => ({
  metadata: { annotations: Object.fromEntries(Object.entries(annotations).map(([key, value]) => [`helm.sh/${key}`, value])) },
});
const account = { hook: "pre-upgrade,pre-install", "hook-weight": "-5", "hook-delete-policy": "before-hook-creation" };
const migration = hook({ "hook-weight": "0" });

test("the ServiceAccount is a hook that runs before the migration Job and survives it", () => {
  assert.deepEqual(serviceAccountHookFailures(hook(account), migration), []);
  const cases: Array<[Record<string, string>, RegExp]> = [
    [{ hook: "pre-install" }, /hook must be pre-install,pre-upgrade/],
    [{ "hook-weight": "first" }, /ServiceAccount needs a numeric/],
    [{ "hook-weight": "0" }, /must run before the migration Job/],
    [{ "hook-delete-policy": "hook-succeeded" }, /must not use hook-succeeded/],
  ];
  for (const [override, problem] of cases) {
    assert.match(serviceAccountHookFailures(hook({ ...account, ...override }), migration).join("\n"), problem);
  }
  assert.match(serviceAccountHookFailures(hook(account), hook({})).join("\n"), /migration Job needs a numeric/);
});
