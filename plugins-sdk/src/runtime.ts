import { AsyncLocalStorage } from "node:async_hooks";
import { existsSync } from "node:fs";
import { mkdir, readdir } from "node:fs/promises";
import { homedir } from "node:os";
import { join } from "node:path";
import { z } from "zod";
import { Bucket } from "./buckets";
import { AnswerCache, cacheKey, type CacheOptions, Unsaved } from "./cache";
import { Collection } from "./collections";
import { checkTimezone, nextDue, parseSchedule, type Schedule } from "./cron";
import { Database } from "./database";
import { parseDuration } from "./duration";
import type { Activity, AgentOptions, AgentReply, Ask, AskAnswer, Caller, Context, CronEntry, CronStatus, Manifest, ManifestCron, Notice } from "./context";

import type { Effect, HTTPAddresses, PermissionMode, PluginDefinition } from "./define";
import { MethodError, toCallError } from "./errors";
import { EventBus } from "./events";
import { checkFields, generatedStores, schemaJSON } from "./check";
import { bucketMethods, collectionMethods, kvMethods, streamMethods, type Generated } from "./generated";
import { isOld, oldCalls, oldGenerate, type OldContext } from "./legacy";
import { readInput } from "./input";
import { checkedItems, outputCheck } from "./output";
import { Kv } from "./kv";
import { needsProject, projectAt, undeclared, type ProjectScope, type ProjectUse } from "./project";
import { logContext, record, runWith, type LogContext } from "./logs";
import type { Store, StoreKind, StoreOptions } from "./store";
import { defaultRetain, Stream } from "./streams";
import { currentAccess, recordRead, tracked, assertWritable } from "./tracking";
import { workflowMethods } from "./workflow/register";
import type { WorkflowBridge } from "./workflow/contracts";
import { extended, workflowContext } from "./workflow/definition";
import { attemptScope, workflowScope } from "./workflow/scope";
import { callFiles, type UploadedFile } from "./uploads";

export type RegisteredMethod = {
  name: string;
  plugin: string;
  effect: Effect;
  stream?: true;
  description?: string;
  approve?: string;
  /** The fields `approve` names, when they aren't the input's own. */
  asksAbout?: (input: any) => unknown;
  approveUpTo?: PermissionMode;
  http?: HTTPAddresses;
  input: z.ZodType;
  output?: z.ZodType;
  strictOutput?: boolean;
  cache?: CacheOptions;
  /** Whether it uses the caller's project; null, it doesn't, and unset, it doesn't say, as the older form can't. */
  project?: ProjectUse | null;
  /** Takes `parsed` and `raw`, as `readInput` answers them. */
  run: (input: unknown, raw: unknown) => Promise<unknown>;
};

/** A call's result with the data it read (what a query depends on) and wrote (what it invalidates). */
export type CallResult = { result: unknown; reads: string[]; invalidates: string[] };

type InvalidationListener = (tags: string[]) => void;

/** A notice as the host hears it: which plugin, from which project. */
export type SentNotice = Notice & { plugin: string; root: string };
type NoticeListener = (notice: SentNotice) => void;

/**
 * What the call making a host request may do: the host holds a read to the
 * host methods that only read, and `confirmed` is the user's yes to this call.
 * `device` is the one whose tap started it: a question it asks goes there alone.
 */
export type HostAccess = { readOnly: boolean; confirmed: boolean; device?: string };

/** Runs a host method for a plugin's `ctx.host`; the plugins server passes it to the host. */
export type HostCaller = (plugin: string, method: string, params: unknown, access?: HostAccess) => Promise<unknown>;

/** The host's `mcp.call` answer: the tool's result, or its refusal as data. */
type MCPAnswer = { result?: unknown; error?: { code: string; message: string } };

/** What an agent's call to a stream gets: the items within this long, or this many. */
const sampleMs = Number(process.env.REPOGO_PLUGINS_SAMPLE_MS ?? 5000);
const sampleLimit = 200;

/** A schedule as the runtime keeps it: read once, with its last run. */
type CronJob = {
  /** The plugin, method, schedule, zone and root: an entry the host sends again keeps its job, and its state. */
  signature: string;
  plugin: string;
  /** The folder of the project it runs in, when its line names one. */
  root?: string;
  /** `<plugin>.<method>`. */
  method: string;
  schedule: string;
  timezone: string;
  parsed: Schedule;
  nextRunAt: number | null;
  lastRunAt: number | null;
  lastDurationMs: number | null;
  lastError: string | null;
  running: boolean;
  runs: number;
};

/** A due time missed by more than this, as when the machine slept through it, is skipped. */
const cronLateMs = 2 * 60_000;

/** A call no one can cancel has a signal that never aborts. */
const never = new AbortController().signal;

/** How long `ctx.agent` waits for the agent's answer unless the call says. */
const agentTimeoutMs = 10 * 60_000;
/** One `chats.wait` at a time this long; the host caps a wait at five minutes. */
const agentWaitMs = 50_000;

/** What `chats.start` and `chats.wait` answer, as `ctx.agent` reads them. */
type StartedChat = { turn_id: string };
type WaitedTurn = { chat_id?: string; state: string; reply?: string; error?: string };

const pluginName = /^[a-z][a-z0-9-]*$/;

/** An import that settles within `loadTimeoutMs`; a late one is ignored, since an import can't be stopped. */
function withinLoadTime<T>(loading: Promise<T>, loadTimeoutMs: number): Promise<T> {
  let timer: Timer | undefined;
  const late = new Promise<never>((_, reject) => {
    timer = setTimeout(() => reject(new Error(`app.ts took over ${loadTimeoutMs / 1000} s to load; a top-level await may never finish`)), loadTimeoutMs);
  });
  loading.catch(() => {});
  return Promise.race([loading, late]).finally(() => clearTimeout(timer));
}
const namespaceName = /^[a-z][a-z0-9.-]*$/;

