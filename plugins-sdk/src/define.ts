import { z } from "zod";
import { cacheOptions, type CacheOptions } from "./cache";
import { checkDefinition, checkMethod } from "./check";
import type { Context } from "./context";
import type { Duration } from "./duration";
import { oldMethod, oldStream, type OldContext, type OldMethodOptions } from "./legacy";
import type { ProjectUse } from "./project";
import type { Workflow } from "./workflow/definition";
import type { Retain } from "./streams";

export type Collections = Record<string, z.ZodObject>;

/** A stream's lines' schema, or that and how long it keeps them (7 days or 50 MB a key unless it says). */
export type StreamDefinition = z.ZodType | { item: z.ZodType; retain: Retain };

/**
 * What a method does. `read` only reads, so cards may run it on their own and
 * again when its data changes. `write` changes data, and needs an explicit
 * call. `destructive` can't be undone, and must ask first (`approve`).
 */
export type Effect = "read" | "write" | "destructive";

/**
 * The chat's permission modes, strictest first, as RepoGo names them for every
 * agent. `approveUpTo` names the least strict one a method still asks in.
 */
export const permissionModes = ["approval-required", "auto-accept-edits", "full-access"] as const;
export type PermissionMode = (typeof permissionModes)[number];

/** A method as the runtime keeps it, whichever form it was written in. */
export type Method<I extends z.ZodType = z.ZodType, O extends z.ZodType = z.ZodType> = {
  input: I;
  /** What it returns; the agent and cards read field names from it. */
  output?: O;
  /** Set on a method whose results are checked against `output`: whether a mismatch is an error, or a warning. */
  checked?: { strict: boolean };
  /** Whether it uses the caller's project. */
  project?: ProjectUse;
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
  /** The read answers from what it saved, and checks again when that's old. */
  cache?: CacheOptions;
  run: (input: z.infer<I>, ctx: any) => unknown | Promise<unknown>;
};

/** Who may call a method over HTTP, as the host reads it: `none` needs no key. */
export type HTTPAccess = "key" | "none";
export type HTTPAddresses = { device?: HTTPAccess; public?: HTTPAccess };

/**
 * `key`: the caller sends the plugin's key as a bearer token, which the host
 * checks before the method runs. `open`: anyone who reaches the address may call.
 */
export type HTTPOpen = "key" | "open";

/**
 * `public`: the environment's own address, through the tunnel. `device`: this
 * machine's loopback and its containers' gateway, where the network is the boundary.
 */
export type MethodHTTP = { device?: HTTPOpen; public?: HTTPOpen };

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
   * With Connected Apps on, serve methods that can run without a project
   * as tools at /mcp/<name>. Each app needs approval for this plugin.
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
   * The stores that get methods of their own (list, create, delete…), which
   * cards and agents call. The rest are reached only through the plugin's
   * methods. Required beside them once the plugin keeps data; `[]` is none.
   */
  generate?: string[];
  /** @deprecated Name the stores that get methods in `generate`. */
  private?: string[];
};

export function definePlugin<T extends PluginDefinition>(plugin: T): T {
  return plugin;
}

/** What every kind of method says about itself. */
type Definition<I extends z.ZodType, O extends z.ZodType, P extends ProjectUse | undefined> = {
  /** What it does, in a line: agents choose methods by it. */
  description: string;
  /**
   * Set when it works on the caller's project: its folder is then
   * `ctx.project.path`, and `ctx.mcp` reaches its MCP servers. `required`
   * refuses a call from outside a project; with `optional`, `ctx.project` is
   * null there. Left out, `ctx` has neither.
   */
  project?: P;
  /** An object, whose fields a card's Params and an agent's input name. */
  inputSchema: I;
  /** How to parse the answer. An ordinary z.object strips extra fields. */
  outputSchema: O;
};

/**
 * A slow read's saved answer. It comes back at once; when it's older than
 * `fresh`, `execute` goes again in the background and cards redraw if the
 * answer changed. Cards don't follow the data `execute` read, so it's for a
 * CLI's or another service's answer, not the plugin's own data.
 */
export type CacheDefinition = {
  fresh: Duration;
  /** How long `execute` has: a minute unless it says. */
  timeout?: Duration;
  /** With `project`: one answer for every project, rather than one each. Without it, every project shares one. */
  shared?: boolean;
};

