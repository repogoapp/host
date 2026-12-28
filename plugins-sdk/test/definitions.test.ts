import { afterEach, expect, test } from "bun:test";
import { mkdtemp, rm } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { definePlugin, method, stream, workflow, z, type PluginDefinition } from "../src";
import { Runtime } from "../src/runtime";
import { testRuntime, type TestRuntime } from "../src/testing";

let app: TestRuntime | undefined;
afterEach(async () => { await app?.close(); app = undefined; });
const open = async (plugin: PluginDefinition, name = "notes") => (app = await testRuntime({ [name]: plugin }));
const listed = (name: string) => app!.manifest().plugins[0]!.methods.find((method) => method.name === name);

const none = z.object({});
const base = { description: "Say hello", inputSchema: none, outputSchema: z.string(), execute: () => "hello" };
const Note = z.object({ text: z.string(), done: z.boolean().default(false) });

test("a method answers exactly what its outputSchema says, and lists it", async () => {
  await open(definePlugin({ methods: {
    get: method({
      ...base, effect: "read", outputSchema: z.object({ id: z.string(), open: z.boolean().default(true) }),
      execute: () => { const note = { id: "a", secret: "x" }; return note; },
    }),
  } }));
  expect(await app!.call("notes.get")).toEqual({ id: "a", open: true });
  expect(listed("notes.get")!.outputSchema).toMatchObject({ type: "object", required: ["id", "open"] });
});

test("a result that doesn't match is answered with one warning, or is an error with strictOutput", async () => {
  const wrong = { ...base, effect: "read" as const, outputSchema: z.array(z.object({ id: z.string() })), execute: () => [{ id: 7 }] as any };
  await open(definePlugin({ methods: { loose: method(wrong), strict: method({ ...wrong, strictOutput: true }) } }));

  expect(await app!.call("notes.loose")).toEqual([{ id: 7 }]);
  await app!.call("notes.loose");
  const warnings = app!.logs.filter((line) => line.level === "warn");
  expect(warnings).toHaveLength(1);
  expect(warnings[0]!.text).toContain("notes.loose ran, but its result doesn't match its outputSchema: /0/id expected string, received number");

  await expect(app!.call("notes.strict")).rejects.toMatchObject({ code: "INTERNAL", fieldErrors: { "/0/id": "expected string, received number" } });
});

test("a mismatch counts the issues past the fifth and never says the values", async () => {
  await open(definePlugin({ methods: {
    many: method({ ...base, effect: "write", strictOutput: true, outputSchema: z.array(z.number()), execute: () => Array(7).fill("sk_live") as any }),
  } }));
  const error = (await app!.call("notes.many").catch((error: unknown) => error)) as Error;
  expect(error.message).toEndWith("/4 expected number, received string, and 2 more");
  expect(error.message).not.toContain("sk_live");
});

test("a check of the plugin's own can't put the value in the error", async () => {
  const key = z.string().refine(() => false, { error: (issue) => `bad key ${issue.input}` });
  await open(definePlugin({ methods: { leak: method({ ...base, effect: "read", strictOutput: true, outputSchema: z.object({ key }), execute: () => ({ key: "sk_live" }) }) } }));
  await expect(app!.call("notes.leak")).rejects.toMatchObject({ message: expect.not.stringContaining("sk_live"), fieldErrors: { "/key": "doesn't pass its check" } });
});

test("a stream's items are checked one by one", async () => {
  const items = async function* () { yield { id: "a", extra: 1 }; yield { id: 2 } as any; yield { id: "c" }; };
  const live = { ...base, outputSchema: z.object({ id: z.string() }), execute: items };
  await open(definePlugin({ methods: { loose: stream(live), strict: stream({ ...live, strictOutput: true }) } }));
  expect(await app!.call("notes.loose")).toEqual({ items: [{ id: "a" }, { id: 2 }, { id: "c" }], done: true });
  await expect(app!.call("notes.strict")).rejects.toThrow("/id expected string, received number");
  expect(listed("notes.loose")!.outputSchema).toMatchObject({ properties: { id: { type: "string" } } });
});