// Loads every plugin in the plugins dir, opens the namespace its data lives
// in, builds its context, and registers its methods. The registry is what the
// agent's tools, cards and schedules all call.
export class Runtime {
  readonly events = new EventBus();
  readonly methods = new Map<string, RegisteredMethod>();
  readonly plugins = new Map<string, PluginDefinition>();
  /** How long a plugin's app.ts may take to import, top-level awaits and all, before it's left out. */
  static loadTimeoutMs = 10_000;
  /** Plugins whose app.ts failed to load, with why; calls to them answer it. */
  readonly failed = new Map<string, string>();
  /** Plugins a schedules-only Worker left out, each with its import once something calls it. */
  private unloaded = new Map<string, Promise<void> | null>();
  readonly crons: CronJob[] = [];
  private contexts = new Map<string, { ctx: Context; oldCtx: OldContext }>();
  private databases = new Map<string, Database>();
  /** Cached reads in each namespace share a database. */
  private answerCaches = new Map<string, AnswerCache>();
  /** Every kv, stream and bucket by tag, shared by the plugins that name it, with its schema's JSON. */
  private stores = new Map<string, { store: Store; schema: string }>();
  private invalidationListeners = new Set<InvalidationListener>();
  private noticeListeners = new Set<NoticeListener>();
  pluginsDir: string | null = null;

  private constructor(
    private dataDir: string,
    private root: string,
    private host?: HostCaller,
    private workflows?: WorkflowBridge,
  ) {}

  /** The outermost caller's folder while a call runs. */
  private callRoot = new AsyncLocalStorage<string>();
  /** The innermost method that says whether it uses the project, and the one it was given. */
  private callProject = new AsyncLocalStorage<ProjectScope>();
  /** A running stream's or cancelable call's signal, `ctx.signal` to the code it runs. */
  private callSignal = new AsyncLocalStorage<AbortSignal>();
  /** Who started the outermost call, `ctx.caller` to the code it runs. */
  private callCaller = new AsyncLocalStorage<Caller>();
  /** Whether the user answered an `approve` for this call or one it runs within, which a destructive MCP tool needs. */
  private callConfirmed = new AsyncLocalStorage<boolean>();
  /** The device whose tap started the outermost call, for the host to ask its questions there alone. */
  private callDevice = new AsyncLocalStorage<string>();
  /** Read through `ctx.plugins()` and written as each cron run starts and ends; this runtime's own, so other Workers aren't stirred. */
  private cronsTag = `crons.${crypto.randomUUID()}`;

  /**
   * `root` is where a call with no folder of its own runs; the working
   * directory when left out. Without `host`, `ctx.host` fails.
   */
  static async open(options: { dataDir: string; root?: string; host?: HostCaller; workflows?: WorkflowBridge }) {
    await mkdir(options.dataDir, { recursive: true });
    return new Runtime(options.dataDir, options.root ?? process.cwd(), options.host, options.workflows);
  }

  /** `only` names the plugins to import, for a Worker that runs schedules: their neighbours' code waits until one calls it. */
  async loadDir(pluginsDir: string, only: string[] | null = null) {
    this.pluginsDir = pluginsDir;
    const entries = await readdir(pluginsDir, { withFileTypes: true });
    for (const entry of entries) {
      if (!entry.isDirectory() || !pluginName.test(entry.name)) continue;
      // A folder with no app.ts has no code to load: pages or data only.
      if (!existsSync(join(pluginsDir, entry.name, "app.ts"))) continue;
      if (only && !only.includes(entry.name)) this.unloaded.set(entry.name, null);
      else await this.load(entry.name);
    }
  }

  /** One plugin failing to load leaves it out with its error; the rest still load. */
  private async load(name: string) {
    try {
      // Lines written while the module loads are the plugin's, with no run behind them.
      const module = await logContext.run({ plugin: name }, () =>
        withinLoadTime(import(join(this.pluginsDir!, name, "app.ts")), Runtime.loadTimeoutMs));
      if (!module.default) throw new Error("app.ts has no default export: end it with export default definePlugin({ … })");
      await this.add(name, module.default);
    } catch (error) {
      const message = toCallError(error).message;
      this.failed.set(name, message);
      record("error", [`${name} failed to load:`, error], { plugin: name });
    }
  }

  /** Imports a plugin `loadDir` left out, once however many calls wait on it. */
  private async loadCalled(name: string) {
    const work = this.unloaded.get(name) ?? this.load(name);
    this.unloaded.set(name, work);
    await work;
  }

  /** Adds a plugin whole or not at all: a throw partway takes back what it registered. */
  async add(name: string, plugin: PluginDefinition) {
    try {
      await this.install(name, plugin);
    } catch (error) {
      this.forget(name);
      throw error;
    }
  }

  /** Takes back a plugin's methods, context and its claim on stores; a store no plugin names any more closes. */
  private forget(name: string) {
    for (const [key, method] of this.methods) if (method.plugin === name) this.methods.delete(key);
    this.contexts.delete(name);
    for (const [tag, { store }] of this.stores) {
      if (!store.plugins.delete(name) || store.plugins.size) continue;
      store.close();
      this.stores.delete(tag);
    }
  }

