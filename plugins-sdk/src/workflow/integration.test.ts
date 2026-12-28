import { Database } from "bun:sqlite";
import { afterEach, expect, test } from "bun:test";
import { chmod, mkdir, mkdtemp, readFile, rm, writeFile } from "node:fs/promises";
import { tmpdir } from "node:os";
import { join } from "node:path";
import { fileURLToPath } from "node:url";
import "../self";
import { Runtime } from "../runtime";
import { WorkflowService } from "./service";
import { WorkflowGateway } from "./gateway";
import { RunJournal } from "./journal";
import { stepPolicy } from "./policy";
import { testWorkflowRuntime } from "./testing";
import type { RunSummary, WorkflowCallbacks } from "./contracts";

const roots: string[] = [];
const closing: (() => Promise<void>)[] = [];
afterEach(async () => { for (const close of closing.splice(0).reverse()) await close(); for (const root of roots.splice(0)) await rm(root, { recursive: true, force: true }); });
const callbacks: WorkflowCallbacks = { host: async () => { throw new Error("No live host in this fixture"); }, invalidate: () => {}, notify: () => {}, logs: () => {} };
async function fixture(version = "A") {
  const root = await mkdtemp(join(tmpdir(), "repogo-workflow-integration-")); roots.push(root);
  const dir = join(root, ".repogo", "plugins");
  await mkdir(join(dir, "reports"), { recursive: true });
  await mkdir(join(dir, "sibling"), { recursive: true });
  await writeFile(join(dir, "reports", "version.ts"), `export const version = ${JSON.stringify(version)};`);
  await writeFile(join(dir, "reports", "app.ts"), `import { definePlugin, workflow, z } from "@repogo/plugins";
import { version } from "./version";
export default definePlugin({ namespace: "fixture.reports", workflows: {
  report: workflow(z.object({ name: z.string() }), async ({ name }, ctx) => {
    const old = await ctx.step.run("saved", () => version);
    const value = await ctx.step.run("read", async ({ attempt }) => {
      if (attempt === 1) throw new Error("retry once");
      return await ctx.call("sibling.version");
    }, { kind: "query", attempts: 2, backoff: { initial: "0.05s", max: "0.05s" } });
    return { name, version: old, sibling: value };
  }),
} });`);
  await writeFile(join(dir, "sibling", "app.ts"), `import { definePlugin, method, z } from "@repogo/plugins";
export default definePlugin({ methods: { version: method(z.object({}), () => ${JSON.stringify(version)}, { effect: "read" }) } });`);
  return { root, dir, dataDir: join(root, "data") };
}
async function open(f: Awaited<ReturnType<typeof fixture>>) {
  const service = await WorkflowService.open(f.dataDir, callbacks);
  const runtime = await Runtime.open({ dataDir: f.dataDir, root: f.root, workflows: request => service.request(request) });
  await runtime.loadDir(f.dir);
  closing.push(async () => { runtime.close(); await service.close(); });
  return { service, runtime };
}
function until(service: WorkflowService, id: string, predicate: (summary: RunSummary) => boolean) {
  return new Promise<RunSummary>((resolve, reject) => {
    const timer = setTimeout(() => { remove(); reject(new Error(`Workflow ${id} did not reach expected state.`)); }, 5000);
    const remove = service.observe(summary => { if (summary.id === id && predicate(summary)) { remove(); clearTimeout(timer); resolve(summary); } });
  });
}

// A run executes the current code: recorded steps keep their results, later ones see the edit.
test("an edit mid-run continues on the new code where the recorded steps still match", async () => {
  const f = await fixture();
  const { service, runtime } = await open(f);
  const start = (await runtime.call("reports.report.start", { input: { name: "first" }, key: "first" })).result as RunSummary;
  const waiting = until(service, start.id, summary => summary.status === "waiting");
  await service.tick();
  await waiting;
  await writeFile(join(f.dir, "reports", "version.ts"), 'export const version = "B";');
  await writeFile(join(f.dir, "sibling", "app.ts"), 'import { definePlugin, method, z } from "@repogo/plugins"; export default definePlugin({ methods: { version: method(z.object({}), () => "B", { effect: "read" }) } });');
  const completed = until(service, start.id, summary => summary.status === "completed");
  service.start();
  await completed;
  const old = (await runtime.call("reports.report.get", { id: start.id })).result as any;
  expect(old.result).toEqual({ name: "first", version: "A", sibling: "B" });
  expect((await runtime.call("reports.report.start", { input: { name: "first" }, key: "first" })).result).toMatchObject({ id: start.id });
  await expect(runtime.call("reports.report.start", { input: { name: "different" }, key: "first" })).rejects.toThrow("different input");
  const next = (await runtime.call("reports.report.start", { input: { name: "second" } })).result as RunSummary;
  const finished = until(service, next.id, summary => summary.status === "completed");
  await finished;
  expect(((await runtime.call("reports.report.get", { id: next.id })).result as any).result).toEqual({ name: "second", version: "B", sibling: "B" });
}, 15000);

