import { z } from "zod";
import { homedir } from "node:os";
import type { RegisteredMethod } from "../runtime";
import type { Workflow } from "./definition";
import type { WorkflowBridge, WorkflowRequest } from "./contracts";
import { runDetailSchema, RunSummarySchema } from "./contracts";
import { MethodError } from "../errors";
import { recordRead } from "../tracking";
import { durationMs } from "./policy";

export function workflowTag(namespace: string) { return `${namespace}.workflows`; }

export function workflowMethods(
  plugin: string, namespace: string, name: string, definition: Workflow, ctx: { root?: string; project?: { path: string } | null; caller: WorkflowRequest["caller"] },
  bridge: WorkflowBridge | undefined, directory: () => string | null,
): RegisteredMethod[] {
  const settings = {
    timeoutMs: durationMs(definition.timeout ?? "30d"), maxOfflineMs: durationMs(definition.maxOffline ?? "14d"),
    retentionMs: durationMs(definition.retention ?? "30d"),
  };
  const perProject = !definition.checked || definition.project !== undefined;
  const invoke = (operation: WorkflowRequest["operation"], input: unknown) => {
    const dir = directory();
    if (!bridge || !dir) throw new MethodError("INTERNAL", "Durable workflows run through the plugins service with source files.");
    // The older form has no project line, and keeps to the caller's folder.
    const root = !definition.checked ? ctx.root! : (definition.project && ctx.project?.path) ?? homedir();
    return bridge({ operation, dir, plugin, namespace, workflow: name, root, perProject, caller: ctx.caller, input: input as Record<string, unknown>, settings });
  };
  const id = z.object({ id: z.string().uuid() }).strict();
  const spec = (method: WorkflowRequest["operation"], effect: "read" | "write", input: z.ZodType, output: z.ZodType, description: string, asks: Pick<RegisteredMethod, "approve" | "asksAbout"> = {}): RegisteredMethod => ({
    name: `${plugin}.${name}.${method}`, plugin, effect, input, output, description, ...asks,
    // Only starting a run needs the project; what is started is reached from anywhere.
    project: !definition.checked ? undefined : !definition.project ? null : method === "start" ? definition.project : "optional",
    run: async (input, raw) => {
      if (effect === "read") recordRead(workflowTag(namespace));
      const request = method === "start"
        ? { ...(input as Record<string, unknown>), input: (raw as Record<string, unknown>).input }
        : input;
      return invoke(method, request);
    },
  });
  const { approve } = definition;
  return [
    spec("list", "read", z.object({ limit: z.number().int().min(1).max(100).default(20), status: z.string().optional(), cursor: z.string().optional(), openFirst: z.boolean().optional().describe("Unfinished runs first, then the last to end, instead of the newest started"), path: z.string().optional().describe("Only runs started from this project's folder") }).strict(),
      z.object({ items: z.array(RunSummarySchema), cursor: z.string().nullable() }), "List workflow runs, from every project"),
    spec("get", "read", id, runDetailSchema(definition.output), "Get one workflow run, with its result once it's completed"),
    spec("start", "write", z.object({ input: definition.input, key: z.string().min(1).max(200).optional() }).strict(), RunSummarySchema,
      definition.description ?? "Start a durable workflow", { approve, asksAbout: ({ input, ...request }) => ({ ...request, ...input }) }),
    spec("retry", "write", id, RunSummarySchema, "Retry a safely failed read step"),
    // It clears the finished steps, so changes they made may be made again.
    spec("restart", "write", id, RunSummarySchema, "Start a run that needs attention over from the beginning, on the current code",
      approve ? { approve: "Start this run over from the beginning?" } : {}),
    spec("cancel", "write", id, RunSummarySchema, "Request cancellation of a workflow"),
    spec("cancelAll", "write", z.object({ status: z.string().optional(), all: z.boolean().optional().describe("Every project's runs, not only the calling project's") }).strict(), z.object({ cancelled: z.number().int() }),
      `Cancel every unfinished run${perProject ? " of the calling project, or of every project with all" : ""}; status keeps to one status`),
  ];
}