  private async install(name: string, plugin: PluginDefinition) {
    if (!pluginName.test(name)) throw new Error(`plugin names are lowercase letters, digits and hyphens, starting with a letter: ${name}`);
    const collections: Context["collections"] = {};
    const buckets: Context["buckets"] = {};
    const kv: Context["kv"] = {};
    const streams: Context["streams"] = {};
    const declared = Object.entries(plugin.collections ?? {});
    const stores = [...declared.map(([n]) => n), ...[plugin.kv, plugin.streams, plugin.buckets].flatMap((group) => Object.keys(group ?? {}))];
    const old = isOld(plugin);
    if (!old) checkFields(name, plugin);
    const generated = new Set(old ? oldGenerate(name, plugin, stores) : generatedStores(name, plugin, stores));
    // Only data needs a file; plugins naming the same namespace share it on purpose.
    const hasCache = Object.values(plugin.methods ?? {}).some((method) => method.cache);
    const hasData = hasCache || stores.length > 0 || Object.keys(plugin.workflows ?? {}).length > 0;
    // Named by hand, so where data goes is never a folder name's accident.
    const namespace = plugin.namespace ?? "";
    if (hasData && !namespace) throw new Error(`plugin ${name} keeps data, so it needs a namespace: "<project>.${name}" for one project's, "${name}" to share it`);
    if (namespace && !namespaceName.test(namespace)) throw new Error(`a plugin's namespace is lowercase letters, digits, dots and hyphens, starting with a letter: ${namespace}`);
    const file = hasData ? await this.database(namespace) : null;
    for (const [collectionName, schema] of declared) {
      const collection = new Collection(file!, this.events, name, namespace, collectionName, schema);
      await collection.setup();
      collections[collectionName] = collection;
      if (generated.has(collectionName)) this.registerGenerated(name, collectionName, collectionMethods(collectionName, collection, schema));
    }
    const options: StoreOptions = {
      database: file!, events: this.events, namespace, dir: join(this.dataDir, namespace),
      announce: (tags) => this.notifyInvalidated(tags),
    };
    for (const [storeName, schema] of Object.entries(plugin.kv ?? {})) {
      const store = await this.store(name, "kv", storeName, schema, () => new Kv(options, storeName, schema));
      kv[storeName] = store;
      if (generated.has(storeName)) this.registerGenerated(name, storeName, kvMethods(storeName, store, schema));
    }
    for (const [storeName, definition] of Object.entries(plugin.streams ?? {})) {
      const { item, retain } = "item" in definition ? definition : { item: definition, retain: defaultRetain };
      const store = await this.store(name, "streams", storeName, item, () => new Stream(options, storeName, item, retain), retain);
      streams[storeName] = store;
      if (generated.has(storeName)) this.registerGenerated(name, storeName, streamMethods(storeName, store, item));
    }
    for (const [storeName, schema] of Object.entries(plugin.buckets ?? {})) {
      const store = await this.store(name, "buckets", storeName, schema, () => new Bucket(options, storeName, schema));
      buckets[storeName] = store;
      if (generated.has(storeName)) this.registerGenerated(name, storeName, bucketMethods(storeName, store, schema, () => this.givenFolder()));
    }

    const runtime = this;
    const access = (): HostAccess => ({ readOnly: currentAccess()?.readOnly ?? false, confirmed: runtime.callConfirmed.getStore() ?? false, device: runtime.callDevice.getStore() });
    const folder = () => runtime.callRoot.getStore() ?? runtime.root;
    // Called from a method that says whether it uses the project, the older form gets what that method was given.
    const callerFolder = () => runtime.givenFolder();
    const mcp = (project: () => string) => async (server: string, tool: string, input?: unknown) => {
      if (!runtime.host) throw new MethodError("INTERNAL", "ctx.mcp runs only under the RepoGo host.");
      const answer = await runtime.host(name, "mcp.call", {
        project: project(),
        server,
        tool,
        input: input ?? {},
        read: currentAccess()?.readOnly ?? false,
        confirmed: runtime.callConfirmed.getStore() ?? false,
      }, access()) as MCPAnswer;
      if (answer.error) throw mcpFailure(server, tool, answer.error);
      return answer.result ?? null;
    };
    const base = {
      plugin: name,
      get caller() { return runtime.callCaller.getStore() ?? "code"; },
      get signal() { return runtime.signal; },
      collections,
      buckets,
      kv,
      streams,
      call: async (method, input) => (await this.call(method.includes(".") ? method : `${name}.${method}`, input)).result,
      host: async (method, params) => {
        if (workflowScope.getStore()) assertWritable("host methods");
        if (!runtime.host) throw new MethodError("INTERNAL", "ctx.host runs only under the RepoGo host.");
        return runtime.host(name, method, params ?? {}, access());
      },
      plugins: () => {
        recordRead(this.cronsTag);
        return this.manifest().plugins;
      },
      notify: (notice) => {
        assertWritable("notifications");
        const sent = { ...notice, plugin: name, root: folder() };
        for (const listener of runtime.noticeListeners) listener(sent);
      },
      activity: async (activity) => {
        assertWritable("activities");
        if (!runtime.host) throw new MethodError("INTERNAL", "ctx.activity runs only under the RepoGo host.");
        await runtime.host(name, "activities.set", activityParams(activity, folder()), access());
      },
      ask: async (question) => {
        assertWritable("questions");
        if (!runtime.host) throw new MethodError("INTERNAL", "ctx.ask runs only under the RepoGo host.");
        return askAnswer(question, await runtime.host(name, "approvals.ask", {
          title: question.title,
          options: question.options,
          card: question.card,
          // The project the call is for; a cron or an HTTP call has none.
          path: runtime.callRoot.getStore(),
          timeout_ms: question.timeout === undefined ? undefined : parseDuration(question.timeout),
        }, access()) as HostAnswer);
      },
    } satisfies Omit<Context, "agent">;
    // One object serves every method, so what a method may use is checked as it's read.
    const used = (what: string) => {
      const scope = runtime.callProject.getStore();
      if (!scope?.use) throw undeclared(scope?.name ?? name, what);
      return scope;
    };
    const given = (what: string) => {
      const { name, path } = used(what);
      if (path === null) throw needsProject(`${name}'s ${what}`);
      return path;
    };
    const ctx: Context<"optional"> = Object.defineProperties(extended(base, {
      mcp: mcp(() => given("ctx.mcp")),
      agent: (prompt: string, options: AgentOptions) => runtime.agent(name, () => given("ctx.agent without a project"), prompt, options ?? {}),
    }), {
      // Not listed among its fields, so spreading ctx doesn't read them.
      project: { get: () => { const { path } = used("ctx.project"); return path === null ? null : { path }; } },
      root: { get: () => { throw new MethodError("INTERNAL", `ctx.root is ctx.project.path, in a method with project: "required" or "optional"`); } },
    }) as Context<"optional">;
    const oldCtx: OldContext = extended(base, {
      get root() { return callerFolder(); },
      mcp: mcp(callerFolder),
      agent: (prompt: string, options: AgentOptions) => runtime.agent(name, callerFolder, prompt, options ?? {}),
      ...oldCalls((question) => base.ask(question), (event, payload) => runtime.events.emit(`${name}.${event}`, payload)),
    });

    const cache = hasCache ? await this.answerCache(namespace, file!) : null;
    for (const [methodName, method] of Object.entries(plugin.methods ?? {})) {
      const fullName = `${name}.${methodName}`;
      const options = method.cache;
      const check = method.checked && method.output ? outputCheck(fullName, method.output, method.checked.strict, options && ((value) => new Unsaved(value))) : null;
      const answer = async (input: unknown) => {
        const result = await method.run(input, method.checked ? ctx : oldCtx);
        if (!check) return result;
        return method.stream && isAsyncIterable(result) ? checkedItems(result, check) : check(result);
      };
      // A saved answer is only as good as the check it passed, so a changed one starts over.
      const savedAs = options && check ? `${fullName}@${Bun.hash(JSON.stringify([schemaJSON(method.output!, "output"), method.checked, options.shared])).toString(36)}` : fullName;
      this.register({
        name: fullName,
        plugin: name,
        effect: method.effect,
        stream: method.stream,
        description: method.description,
        approve: method.approve,
        approveUpTo: method.approveUpTo,
        http: method.http,
        input: method.input,
        output: method.output,
        strictOutput: method.checked?.strict,
        cache: options,
        project: method.checked ? method.project ?? null : undefined,
        run: options && cache
          ? (input) => cache.read(cacheKey(savedAs, options.shared ? null : callerFolder(), input), options,
            (signal) => this.callSignal.run(AbortSignal.any([this.signal, signal]), () => answer(input)))
          : answer,
      });
    }

    this.contexts.set(name, { ctx, oldCtx });
    for (const [workflowName, definition] of Object.entries(plugin.workflows ?? {})) {
      if (!/^[a-z][a-zA-Z0-9_-]*$/.test(workflowName)) throw new Error(`Invalid workflow name ${workflowName}.`);
      for (const method of workflowMethods(name, namespace, workflowName, definition, definition.checked ? ctx : oldCtx, this.workflows, () => this.pluginsDir)) this.register(method);
    }

    if (!old) this.checkEvents(name, plugin);
    // Last, as nothing after it throws: a handler can't be taken back.
    for (const [event, handler] of Object.entries(plugin.on ?? {})) {
      this.events.on(`${name}.${event}`, (e) => logContext.run(this.logContextFor(name), () => old
        ? handler(e.payload, oldCtx)
        : this.callProject.run({ name: `${name}'s handler for ${event}`, use: null, path: null }, () => handler(e.payload, ctx))));
    }
    this.plugins.set(name, plugin);
  }

