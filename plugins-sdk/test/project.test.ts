import { afterEach, beforeAll, afterAll, expect, test } from "bun:test";
import { mkdir, mkdtemp, rm, writeFile } from "node:fs/promises";
import { homedir, tmpdir } from "node:os";
import { join } from "node:path";
import { cached, definePlugin, method, stream, workflow, z, type Context, type PluginDefinition } from "../src";
import { testRuntime, type TestRuntime } from "../src/testing";

let app: TestRuntime | undefined;
let web = "";
let api = "";
beforeAll(async () => {
  web = await mkdtemp(join(tmpdir(), "repogo-web-"));
  api = await mkdtemp(join(tmpdir(), "repogo-api-"));
});
afterAll(async () => { for (const dir of [web, api]) await rm(dir, { recursive: true, force: true }); });
afterEach(async () => { await app?.close(); app = undefined; });

const asked: { method: string; params: any }[] = [];
const open = async (plugins: Record<string, PluginDefinition>) => {
  asked.length = 0;
  app = await testRuntime(plugins, {
    mcp: (call) => call.project,
    host: (method, params) => {
      asked.push({ method, params });
      return method === "chats.start" ? { turn_id: "t" } : { state: "done", chat_id: "c", reply: "ok" };
    },
  });
  return app;
};
const base = { description: "Say where", effect: "read" as const, inputSchema: z.object({}), outputSchema: z.any() };

test("a method gets its caller's project only when it says it uses one", async () => {
  await open({ where: definePlugin({ methods: {
    needs: method({ ...base, project: "required", execute: (_, ctx) => ctx.project.path }),
    may: method({ ...base, project: "optional", execute: (_, ctx) => ctx.project?.path ?? "none" }),
    never: method({ ...base, execute: (_, ctx) => (ctx as any).project }),
    old: method({ ...base, execute: (_, ctx) => (ctx as any).root }),
  } }) });
  expect(await app!.call("where.needs", {}, { project: web })).toBe(web);
  expect(await app!.call("where.may", {}, { project: web })).toBe(web);
  expect(await app!.call("where.may")).toBe("none");
  await expect(app!.call("where.needs")).rejects.toMatchObject({ code: "VALIDATION", message: expect.stringContaining("where.needs works on a project") });
  // Home is where a call without a project runs.
  await expect(app!.call("where.needs", {}, { project: homedir() })).rejects.toThrow("this call has none");
  await expect(app!.call("where.never", {}, { project: web })).rejects.toThrow('where.never uses ctx.project, so its definition needs project: "required"');
  await expect(app!.call("where.old", {}, { project: web })).rejects.toThrow("ctx.root is ctx.project.path");
  expect(app!.manifest().plugins[0]!.methods.map((m) => m.project)).toEqual(["required", "optional", null, null]);
});

test("ctx can be spread by a method that uses no project", async () => {
  await open({ where: definePlugin({ methods: { copy: method({ ...base, execute: (_, ctx) => Object.keys({ ...ctx }).includes("caller") }) } }) });
  expect(await app!.call("where.copy")).toBe(true);
});

test("ctx.mcp and ctx.agent run in the project, and need one", async () => {
  await open({ where: definePlugin({ methods: {
    tool: method({ ...base, project: "optional", execute: (_, ctx) => ctx.mcp("stripe", "read") }),
    undeclaredTool: method({ ...base, execute: (_, ctx) => (ctx as any).mcp("stripe", "read") }),
    chat: method({ ...base, effect: "write", project: "optional", execute: async (_, ctx) => (await ctx.agent("hi", { agent: "claude" })).text }),
    chatIn: method({ ...base, effect: "write", execute: async (_, ctx) => (await ctx.agent("hi", { agent: "claude", project: api })).text }),
    undeclaredChat: method({ ...base, effect: "write", execute: (_, ctx) => ctx.agent("hi", { agent: "claude" } as any) }),
  } }) });
  expect(await app!.call("where.tool", {}, { project: web })).toBe(web);
  await expect(app!.call("where.tool")).rejects.toThrow("this call has none");
  await expect(app!.call("where.undeclaredTool", {}, { project: web })).rejects.toThrow("uses ctx.mcp");
  expect(await app!.call("where.chat", {}, { project: web })).toBe("ok");
  expect(asked[0]!.params.cwd).toBe(web);
  await expect(app!.call("where.chat")).rejects.toThrow("this call has none");
  asked.length = 0;
  expect(await app!.call("where.chatIn", {}, { project: web })).toBe("ok");
  expect(asked[0]!.params.cwd).toBe(api);
  await expect(app!.call("where.undeclaredChat", {}, { project: web })).rejects.toThrow("uses ctx.agent without a project");
});