test("a workflow written as one object saves its steps' effects, and fails on a result its outputSchema doesn't take", async () => {
  const f = await fixture();
  await writeFile(join(f.dir, "reports", "app.ts"), `import { definePlugin, workflow, z } from "@repogo/plugins";
const report = { description: "Report", inputSchema: z.object({}), outputSchema: z.object({ total: z.number() }) };
export default definePlugin({ namespace: "fixture.reports", workflows: {
  good: workflow({ ...report, execute: async (_, ctx) => {
    const total = await ctx.step({ name: "count", effect: "read", execute: () => 2 });
    await ctx.step({ name: "save", effect: "write", execute: () => null });
    return { total, extra: true } as { total: number };
  } }),
  bad: workflow({ ...report, execute: () => ({ total: "2" }) as any }),
  root: workflow({ ...report, project: "optional", execute: (_, ctx) => (ctx as any).root }),
} });`);
  const { service, runtime } = await open(f);
  service.start();
  const run = async (name: string) => {
    const { id } = (await runtime.call(`reports.${name}.start`, { input: {} })).result as RunSummary;
    const get = async () => (await runtime.call(`reports.${name}.get`, { id })).result as any;
    const ended = until(service, id, summary => ["completed", "failed"].includes(summary.status));
    const now = await get();
    return ["completed", "failed"].includes(now.status) ? now : (await ended, get());
  };
  expect(await run("good")).toMatchObject({ status: "completed", result: { total: 2 }, steps: [{ status: "completed" }, { status: "completed" }] });
  const saved = await Promise.all([...new Bun.Glob("**/*.jsonl").scanSync(f.dataDir)].map(path => readFile(join(f.dataDir, path), "utf8")));
  expect(saved.join("")).toContain('"kind":"query"');
  expect(saved.join("")).toContain('"kind":"mutation"');
  expect(await run("bad")).toMatchObject({ status: "failed", error: { message: expect.stringContaining("doesn't match its outputSchema: /total expected number") } });
  expect(await run("root")).toMatchObject({ status: "failed", error: { message: expect.stringContaining("ctx.root is ctx.project.path") } });
}, 15000);

test("a service restart resumes a waiting run", async () => {
  const f = await fixture();
  let service = await WorkflowService.open(f.dataDir, callbacks);
  const runtime = await Runtime.open({ dataDir: f.dataDir, root: f.root, workflows: request => service.request(request) });
  await runtime.loadDir(f.dir);
  const start = (await runtime.call("reports.report.start", { input: { name: "restart" } })).result as RunSummary;
  const waiting = until(service, start.id, summary => summary.status === "waiting");
  await service.tick(); await waiting;
  await service.close();
  service = await WorkflowService.open(f.dataDir, callbacks);
  closing.push(async () => { runtime.close(); await service.close(); });
  const completed = until(service, start.id, summary => summary.status === "completed");
  service.start(); await completed;
  const result = await service.request({ operation: "get", dir: f.dir, root: f.root, plugin: "reports", namespace: "fixture.reports", workflow: "report", perProject: true, input: { id: start.id } }) as any;
  expect(result.result).toEqual({ name: "restart", version: "A", sibling: "A" });
}, 15000);

const target = (f: Awaited<ReturnType<typeof fixture>>, id: string) => ({ dir: f.dir, root: f.root, plugin: "reports", namespace: "fixture.reports", workflow: "report", perProject: true, input: { id } });

test("catalog loss recovers completed runs from their journals", async () => {
  const f = await fixture();
  const original = await open(f);
  const start = (await original.runtime.call("reports.report.start", { input: { name: "recovered" } })).result as RunSummary;
  const complete = until(original.service, start.id, s => s.status === "completed");
  original.service.start(); await complete; await original.service.close();
  for (const suffix of ["", "-wal", "-shm"]) await rm(join(f.dataDir, ".workflows", `catalog.db${suffix}`), { force: true });
  const service = await WorkflowService.open(f.dataDir, callbacks); closing.push(() => service.close());
  const result = await service.request({ ...target(f, start.id), operation: "get" }) as any;
  expect(result.status).toBe("completed");
  expect(result.result).toEqual({ name: "recovered", version: "A", sibling: "A" });
  await service.tick();
  expect((await service.request({ ...target(f, start.id), operation: "get" }) as any).status).toBe("completed");
}, 15000);