  async executeWorkflow(plugin: string, name: string, input: unknown, context: import("./workflow/runner").RunContext & { root: string; runId: string; caller: Caller }): Promise<unknown> {
    const definition = this.plugins.get(plugin)?.workflows?.[name];
    if (!definition) throw new MethodError("NOT_FOUND", `No workflow ${plugin}.${name}.`);
    const { ctx, oldCtx } = this.contexts.get(plugin)!;
    const project = definition.checked ? definition.project ?? null : undefined;
    return workflowScope.run(context.signal, () => this.callCaller.run(context.caller, () => this.callRoot.run(context.root, () => runWith(
      { plugin, method: `${plugin}.${name}`, caller: context.caller, callId: context.runId }, async () => {
        const result = await this.inProject(this.projectFor({ name: `${plugin}.${name}`, project }), () =>
          definition.run(definition.input.parse(input), workflowContext(definition.checked ? ctx : oldCtx, context)));
        if (definition.checked) return outputCheck(`${plugin}.${name}`, definition.output!, true)(result);
        return definition.output ? definition.output.parse(result) : result;
      },
    ))));
  }

  private get signal() {
    return this.callSignal.getStore() ?? attemptScope.getStore()?.signal ?? workflowScope.getStore() ?? never;
  }

  private lookup(name: string) {
    const method = this.methods.get(name);
    if (method) return method;
    const plugin = name.split(".")[0];
    const why = this.failed.get(plugin);
    if (why) throw new MethodError("INTERNAL", `The plugin ${plugin} failed to load: ${why}`);
    throw new MethodError("NOT_FOUND", `There is no method ${name}.`);
  }