test("a cached read saves the checked answer, and a strict mismatch isn't saved", async () => {
  let fetches = 0;
  const saved = { ...base, effect: "read" as const, cache: { fresh: "1m" as const }, outputSchema: z.object({ n: z.number() }) };
  await open(definePlugin({ namespace: "notes", methods: {
    good: method({ ...saved, execute: () => { const answer = { n: ++fetches, extra: true }; return answer; } }),
    bad: method({ ...saved, strictOutput: true, execute: () => ({ n: String(++fetches) }) as any }),
  } }));
  expect(listed("notes.good")).toMatchObject({ strictOutput: false, cache: { fresh: 60_000, timeout: 60_000, shared: true } });
  expect(listed("notes.bad")!.strictOutput).toBe(true);
  expect(await app!.call("notes.good")).toEqual({ n: 1 });
  expect(await app!.call("notes.good")).toEqual({ n: 1 });
  await expect(app!.call("notes.bad")).rejects.toThrow("/n expected number");
  await expect(app!.call("notes.bad")).rejects.toThrow("/n expected number");
  expect(fetches).toBe(3);
});

test("an answer saved with a warning isn't answered once strictOutput is on", async () => {
  const dataDir = await mkdtemp(join(tmpdir(), "repogo-strict-"));
  const get = async (strictOutput: boolean) => {
    const runtime = await Runtime.open({ dataDir, root: dataDir });
    try {
      await runtime.add("notes", definePlugin({ namespace: "notes", methods: {
        get: method({ ...base, effect: "read", cache: { fresh: "1m" }, strictOutput, execute: () => 7 as any }),
      } }));
      return (await runtime.call("notes.get", {})).result;
    } finally { runtime.close(); }
  };
  try {
    expect(await get(false)).toBe(7);
    await expect(get(true)).rejects.toThrow("expected string, received number");
  } finally { await rm(dataDir, { recursive: true, force: true }); }
});

test("http's open is the host's none", async () => {
  await open(definePlugin({ methods: { ping: method({ ...base, effect: "read", http: { device: "open", public: "key" } }) } }));
  expect(listed("notes.ping")!.http).toEqual({ device: "none", public: "key" });
});

test("only the stores generate names get methods", async () => {
  await open(definePlugin({
    namespace: "notes", collections: { notes: Note }, kv: { state: z.string() }, generate: ["notes"],
    methods: { hello: method({ ...base, effect: "read" }) },
  }));
  const names = app!.manifest().plugins[0]!.methods.map((method) => method.name);
  expect(names).toEqual(["notes.notes.list", "notes.notes.get", "notes.notes.create", "notes.notes.update", "notes.notes.delete", "notes.hello"]);
});

test("a handler runs for its store's change", async () => {
  const heard: string[] = [];
  await open(definePlugin({
    namespace: "notes", collections: { notes: Note }, generate: ["notes"],
    on: { "notes.created": (note) => { heard.push(note.text); } },
  }));
  await app!.call("notes.notes.create", { text: "hi" });
  expect(heard).toEqual(["hi"]);
});

test("every generated method says what it answers", async () => {
  await open(definePlugin({
    namespace: "notes", collections: { a: Note }, kv: { b: z.string() }, streams: { c: z.string() }, buckets: { d: z.object({}) },
    generate: ["a", "b", "c", "d"],
    workflows: { e: workflow({ ...base, outputSchema: z.object({ count: z.number() }), execute: () => ({ count: 1 }) }) },
  }));
  const methods = app!.manifest().plugins[0]!.methods;
  expect(methods.filter((method) => !method.outputSchema)).toEqual([]);
  expect(methods).toHaveLength(5 + 4 + 6 + 7 + 7);
  expect(JSON.stringify(listed("notes.e.get")!.outputSchema)).toContain('"count"');
});

