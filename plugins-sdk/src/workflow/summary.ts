import type { RunMetadata, RunSummary } from "./contracts";
import { projectAt } from "../project";
import { initialState, retryRefusal, type RunState } from "./state";
import type { JournalFailure, JSONValue } from "./events";

export function summarize(run: RunMetadata, state: RunState): RunSummary {
  const step = state.currentStep && Object.hasOwn(state.steps, state.currentStep) ? state.steps[state.currentStep] : null;
  const sleep = state.currentStep && Object.hasOwn(state.sleeps, state.currentStep) ? state.sleeps[state.currentStep] : null;
  return {
    id: run.id, workflow: run.workflow, status: state.status, currentStep: state.currentStep,
    attempt: step?.attempt ?? 0, createdAt: run.createdAt,
    updatedAt: state.updatedAt ?? run.createdAt, nextAttemptAt: state.cancelRequested || !activeStatuses.has(state.status) ? null : sleep?.status === "waiting" ? sleep.wakeAt : step?.nextAttemptAt ?? null,
    deadlineAt: state.deadlineAt, endedAt: state.endedAt, path: projectAt(run.root),
  };
}

export const terminalStatuses = new Set(["completed", "failed", "cancelled", "expired", "unknown"]);
export const activeStatuses = new Set(["pending", "running", "waiting"]);
/** Not finished: what Cancel all reaches, and what a deadline can still expire. */
export const openStatuses = new Set([...activeStatuses, "attention"]);

export function describe(state: RunState, now: number) {
  const bounded = (value: unknown) => JSON.stringify(value).length <= 16 * 1024 ? value : null;
  const input = bounded(state.input);
  const result = bounded(state.result);
  // What was still open when the run ended, ended with it.
  const ended = terminalStatuses.has(state.status);
  // A change cut off before its outcome was saved may have been made.
  const interrupted = (step: RunState["steps"][string]) => ended && step.status === "running" && step.policy.kind === "mutation";
  const closed = ended ? { status: state.status === "expired" ? "expired" : "cancelled", endedAt: state.endedAt } : {};
  return {
    error: briefError(state.error), input, result,
    resultTruncated: result === null && state.result !== null,
    inputTruncated: input === null && state.input !== null,
    expiryReason: state.expiryReason, cancelRequested: state.cancelRequested, actions: actionsOf(state, now),
    steps: state.operationOrder.slice(-20).map(id => {
      const sleep = Object.hasOwn(state.sleeps, id) ? state.sleeps[id] : null;
      if (sleep) return { id, kind: "sleep", status: sleep.status, attempt: 0, attempts: 0, error: null, nextAttemptAt: activeStatuses.has(state.status) && sleep.status === "waiting" ? sleep.wakeAt : null, durationMs: sleep.durationMs, startedAt: sleep.startedAt, endedAt: sleep.endedAt, ...(!sleep.endedAt && closed) };
      const step = state.steps[id]!;
      return { id, kind: "step", durationMs: null, status: step.status, attempt: step.attempt, attempts: step.limit, error: briefError(step.error), nextAttemptAt: activeStatuses.has(state.status) ? step.nextAttemptAt : null, startedAt: step.startedAt, endedAt: step.endedAt, ...(!step.endedAt && closed), ...(interrupted(step) && { status: "unknown" }) };
    }),
  };
}

/** What the run accepts now, by the rules that would refuse it. */
function actionsOf(state: RunState, now: number) {
  const actions: ("cancel" | "retry" | "restart")[] = [];
  if (openStatuses.has(state.status) && !state.cancelRequested) actions.push("cancel");
  if (state.currentStep && !retryRefusal(state, state.currentStep, new Date(now).toISOString())) actions.push("retry");
  if (state.status === "attention") actions.push("restart");
  return actions;
}

export function briefError(error: JournalFailure | null) {
  return error ? { ...error, message: error.message.slice(0, 4000) } : null;
}
export function unavailableDetail(input: JSONValue, error: string | null) {
  return { ...describe({ ...initialState(), input, error: error ? { message: error } : null }, 0), actions: [] };
}
