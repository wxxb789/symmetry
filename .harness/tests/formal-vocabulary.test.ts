import assert from "node:assert/strict";
import { readdirSync, readFileSync } from "node:fs";
import path from "node:path";
import { test } from "bun:test";
import * as v from "valibot";
import { checkActionVocabulary, checkWitnessTrace, configSchema } from "../lib/formal.ts";
import { ROOT } from "./support.ts";

const specs = path.join(ROOT, "specs", "quint");
const json = (file: string): any => JSON.parse(readFileSync(path.join(specs, file), "utf8"));
const gate = json("gate.json");

test("the checked-in traces are exactly the declared witnesses and use the declared vocabulary", () => {
  const witnesses = Object.keys(gate.witnesses);
  assert.deepEqual(readdirSync(path.join(specs, "traces")).sort(), witnesses.map((name) => `${name}.tlc.json`).sort());
  for (const witness of witnesses) {
    checkWitnessTrace(gate.actions, witness, gate.witnesses[witness], json(`traces/${witness}.tlc.json`));
  }
});

test("every declared action is replayed by some witness trace", () => {
  const traced = Object.keys(gate.witnesses).flatMap((witness) =>
    json(`traces/${witness}.tlc.json`).counterexample.action.map(([, action]: [unknown, { name: string }]) => action.name),
  );
  assert.deepEqual([...new Set(traced)].sort(), Object.keys(gate.actions).sort());
});

test("a trace outside the vocabulary or with other rejections fails", () => {
  const actions = { clock_w: "advance_clock" };
  const trace = (name: string, stepAction: string, error: string) => ({
    counterexample: { action: [[[0, {}], { name }, [1, { lastStep: { stepAction }, lastReply: { error } }]]] },
  });
  assert.doesNotThrow(() => checkWitnessTrace(actions, "W", ["lease_expired"], trace("clock_w", "advance_clock", "lease_expired")));
  const cases: Array<[unknown, string[], RegExp]> = [
    [trace("other_w", "advance_clock", ""), [], /unknown action other_w/],
    [trace("clock_w", "progress", ""), [], /declared as advance_clock, trace records progress/],
    [trace("clock_w", "advance_clock", "ownership_lost"), [], /differ from declared \[\]/],
    [trace("clock_w", "advance_clock", ""), ["lease_expired"], /differ from declared \[lease_expired\]/],
    [{ counterexample: { action: [] } }, [], /length|Invalid/i],
    [{ counterexample: { action: [[0, { name: "clock_w" }, [1, {}]]] } }, [], /lastStep|Invalid/i],
  ];
  for (const [input, errors, problem] of cases) assert.throws(() => checkWitnessTrace(actions, "W", errors, input), problem, String(problem));
});

test("the declared actions are every action of the witness module except its entry points", () => {
  const typecheck = {
    modules: [{
      name: "witnesses",
      declarations: [
        ...["a_w", "b_w", "init_w", "step_w"].map((name) => ({ kind: "def", qualifier: "action", name })),
        { kind: "def", qualifier: "val", name: "Witness" },
        { kind: "var" },
      ],
    }],
  };
  assert.doesNotThrow(() => checkActionVocabulary({ a_w: "a", b_w: "b" }, "witnesses", typecheck));
  for (const declared of [{ a_w: "a" }, { a_w: "a", b_w: "b", c_w: "c" }]) {
    assert.throws(() => checkActionVocabulary(declared as Record<string, string>, "witnesses", typecheck), /differ from declared/);
  }
  assert.throws(() => checkActionVocabulary({}, "absent", typecheck), /no module absent/);
});

test("gate.json must declare named witnesses with distinct errors and a non-empty vocabulary", () => {
  assert.ok(v.is(configSchema, gate));
  for (const [label, override] of [
    ["array witnesses", { witnesses: ["WitnessX"] }],
    ["no witnesses", { witnesses: {} }],
    ["no actions", { actions: {} }],
    ["duplicate error", { witnesses: { WitnessX: ["a", "a"] } }],
  ] as const) {
    assert.equal(v.is(configSchema, { ...gate, ...override }), false, label);
  }
});