  /** A card's automatic reads and every method they reach must be read-only. */
  async call(name: string, input: unknown = {}, options: { expect?: "read"; confirmed?: boolean; root?: string; caller?: Caller; chat?: string; device?: string; files?: UploadedFile[]; signal?: AbortSignal } = {}): Promise<CallResult> {
    // `ctx.signal` for this call and the calls it makes: aborted when the caller leaves.
    if (options.signal) {
      const { signal, ...rest } = options;
      return this.callSignal.run(signal, () => this.call(name, input, rest));
    }
    // The host's files become the input's, and stay trusted for the calls this one makes.
    if (options.files) {
      const { files, ...rest } = options;
      const fields = (input ?? {}) as Record<string, unknown>;
      if (Object.hasOwn(fields, "files")) throw new MethodError("VALIDATION", "files comes from the upload; leave it out of the input.");
      return callFiles.run(files, () => this.call(name, { ...fields, files }, rest));
    }
    if (options.root && options.root !== this.callRoot.getStore()) {
      const { root, ...rest } = options;
      return this.callRoot.run(root, () => this.call(name, input, rest));
    }
    if (options.caller && options.caller !== this.callCaller.getStore()) {
      const { caller, ...rest } = options;
      return this.callCaller.run(caller, () => this.call(name, input, rest));
    }
    if (options.device && options.device !== this.callDevice.getStore()) {
      const { device, ...rest } = options;
      return this.callDevice.run(device, () => this.call(name, input, rest));
    }
    const owner = name.split(".")[0]!;
    if (this.unloaded.has(owner)) await this.loadCalled(owner);
    const method = this.lookup(name);
    // Lines the method writes carry it, under the outermost call's id.
    const where = this.logContextFor(method.plugin, name, options.chat);
    if (!logContext.getStore()) return runWith(where, () => this.call(name, input, options));
    if (where !== logContext.getStore()) return logContext.run(where, () => this.call(name, input, options));
    if ((options.expect === "read" || currentAccess()?.readOnly) && method.effect !== "read") {
      throw new MethodError("FORBIDDEN", `${name} changes data, so it only runs when the user acts.`);
    }
    const { raw, parsed } = readInput(method.input, input);
    const scope = this.projectFor(method);
    // Asked after the input is read, so the question can name what it acts on.
    // No one is there to answer a workflow or a cron, however deep the call.
    if (method.approve && (options.confirmed === false || workflowScope.getStore() || this.callCaller.getStore() === "cron")) {
      throw new MethodError("CONFIRM", fillQuestion(method.approve, method.asksAbout?.(parsed) ?? parsed));
    }
    if (method.stream) return { result: await this.sample(method, parsed, raw, scope), reads: [], invalidates: [] };
    // A skipped question is not approval. Positional calls keep their implicit
    // confirmation only while the entire chain uses the positional form.
    const positional = !scope && !this.callProject.getStore();
    const confirmed = this.callConfirmed.getStore() || (!!method.approve && (positional || options.confirmed === true));
    // A read is read-only however it's called, and so is everything it calls.
    const run = await tracked(method.effect === "read", (tags) => this.notifyInvalidated(tags), () =>
      this.callConfirmed.run(confirmed, async () => {
        const result = await this.inProject(scope, () => method.run(parsed, raw));
        await this.events.emit(name, { input: parsed, result });
        return result;
      }));
    // Announced by the outermost call, and even when the method threw after writing.
    const invalidates = run.outermost ? [...run.access.writes] : [];
    if (invalidates.length > 0) this.notifyInvalidated(invalidates);
    if (!run.ok) {
      // An approve is a question, not a failure; anything else is the plugin's error to read later.
      if (!(run.error instanceof MethodError && run.error.code === "CONFIRM")) record("error", [run.error]);
      throw run.error;
    }
    return { result: run.value ?? null, reads: [...run.access.reads], invalidates };
  }

  /**
   * Runs a stream method, passing each item it yields to `onItem` until it
   * returns, throws or `signal` aborts. Bad input throws here, before it starts.
   */
  stream(name: string, input: unknown, options: { root?: string; caller?: Caller; signal: AbortSignal }, onItem: (item: unknown) => void): Promise<void> {
    const method = this.lookup(name);
    if (!method.stream) throw new MethodError("VALIDATION", `${name} is not a stream.`);
    const { raw, parsed } = readInput(method.input, input);
    const scope = this.projectFor(method, options.root);
    const run = () => this.runStream(method, parsed, raw, scope, options.signal, onItem);
    const rooted = () => options.root ? this.callRoot.run(options.root, run) : run();
    return options.caller ? this.callCaller.run(options.caller, rooted) : rooted();
  }

  private runStream(method: RegisteredMethod, parsed: unknown, raw: unknown, scope: ProjectScope | undefined, signal: AbortSignal, onItem: (item: unknown) => void) {
    const where = this.logContextFor(method.plugin, method.name);
    return this.callSignal.run(signal, () => runWith(where, async () => {
      if (signal.aborted) return;
      // Read-only like a query: a stream a card starts on its own may not write.
      const run = await tracked(true, (tags) => this.notifyInvalidated(tags), () => this.inProject(scope, async () => {
        const items = await method.run(parsed, raw);
        if (!isAsyncIterable(items)) throw new MethodError("INTERNAL", `${method.name} is a stream but returned no async iterable.`);
        for await (const item of items) {
          if (signal.aborted) break;
          onItem(item);
        }
      }));
      if (!run.ok && !signal.aborted) {
        record("error", [run.error]);
        throw run.error;
      }
    }));
  }

  /**
   * The project a method gets: its caller's, when it says it uses one. A method
   * that doesn't say passes none on, so what it calls works the same from a
   * schedule as from a chat.
   */
  private projectFor({ name, project }: Pick<RegisteredMethod, "name" | "project">, root = this.callRoot.getStore()): ProjectScope | undefined {
    if (project === undefined) return undefined;
    const outer = this.callProject.getStore();
    const path = project ? (outer ? outer.path : projectAt(root)) : null;
    if (project === "required" && path === null) throw needsProject(name);
    return { name, use: project, path };
  }

  private inProject<T>(scope: ProjectScope | undefined, run: () => T): T {
    return scope ? this.callProject.run(scope, run) : run();
  }

