import type { Bucket } from "./buckets";
import type { Collection } from "./collections";
import type { Kv } from "./kv";
import type { Stream } from "./streams";
import type { Effect, HTTPAddresses, PermissionMode, PluginIcon } from "./define";
import type { CacheOptions } from "./cache";
import type { Duration } from "./duration";
import type { Project, ProjectUse } from "./project";

/** An alert for the user's phones: what it says, and the page a tap opens. */
export type Notice = {
  title: string;
  body: string;
  /** A page target, `~/.repogo/plugins/vercel/pages/index.ui?project=a`; a tap opens it. */
  page?: string;
  /** An `https` or `itms-services` link a tap opens instead of the page, such as a build's install. */
  url?: string;
  /** Alerts sharing a collapse id replace one another; defaults to the plugin and title. */
  collapse?: string;
  /** `high` is for what the user must act on soon: Time Sensitive on iOS, the "Needs you" channel on Android. */
  priority?: "normal" | "high";
};

/** A Live Activity's color: the cards' named colors, less `secondary`. */
export type ActivityTint =
  | "primary" | "accent" | "success" | "warning" | "danger"
  | "blue" | "green" | "orange" | "red" | "purple" | "pink" | "teal" | "yellow" | "gray";

/** A segment per step, or one bar. */
export type ActivityProgress =
  | {
      kind: "steps";
      /** 1 to 8 names of at most 24 characters. */
      steps: string[];
      /** The active step, 0 to `steps.length`; the ones before it are complete. */
      current: number;
    }
  | {
      kind: "bar";
      /** 0 to 1. */
      value: number;
    };

/** The card's clock, which the phone ticks with no pushes. */
export type ActivityTimer =
  | {
      kind: "elapsed";
      /** Unix ms; the activity's first start unless said. */
      startedAt?: number;
    }
  | {
      kind: "countdown";
      /** Unix ms; reaching it ends nothing. */
      endsAt: number;
    }
  | { kind: "none" };

/**
 * A Live Activity on the user's phones, sent whole each time: the same `id`
 * updates it, a field left out takes its default, and status `done` or
 * `failed` ends it with this state.
 */
export type Activity = {
  /** The activity's id within the plugin, at most 64 bytes. */
  id: string;
  /** At most 60 characters, as a notice's title. */
  title: string;
  /** At most 120 characters, as a notice's body. */
  body?: string;
  /** A page target, `~/.repogo/plugins/deploys/pages/index.ui?project=web`; a tap opens it. */
  page?: string;
  /** An SF Symbol name, `shippingbox`; `circle.dotted`, or a check or a cross once ended, unless said. */
  symbol?: string;
  /** Colors the symbol, the progress and the label; white, or green or red once ended, unless said. */
  tint?: ActivityTint;
  /** The card's value, at most 24 characters; "2 of 4", "40%" or the status unless said, and "" hides it. */
  label?: string;
  /** The Dynamic Island's value, at most 10 characters; the label, or "2/4", unless said. */
  compactLabel?: string;
  /** No progress unless said. */
  progress?: ActivityProgress;
  /** Elapsed since the first start unless said. */
  timer?: ActivityTimer;
  /** `running` unless said; `done` and `failed` end it. */
  status?: "running" | "done" | "failed";
};

/** One method as `ctx.plugins()` and the agent's `plugins` tool list it. */
export type ManifestMethod = {
  /** `<plugin>.<method>`, the name `ctx.call` takes. */
  name: string;
  effect: Effect;
  /** A read that sends items as they happen. */
  stream: boolean;
  description: string | null;
  /** What a card asks before running it; null runs on tap. */
  approve: string | null;
  /** The least strict chat mode an agent's call still asks in; null with no approve. */
  approveUpTo: PermissionMode | null;
  /** Who may call it over HTTP, at each address; null, no one anywhere. */
  http: HTTPAddresses | null;
  inputSchema: unknown;
  /** What it answers (one item, for a stream); null when it declares nothing. */
  outputSchema: unknown;
  /** Whether a result that doesn't match is an error. */
  strictOutput: boolean;
  /** How a cached read keeps its answers, its times in ms; null for any other. */
  cache: CacheOptions | null;
  /** The declared project setting. Positional and generated store methods report null. */
  project: ProjectUse | null;
};

/** One cron and how it's going: times in ms, and what its last run threw. */
export type ManifestCron = {
  method: string;
  schedule: string;
  timezone: string;
  nextRunAt: number | null;
  lastRunAt: number | null;
  lastError: string | null;
  /** How long its last run took: a run far past its interval blocked or waited on something. */
  lastDurationMs: number | null;
  running: boolean;
  runs: number;
};

/** Where a plugin's buckets and streams sit on disk, for an agent's own file tools, and its kv names. */
export type ManifestStorage = {
  buckets: { name: string; path: string }[];
  kv: { name: string }[];
  streams: { name: string; path: string }[];
};

/**
 * One schedule the host gives a Worker, from a line of `~/.repogo/crons.json`: call
 * `<plugin>.<method>` with `{}` when `schedule` comes due in `timezone` (the environment's),
 * from `root`, the line's project, or from none.
 */
export type CronEntry = { plugin: string; method: string; schedule: string; timezone?: string; root?: string };

/** A schedule and how it's going; `error` says why it couldn't be set, and then nothing runs. */
export type CronStatus = ManifestCron & { plugin: string; error: string | null };