test("missing journals block execution without recreating history or blocking healthy runs", async () => {
  const f = await fixture(); const { runtime, service } = await open(f);
  const start = (await runtime.call("reports.report.start", { input: { name: "missing" } })).result as RunSummary;
  const path = join(f.dataDir, "fixture.reports", "workflows", start.id, "events.jsonl");
  await rm(path); await service.tick();
  expect((await runtime.call("reports.report.get", { id: start.id })).result).toMatchObject({ status: "blocked" });
  await expect(readFile(path)).rejects.toThrow();
  const next = (await runtime.call("reports.report.start", { input: { name: "healthy" } })).result as RunSummary;
  const complete = until(service, next.id, s => s.status === "completed"); service.start(); await complete;
}, 15000);

test("offline expiry precedes dispatch and retention removes journals", async () => {
  const f = await fixture(); let now = Date.now();
  const service = await WorkflowService.open(f.dataDir, callbacks, { clock: { now: () => now, schedule: () => () => {} } });
  const runtime = await Runtime.open({ dataDir: f.dataDir, root: f.root, workflows: request => service.request(request) });
  await runtime.loadDir(f.dir); closing.push(async () => { runtime.close(); await service.close(); });
  const start = (await runtime.call("reports.report.start", { input: { name: "offline" } })).result as RunSummary;
  now += 14 * 86400_000; await service.tick();
  expect((await runtime.call("reports.report.get", { id: start.id })).result).toMatchObject({ status: "expired", steps: [] });
  now += 30 * 86400_000; await service.tick();
  expect((await runtime.call("reports.report.list")).result).toEqual({ items: [], cursor: null });
  await expect(readFile(join(f.dataDir, "fixture.reports", "workflows", start.id, "events.jsonl"))).rejects.toThrow();
});

test.skipIf(process.getuid?.() === 0 || process.platform === "win32")("failed retention cleanup keeps its catalog reference and retries", async () => {
  const f = await fixture(); let now = Date.now();
  const service = await WorkflowService.open(f.dataDir, callbacks, { clock: { now: () => now, schedule: () => () => {} } });
  const runtime = await Runtime.open({ dataDir: f.dataDir, root: f.root, workflows: request => service.request(request) });
  await runtime.loadDir(f.dir); closing.push(async () => { runtime.close(); await service.close(); });
  const run = (await runtime.call("reports.report.start", { input: { name: "cleanup" } })).result as RunSummary;
  now += 14 * 86400_000; await service.tick();
  now += 30 * 86400_000;
  const directory = join(f.dataDir, "fixture.reports", "workflows");
  await chmod(directory, 0o500);
  try {
    await service.tick();
    expect((await runtime.call("reports.report.list")).result).toMatchObject({ items: [{ id: run.id, status: "expired" }] });
    const { Database } = await import("bun:sqlite");
    const database = new Database(join(f.dataDir, ".workflows", "catalog.db"), { readonly: true });
    try { expect(database.query("select seen from availability where id = 1").get()).toEqual({ seen: now }); }
    finally { database.close(); }
  } finally { await chmod(directory, 0o700); }
  await service.tick();
  expect((await runtime.call("reports.report.list")).result).toEqual({ items: [], cursor: null });
});

/** The fixture's workflow with its first step renamed: an edit the recorded run can't follow. */
const renamed = `import { definePlugin, workflow, z } from "@repogo/plugins";
export default definePlugin({ namespace: "fixture.reports", workflows: {
  report: workflow(z.object({ name: z.string() }), async ({ name }, ctx) => {
    const version = await ctx.step.run("renamed", () => "B");
    return { name, version };
  }),
} });`;

test("an edit the recorded steps can't follow needs attention, and restart runs it on the new code", async () => {
  const f = await fixture();
  const { service, runtime } = await open(f);
  const start = (await runtime.call("reports.report.start", { input: { name: "edited" }, key: "edited" })).result as RunSummary;
  const waiting = until(service, start.id, summary => summary.status === "waiting");
  await service.tick(); await waiting;
  await writeFile(join(f.dir, "reports", "app.ts"), renamed);
  const attention = until(service, start.id, summary => summary.status === "attention");
  service.start(); await attention;
  const detail = (await runtime.call("reports.report.get", { id: start.id })).result as any;
  expect(detail.error.message).toContain("The workflow changed since this run started: expected saved, but the code ran renamed");
  await service.tick();
  expect((await runtime.call("reports.report.get", { id: start.id })).result).toMatchObject({ status: "attention" });
  const completed = until(service, start.id, summary => summary.status === "completed");
  expect((await runtime.call("reports.report.restart", { id: start.id })).result).toMatchObject({ id: start.id, status: "running" });
  await completed;
  expect(((await runtime.call("reports.report.get", { id: start.id })).result as any).result).toEqual({ name: "edited", version: "B" });
  // The key still names the same run.
  expect((await runtime.call("reports.report.start", { input: { name: "edited" }, key: "edited" })).result).toMatchObject({ id: start.id });
  await expect(runtime.call("reports.report.restart", { id: start.id })).rejects.toThrow("needs attention");
}, 15000);