  /** The folder the caller has to give: home when it says it has none, as a bucket's `put` refuses. */
  private givenFolder() {
    const outer = this.callProject.getStore();
    return outer ? outer.path ?? homedir() : this.callRoot.getStore() ?? this.root;
  }

  /** A stream called once, by an agent or by code: what arrives within `sampleMs`, at most `sampleLimit` items. */
  private async sample(method: RegisteredMethod, parsed: unknown, raw: unknown, scope: ProjectScope | undefined) {
    const items: unknown[] = [];
    const stop = new AbortController();
    const signal = AbortSignal.any([this.signal, stop.signal]);
    if (signal.aborted) return { items, done: false };
    const timer = setTimeout(() => stop.abort(), sampleMs);
    try {
      const stopped = new Promise<void>((resolve) => signal.addEventListener("abort", () => resolve(), { once: true }));
      const ended = this.runStream(method, parsed, raw, scope, signal, (item) => {
        items.push(item);
        if (items.length >= sampleLimit) stop.abort();
      });
      await Promise.race([ended, stopped]);
      // Done is the stream ending on its own, not being cut off here.
      return { items, done: !signal.aborted };
    } finally {
      clearTimeout(timer);
      stop.abort();
    }
  }

  /** Notices plugins send, for the host to push to the phones. */
  onNotify(listener: NoticeListener) {
    this.noticeListeners.add(listener);
    return () => this.noticeListeners.delete(listener);
  }

  /** Tags written by any call, as they commit; cards refetch the queries that read them. */
  onInvalidate(listener: InvalidationListener) {
    this.invalidationListeners.add(listener);
    return () => this.invalidationListeners.delete(listener);
  }

  /**
   * Replaces the schedules with `entries`, the host's whole set for this folder,
   * and says how each went. One the host sent before keeps its timing and runs;
   * one left out is never started again, though a run already going finishes.
   */
  setCrons(entries: CronEntry[]): CronStatus[] {
    const kept = new Map(this.crons.map((job) => [job.signature, job]));
    const jobs: CronJob[] = [];
    const statuses: CronStatus[] = [];
    for (const entry of entries) {
      const timezone = entry.timezone ?? Intl.DateTimeFormat().resolvedOptions().timeZone;
      const signature = `${entry.plugin}.${entry.method} ${entry.schedule} ${timezone} ${entry.root ?? ""}`;
      try {
        const job = kept.get(signature) ?? this.cronJob(entry, timezone, signature);
        jobs.push(job);
        statuses.push({ ...cronState(job), plugin: job.plugin, error: null });
      } catch (error) {
        statuses.push({
          plugin: entry.plugin, method: `${entry.plugin}.${entry.method}`, schedule: entry.schedule, timezone, error: (error as Error).message,
          nextRunAt: null, lastRunAt: null, lastError: null, lastDurationMs: null, running: false, runs: 0,
        });
      }
    }
    this.crons.splice(0, this.crons.length, ...jobs);
    this.notifyInvalidated([this.cronsTag]);
    return statuses;
  }

  /** Checks an entry against what's loaded, so one that could never run says why. */
  private cronJob(entry: CronEntry, timezone: string, signature: string): CronJob {
    const why = this.failed.get(entry.plugin);
    if (why) throw new Error(`${entry.plugin} failed to load: ${why}`);
    if (!this.plugins.has(entry.plugin)) throw new Error(`${entry.plugin} isn't loaded here`);
    const name = `${entry.plugin}.${entry.method}`;
    const method = this.methods.get(name);
    if (!method || method.plugin !== entry.plugin) throw new Error(`${entry.method} isn't one of ${entry.plugin}'s methods`);
    if (method.stream) throw new Error(`${name} is a stream; a cron runs a read or a write`);
    if (method.approve) throw new Error(`${name} asks before it runs, so nothing may run it on a schedule`);
    if (!method.input.safeParse({}).success) throw new Error(`${name} needs input; a cron calls it with {}`);
    const parsed = parseSchedule(entry.schedule);
    try { checkTimezone(timezone); } catch { throw new Error(`"${timezone}" isn't a time zone`); }
    if (method.project === "required" && !projectAt(entry.root)) throw new Error(`${name} works on a project, so its line needs one: "project": "~/code/app"`);
    const nextRunAt = nextDue(parsed, Date.now(), timezone);
    if (nextRunAt === null) throw new Error(`"${entry.schedule}" is never due`);
    return {
      signature, plugin: entry.plugin, root: entry.root, method: name, schedule: entry.schedule, timezone, parsed,
      nextRunAt, lastRunAt: null, lastDurationMs: null, lastError: null, running: false, runs: 0,
    };
  }

  /**
   * Starts every cron due by `now` and returns the runs it started, for a test
   * to wait on. A due time that comes while the job still runs is skipped, as is
   * one missed by more than two minutes: nothing is caught up.
   */
  tickCrons(now = Date.now()): Promise<void>[] {
    const started: Promise<void>[] = [];
    for (const job of this.crons) {
      if (job.nextRunAt === null || job.nextRunAt > now) continue;
      const due = job.nextRunAt;
      job.nextRunAt = nextDue(job.parsed, now, job.timezone);
      // A time that comes while the job still runs, or that was slept through, is skipped.
      if (job.running || now - due > cronLateMs) continue;
      job.running = true;
      job.lastRunAt = now;
      const startedAt = Date.now();
      started.push(this.call(job.method, {}, { caller: "cron", root: job.root }).then(
        () => { job.lastError = null; },
        // The call recorded the error under the cron's run; the job keeps its message for `plugins`.
        (error) => { job.lastError = toCallError(error).message; },
      ).finally(() => {
        job.running = false;
        job.runs += 1;
        job.lastDurationMs = Date.now() - startedAt;
        this.notifyInvalidated([this.cronsTag]);
      }));
    }
    if (started.length) this.notifyInvalidated([this.cronsTag]);
    return started;
  }