/** What each effect takes with it: only a read is cached, only a change asks, and nothing that asks answers HTTP. */
type EffectOptions =
  | { effect: "read"; cache?: CacheDefinition; http?: MethodHTTP; approve?: undefined }
  | { effect: "write"; http?: MethodHTTP; approve?: undefined; cache?: undefined }
  | {
      effect: "write" | "destructive";
      /** The question asked before a tap or an agent's call runs it, filled from the input: "Delete {{name}}?". */
      approve: string;
      http?: undefined;
      cache?: undefined;
    };

export type MethodDefinition<I extends z.ZodType, O extends z.ZodType, P extends ProjectUse | undefined = undefined> = Definition<I, O, P> & EffectOptions & {
  /** A result that doesn't match `outputSchema` is an error, rather than a warning in the plugin's logs. */
  strictOutput?: boolean;
  execute: (input: z.output<I>, ctx: Context<P>) => Result<O> | Promise<Result<O>>;
};

/** What `execute` returns: the schema's value, or nothing where it takes null. */
type Result<O extends z.ZodType> = z.input<O> | (null extends z.input<O> ? void : never);

/** A function agents, cards, crons and other plugins call. */
export function method<I extends z.ZodType, O extends z.ZodType, P extends ProjectUse | undefined = undefined>(definition: MethodDefinition<I, O, P>): Method<I, O>;
/** @deprecated Pass one object: `method({ description, effect, inputSchema, outputSchema, execute })`. */
export function method<I extends z.ZodType, O extends z.ZodType = z.ZodType>(
  input: I, run: (input: z.infer<I>, ctx: OldContext) => unknown, options?: OldMethodOptions<O>,
): Method<I, O>;
export function method(first: MethodDefinition<any, any, any> | z.ZodType, run?: Method["run"], options?: OldMethodOptions<any>): Method<any, any> {
  if (first instanceof z.ZodType) return oldMethod(first, run!, options);
  checkMethod(first);
  const { inputSchema, outputSchema, execute, strictOutput = false, cache, http, ...rest } = first;
  return {
    ...rest, input: inputSchema, output: outputSchema, run: execute, checked: { strict: strictOutput },
    http: http && { device: wireAccess(http.device), public: wireAccess(http.public) },
    cache: cache && cacheOptions({ ...cache, shared: cache.shared ?? !first.project }),
  };
}

function wireAccess(access: HTTPOpen | undefined): HTTPAccess | undefined {
  return access === "open" ? "none" : access;
}

export type LiveDefinition<I extends z.ZodType, O extends z.ZodType, P extends ProjectUse | undefined = undefined> = Omit<Definition<I, O, P>, "outputSchema"> & {
  /** One item it yields, not the list. Give items an `id`. */
  outputSchema: O;
  /** An item that doesn't match ends the stream with an error, rather than being sent with a warning. */
  strictOutput?: boolean;
  execute: (input: z.output<I>, ctx: Context<P>) => AsyncIterable<z.input<O>>;
};

/**
 * A read that sends items as they happen: a log tail, a build's output. Each
 * `yield` is one item; a card shows them as a list that grows. It runs while
 * someone watches and `ctx.signal` aborts when the last one leaves, so pass it
 * on (`Bun.spawn(cmd, { signal: ctx.signal })`). Like any read, it may not write.
 */
export function stream<I extends z.ZodType, O extends z.ZodType, P extends ProjectUse | undefined = undefined>(definition: LiveDefinition<I, O, P>): Method<I, O>;
/** @deprecated Pass one object: `stream({ description, inputSchema, outputSchema, execute })`. */
export function stream<I extends z.ZodType>(
  input: I, run: (input: z.infer<I>, ctx: OldContext) => AsyncIterable<unknown>, options?: { description?: string },
): Method<I>;
export function stream(first: LiveDefinition<any, any, any> | z.ZodType, run?: Method["run"], options?: { description?: string }): Method<any, any> {
  if (first instanceof z.ZodType) return oldStream(first, run!, options);
  checkDefinition("stream", first, ["strictOutput"]);
  const { description, project, inputSchema, outputSchema, execute, strictOutput = false } = first;
  return { description, project, input: inputSchema, output: outputSchema, run: execute, effect: "read", stream: true, checked: { strict: strictOutput } };
}
