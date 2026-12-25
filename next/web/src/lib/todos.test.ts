import { test } from "node:test";
import assert from "node:assert/strict";
import type { TodoStep } from "./contract.gen.ts";
import { currentStep, forUser, progress, waitingFor } from "./todos.ts";

const step = (text: string, state: TodoStep["state"], waits?: string): TodoStep => ({ text, state, ...(waits ? { for: waits } : {}) });

test("a list says how far it is and whether it waits for the user", () => {
  assert.equal(progress([]), undefined);
  const steps = [step("Fix it", "done"), step("Run all tests", "waiting", "the CI runner"), step("Open the PR", "open")];
  assert.deepEqual(progress(steps), { done: 1, total: 3, asks: false });
  assert.equal(currentStep(steps), "Open the PR");
  assert.equal(currentStep([...steps, step("Write the docs", "doing")]), "Write the docs");
  const asking = step("Pick a name", "waiting", "@user to pick one.");
  assert.deepEqual(progress([...steps, asking]), { done: 1, total: 4, asks: true });
  assert.equal(waitingFor(asking), "Waiting for you to pick one.");
});

test("only @user itself is the user", () => {
  for (const waits of ["@user", "an answer from @User.", "@user: which one?"]) assert.equal(forUser(step("a", "waiting", waits)), true, waits);
  for (const waits of ["@userland", "the user", "me@user.dev"]) assert.equal(forUser(step("a", "waiting", waits)), false, waits);
  assert.equal(forUser(step("a", "open", "@user")), false);
});
