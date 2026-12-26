import type { TodoStep } from "./contract.gen.ts";

export interface Progress { done: number; total: number; asks: boolean }

// Whether a step waits for the user, by the same rule as the engine's.
export const forUser = (step: TodoStep): boolean => step.state === "waiting" && /(^|\s)@user[.,;:!?]*(\s|$)/i.test(step.for ?? "");

// How far a session's list is, for its row in the sidebar, or nothing without a list. asks says that a step waits for the user.
export const progress = (steps: readonly TodoStep[] = []): Progress | undefined =>
  steps.length ? { done: steps.filter(step => step.state === "done").length, total: steps.length, asks: steps.some(forUser) } : undefined;

// What a waiting step waits for, said to the user.
export const waitingFor = (step: TodoStep): string => `Waiting for ${(step.for ?? "").replace(/@user\b/gi, "you")}`;

// What a session works on: the step it is on, or else the next one.
export const currentStep = (steps: readonly TodoStep[] = []): string =>
  (steps.find(step => step.state === "doing") ?? steps.find(step => step.state === "open") ?? steps.find(step => step.state === "waiting"))?.text ?? "";
