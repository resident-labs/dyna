import { test } from "node:test";
import assert from "node:assert/strict";
import type { TodoStep } from "./contract.gen.ts";
import { currentStep, progress } from "./todos.ts";

const step = (text: string, state: TodoStep["state"], waits?: string): TodoStep => ({ text, state, ...(waits ? { for: waits } : {}) });

test("a list says how far it is", () => {
  assert.equal(progress([]), undefined);
  const steps = [step("Fix it", "done"), step("Run all tests", "waiting", "the CI runner"), step("Open the PR", "open")];
  assert.deepEqual(progress(steps), { done: 1, total: 3 });
  assert.equal(currentStep(steps), "Open the PR");
  assert.equal(currentStep([...steps, step("Write the docs", "doing")]), "Write the docs");
});