test("cancel all cancels the workflow's unfinished runs, or only those in one status", async () => {
  const f = await sleepingFixture("1h");
  const { service, runtime } = await open(f);
  const runs: RunSummary[] = [];
  for (const name of ["one", "two"]) runs.push((await runtime.call("reports.report.start", { input: { name } })).result as RunSummary);
  const waits = runs.map(run => until(service, run.id, s => s.status === "waiting"));
  await service.tick(); await Promise.all(waits);
  expect((await runtime.call("reports.report.cancelAll", { status: "attention" })).result).toEqual({ cancelled: 0 });
  expect((await runtime.call("reports.report.cancelAll", {})).result).toEqual({ cancelled: 2 });
  for (const run of runs) expect((await runtime.call("reports.report.get", { id: run.id })).result).toMatchObject({ status: "cancelled" });
  expect((await runtime.call("reports.report.cancelAll", {})).result).toEqual({ cancelled: 0 });
}, 15000);

test("active cancellation persists intent and prevents manual retry", async () => {
  const f = await fixture();
  await writeFile(join(f.dir, "reports", "app.ts"), `import { definePlugin, workflow, z } from "@repogo/plugins";
export default definePlugin({ namespace: "fixture.reports", workflows: {
  report: workflow(z.object({ name: z.string() }), async (_, ctx) => ctx.step.run("wait", async ({ signal }) => {
    await new Promise(resolve => signal.addEventListener("abort", resolve, { once: true })); return "late";
  }, { kind: "query" })),
} });`);
  const { runtime, service } = await open(f);
  const start = (await runtime.call("reports.report.start", { input: { name: "cancel" } })).result as RunSummary;
  const running = until(service, start.id, s => s.currentStep === "wait"); service.start(); await running;
  // Refused at once: waiting for the step would hold up every other run.
  await expect(runtime.call("reports.report.retry", { id: start.id })).rejects.toThrow("still going");
  const cancelled = until(service, start.id, s => s.status === "cancelled");
  await runtime.call("reports.report.cancel", { id: start.id }); await cancelled;
  expect((await runtime.call("reports.report.get", { id: start.id })).result).toMatchObject({ status: "cancelled", cancelRequested: true });
  await expect(runtime.call("reports.report.retry", { id: start.id })).rejects.toThrow("safely failed query");
}, 15000);


test("a retried run says it's waiting, not that its step failed", async () => {
  const f = await fixture();
  await writeFile(join(f.dir, "reports", "app.ts"), `import { definePlugin, workflow, z } from "@repogo/plugins";
export default definePlugin({ namespace: "fixture.reports", workflows: {
  report: workflow(z.object({}), async (_, ctx) => ctx.step.run("read", async () => { throw new Error("no"); }, { kind: "query" })),
} });`);
  const { runtime, service } = await open(f);
  const { id } = (await runtime.call("reports.report.start", { input: {} })).result as RunSummary;
  const failed = until(service, id, s => s.status === "failed");
  await service.tick(); await failed;
  await runtime.call("reports.report.retry", { id });
  await service.tick();
  const detail = (await runtime.call("reports.report.get", { id })).result as any;
  // Read before the new process has said anything of its own.
  expect(detail).toMatchObject({ status: "waiting", actions: ["cancel"], steps: [{ id: "read", status: "waiting" }] });
}, 15000);

test("the file-backed developer helper runs public lifecycle methods", async () => {
  const f = await fixture();
  const app = await testWorkflowRuntime(f.dir, { root: f.root });
  closing.push(() => app.close());
  const run = await app.call("reports.report.start", { input: { name: "helper" } }) as RunSummary;
  expect(await app.wait("reports.report", run.id)).toMatchObject({ status: "completed", result: { name: "helper", version: "A", sibling: "A" } });
});

test("input transforms are applied to raw input once by the handler", async () => {
  const f = await fixture();
  await writeFile(join(f.dir, "reports", "app.ts"), `import { definePlugin, workflow, z } from "@repogo/plugins";
export default definePlugin({ namespace: "fixture.reports", workflows: {
 report: workflow(z.object({name:z.string()}).transform(value => ({name:value.name + "!"})), async input => input),
}});`);
  const app = await testWorkflowRuntime(f.dir); closing.push(() => app.close());
  const run = await app.call("reports.report.start", { input: { name: "once" } }) as RunSummary;
  expect(await app.wait("reports.report", run.id)).toMatchObject({ result: { name: "once!" } });
});

