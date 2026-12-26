import type { WorkflowRequest } from "./workflow/contracts";
import type { Caller, CronEntry } from "./context";
import type { CallError } from "./errors";
import type { LogRecord } from "./logs";
import type { Manifest } from "./context";
import type { HostAccess, SentNotice } from "./runtime";
import type { UploadedFile } from "./uploads";

// What the host and the plugins server say to each other over the socket: one JSON
// object per line. A request carries an `id` and gets one reply with that `id`;
// a push (`data`) has none.

/**
 * Every request names the code it runs, `dir`: a `.repogo/plugins` folder, or
 * the environment's own under `~/.repogo`. `root` is the caller's project; a
 * project's folder leaves it out and its checkout is the root.
 */
export type Target = { dir: string; root?: string };

export type Request =
  | { id: number; method: "list"; params: Target }
  /**
   * `confirmed`: the user has answered the method's `confirm`, or the caller isn't a tap; `chat` is the agent's,
   * for its log lines; `files` are the phone's uploads the host resolved, which become the input's `files`;
   * `device` is the one whose tap this is, which alone is asked the call's own questions.
   */
  | { id: number; method: "call"; params: Target & { name: string; input?: unknown; files?: UploadedFile[]; confirmed?: boolean; caller?: Caller; chat?: string; device?: string } }
  /** `subscription` is the caller's id, so a push can't arrive before the caller
   *  knows it; subscribing again under an id replaces it. */
  | { id: number; method: "subscribe"; params: Target & { subscription: string; name: string; input?: unknown } }
  | { id: number; method: "unsubscribe"; params: { subscription: string } }
  /** Aborts the `ctx.signal` of the `call` sent under id `call`, whose caller left; that call still gets its one reply. */
  | { id: number; method: "cancel"; params: { call: number } }
  | { id: number; method: "reload"; params: Target }
  /**
   * The folder's whole set of schedules, replacing the last. `plugins` are the
   * ones they name: a folder opened only for them imports nothing else.
   */
  | { id: number; method: "crons"; params: { dir: string; plugins: string[]; crons: CronEntry[] } };

/** `stream`: the method is a stream; its result starts empty and pushes add `items`. */
export type Subscribed = { subscription: string; revision: number; result: unknown; stream?: true };

export type Reply = { id: number; result: unknown } | { id: number; error: CallError };

/**
 * A subscription's news. A query's new result (or error), sent only when it
 * differs from the last one sent. A stream's new `items`, to add to what it
 * holds, with `done` once it ends (and `error` when it failed); a stream's
 * `result` replaces everything held, as when its plugins reload and it starts over.
 */
export type DataPush = {
  method: "data";
  params: { subscription: string; revision: number } & (
    | { result: unknown }
    | { error: CallError }
    | { items: unknown[]; done?: true; error?: CallError }
  );
};

/** A plugin's alert for the phones, for the host to push. */
export type NotifyPush = { method: "notify"; params: SentNotice };

/** Console lines the plugins in `dir` wrote, for the host to keep. */
export type LogPush = { method: "log"; params: { dir: string; records: LogRecord[] } };

/**
 * A plugin's `ctx.host`: a request the server makes of the host, under the
 * server's own ids, which the host answers with a `Reply`.
 */
export type HostCall = { id: number; method: "host"; params: { plugin: string; method: string; params: unknown; access?: HostAccess } };

// Between the server and a project's Worker.

export type ToWorker =
  | { type: "workflowed"; id: number; result: unknown }
  | { type: "workflowed"; id: number; error: CallError }
  /** `only` names the plugins to import; null is all of them. */
  | { type: "open"; dir: string; dataDir: string; root: string; only: string[] | null }
  /** The folder's schedules; the reply is each one's status. */
  | { type: "crons"; id: number; crons: CronEntry[] }
  | { type: "list"; id: number }
  | { type: "call"; id: number; name: string; input: unknown; files?: UploadedFile[]; confirmed: boolean; caller: Caller; root?: string; chat?: string; device?: string }
  | { type: "subscribe"; id: number; subscription: string; name: string; input: unknown; root?: string }
  | { type: "unsubscribe"; subscription: string }
  /** Aborts the signal of the call sent under `id`. */
  | { type: "cancel"; id: number }
  /** Another Worker wrote these tags. */
  | { type: "invalidate"; tags: string[] }
  /** The host's answer to a `host` the Worker sent. */
  | { type: "hosted"; id: number; result: unknown }
  | { type: "hosted"; id: number; error: CallError }
  /** The Worker is about to end: abort its streams, so what they started stops too. */
  | { type: "stop" };

export type FromWorker =
  | { type: "workflow"; id: number; request: WorkflowRequest }
  | { type: "reply"; id: number; result: unknown; stream?: true }
  | { type: "reply"; id: number; error: CallError }
  | { type: "data"; subscription: string; result: unknown }
  | { type: "data"; subscription: string; error: CallError }
  /** This Worker wrote these tags; the other Workers re-run what read them. */
  | { type: "invalidated"; tags: string[] }
  /** A plugin here sent an alert. */
  | { type: "notified"; notice: SentNotice }
  /** Console lines the plugins here wrote since the last batch. */
  | { type: "log"; records: LogRecord[] }
  /** A plugin here called a host method; the answer comes back as `hosted`. */
  | { type: "host"; id: number; plugin: string; method: string; params: unknown; access?: HostAccess }
  /** A stream's items since the last, or its end. */
  | { type: "items"; subscription: string; items: unknown[]; done?: true; error?: CallError }
  /** Its streams are aborted, after a `stop`. */
  | { type: "stopped" };

export type { Manifest };