  /**
   * The run a line is attributed to: the outermost call's id, caller and chat
   * stay through the calls it makes; the plugin and method are the code running.
   */
  private logContextFor(plugin: string, method?: string, chat?: string): LogContext {
    const outer = logContext.getStore();
    if (outer && outer.plugin === plugin && outer.method === method) return outer;
    return {
      plugin,
      method: method ?? outer?.method,
      caller: this.callCaller.getStore() ?? outer?.caller,
      callId: outer?.callId ?? crypto.randomUUID().slice(0, 8),
      chatId: chat ?? outer?.chatId,
    };
  }

  /** Starts a chat for the plugin and waits for the agent's answer. */
  private async agent(plugin: string, folder: () => string, prompt: string, options: AgentOptions): Promise<AgentReply> {
    assertWritable("agents");
    if (!this.host) throw new MethodError("INTERNAL", "ctx.agent runs only under the RepoGo host.");
    if (!options.agent) throw new MethodError("VALIDATION", "ctx.agent needs the agent to run: { agent: \"claude\" } or \"codex\".");
    const started = (await this.host(plugin, "chats.start", {
      cwd: options.project ?? folder(),
      agent: options.agent,
      title: options.title ?? "",
      turn: { prompt, config: options.permissionMode ? { permission_mode: options.permissionMode } : {}, attachments: [] },
    })) as StartedChat;
    const deadline = Date.now() + parseDuration(options.timeout ?? agentTimeoutMs);
    let chatId = "";
    for (;;) {
      const remaining = deadline - Date.now();
      if (remaining <= 0) {
        throw new MethodError("INTERNAL", `The agent didn't answer in time; its chat ${chatId || started.turn_id} is still running.`);
      }
      const waited = (await this.host(plugin, "chats.wait", { turn_id: started.turn_id, timeout_ms: Math.min(remaining, agentWaitMs) })) as WaitedTurn;
      chatId = waited.chat_id ?? chatId;
      if (waited.state === "queued" || waited.state === "running") continue;
      if (waited.state !== "done") throw new MethodError("INTERNAL", `The agent's turn ${waited.state}${waited.error ? `: ${waited.error}` : ""} (chat ${chatId}).`);
      return { chatId, text: waited.reply ?? "" };
    }
  }

  manifest(): Manifest {
    const plugins = [...this.plugins.entries()].map(([name, plugin]) => ({
      name,
      title: plugin.title ?? null,
      icon: plugin.icon ?? null,
      description: plugin.description ?? null,
      mcp: plugin.mcp ? { instructions: (typeof plugin.mcp === "object" ? plugin.mcp.instructions : null) ?? null } : null,
      methods: [...this.methods.values()]
        .filter((method) => method.plugin === name)
        .map((method) => ({
          name: method.name,
          effect: method.effect,
          stream: method.stream ?? false,
          description: method.description ?? null,
          approve: method.approve ?? null,
          approveUpTo: method.approve ? method.approveUpTo ?? "full-access" : null,
          http: method.http ?? null,
          inputSchema: schemaJSON(method.input, "input"),
          outputSchema: method.output ? schemaJSON(method.output, "output") : null,
          strictOutput: method.strictOutput ?? false,
          cache: method.cache ?? null,
          project: method.project ?? null,
        })),
      workflows: Object.entries(plugin.workflows ?? {}).map(([name, definition]) => ({ name, description: definition.description ?? null })),
      crons: this.crons.filter((job) => job.plugin === name).map(cronState),
      storage: {
        buckets: this.storesOf(name, "buckets").map((store) => ({ name: store.name, path: (store as Bucket<any>).path })),
        kv: this.storesOf(name, "kv").map((store) => ({ name: store.name })),
        streams: this.storesOf(name, "streams").map((store) => ({ name: store.name, path: (store as Stream<any>).path })),
      },
    }));
    const failed = [...this.failed].map(([name, error]) => ({ name, error }));
    return { plugins, failed };
  }

  /** The crons running now, to name in a warning when something has blocked the Worker. */
  get runningCrons() {
    return this.crons.filter((job) => job.running).map((job) => job.method);
  }

  /** Whether any plugin keeps kv, streams or buckets, which `tickStorage` looks after. */
  get hasStorage() {
    return this.stores.size > 0;
  }

  /**
   * Expires kv keys, trims streams and rescans buckets, each as often as it
   * needs; the Worker calls it every few seconds. One store failing doesn't stop the rest.
   */
  async tickStorage(now = Date.now()) {
    for (const { store } of this.stores.values()) {
      await store.tick(now).catch((error) => console.error(`[${store.kind}] ${store.name}:`, toCallError(error).message));
    }
  }

  close() {
    for (const { store } of this.stores.values()) store.close();
    for (const database of this.databases.values()) database.close();
  }

  private async database(namespace: string): Promise<Database> {
    let database = this.databases.get(namespace);
    if (database) return database;
    await mkdir(join(this.dataDir, namespace), { recursive: true });
    database = await Database.open(join(this.dataDir, namespace, "data.db"));
    this.databases.set(namespace, database);
    return database;
  }

  private async answerCache(namespace: string, database: Database) {
    let cache = this.answerCaches.get(namespace);
    if (cache) return cache;
    cache = new AnswerCache(database, namespace, (tags) => this.notifyInvalidated(tags));
    await cache.setup();
    this.answerCaches.set(namespace, cache);
    return cache;
  }