test.each(["confirm", "host"])("unattended workflows refuse unsafe capability paths: %s", async mode => {
  const f = await fixture();
  await writeFile(join(f.dir, "reports", "app.ts"), `import { definePlugin, workflow, method, z } from "@repogo/plugins";
export default definePlugin({ namespace: "fixture.reports", methods: {
 danger: method(z.object({}), () => { throw new Error("should never execute"); }, {approve:"Delete everything?"}),
}, workflows: {
 report: workflow(z.object({mode:z.string()}), async ({mode}, ctx) => ctx.step.run("work", () => mode === "confirm" ? ctx.call("danger") : ctx.host("actions.run", {}), {kind:${JSON.stringify(mode === "host" ? "query" : "mutation")}})),
}});`);
  let calls = 0;
  const app = await testWorkflowRuntime(f.dir, { host: () => { calls++; return null; } }); closing.push(() => app.close());
  const run = await app.call("reports.report.start", { input: { mode } }) as RunSummary;
  const result = await app.wait("reports.report", run.id) as any;
  expect(result.status).toBe("failed");
  expect(result.error.message).toContain(mode === "confirm" ? "Delete everything?" : "read can't change data");
  expect(calls).toBe(0);
});


test("an executor refuses a journal deleted after admission without recreating history", async () => {
  const f = await fixture(); const { runtime } = await open(f);
  const run = await runtime.call("reports.report.start", { input: { name: "deleted" } });
  const summary = run.result as RunSummary;
  const directory = join(f.dataDir, "fixture.reports", "workflows", summary.id);
  const journal = await RunJournal.openExisting(directory);
  const metadata = journal.state.metadata;
  await journal.close(); await rm(join(directory, "events.jsonl"));
  const errors: string[] = [];
  const worker = Bun.spawn([process.execPath, "--no-env-file", fileURLToPath(new URL("./executor.ts", import.meta.url))], {
    stdin: "ignore", stdout: "ignore", stderr: "ignore", ipc: message => { if (message.type === "error") errors.push(message.message); },
  });
  worker.send({ type: "start", run: metadata, directory, dataDir: f.dataDir });
  expect(await worker.exited).toBe(1);
  expect(errors.length).toBeGreaterThan(0);
  await expect(readFile(join(directory, "events.jsonl"))).rejects.toThrow();
});

test("cancelling an interrupted mutation preserves its unknown effect", async () => {
  const f = await fixture(); const { runtime } = await open(f);
  const run = (await runtime.call("reports.report.start", { input: { name: "interrupted" } })).result as RunSummary;
  const journal = await RunJournal.openExisting(join(f.dataDir, "fixture.reports", "workflows", run.id));
  await journal.append({ type: "step.started", stepId: "write", attempt: 1, policy: stepPolicy() });
  await journal.close(); await runtime.call("reports.report.cancel", { id: run.id });
  expect((await runtime.call("reports.report.get", { id: run.id })).result).toMatchObject({ status: "cancelled", steps: [{ id: "write", status: "unknown" }] });
});

test("an unavailable catalog is isolated and reconnects after its owner releases it", async () => {
  const f = await fixture(); const { service } = await open(f);
  const gateway = await WorkflowGateway.open(f.dataDir, callbacks); closing.push(() => gateway.close());
  await expect(gateway.request({ ...target(f, ""), operation: "list" })).rejects.toThrow("unavailable");
  await service.close();
  expect(await gateway.request({ ...target(f, ""), operation: "list" })).toEqual({ items: [], cursor: null });
});

test("a known network outage survives restart and expires before a healthy heartbeat can erase it", async () => {
  const f = await fixture(); let now = Date.now(); let online = false;
  const options = { clock: { now: () => now, schedule: () => () => {} }, network: () => online };
  let service = await WorkflowService.open(f.dataDir, callbacks, options);
  const runtime = await Runtime.open({ dataDir: f.dataDir, root: f.root, workflows: request => service.request(request) });
  await runtime.loadDir(f.dir); closing.push(async () => { runtime.close(); await service.close(); });
  const run = (await runtime.call("reports.report.start", { input: { name: "network" } })).result as RunSummary;
  const journal = await RunJournal.openExisting(join(f.dataDir, "fixture.reports", "workflows", run.id), options.clock);
  await journal.append({ type: "step.started", stepId: "offline", attempt: 1, policy: stepPolicy({ kind: "query", attempts: 2 }) });
  await journal.append({ type: "step.retryScheduled", stepId: "offline", attempt: 1, error: { message: "waiting" }, delayMs: 20 * 86400_000 });
  await journal.close(); await service.close();
  now += 13 * 86400_000; service = await WorkflowService.open(f.dataDir, callbacks, options); await service.tick();
  expect((await runtime.call("reports.report.get", { id: run.id })).result).toMatchObject({ status: "waiting" });
  now += 86400_000; online = true; await service.tick();
  expect((await runtime.call("reports.report.get", { id: run.id })).result).toMatchObject({ status: "expired", expiryReason: "Environment unavailable beyond the workflow offline limit." });
});