export type Manifest = {
  plugins: {
    name: string;
    title: string | null;
    icon: PluginIcon | null;
    description: string | null;
    /** Set when the plugin serves itself as an MCP server (`mcp`). */
    mcp: { instructions: string | null } | null;
    methods: ManifestMethod[];
    /** Its workflows, whose runs `<plugin>.<name>.list` answers. */
    workflows: { name: string; description: string | null }[];
    crons: ManifestCron[];
    storage: ManifestStorage;
  }[];
  /** Plugins whose app.ts failed to load, each with why; the others still load and answer. */
  failed: { name: string; error: string }[];
};

// What every method and handler receives. Kept small on purpose: it is the
// whole surface an agent has to learn.
/** Who started a call: a tap or a card's query, an agent's `plugin_call`, a cron, plugin code with none of those behind it, or a request at the public (`http`) or device address. */
export const callers = ["card", "agent", "cron", "code", "http", "device"] as const;
export type Caller = typeof callers[number];

/** One answer a question offers. The first without a role is the sheet's main button. */
export type AskOption = { id: string; label: string; role?: "cancel" | "destructive" };

/** What `ctx.ask` puts on the user's phones. */
export type Ask = {
  /** What is asked, in a line: `"Name the new environment"`. */
  title: string;
  /** The answers, in order. Left out, they are Allow and Deny; a Cancel is added when none has the `cancel` role. */
  options?: AskOption[];
  /** The sheet's body, as card markup: what to show, and fields to fill in. Its state comes back with the answer. */
  card?: string;
  /** How long to wait for an answer: ten minutes unless said, a day at most. */
  timeout?: Duration;
};

/** How a question ended. `cancel` is every way but the user picking an option that isn't the way out. */
export type AskAnswer = {
  /** The option's `id`; the way out's when `cancel`. */
  option: string;
  /** The card's state when the option was tapped, as text by name; empty when `cancel`. */
  state: Record<string, string>;
  cancel: boolean;
  /** Why nobody picked: the wait ran out, the question was withdrawn, or this plugin already has too many open. */
  reason?: "expired" | "cancelled" | "busy";
  /** The device that answered, when one did. */
  by?: string;
};

/** How `ctx.agent` runs a chat: which agent, in which project, and how long to wait for its answer. */
export type AgentOptions = {
  /** An installed agent name from `agents.list`. */
  agent: string;
  /** The folder the chat runs in: the calling project's unless said, so needed when there is none. */
  project?: string;
  title?: string;
  /** How long to wait for the answer; 10 minutes unless said. */
  timeout?: Duration;
  /** The chat's permission mode; the agent's default unless said. A plugin an agent called can't ask for more than that agent's own. */
  permissionMode?: PermissionMode;
};

/** What the agent answered, and the chat it answered in, to open or message later. */
export type AgentReply = { chatId: string; text: string };

type BaseContext = {
  plugin: string;
  /** Who started the outermost call; `ctx.call` passes it on. */
  caller: Caller;
  collections: Record<string, Collection<any>>;
  buckets: Record<string, Bucket<any>>;
  kv: Record<string, Kv<any>>;
  streams: Record<string, Stream<any>>;
  call: (method: string, input?: unknown) => Promise<unknown>;
  /**
   * Runs a host method available to plugins.
   * `ctx.host("git.status", { path: ctx.project.path })`. Its answer doesn't re-run a query.
   */
  host: (method: string, params?: unknown) => Promise<unknown>;
  /**
   * The plugins beside this one in the environment's plugins folder, with
   * their methods: what `call` can reach.
   */
  plugins: () => Manifest["plugins"];
  /** Aborts when a stream's last watcher leaves, or when an HTTP caller of a read or write goes away first. */
  signal: AbortSignal;
  /** Sends an alert to every phone paired with this environment. */
  notify: (notice: Notice) => void;
  /**
   * Shows or updates a Live Activity on every paired phone:
   * `await ctx.activity({ id: "deploy", title: "Deploying", progress: { kind: "steps", steps: ["Build", "Ship"], current: 0 } })`.
   * A plugin shows at most two at once.
   */
  activity: (activity: Activity) => Promise<void>;
  /**
   * Asks the user a question on their phones and waits for the answer:
   * `await ctx.ask({ title: "Name it", card: '<Input name="name"/>', options: [{ id: "create", label: "Create" }] })`.
   * A no, a timeout and a withdrawn question all answer `cancel: true`; none throws.
   * Not from a read or a stream. Never ask for a key or a password.
   */
  ask: (question: Ask) => Promise<AskAnswer>;
};

type ProjectContext = {
  /**
   * Runs a tool of an MCP server the user switched on for the calling project:
   * `ctx.mcp("stripe", "stripe_api_read", { … })`, answering the tool's result.
   * A query may run only read-only tools; a destructive tool runs only from a
   * call approved at entry. Its answer doesn't re-run a query.
   */
  mcp: (server: string, tool: string, input?: unknown) => Promise<unknown>;
};

type AgentContext<O> = {
  /**
   * Starts a chat with `prompt` and waits for the agent's whole answer:
   * `await ctx.agent("Why is the build failing?", { agent: agentName })`.
   * Throws once `timeout` passes, naming the chat, which keeps running.
   */
  agent: (prompt: string, options: O) => Promise<AgentReply>;
};

/**
 * What a method with this `project` receives: `Context<"required">` has
 * `ctx.project.path` and `ctx.mcp`, and `Context` neither. A helper that takes
 * `Context` works from every method.
 */
export type Context<P extends ProjectUse | undefined = undefined> = BaseContext & (
  P extends "required" ? { project: Project } & ProjectContext & AgentContext<AgentOptions>
  : P extends "optional" ? { project: Project | null } & ProjectContext & AgentContext<AgentOptions>
  : AgentContext<AgentOptions & { project: string }>);