  // One store per tag, set up when the first plugin names it; a second plugin
  // naming it shares it, and must declare the same schema (and retention).
  private async store<T extends Store>(plugin: string, kind: StoreKind, name: string, schema: z.ZodType, make: () => T, extra?: unknown): Promise<T> {
    const signature = JSON.stringify([schemaJSON(schema, "output"), extra ?? null]);
    const made = make();
    const found = this.stores.get(made.tag);
    if (found && found.schema !== signature) {
      throw new Error(`${plugin}: ${kind} ${name} is declared by another plugin in this namespace with a different schema`);
    }
    const store = (found?.store ?? made) as T;
    if (!found) {
      await store.setup();
      this.stores.set(store.tag, { store, schema: signature });
    }
    store.plugins.add(plugin);
    return store;
  }

  private storesOf(plugin: string, kind: StoreKind) {
    return [...this.stores.values()].map(({ store }) => store).filter((store) => store.kind === kind && store.plugins.has(plugin));
  }

  private notifyInvalidated(tags: string[]) {
    for (const listener of this.invalidationListeners) listener(tags);
  }

  /** A handler for an event nothing sends would never run, so it fails the load. */
  private checkEvents(plugin: string, definition: PluginDefinition) {
    const prefix = `${plugin}.`;
    const events = new Set([...this.methods.values()].filter((method) => method.plugin === plugin && !method.stream).map((method) => method.name.slice(prefix.length)));
    const changes = (stores: object | undefined, names: string[]) => {
      for (const store of Object.keys(stores ?? {})) for (const change of names) events.add(`${store}.${change}`);
    };
    changes({ ...definition.collections, ...definition.kv }, ["created", "updated", "deleted"]);
    changes(definition.buckets, ["created", "changed", "metaChanged", "deleted"]);
    for (const event of Object.keys(definition.on ?? {})) {
      if (events.has(event)) continue;
      const own = event.startsWith(prefix) && events.has(event.slice(prefix.length)) ? `; leave out the plugin's name: "${event.slice(prefix.length)}"` : "";
      throw new Error(`plugin ${plugin} has a handler for "${event}", which nothing sends${own}`);
    }
  }

  private register(method: RegisteredMethod) {
    if (this.methods.has(method.name)) throw new Error(`${method.name} is defined twice; rename the method or the data`);
    // Generated and positional methods also need a question for destructive calls.
    if (method.effect === "destructive" && !method.approve) {
      throw new Error(`${method.name} is destructive, so it needs an approve question, such as { approve: "Delete {{id}}?" }`);
    }
    this.methods.set(method.name, method);
  }

  private registerGenerated(plugin: string, name: string, methods: Record<string, Generated>) {
    for (const [method, { run, ...spec }] of Object.entries(methods)) {
      this.register({
        name: `${plugin}.${name}.${method}`, plugin, ...spec,
        run: async (input, raw) => run(input, this.signal, raw),
      });
    }
  }
}

/** An approve question with `{{field}}` filled from the call's input: "Restart {{machine}}?". */
function fillQuestion(question: string, input: unknown) {
  const fields = (input ?? {}) as Record<string, unknown>;
  return question.replace(/\{\{\s*([A-Za-z0-9_]+)\s*\}\}/g, (_, field) => {
    const value = Object.hasOwn(fields, field) ? fields[field] : undefined;
    return value === undefined || value === null ? "" : String(value);
  });
}

function cronState(job: CronJob): ManifestCron {
  return {
    method: job.method, schedule: job.schedule, timezone: job.timezone,
    nextRunAt: job.nextRunAt, lastRunAt: job.lastRunAt, lastError: job.lastError, lastDurationMs: job.lastDurationMs,
    running: job.running, runs: job.runs,
  };
}

/** A tool's refusal as the plugin's caller reads it. */
function mcpFailure(server: string, tool: string, error: { code: string; message: string }) {
  switch (error.code) {
    case "NOT_READ_ONLY":
      return new MethodError("FORBIDDEN", `${server}.${tool} changes data, so it runs from a write, not a read.`);
    case "CONFIRM":
      return new MethodError("FORBIDDEN", `${server}.${tool} may destroy data, so it runs only from a method with an approve.`);
  }
  return new MethodError("INTERNAL", error.message);
}

/** `activities.set`'s params: the activity in the wire's snake_case, with the calling project. */
function activityParams(activity: Activity, project: string) {
  const { compactLabel, timer, ...rest } = activity;
  return {
    ...rest,
    compact_label: compactLabel,
    timer: timer && {
      kind: timer.kind,
      started_at: timer.kind === "elapsed" ? timer.startedAt : undefined,
      ends_at: timer.kind === "countdown" ? timer.endsAt : undefined,
    },
    project,
  };
}

function isAsyncIterable(value: unknown): value is AsyncIterable<unknown> {
  return typeof (value as AsyncIterable<unknown> | null)?.[Symbol.asyncIterator] === "function";
}

/** What `approvals.ask` answers: how the question ended, the option picked and the card's state. */
type HostAnswer = { decision: "allowed" | "denied" | "expired" | "cancelled" | "busy"; option?: string; state?: Record<string, string>; by?: string };

/** The host's answer as a plugin reads it: every way but a pick that isn't the way out is a cancel naming the way out. */
function askAnswer(question: Ask, answer: HostAnswer): AskAnswer {
  const by = answer.by ? { by: answer.by } : {};
  if (answer.decision === "allowed") return { option: answer.option ?? "", state: answer.state ?? {}, cancel: false, ...by };
  const wayOut = answer.option ?? question.options?.find(option => option.role === "cancel")?.id ?? (question.options ? "cancel" : "deny");
  return answer.decision === "denied" ? { option: wayOut, state: {}, cancel: true, ...by } : { option: wayOut, state: {}, cancel: true, reason: answer.decision };
}