async function sleepingFixture(duration = "0.5s", timeout = "30d") {
  const f = await fixture();
  await writeFile(join(f.dir, "reports", "app.ts"), `import { definePlugin, workflow, z } from "@repogo/plugins";
import { version } from "./version";
export default definePlugin({ namespace: "fixture.reports", kv: { counts: z.number() }, workflows: {
 report: workflow(z.object({ name: z.string(), pause: z.boolean().default(true) }), async ({name, pause}, ctx) => {
  const saved = await ctx.step.run("first", async () => {
    await ctx.kv.counts.set(ctx.runId, (await ctx.kv.counts.get(ctx.runId) ?? 0) + 1);
    return version;
  });
  if (pause) await ctx.sleep(${JSON.stringify(duration)});
  return ctx.step.run("second", async () => ({ name, version: saved, count: await ctx.kv.counts.get(ctx.runId), sibling: await ctx.call("sibling.version") }));
 }, { timeout: ${JSON.stringify(timeout)} }),
}});`);
  return f;
}

test("public ctx.sleep survives service restart without repeating step one", async () => {
  const f = await sleepingFixture();
  let service = await WorkflowService.open(f.dataDir, callbacks);
  const runtime = await Runtime.open({ dataDir: f.dataDir, root: f.root, workflows: request => service.request(request) });
  await runtime.loadDir(f.dir);
  closing.push(async () => { runtime.close(); await service.close(); });
  const start = (await runtime.call("reports.report.start", { input: { name: "sleeping" } })).result as RunSummary;
  const sleeping = until(service, start.id, s => s.status === "waiting" && s.currentStep === "@sleep:2");
  await service.tick();
  const waiting = await sleeping;
  expect(waiting.attempt).toBe(0);
  expect(waiting.nextAttemptAt).not.toBeNull();
  await service.close();
  const state = await RunJournal.openExisting(join(f.dataDir, "fixture.reports", "workflows", start.id));
  expect(state.state.sleeps["@sleep:2"].wakeAt).toBe(waiting.nextAttemptAt!);
  await state.close();
  service = await WorkflowService.open(f.dataDir, callbacks);
  const completed = until(service, start.id, s => s.status === "completed");
  service.start(); await completed;
  const result = await service.request({ ...target(f, start.id), operation: "get" }) as any;
  expect(result.result).toEqual({ name: "sleeping", version: "A", count: 1, sibling: "A" });
  expect(result.steps).toMatchObject([{ id: "first", kind: "step" }, { id: "@sleep:2", kind: "sleep", status: "completed" }, { id: "second", kind: "step" }]);
  const lines = (await readFile(join(f.dataDir, "fixture.reports", "workflows", start.id, "events.jsonl"), "utf8")).trim().split("\n").map(line => JSON.parse(line));
  expect(lines.filter(event => event.type === "sleep.scheduled")).toHaveLength(1);
  expect(lines.filter(event => event.type === "sleep.completed")).toHaveLength(1);
}, 15000);

test("sleeping workflows do not exhaust executor slots and another run can finish", async () => {
  const f = await sleepingFixture("1h");
  const service = await WorkflowService.open(f.dataDir, callbacks, { storageLimit: 2 * 1024 ** 3 });
  const runtime = await Runtime.open({ dataDir: f.dataDir, root: f.root, workflows: request => service.request(request) });
  await runtime.loadDir(f.dir); closing.push(async () => { runtime.close(); await service.close(); });
  const sleeping: RunSummary[] = [];
  for (let i = 0; i < 4; i++) sleeping.push((await runtime.call("reports.report.start", { input: { name: `sleep-${i}` } })).result as RunSummary);
  const last = (await runtime.call("reports.report.start", { input: { name: "awake", pause: false } })).result as RunSummary;
  const waits = sleeping.map(run => until(service, run.id, s => s.status === "waiting"));
  const done = until(service, last.id, s => s.status === "completed");
  service.start(); await Promise.all([...waits, done]);
  expect((await runtime.call("reports.report.get", { id: last.id })).result).toMatchObject({ status: "completed", result: { name: "awake", count: 1 } });
  for (const run of sleeping) {
    expect((await runtime.call("reports.report.get", { id: run.id })).result).toMatchObject({ status: "waiting" });
  }
}, 15000);

