import type { z } from "zod";
import type { CacheOptions } from "./cache";
import type { Context } from "./context";
import { parseDuration, type Duration } from "./duration";
import type { Workflow } from "./workflow/definition";
import type { Retain } from "./streams";

export type Collections = Record<string, z.ZodObject>;

/** A stream's lines' schema, or that and how long it keeps them (7 days or 50 MB a key unless it says). */
export type StreamDefinition = z.ZodType | { item: z.ZodType; retain: Retain };

/**
 * What a method does. `read` only reads, so cards may run it on their own and
 * again when its data changes. `write` changes data, and runs only when the
 * user acts. `destructive` can't be undone, and must ask first (`approve`).
 * Unmarked methods write: repeating one is never assumed safe.
 */
export type Effect = "read" | "write" | "destructive";

/**
 * The chat's permission modes, strictest first, as RepoGo names them for every
 * agent. `approveUpTo` names the least strict one a method still asks in.
 */
export const permissionModes = ["approval-required", "auto-accept-edits", "full-access"] as const;
export type PermissionMode = (typeof permissionModes)[number];

export type Method<I extends z.ZodType = z.ZodType, O extends z.ZodType = z.ZodType> = {
  input: I;
  /** What it returns; the agent and cards read field names from it. */
  output?: O;
  effect: Effect;
  /** Set by `stream`: a read that sends items as they happen. */
  stream?: true;
  description?: string;
  /**
   * The question asked before it runs, such as "Delete {{name}}?", filled from
   * its input; required for a destructive method. Methods without one run on tap.
   */
  approve?: string;
  /**
   * The least strict chat mode in which an agent's call still asks `approve`:
   * it asks in that mode and every stricter one, and runs unasked in the rest.
   * Unset is "full-access", every mode. A card's tap always asks.
   */
  approveUpTo?: PermissionMode;
  /** Who may call it over HTTP, at each address; an address it doesn't name serves it to no one. */
  http?: HTTPAddresses;
  /** Set by `cached`: the read answers from what it saved, and checks again when that's old. */
  cache?: CacheOptions;
  run: (input: z.infer<I>, ctx: Context) => unknown | Promise<unknown>;
};

/**
 * `key`: the caller sends the plugin's key as a bearer token, which the host
 * checks before the method runs. `none`: anyone who reaches the address may call.
 */
export type HTTPAccess = "key" | "none";

/**
 * `public`: the environment's own address, through the tunnel. `device`: this
 * machine's loopback and its containers' gateway, where the network is the boundary.
 */
export type HTTPAddresses = { device?: HTTPAccess; public?: HTTPAccess };

/** `true` is `{ public: "key" }`. */
export type HTTPOption = true | HTTPAddresses;

function httpAddresses(option: HTTPOption | undefined): HTTPAddresses | undefined {
  return option === true ? { public: "key" } : option;
}

export type Handler = (payload: any, ctx: Context) => unknown | Promise<unknown>;

/**
 * How a device draws a plugin, as a card Item draws its tile: an icon on a
 * coloured tile, a site's favicon, or a picture.
 */
export type PluginIcon =
  | {
      /** A Lucide icon name (lucide.dev), the same on every platform. */
      name: string;
      /** An SF Symbol drawn in its place on Apple's platforms. */
      sfIcon?: string;
      /** A Material Symbol drawn in its place on Android. */
      androidIcon?: string;
      /** The tile's colour, one of the cards' named colours: blue, green, orange, red, purple, pink, teal, yellow, gray, accent, success, warning, danger. Gray unless set. */
      color?: string;
    }
  /** A site whose favicon is the tile: "vercel.com". */
  | { site: string }
  /** A picture that is the tile: a PNG, JPEG or WebP in the plugin's folder (at most 64 KB), or an https URL. */
  | { image: string };