test("ctx.call passes the project on only from a method that uses it", async () => {
  const inner = method({ ...base, project: "required", execute: (_, ctx) => ctx.project.path });
  await open({
    inner: definePlugin({ methods: { get: inner } }),
    outer: definePlugin({ methods: {
      uses: method({ ...base, project: "optional", execute: (_, ctx) => ctx.call("inner.get") }),
      doesnt: method({ ...base, execute: (_, ctx) => ctx.call("inner.get") }),
      older: method(z.object({}), (_, ctx) => ctx.call("inner.get"), { effect: "read" }),
    } }),
  });
  expect(await app!.call("outer.uses", {}, { project: web })).toBe(web);
  expect(await app!.call("outer.older", {}, { project: web })).toBe(web);
  await expect(app!.call("outer.doesnt", {}, { project: web })).rejects.toThrow("inner.get works on a project");
});

test("a saved answer is every project's, or each project's own when the method uses it", async () => {
  let runs = 0;
  const saved = { ...base, cache: { fresh: "1m" as const } };
  await open({ count: definePlugin({ namespace: "count", methods: {
    all: method({ ...saved, execute: () => ++runs }),
    each: method({ ...saved, project: "optional", execute: () => ++runs }),
    one: method({ ...saved, project: "optional", cache: { fresh: "1m", shared: true }, execute: () => ++runs }),
    older: cached(z.object({}), () => ++runs, { fresh: "1m" }),
  } }) });
  const calls = async (name: string) => {
    const before = runs;
    for (const project of [web, api, web, undefined, undefined]) await app!.call(name, {}, { project });
    return runs - before;
  };
  expect(await calls("count.all")).toBe(1);
  expect(await calls("count.each")).toBe(3);
  expect(await calls("count.one")).toBe(1);
  expect(await calls("count.older")).toBe(3);
  expect(app!.manifest().plugins[0]!.methods.map((m) => m.cache!.shared)).toEqual([true, false, true, false]);
});

test("the older form gets only the project the method calling it was given", async () => {
  let runs = 0;
  await open({
    older: definePlugin({ namespace: "older", methods: {
      root: method(z.object({}), (_, ctx) => ctx.root, { effect: "read" }),
      tool: method(z.object({}), (_, ctx) => ctx.mcp("stripe", "read"), { effect: "read" }),
      saved: cached(z.object({}), (_, ctx) => { runs++; return ctx.root; }, { fresh: "1m" }),
    } }),
    outer: definePlugin({ namespace: "outer", methods: {
      all: method({ ...base, cache: { fresh: "1m" }, execute: (_, ctx) => Promise.all([ctx.call("older.root"), ctx.call("older.tool"), ctx.call("older.saved")]) }),
      each: method({ ...base, project: "optional", execute: (_, ctx) => Promise.all([ctx.call("older.root"), ctx.call("older.tool"), ctx.call("older.saved")]) }),
    } }),
  });
  for (const project of [web, api]) {
    expect(await app!.call("outer.all", {}, { project })).toEqual([homedir(), homedir(), homedir()]);
    expect(await app!.call("outer.each", {}, { project })).toEqual([project, project, project]);
    expect(await app!.call("older.root", {}, { project })).toBe(project);
  }
  expect(runs).toBe(3);
});

test("a cron can't reach a method that asks through another", async () => {
  let wiped = 0;
  await open({ data: definePlugin({ methods: {
    wipe: method({ ...base, effect: "destructive", approve: "Wipe it?", execute: () => ++wiped }),
    tidy: method({ ...base, effect: "write", execute: (_, ctx) => ctx.call("data.wipe") }),
  } }) });
  await expect(app!.call("data.tidy", {}, { caller: "cron" })).rejects.toMatchObject({ code: "CONFIRM" });
  expect(wiped).toBe(0);
  expect(await app!.call("data.tidy", {}, { caller: "card" })).toBe(1);
});

test("an answer that doesn't match its schema is given but not saved", async () => {
  const answers: unknown[] = ["bad", 2, "bad"];
  await open({ count: definePlugin({ namespace: "count", methods: {
    next: method({ ...base, outputSchema: z.number(), cache: { fresh: "1m" }, execute: () => answers.shift() as number }),
  } }) });
  expect(await app!.call("count.next")).toBe("bad");
  expect(await app!.call("count.next")).toBe(2);
  expect(await app!.call("count.next")).toBe(2);
});

test("a stream and a handler follow the same rule", async () => {
  const seen: unknown[] = [];
  await open({ live: definePlugin({
    methods: {
      where: stream({ description: "Where", inputSchema: z.object({}), outputSchema: z.string(), project: "required", execute: async function* (_, ctx) { yield ctx.project.path; } }),
      ping: method({ ...base, effect: "write", project: "required", execute: () => null }),
    },
    on: { ping: (_, ctx) => { try { (ctx as any).project; } catch (error) { seen.push((error as Error).message); } } },
  }) });
  expect(await app!.call("live.where", {}, { project: web })).toEqual({ items: [web], done: true });
  await expect(app!.call("live.where")).rejects.toThrow("live.where works on a project");
  await app!.call("live.ping", {}, { project: web });
  expect(seen).toEqual([expect.stringContaining("live's handler for ping uses ctx.project")]);
});

test("a notice says which project the call came from, declared or not", async () => {
  await open({ ping: definePlugin({ methods: { send: method({ ...base, effect: "write", outputSchema: z.null(), execute: (_, ctx) => ctx.notify({ title: "a", body: "b" }) }) } }) });
  await app!.call("ping.send", {}, { project: web });
  expect(app!.notices).toMatchObject([{ root: web }]);
});