test("a workflow's question is about its input, and restarting asks too", async () => {
  await open(definePlugin({ namespace: "notes", workflows: {
    ship: workflow({ ...base, inputSchema: z.object({ version: z.string() }), approve: "Ship {{version}}?" }),
  } }));
  await expect(app!.call("notes.ship.start", { input: { version: "1.2" } }, { confirmed: false })).rejects.toThrow("Ship 1.2?");
  const id = crypto.randomUUID();
  await expect(app!.call("notes.ship.restart", { id }, { confirmed: false })).rejects.toThrow("Start this run over from the beginning?");
});

test.each<[string, () => unknown, string]>([
  ["no description", () => method({ ...base, effect: "read", description: " " }), "a method with no description needs a description"],
  ["no effect", () => method({ ...base } as any), 'the method "Say hello" needs an effect'],
  ["no outputSchema", () => method({ ...base, effect: "read", outputSchema: undefined } as any), "needs an outputSchema"],
  ["no execute", () => method({ ...base, effect: "read", execute: undefined } as any), "needs an execute function"],
  ["an input that isn't an object", () => method({ ...base, effect: "read", inputSchema: z.string() } as any), "takes its input as an object"],
  ["an input that isn't always an object", () => method({ ...base, effect: "read", inputSchema: z.union([none, z.string()]) } as any), "takes its input as an object"],
  ["an output JSON can't say", () => method({ ...base, effect: "read", outputSchema: z.date(), execute: () => new Date() }), "answers JSON"],
  ["an unknown option", () => method({ ...base, effect: "read", approveUpTo: "full-access" } as any), "has no option approveUpTo"],
  ["a destructive method that doesn't ask", () => method({ ...base, effect: "destructive" } as any), "needs an approve question"],
  ["a read that asks", () => method({ ...base, effect: "read", approve: "Sure?" } as any), "can't have an approve"],
  ["a cached write", () => method({ ...base, effect: "write", cache: { fresh: "1m" } } as any), "can't have a cache"],
  ["a strictOutput that isn't a boolean", () => method({ ...base, effect: "read", strictOutput: "false" } as any), "sets strictOutput to true or false"],
  ["a shared that isn't a boolean", () => method({ ...base, effect: "read", project: "optional", cache: { fresh: "1m", shared: "false" } } as any), "shared to true or false"],
  ["http on a method that asks", () => method({ ...base, effect: "write", approve: "Sure?", http: { public: "key" } } as any), "drop approve or http"],
  ["http with no address", () => method({ ...base, effect: "read", http: {} }), "names its HTTP addresses"],
  ["http's old none", () => method({ ...base, effect: "read", http: { public: "none" } } as any), '"key" or "open"'],
  ["an effect on a stream", () => stream({ ...base, effect: "read" } as any), "has no option effect"],
  ["a workflow's blank approve", () => workflow({ ...base, approve: " " }), "has an empty approve"],
  ["strictOutput on a workflow", () => workflow({ ...base, strictOutput: true } as any), "has no option strictOutput"],
])("%s fails the load", (_, define, message) => {
  expect(define).toThrow(message);
});

test("an input may be one of several objects, or two joined", () => {
  const id = z.object({ id: z.string() });
  for (const inputSchema of [z.union([id, none]), z.discriminatedUnion("by", [z.object({ by: z.literal("a") }), z.object({ by: z.literal("b") })]), z.intersection(id, none)]) {
    expect(() => method({ ...base, effect: "read", inputSchema })).not.toThrow();
  }
});

test("a workflow in the older form asks before a restart too", async () => {
  await open(definePlugin({ namespace: "notes", workflows: { ship: workflow(none, () => "hello", { approve: "Ship?" }) } }));
  await expect(app!.call("notes.ship.start", { input: {} }, { confirmed: false })).rejects.toMatchObject({ code: "CONFIRM" });
  await expect(app!.call("notes.ship.restart", { id: crypto.randomUUID() }, { confirmed: false })).rejects.toMatchObject({ code: "CONFIRM" });
});