test("openFirst lists an old run that isn't finished before newer ones that are", async () => {
  const f = await fixture(); const { runtime } = await open(f);
  const runs: string[] = [];
  for (const name of ["old", "newer", "newest"]) {
    runs.push(((await runtime.call("reports.report.start", { input: { name } })).result as RunSummary).id);
    await Bun.sleep(2);
  }
  const [old, newer, newest] = runs;
  for (const id of [newest, newer]) { await runtime.call("reports.report.cancel", { id }); await Bun.sleep(2); }
  const page = async (input: object) => (await runtime.call("reports.report.list", input)).result as { items: RunSummary[]; cursor: string | null };
  expect((await page({})).items.map(run => run.id)).toEqual([newest!, newer!, old!]);
  const first = await page({ openFirst: true, limit: 1 });
  expect(first.items.map(run => run.id)).toEqual([old!]);
  expect((await page({ openFirst: true, cursor: first.cursor })).items.map(run => run.id)).toEqual([newer!, newest!]);
});

test("public cancellation stops a sleeping run without dispatching its next step", async () => {
  const f = await sleepingFixture("1h");
  const { runtime, service } = await open(f);
  const start = (await runtime.call("reports.report.start", { input: { name: "cancel-sleep" } })).result as RunSummary;
  const waiting = until(service, start.id, s => s.status === "waiting");
  await service.tick(); await waiting;
  const cancelled = until(service, start.id, s => s.status === "cancelled");
  await runtime.call("reports.report.cancel", { id: start.id }); await cancelled;
  await service.tick();
  expect((await runtime.call("reports.report.get", { id: start.id })).result).toMatchObject({ status: "cancelled" });
  const path = join(f.dataDir, "fixture.reports", "workflows", start.id, "events.jsonl");
  const lines = (await readFile(path, "utf8")).trim().split("\n").map(line => JSON.parse(line));
  expect(lines.some(event => event.type === "step.started" && event.stepId === "second")).toBe(false);
}, 15000);


test("the scheduler expires a sleeping run at its earlier run deadline", async () => {
  const f = await sleepingFixture("5m", "1m"); let now = Date.now();
  const service = await WorkflowService.open(f.dataDir, callbacks, { clock: { now: () => now, schedule: () => () => {} } });
  const runtime = await Runtime.open({ dataDir: f.dataDir, root: f.root, workflows: request => service.request(request) });
  await runtime.loadDir(f.dir); closing.push(async () => { runtime.close(); await service.close(); });
  const run = (await runtime.call("reports.report.start", { input: { name: "deadline" } })).result as RunSummary;
  const waiting = until(service, run.id, s => s.status === "waiting");
  await service.tick(); const asleep = await waiting;
  expect(Date.parse(asleep.nextAttemptAt!)).toBeGreaterThan(Date.parse(asleep.deadlineAt!));
  now += 60_000; await service.tick();
  const result = (await runtime.call("reports.report.get", { id: run.id })).result as any;
  expect(result.status).toBe("expired"); expect(result.nextAttemptAt).toBeNull();
  expect(result.steps.find((step: any) => step.kind === "sleep").nextAttemptAt).toBeNull();
  expect(result.steps.some((step: any) => step.id === "second")).toBe(false);
});

const scoped = (project: string) => `import { definePlugin, workflow, z } from "@repogo/plugins";
export default definePlugin({ namespace: "fixture.reports", workflows: {
  report: workflow({ description: "Report", ${project} inputSchema: z.object({ name: z.string() }), outputSchema: z.any(), execute: async (_, ctx) => {
    const first = await ctx.step({ name: "first", effect: "read", execute: () => ${project ? "ctx.project?.path ?? null" : "typeof ctx.caller"} });
    await ctx.sleep("1h");
    return first;
  } }),
} });`;
async function twoProjects(project: string) {
  const f = await fixture();
  await writeFile(join(f.dir, "reports", "app.ts"), scoped(project));
  const [web, api] = [join(f.root, "web"), join(f.root, "api")];
  const { service, runtime } = await open(f);
  const call = async (method: string, input: unknown, root?: string) => (await runtime.call(`reports.report.${method}`, input, { root })).result as any;
  return { f, service, web, api, call };
}

test("a workflow with no project has one set of runs, wherever they were started", async () => {
  const { web, api, call } = await twoProjects("");
  const run = await call("start", { input: { name: "a" }, key: "2.1" }, web);
  expect(run).toMatchObject({ path: null, endedAt: null });
  expect((await call("start", { input: { name: "a" }, key: "2.1" }, api)).id).toBe(run.id);
  expect((await call("list", {}, api)).items).toHaveLength(1);
  expect(await call("cancelAll", {}, api)).toEqual({ cancelled: 1 });
}, 15000);