test("a schedule for a method that needs a project says so until its line names one", async () => {
  await open({ tick: definePlugin({ methods: {
    needs: method({ ...base, project: "required", execute: () => null }),
    may: method({ ...base, project: "optional", execute: () => null }),
  } }) });
  const line = { plugin: "tick", schedule: "* * * * *" };
  const errors = app!.setCrons([{ ...line, method: "needs" }, { ...line, method: "needs", root: web }, { ...line, method: "may" }]).map((cron) => cron.error);
  expect(errors).toEqual([expect.stringContaining('its line needs one: "project"'), null, null]);
});

test("a bucket's put copies from the project only when its caller has one to give", async () => {
  await writeFile(join(web, "a.txt"), "hi");
  await mkdir(join(web, "sub"), { recursive: true });
  const from = join(web, "a.txt");
  const put = (ctx: Context) => ctx.call("files.docs.put", { from, name: "a.txt" });
  await open({ files: definePlugin({
    namespace: "files", buckets: { docs: z.object({}) }, generate: ["docs"],
    methods: {
      uses: method({ ...base, effect: "write", project: "required", execute: async (_, ctx) => { await put(ctx); return "copied"; } }),
      doesnt: method({ ...base, effect: "write", execute: (_, ctx) => put(ctx) }),
    },
  }) });
  await app!.call("files.docs.put", { from, name: "a.txt" }, { project: web });
  expect(await app!.call("files.uses", {}, { project: web })).toBe("copied");
  await expect(app!.call("files.doesnt", {}, { project: web })).rejects.toMatchObject({ code: "FORBIDDEN" });
});

test.each<[string, () => unknown, string]>([
  ["an unknown project", () => method({ ...base, project: true, execute: () => 1 } as any), '"required" or "optional"'],
  ["a required project over HTTP", () => method({ ...base, project: "required", http: { device: "open" }, execute: () => 1 }), "which an HTTP call never has"],
  ["shared without a project", () => method({ ...base, cache: { fresh: "1m", shared: true }, execute: () => 1 }), "drop shared"],
])("%s fails the load", (_, define, message) => { expect(define).toThrow(message); });

// Never called: `bun run typecheck` is what tests it.
test("types leave the project off a method that doesn't use it", () => {
  const check = () => {
    // @ts-expect-error not declared
    method({ ...base, execute: (_, ctx) => ctx.project });
    // @ts-expect-error not declared
    method({ ...base, execute: (_, ctx) => ctx.mcp("a", "b") });
    // @ts-expect-error no project to start the chat in
    method({ ...base, execute: (_, ctx) => ctx.agent("hi", { agent: "claude" }) });
    // @ts-expect-error may be null
    method({ ...base, project: "optional", execute: (_, ctx) => ctx.project.path });
    // @ts-expect-error not declared
    workflow({ description: "x", inputSchema: z.object({}), outputSchema: z.any(), execute: async (_, ctx) => ctx.project });
    const helper = (ctx: Context) => ctx.caller;
    method({ ...base, project: "required", execute: (_, ctx) => helper(ctx) });
    method({ ...base, project: "optional", execute: (_, ctx) => helper(ctx) });
    method(z.object({}), (_, ctx) => helper(ctx) + ctx.root);
  };
  expect(check).toBeFunction();
});

test("a missing project fails before asking to run a change", async () => {
  await open({ jobs: { methods: {
    build: method({ ...base, project: "required", effect: "write", approve: "Build?", execute: () => null }),
  } } });
  await expect(app!.call("jobs.build", {}, { confirmed: false })).rejects.toMatchObject({ code: "VALIDATION" });
});

test("skipping a nested approval does not manufacture confirmation for a tool", async () => {
  const write = { ...base, effect: "write" as const, project: "required" as const };
  app = await testRuntime({ jobs: { methods: {
    wrapper: method({ ...write, execute: (_, ctx) => ctx.call("change") }),
    approved: method({ ...write, approve: "Proceed?", execute: (_, ctx) => ctx.call("change") }),
    change: method({ ...write, approve: "Change?", execute: (_, ctx) => ctx.mcp("service", "change") }),
  } } }, { mcp: call => call.confirmed });
  expect(await app.call("jobs.wrapper", {}, { project: web, confirmed: false })).toBe(false);
  expect(await app.call("jobs.approved", {}, { project: web, confirmed: true })).toBe(true);
});

test("positional calls keep their implicit approval for MCP tools", async () => {
  app = await testRuntime({ jobs: { methods: {
    wrapper: method(z.object({}), (_, ctx) => ctx.call("change")),
    change: method(z.object({}), (_, ctx) => ctx.mcp("service", "change"), { approve: "Change?" }),
  } } }, { mcp: call => call.confirmed });
  expect(await app.call("jobs.wrapper", {}, { project: web })).toBe(true);
  expect(await app.call("jobs.change", {}, { project: web })).toBe(true);
});