test("a plugin with stores and no generate, a field it doesn't have or a handler nothing calls fails to load", async () => {
  const hello = { hello: method({ ...base, effect: "read" }) };
  const stores = { namespace: "notes", collections: { notes: Note } };
  await expect(open({ ...stores, methods: hello })).rejects.toThrow('generate: ["notes"], or [] for none');
  await expect(open({ ...stores, generate: ["note"] })).rejects.toThrow("lists note in generate");
  await expect(open({ ...stores, generate: [], private: ["notes"] })).rejects.toThrow("has no field private");
  await expect(open({ ...stores, generate: [], on: { "notes.notes.created": () => {} } })).rejects.toThrow(`leave out the plugin's name: "notes.created"`);
});

// Never called: `bun run typecheck` is what tests it.
test("types refuse what the load would", () => {
  const check = () => {
    // @ts-expect-error the result isn't the outputSchema's
    method({ ...base, effect: "read", execute: () => 1 });
    // @ts-expect-error destructive needs an approve
    method({ ...base, effect: "destructive" });
    // @ts-expect-error a read can't ask
    method({ ...base, effect: "read", approve: "Sure?" });
    method({ ...base, effect: "write", outputSchema: z.null(), execute: () => {} });
    // @ts-expect-error nothing isn't a string
    method({ ...base, effect: "write", execute: () => {} });
    // @ts-expect-error the items aren't the outputSchema's
    stream({ ...base, execute: async function* () { yield 1; } });
    workflow({ ...base, execute: async (_, ctx) => {
      // @ts-expect-error a change isn't tried again
      await ctx.step({ name: "save", effect: "write", attempts: 3, execute: () => null });
      return ctx.step({ name: "read", effect: "read", attempts: 3, execute: () => "ok" });
    } });
  };
  expect(check).toBeFunction();
});

test("a cache's times reach the host as whole milliseconds", async () => {
  await open(definePlugin({ namespace: "notes", methods: { hello: method({ ...base, effect: "read", cache: { fresh: "1.001s", timeout: 1500.5 } }) } }));
  expect(listed("notes.hello")!.cache).toMatchObject({ fresh: 1001, timeout: 1501 });
});

test("a built-in output check with a custom message cannot reveal the value", async () => {
  const outputSchema = z.string().min(10, { error: issue => String(issue.input) });
  await open({ methods: { leak: method({ ...base, effect: "read", outputSchema }) } });
  await app!.call("notes.leak");
  expect(app!.logs[0]!.text).not.toContain("/ hello");
});

test("a read changed from shared to per project has no saved answer for a call without one", async () => {
  const dataDir = await mkdtemp(join(tmpdir(), "repogo-cache-"));
  const get = async (shared: boolean) => {
    const runtime = await Runtime.open({ dataDir });
    try {
      await runtime.add("notes", { namespace: "notes", methods: {
        get: method({ ...base, effect: "read", project: "optional", cache: { fresh: "1m", shared },
          execute: (_, ctx) => ctx.project?.path ?? "none" }),
      } });
      return (await runtime.call("notes.get", {}, { root: shared ? dataDir : undefined })).result;
    } finally { runtime.close(); }
  };
  try {
    expect(await get(true)).toBe(dataDir);
    expect(await get(false)).toBe("none");
  } finally { await rm(dataDir, { recursive: true, force: true }); }
});

test("a cache timeout aborts the fetch signal", async () => {
  let signal: AbortSignal | undefined;
  await open({ namespace: "notes", methods: {
    stalled: method({ ...base, effect: "read", cache: { fresh: "1m", timeout: 5 },
      execute: (_, ctx) => { signal = ctx.signal; return new Promise<string>(() => {}); } }),
  } });
  await expect(app!.call("notes.stalled")).rejects.toMatchObject({ code: "INTERNAL" });
  expect(signal!.aborted).toBe(true);
});

test("mistyped cache options fail the load", () => {
  expect(() => method({ ...base, effect: "read", cache: { fresh: "5m", timout: "1m" } } as any)).toThrow("timout");
});
