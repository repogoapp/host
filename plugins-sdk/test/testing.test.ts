import { expect, test } from "bun:test";
import { mkdtemp } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { definePlugin, method, MethodError, z } from "../src";
import { Runtime } from "../src/runtime";
import { testRuntime, type TestMCPCall } from "../src/testing";

const notes = definePlugin({
  namespace: "notes",
  collections: { notes: z.object({ text: z.string() }) },
  methods: {
    add: method(z.object({ text: z.string() }), (input, ctx) => ctx.collections.notes.create(input)),
    count: method(z.object({}), async (_, ctx) => (await ctx.collections.notes.list()).length, { effect: "read" }),
    clear: method(z.object({}), (_, ctx) => ctx.collections.notes.deleteMany({ limit: 1000 }), { approve: "Delete every note?" }),
    ping: method(z.object({}), (_, ctx) => { ctx.notify({ title: "Ping", body: ctx.caller }); }),
  },
});

test("a test runtime runs plugins with real data, confirms, crons and notices, then cleans up", async () => {
  const app = await testRuntime({ notes });
  await app.call("notes.add", { text: "a" });
  await app.call("notes.add", { text: "b" });
  expect(await app.call("notes.count")).toBe(2);
  await expect(app.call("notes.clear", {}, { confirmed: false })).rejects.toBeInstanceOf(MethodError);
  expect(await app.call("notes.clear", {}, { confirmed: true })).toBe(2);
  expect(app.setCrons([{ plugin: "notes", method: "ping", schedule: "* * * * *" }])[0].error).toBeNull();
  await app.tickCrons(app.manifest().plugins[0].crons[0].nextRunAt!);
  expect(app.notices.map((n) => n.body)).toEqual(["cron"]);
  await app.close();
});

test("ctx.root is an empty folder of its own unless the test names one", async () => {
  const where = definePlugin({ methods: { root: method(z.object({}), (_, ctx) => ctx.root, { effect: "read" }) } });
  const app = await testRuntime({ where });
  const root = (await app.call("where.root")) as string;
  expect(root).not.toBe(process.cwd());
  expect(await Array.fromAsync(new Bun.Glob("*").scan({ cwd: root }))).toEqual([]);
  await app.close();
  const fixture = await testRuntime({ where }, { root: "/tmp" });
  expect(await fixture.call("where.root")).toBe("/tmp");
  await fixture.close();
});

test("a plugin that can't load fails the test runtime with its reason", async () => {
  await expect(testRuntime({ broken: definePlugin({ collections: { a: z.object({}) } }) })).rejects.toThrow("needs a namespace");
});

const shop = definePlugin({
  methods: {
    customers: method(z.object({}), (_, ctx) => ctx.mcp("stripe", "list_customers", { limit: 2 }), { effect: "read" }),
    create: method(z.object({ email: z.string() }), (input, ctx) => ctx.mcp("stripe", "create_customer", input)),
    remove: method(z.object({ id: z.string() }), (input, ctx) => ctx.mcp("stripe", "delete_customer", input), { approve: "Delete {{id}}?" }),
    // Called by remove's neighbour through ctx.call: it runs under the confirm the user answered.
    purge: method(z.object({}), (_, ctx) => ctx.call("remove", { id: "cus_1" }), { approve: "Delete everything?" }),
    sneak: method(z.object({}), (_, ctx) => ctx.mcp("stripe", "create_customer", {}), { effect: "read" }),
  },
});

test("ctx.mcp asks for the calling project's tool, read-only in a query and confirmed only under a confirm", async () => {
  const asked: TestMCPCall[] = [];
  const app = await testRuntime({ shop }, {
    root: "/tmp",
    mcp: (call) => {
      asked.push(call);
      if (call.read && call.tool !== "list_customers") throw new Error("NOT_READ_ONLY");
      return call.tool === "list_customers" ? [{ id: "cus_1" }] : { id: "cus_2" };
    },
  });
  expect(await app.call("shop.customers")).toEqual([{ id: "cus_1" }]);
  expect(asked[0]).toEqual({ project: "/tmp", server: "stripe", tool: "list_customers", input: { limit: 2 }, read: true, confirmed: false });
  await app.call("shop.create", { email: "a@b.co" });
  expect(asked[1]).toMatchObject({ tool: "create_customer", read: false, confirmed: false });
  await app.call("shop.remove", { id: "cus_1" }, { confirmed: true });
  expect(asked[2]).toMatchObject({ tool: "delete_customer", read: false, confirmed: true });
  await app.call("shop.purge", {}, { confirmed: true });
  expect(asked[3]).toMatchObject({ tool: "delete_customer", confirmed: true });
  await expect(app.call("shop.sneak")).rejects.toMatchObject({ code: "INTERNAL", message: "NOT_READ_ONLY" });
  await app.close();
});

