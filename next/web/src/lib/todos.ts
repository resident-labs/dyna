import type { TodoStep } from "./contract.gen.ts";

export interface Progress { done: number; total: number }

// How far a session's list is, for its row in the sidebar, or nothing without a list.
export const progress = (steps: readonly TodoStep[] = []): Progress | undefined =>
  steps.length ? { done: steps.filter(step => step.state === "done").length, total: steps.length } : undefined;

// What a session works on: the step it is on, or else the next one.
export const currentStep = (steps: readonly TodoStep[] = []): string =>
  (steps.find(step => step.state === "doing") ?? steps.find(step => step.state === "open") ?? steps.find(step => step.state === "waiting"))?.text ?? "";
