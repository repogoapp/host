// What a plugin's code imports from "@repogo/plugins". The runtime that loads
// plugins (run.ts, serve.ts, worker.ts) ships inside the host, not in this package.
export { cached, definePlugin, method, stream } from "./define";
export { remotePlugin } from "./remote";
export { upload, type UploadedFile } from "./uploads";
export type { PluginDefinition, PluginIcon, Method, Effect, PermissionMode, HTTPAccess, HTTPAddresses, HTTPOption, StreamDefinition } from "./define";
export type { Activity, ActivityProgress, ActivityTimer, ActivityTint, AgentOptions, AgentReply, Ask, AskAnswer, AskOption, Caller, Context, CronEntry, CronStatus, Manifest, ManifestCron, ManifestMethod, ManifestStorage } from "./context";
export type { LogLevel, LogRecord } from "./logs";
export type { BucketFile, FileStatus, PutFile } from "./buckets";
export type { KvEntry, SetOptions } from "./kv";
export type { Retain, StreamEntry, StreamKey } from "./streams";
export type { Duration } from "./duration";
export { MethodError, toCallError, type CallError } from "./errors";
export { z } from "zod";

export { workflow, type Workflow, type WorkflowContext, type WorkflowOptions } from "./workflow/definition";
export { NonRetryable } from "./workflow/errors";
export type { StepContext } from "./workflow/definition";
export type { StepOptions } from "./workflow/policy";
export type { RunSummary } from "./workflow/contracts";