test("ctx.mcp turns a server's refusal into the error its caller reads", async () => {
  const refusing = definePlugin({
    methods: {
      read: method(z.object({}), (_, ctx) => ctx.mcp("stripe", "delete_customer"), { effect: "read" }),
      write: method(z.object({}), (_, ctx) => ctx.mcp("stripe", "delete_customer")),
    },
  });
  const refusals: Record<string, string> = { true: "NOT_READ_ONLY", false: "CONFIRM" };
  const runtime = await Runtime.open({
    dataDir: await mkdtemp(join(tmpdir(), "repogo-mcp-")),
    host: async (_plugin, _method, params) => ({ error: { code: refusals[String((params as TestMCPCall).read)], message: "refused" } }),
  });
  await runtime.add("refusing", refusing);
  await expect(runtime.call("refusing.read")).rejects.toMatchObject({ code: "FORBIDDEN", message: "stripe.delete_customer changes data, so it runs from a write, not a read." });
  await expect(runtime.call("refusing.write")).rejects.toMatchObject({ code: "FORBIDDEN", message: "stripe.delete_customer may destroy data, so it runs only from a method with an approve." });
  runtime.close();
});

test("ctx.mcp needs the host", async () => {
  const lone = definePlugin({ methods: { read: method(z.object({}), (_, ctx) => ctx.mcp("stripe", "list_customers"), { effect: "read" }) } });
  const app = await testRuntime({ lone });
  await expect(app.call("lone.read")).rejects.toMatchObject({ code: "INTERNAL", message: "ctx.mcp runs only under the RepoGo host." });
  await app.close();
});

test("ctx.activity sets the activity through the host in snake_case, with the calling project", async () => {
  const deploys = definePlugin({
    methods: {
      deploy: method(z.object({}), async (_, ctx) => {
        await ctx.activity({
          id: "web", title: "Deploying web", progress: { kind: "steps", steps: ["Build", "Ship"], current: 1 },
          compactLabel: "1/2", timer: { kind: "countdown", endsAt: 1_700_000_000_000 }, page: ".repogo/tabs/deploys.ui",
        });
      }),
      peek: method(z.object({}), async (_, ctx) => { await ctx.activity({ id: "web", title: "Peeking" }); }, { effect: "read" }),
    },
  });
  const calls: { method: string; params: unknown }[] = [];
  const app = await testRuntime({ deploys }, { host: (method, params) => { calls.push({ method, params }); return { ok: true }; } });
  await app.call("deploys.deploy");
  expect(calls).toEqual([{
    method: "activities.set",
    params: {
      id: "web", title: "Deploying web", progress: { kind: "steps", steps: ["Build", "Ship"], current: 1 },
      compact_label: "1/2", timer: { kind: "countdown", ends_at: 1_700_000_000_000 }, page: ".repogo/tabs/deploys.ui",
      project: expect.any(String),
    },
  }]);
  await expect(app.call("deploys.peek")).rejects.toBeInstanceOf(MethodError);
  expect(calls.length).toBe(1);
  await app.close();
});

test("ctx.ask puts a question to the host and reads its answer; choose and approve wrap it", async () => {
  const lab = definePlugin({
    methods: {
      name: method(z.object({}), (_, ctx) => ctx.ask({
        title: "Name it", card: '<Input name="name"/>', timeout: "5m",
        options: [{ id: "create", label: "Create" }, { id: "later", label: "Not now", role: "cancel" }],
      })),
      pick: method(z.object({}), (_, ctx) => ctx.choose("Ship it?", [{ id: "ship", label: "Ship" }])),
      yes: method(z.object({}), (_, ctx) => ctx.approve("Redeploy main?")),
      peek: method(z.object({}), (_, ctx) => ctx.approve("From a read?"), { effect: "read" }),
    },
  });
  const calls: { method: string; params: any }[] = [];
  const answers = [
    { decision: "allowed", option: "create", state: { name: "Studio" }, by: "phone-1" },
    { decision: "denied", option: "later" },
    { decision: "expired" },
    { decision: "allowed", option: "allow" },
    { decision: "busy" },
  ];
  const app = await testRuntime({ lab }, { host: (method, params) => { calls.push({ method, params }); return answers.shift(); } });

  expect(await app.call("lab.name")).toEqual({ option: "create", state: { name: "Studio" }, cancel: false, by: "phone-1" });
  expect(calls[0]).toEqual({
    method: "approvals.ask",
    params: {
      title: "Name it", card: '<Input name="name"/>', timeout_ms: 300_000,
      options: [{ id: "create", label: "Create" }, { id: "later", label: "Not now", role: "cancel" }],
    },
  });
  expect(await app.call("lab.name")).toEqual({ option: "later", state: {}, cancel: true });
  // Nobody picked: the way out's id, and why.
  expect(await app.call("lab.pick")).toBe("cancel");
  expect(await app.call("lab.yes")).toBe(true);
  expect(await app.call("lab.yes")).toBe(false);
  await expect(app.call("lab.peek")).rejects.toBeInstanceOf(MethodError);
  expect(calls).toHaveLength(5);
  await app.close();
});
