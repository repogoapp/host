import { callers, type Caller } from "../context";
import type { describe } from "./summary";
import { z } from "zod";
import { isAbsolute } from "node:path";
import { DurationMsSchema } from "./policy";
import type { HostCaller, SentNotice } from "../runtime";
import type { LogRecord } from "../logs";

export const RunSummarySchema = z.object({
  id: z.string(), workflow: z.string(), status: z.enum(["pending", "running", "waiting", "attention", "completed", "failed", "cancelled", "expired", "unknown", "blocked"]), currentStep: z.string().nullable(),
  attempt: z.number().int(), createdAt: z.string(), updatedAt: z.string(),
  nextAttemptAt: z.string().nullable(), deadlineAt: z.string().nullable(), endedAt: z.string().nullable(),
  /** The folder of the project it was started from; null for none. */
  path: z.string().nullable(),
});
export type RunSummary = z.infer<typeof RunSummarySchema>;
const FailureSchema = z.object({ message: z.string(), code: z.string().optional() }).nullable();
/** A run in full, as `get` answers it: `describe`'s fields beside its summary. */
export function runDetailSchema(result: z.ZodType = z.unknown()) {
  return RunSummarySchema.extend({
    error: FailureSchema, input: z.unknown(), inputTruncated: z.boolean(),
    result: result.nullable(), resultTruncated: z.boolean(),
    expiryReason: z.string().nullable(), cancelRequested: z.boolean(),
    /** What the run accepts now. */
    actions: z.array(z.enum(["cancel", "retry", "restart"])),
    steps: z.array(z.object({
      id: z.string(), kind: z.enum(["step", "sleep"]), status: z.string(), attempt: z.number().int(), attempts: z.number().int(),
      error: FailureSchema, nextAttemptAt: z.string().nullable(), durationMs: z.number().nullable(),
      startedAt: z.string(), endedAt: z.string().nullable(),
    })),
  });
}
export type WorkflowTarget = { dir: string; plugin: string; namespace: string; workflow: string; root: string };
export type WorkflowRequest = WorkflowTarget & {
  operation: "start" | "list" | "get" | "cancel" | "cancelAll" | "retry" | "restart";
  input: Record<string, unknown>;
  /** Whether `root` is a project the workflow works on, which `key` and `cancelAll` then keep to. */
  perProject: boolean;
  caller?: Caller;
  settings?: { timeoutMs: number; maxOfflineMs: number; retentionMs: number };
};
export type WorkflowBridge = (request: WorkflowRequest) => Promise<unknown>;
export const RunMetadataSchema = z.object({
  id: z.string().uuid(),
  dir: z.string().refine(isAbsolute), root: z.string().refine(isAbsolute),
  namespace: z.string().regex(/^[a-z0-9][a-z0-9.-]*$/), plugin: z.string().regex(/^[a-z0-9][a-z0-9-]*$/),
  caller: z.enum(callers),
  workflow: z.string().regex(/^[a-z][a-zA-Z0-9_-]*$/), input: z.json(), key: z.string().nullable(),
  timeoutMs: DurationMsSchema, maxOfflineMs: DurationMsSchema, retentionMs: DurationMsSchema, createdAt: z.iso.datetime(),
}).strict();
export const RunLocationSchema = RunMetadataSchema.omit({ input: true, timeoutMs: true, workflow: true, createdAt: true });
export type RunMetadata = z.infer<typeof RunMetadataSchema>;
export type ExecutorStart = { type: "start"; run: RunMetadata; directory: string; dataDir: string };
export type ExecutorMessage =
  | { type: "host"; id: number; plugin: string; method: string; params: unknown }
  | { type: "state"; summary: RunSummary; detail: ReturnType<typeof describe> }
  | { type: "invalidated"; tags: string[] }
  | { type: "notice"; notice: SentNotice }
  | { type: "log"; records: LogRecord[] }
  | { type: "done" }
  | { type: "error"; message: string };
export type WorkflowCallbacks = {
  host: HostCaller;
  invalidate: (tags: string[]) => void;
  notify: (notice: SentNotice) => void;
  logs: (dir: string, records: LogRecord[]) => void;
};
