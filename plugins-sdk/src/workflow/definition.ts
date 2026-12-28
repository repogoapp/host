import { z } from "zod";
import { checkDefinition } from "../check";
import type { Context } from "../context";
import type { Duration } from "../duration";
import { oldWorkflow, type OldContext, type OldSteps, type WorkflowOptions } from "../legacy";
import type { ProjectUse } from "../project";
import type { StepContext as AttemptContext } from "./attempts";
import type { StepOptions } from "./policy";
import type { JSONValue } from "./events";
import { attemptScope } from "./scope";
import type { RunContext } from "./runner";

export type StepContext = AttemptContext & { runId: string; idempotencyKey: string };
type StepTiming = Omit<StepOptions, "kind">;
type StepDefinition<T extends JSONValue> = StepTiming & {
  /** Names the step in the run's history: unique within the workflow. */
  name: string;
  execute: (ctx: StepContext) => T | Promise<T>;
} & (
    | { effect: "read" }
    /** What a change did before it failed isn't known, so it isn't tried again. */
    | { effect: "write"; attempts?: 1; backoff?: undefined }
  );
export type WorkflowSteps = OldSteps & (<T extends JSONValue>(step: StepDefinition<T>) => Promise<T>);
type WorkflowRunContext = Omit<RunContext, "step"> & { runId: string; step: WorkflowSteps };
export type WorkflowContext<P extends ProjectUse | undefined = undefined> = Context<P> & WorkflowRunContext;
export type OldWorkflowContext = OldContext & WorkflowRunContext;

/** `base` with the run's own fields. Its getters are carried over unread, since one may refuse. */
export function workflowContext(base: Context, run: RunContext & { runId: string }): WorkflowContext {
  const runStep: OldSteps["run"] = (name, callback, options) =>
    run.step.run(name, (context) => callback({ ...context, runId: run.runId, idempotencyKey: `${run.runId}:${name}` }), options);
  const step = ({ name, effect, execute, ...timing }: StepDefinition<JSONValue>) => {
    if (effect !== "read" && effect !== "write") throw new Error(`the step ${name} needs an effect: "read" or "write"`);
    return runStep(name, execute, { ...timing, kind: journalKinds[effect] });
  };
  return extended(base, {
    runId: run.runId,
    sleep: run.sleep,
    get signal() { return attemptScope.getStore()?.signal ?? run.signal; },
    step: Object.assign(step, { run: runStep } satisfies OldSteps) as WorkflowSteps,
  }) as WorkflowContext;
}

/** `base` and `more` as one object, getters kept as getters. */
export function extended<A extends object, B extends object>(base: A, more: B): Omit<A, keyof B> & B {
  return Object.defineProperties({}, { ...Object.getOwnPropertyDescriptors(base), ...Object.getOwnPropertyDescriptors(more) }) as Omit<A, keyof B> & B;
}

/** A step's effect as saved runs name it. */
const journalKinds = { read: "query", write: "mutation" } as const;

export type WorkflowLimits = {
  /** The question asked before a run starts, filled from its input: "Ship {{version}}?". A restart asks a plain one. */
  approve?: string;
  /** How long a run has, sleeps included: 30 days unless it says. */
  timeout?: Duration;
  /** How long the environment may be off before a run expires: 14 days unless it says. */
  maxOffline?: Duration;
  /** How long a finished run is kept: 30 days unless it says. */
  retention?: Duration;
};
/** A workflow as the runtime keeps it, whichever form it was written in. */
export type Workflow<I extends z.ZodType = z.ZodType, O extends z.ZodType = z.ZodType> = WorkflowLimits & {
  description?: string;
  input: I;
  output?: O;
  /** Set on one written as one object. */
  checked?: true;
  project?: ProjectUse;
  run: (input: z.infer<I>, ctx: any) => unknown | Promise<unknown>;
};
export type WorkflowDefinition<I extends z.ZodType, O extends z.ZodType, P extends ProjectUse | undefined = undefined> = WorkflowLimits & {
  description: string;
  /**
   * Set when a run works on the project it was started from. `start`'s `key`
   * and `cancelAll` then go by project; without it, a run belongs to none.
   */
  project?: P;
  inputSchema: I;
  /** What a finished run's `result` holds; a run whose result doesn't match fails. */
  outputSchema: O;
  execute: (input: z.output<I>, ctx: WorkflowContext<P>) => z.input<O> | Promise<z.input<O>>;
};

/** A long job whose finished steps are kept, so it continues after the host restarts. */
export function workflow<I extends z.ZodType, O extends z.ZodType, P extends ProjectUse | undefined = undefined>(definition: WorkflowDefinition<I, O, P>): Workflow<I, O>;
/** @deprecated Pass one object: `workflow({ description, inputSchema, outputSchema, execute })`. */
export function workflow<I extends z.ZodType, O extends z.ZodType = z.ZodType>(
  input: I, run: (input: z.infer<I>, ctx: OldWorkflowContext) => unknown, options?: WorkflowOptions<O>,
): Workflow<I, O>;
export function workflow(first: WorkflowDefinition<any, any, any> | z.ZodType, run?: Workflow["run"], options?: WorkflowOptions<any>): Workflow<any, any> {
  if (first instanceof z.ZodType) return oldWorkflow(first, run!, options);
  checkDefinition("workflow", first, ["approve", "timeout", "maxOffline", "retention"]);
  const { inputSchema, outputSchema, execute, ...rest } = first;
  return { ...rest, input: inputSchema, output: outputSchema, run: execute, checked: true };
}