export type PluginDefinition = {
  /** The name a device shows ("Vercel"); the folder's name stays its id, which cards, crons and URLs use. */
  title?: string;
  icon?: PluginIcon;
  /** One line, shown to the agent in the index of plugins, and under its name on a device. */
  description?: string;
  /**
   * Serves the plugin as an MCP server of its own, for apps outside RepoGo
   * (Claude, Cursor) at `/mcp/<name>` on the environment's address: each
   * method a tool, each app let in by a sign-in the phone approves, reaching
   * this plugin only. `instructions` tells the app what the plugin is for.
   * Served while Connected Apps is on for the environment.
   */
  mcp?: boolean | { instructions?: string };
  /**
   * Where the plugin's data lives: `<namespace>/` in the data dir, holding `data.db`
   * and its buckets' and streams' files. Plugins naming the same namespace share its
   * data. Required once the plugin keeps data; by convention a project's own is
   * `<project>.<name>` (`repogo.plans`) and data for every project a bare name (`todos`).
   */
  namespace?: string;
  collections?: Collections;
  /** Files with a `meta.json` each, in `<namespace>/buckets/<name>/`; the schema is the meta's. */
  buckets?: Record<string, z.ZodObject>;
  /** Keys to values, in the namespace's `data.db`; a key may expire. */
  kv?: Record<string, z.ZodType>;
  /** Append-only JSONL per key, in `<namespace>/streams/<name>/`, kept as `retain` says. */
  streams?: Record<string, StreamDefinition>;
  methods?: Record<string, Method<any, any>>;
  workflows?: Record<string, Workflow<any, any>>;
  on?: Record<string, Handler>;
  /**
   * Data named here gets no generated methods (list, create, delete…), so cards
   * and agents reach it only through the plugin's own: an audit log, say.
   */
  private?: string[];
};

export function definePlugin<T extends PluginDefinition>(plugin: T): T {
  return plugin;
}

type MethodOptions<O extends z.ZodType> = {
  output?: O;
  description?: string;
  http?: HTTPOption;
  approveUpTo?: PermissionMode;
} & ({ effect: "destructive"; approve: string } | { effect?: "read" | "write"; approve?: string });

export function method<I extends z.ZodType, O extends z.ZodType = z.ZodType>(
  input: I,
  run: (input: z.infer<I>, ctx: Context) => unknown | Promise<unknown>,
  options: MethodOptions<O> = {},
): Method<I, O> {
  if ("kind" in options) throw new Error('method: kind is now effect: "read", "write" or "destructive"');
  if ("confirm" in options) throw new Error('method: confirm is now approve: "Delete {{id}}?"');
  if (options.approveUpTo !== undefined && !permissionModes.includes(options.approveUpTo)) {
    throw new Error(`method: approveUpTo is one of ${permissionModes.join(", ")}`);
  }
  if (options.approveUpTo !== undefined && !options.approve) throw new Error("method: approveUpTo needs an approve question to ask");
  return {
    input, run, effect: options.effect ?? "write", output: options.output,
    description: options.description, approve: options.approve, approveUpTo: options.approveUpTo,
    http: httpAddresses(options.http),
  };
}

/**
 * A read that answers at once from what it saved last time, for answers that
 * are slow to get: a CLI's list, another service's API. When the saved answer
 * is older than `fresh`, `run` goes again in the background, and cards showing
 * it redraw only if the answer changed. With nothing saved, the first call
 * waits for `run`. Each project keeps its own answers unless `shared`.
 * `run` is read-only, like any read's; it has `timeout` (a minute unless it says).
 */
export function cached<I extends z.ZodType, O extends z.ZodType = z.ZodType>(
  input: I,
  run: (input: z.infer<I>, ctx: Context) => unknown | Promise<unknown>,
  options: { fresh: Duration; shared?: boolean; timeout?: Duration; output?: O; description?: string; http?: HTTPOption },
): Method<I, O> {
  return {
    input, run, effect: "read", output: options.output, description: options.description, http: httpAddresses(options.http),
    cache: { fresh: parseDuration(options.fresh), shared: options.shared ?? false, timeout: parseDuration(options.timeout ?? "1m") },
  };
}

/**
 * A method that sends items as they happen: a log tail, a build's output. Each
 * `yield` is one item; a card shows them as a list that grows. It runs while
 * someone watches and `ctx.signal` aborts when the last one leaves, so pass it
 * on (`Bun.spawn(cmd, { signal: ctx.signal })`). Like any read, it may not write.
 */
export function stream<I extends z.ZodType>(
  input: I,
  run: (input: z.infer<I>, ctx: Context) => AsyncIterable<unknown>,
  options: { description?: string } = {},
): Method<I> {
  return { input, run, effect: "read", stream: true, description: options.description };
}
