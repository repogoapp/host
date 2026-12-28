import type { z } from "zod";
import { checkStores } from "./check";
import type { Ask, AskAnswer, AskOption, Context } from "./context";
import { permissionModes, type CacheDefinition, type HTTPAddresses, type Method, type PermissionMode, type PluginDefinition } from "./define";
import { cacheOptions } from "./cache";
import type { StepContext, Workflow, WorkflowLimits } from "./workflow/definition";
import type { JSONValue } from "./workflow/events";
import type { StepOptions } from "./workflow/policy";

// Everything only plugins written before the one-object form need, kept so
// they load unedited. Deleting this file, and following the type errors, takes
// the old form out.

/** @deprecated `http` is `{ device?, public? }`, each "key" or "open". `true` is `{ public: "key" }`. */
export type HTTPOption = true | HTTPAddresses;
const oldHTTP = (http: HTTPOption | undefined): HTTPAddresses | undefined => (http === true ? { public: "key" } : http);

export type OldMethodOptions<O extends z.ZodType> = {
  output?: O;
  description?: string;
  http?: HTTPOption;
  approveUpTo?: PermissionMode;
} & ({ effect: "destructive"; approve: string } | { effect?: "read" | "write"; approve?: string });

/** `method(input, run, options)`: unmarked, it writes; its result is answered unchecked. */
export function oldMethod(input: z.ZodType, run: Method["run"], options: OldMethodOptions<z.ZodType> = {}): Method {
  if ("kind" in options) throw new Error('method: kind is now effect: "read", "write" or "destructive"');
  if ("confirm" in options) throw new Error('method: confirm is now approve: "Delete {{id}}?"');
  if (options.approveUpTo !== undefined && !permissionModes.includes(options.approveUpTo)) {
    throw new Error(`method: approveUpTo is one of ${permissionModes.join(", ")}`);
  }
  if (options.approveUpTo !== undefined && !options.approve) throw new Error("method: approveUpTo needs an approve question to ask");
  return { ...options, input, run, effect: options.effect ?? "write", http: oldHTTP(options.http) };
}

/** `stream(input, run, options)`: its items are sent unchecked. */
export function oldStream(input: z.ZodType, run: Method["run"], options: { description?: string } = {}): Method {
  return { input, run, effect: "read", stream: true, description: options.description };
}

/** @deprecated `method({ effect: "read", cache: { fresh }, … })`. */
export function cached<I extends z.ZodType, O extends z.ZodType = z.ZodType>(
  input: I,
  run: (input: z.infer<I>, ctx: OldContext) => unknown,
  options: CacheDefinition & { output?: O; description?: string; http?: HTTPOption },
): Method<I, O> {
  return {
    input, run, effect: "read", output: options.output, description: options.description, http: oldHTTP(options.http),
    cache: cacheOptions({ ...options, shared: options.shared === true }),
  };
}

/** @deprecated `workflow({ description, inputSchema, outputSchema, execute })`. */
export type WorkflowOptions<O extends z.ZodType = z.ZodType> = WorkflowLimits & { description?: string; output?: O };

/** `workflow(input, run, options)`. */
export function oldWorkflow(input: z.ZodType, run: Workflow["run"], options: WorkflowOptions = {}): Workflow {
  return { input, run, ...options };
}

export type OldSteps = {
  /** @deprecated Pass one object: `ctx.step({ name, effect, execute })`. */
  run<T extends JSONValue>(name: string, callback: (ctx: StepContext) => T | Promise<T>, options?: StepOptions): Promise<T>;
};

/** Whether nothing in a plugin is in the one-object form, so it loads by the old rules. */
export function isOld(plugin: PluginDefinition) {
  const written = [...Object.values(plugin.methods ?? {}), ...Object.values(plugin.workflows ?? {})];
  return !plugin.generate && !written.some((definition) => definition.checked);
}

/** The stores that get methods in a plugin with no `generate`: all but its `private` ones. */
export function oldGenerate(name: string, plugin: PluginDefinition, stores: string[]): string[] {
  const hidden = plugin.private ?? [];
  checkStores(name, stores, hidden, "as private");
  return stores.filter((store) => !hidden.includes(store));
}

export type OldContext = Omit<Context<"required">, "project"> & OldCalls & {
  /** @deprecated `ctx.project.path`, in a method with `project`. The caller's folder, or home without one. */
  root: string;
};

type OldCalls = {
  /** @deprecated Call the method the handler would run. */
  emit: (name: string, payload: unknown) => Promise<void>;
  /** @deprecated `(await ctx.ask({ title, options })).option`. */
  choose: (title: string, options: AskOption[], more?: Pick<Ask, "card" | "timeout">) => Promise<string>;
  /** @deprecated `!(await ctx.ask({ title })).cancel`. */
  approve: (title: string, more?: Pick<Ask, "card" | "timeout">) => Promise<boolean>;
  /** @deprecated `console.log`: every console line is kept. */
  log: (...args: unknown[]) => void;
};

export function oldCalls(ask: (question: Ask) => Promise<AskAnswer>, emit: OldCalls["emit"]): OldCalls {
  return {
    emit,
    choose: async (title, options, more) => (await ask({ title, options, ...more })).option,
    approve: async (title, more) => !(await ask({ title, ...more })).cancel,
    log: (...args) => console.log(...args),
  };
}