test("a workflow on a project shows every project's runs, and keeps key and cancelAll to the caller's", async () => {
  const { service, web, api, call } = await twoProjects('project: "optional",');
  const start = { input: { name: "a" }, key: "latest" };
  const ofWeb = await call("start", start, web);
  const ofAPI = await call("start", start, api);
  const ofNone = await call("start", start);
  expect([ofWeb.path, ofAPI.path, ofNone.path]).toEqual([web, api, null]);
  expect(new Set([ofWeb.id, ofAPI.id, ofNone.id]).size).toBe(3);
  expect((await call("start", start, web)).id).toBe(ofWeb.id);
  const waiting = [ofWeb, ofAPI, ofNone].map(run => until(service, run.id, s => s.status === "waiting"));
  await service.tick(); await Promise.all(waiting);

  expect((await call("list", {}, web)).items).toHaveLength(3);
  expect((await call("list", { path: api }, web)).items.map((run: RunSummary) => run.id)).toEqual([ofAPI.id]);
  const detail = await call("get", { id: ofAPI.id }, web);
  expect(detail).toMatchObject({ path: api, actions: ["cancel"], steps: [{ id: "first", status: "completed" }, { kind: "sleep", endedAt: null }] });
  expect(Date.parse(detail.steps[0].endedAt)).toBeGreaterThanOrEqual(Date.parse(detail.steps[0].startedAt));

  expect(await call("cancelAll", {}, web)).toEqual({ cancelled: 1 });
  expect(await call("get", { id: ofWeb.id }, api)).toMatchObject({ status: "cancelled", actions: [], endedAt: expect.any(String), steps: [{ status: "completed" }, { kind: "sleep", status: "cancelled", endedAt: expect.any(String) }] });
  expect(await call("cancelAll", { all: true }, web)).toEqual({ cancelled: 2 });
}, 15000);

test("a workflow that needs a project starts only in one, and its run keeps it", async () => {
  const { service, web, api, call } = await twoProjects('project: "required",');
  await expect(call("start", { input: { name: "a" } })).rejects.toThrow("reports.report.start works on a project");
  const run = await call("start", { input: { name: "a" } }, web);
  const waiting = until(service, run.id, s => s.status === "waiting");
  await service.tick(); await waiting;
  await call("cancel", { id: run.id }, api);
  const lines = await readFile(join((await call("get", { id: run.id })).path, "..", "data", "fixture.reports", "workflows", run.id, "events.jsonl"), "utf8");
  expect(lines).toContain(`"result":${JSON.stringify(web)}`);
}, 15000);

test("a run saved by an older host still lists, with its project and its end", async () => {
  const f = await fixture();
  const first = await open(f);
  const run = (await first.runtime.call("reports.report.start", { input: { name: "old" } })).result as RunSummary;
  await first.runtime.call("reports.report.cancel", { id: run.id });
  await closing.pop()!();
  const database = new Database(join(f.dataDir, ".workflows", "catalog.db"));
  database.run("update runs set summary = json_remove(summary, '$.path', '$.endedAt')");
  database.close();
  const { runtime } = await open(f);
  const listed = ((await runtime.call("reports.report.list", {})).result as any).items[0];
  expect(listed).toMatchObject({ id: run.id, path: f.root, status: "cancelled", endedAt: expect.any(String) });
}, 15000);

test("a run can be cancelled before its executor publishes a first step", async () => {
  const f = await fixture();
  const { runtime, service } = await open(f);
  const { id } = (await runtime.call("reports.report.start", { input: { name: "first" } })).result as RunSummary;
  await service.tick();
  expect((await runtime.call("reports.report.get", { id })).result).toMatchObject({ actions: ["cancel"] });
});

test("a cancellation queued with dispatch prevents work from starting", async () => {
  const f = await sleepingFixture("1h");
  const { runtime, service } = await open(f);
  const { id } = (await runtime.call("reports.report.start", { input: { name: "stop" } })).result as RunSummary;
  const targetRun = target(f, id);
  const [, result] = await Promise.all([service.tick(), service.request({ ...targetRun, operation: "cancel" })]);
  expect(result).toMatchObject({ id });
  expect((await runtime.call("reports.report.get", { id })).result).toMatchObject({ cancelRequested: true });
});

test("a crash after recording cancellation cannot leave a sleep waiting", async () => {
  const f = await fixture();
  const { runtime, service } = await open(f);
  const { id } = (await runtime.call("reports.report.start", { input: { name: "sleep" } })).result as RunSummary;
  const journal = await RunJournal.openExisting(join(f.dataDir, "fixture.reports", "workflows", id));
  await journal.append({ type: "sleep.scheduled", sleepId: "@sleep:1", durationMs: 3600000 });
  await journal.append({ type: "run.cancelRequested" });
  await journal.close();
  await service.tick();
  expect((await runtime.call("reports.report.get", { id })).result).toMatchObject({ status: "cancelled", actions: [] });
});
