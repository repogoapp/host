import { expect, test } from "bun:test";
import { definePlugin, method, stream, z } from "../src";
import { toCallError } from "../src/errors";
import { readInput } from "../src/input";
import { testRuntime } from "../src/testing";

const Days = z.object({ days: z.number().int().min(1).max(90).default(30) });
const failure = (schema: z.ZodType, input: unknown) => {
  try { readInput(schema, input); } catch (error) { return toCallError(error); }
  throw new Error("the input was taken");
};

test("text that says a number or true/false is read as one where the field wants it", () => {
  const schema = z.object({ n: z.number(), on: z.boolean().optional(), size: z.number().nullable() });
  expect(readInput(schema, { n: "-2.5", on: "false", size: "4" }).parsed).toEqual({ n: -2.5, on: false, size: 4 });
  const nested = z.object({ rows: z.array(z.object({ n: z.number() })) });
  expect(readInput(nested, { rows: [{ n: 1 }, { n: "2" }] }).parsed).toEqual({ rows: [{ n: 1 }, { n: 2 }] });
});

test("a field that takes text keeps it, even beside one that's read", () => {
  const schema = z.object({ code: z.string(), n: z.number(), either: z.union([z.string(), z.number()]) });
  expect(readInput(schema, { code: "0030", n: "30", either: "7" }).parsed).toEqual({ code: "0030", n: 30, either: "7" });
});

test("text that isn't plainly a number or true/false is still refused", () => {
  for (const days of ["", " ", "30 days", "abc", "1e3", "0x10", "Infinity", " 30"]) {
    expect(failure(Days, { days })).toMatchObject({ code: "VALIDATION", message: "Invalid input: expected number, received string" });
  }
  for (const on of ["", "1", "yes", "True"]) expect(failure(z.object({ on: z.boolean() }), { on }).code).toBe("VALIDATION");
});

test("the schema's own limits still hold, and say so", () => {
  expect(failure(Days, { days: "120" }).fieldErrors!["/days"]).toContain("<=90");
  expect(failure(Days, { days: "2.5" }).code).toBe("VALIDATION");
});

test("the caller's input isn't changed, and raw keeps out what wasn't sent", () => {
  const input = Object.freeze({ n: "3" });
  expect(readInput(z.object({ n: z.number(), more: z.string().default("x") }), input)).toEqual({ raw: { n: 3 }, parsed: { n: 3, more: "x" } });
  expect(input).toEqual({ n: "3" });
  // A workflow's run is checked again from raw, so it has the numbers too.
  expect(readInput(z.object({ input: Days }), { input: { days: "7" } }).raw).toEqual({ input: { days: 7 } });
  expect(readInput(Days, undefined)).toEqual({ raw: {}, parsed: { days: 30 } });
});

test("a refusal that no text explains checks the input once", () => {
  let checks = 0;
  const schema = z.object({ code: z.string().transform((code) => (checks++, code)), n: z.number() });
  expect(failure(schema, { code: "a" }).fieldErrors).toHaveProperty("/n");
  expect(failure(schema, { code: "a", n: "b" }).fieldErrors).toHaveProperty("/n");
  expect(checks).toBe(2);
});

test("only what holds a converted value is copied, once", () => {
  const file = { name: "a.png" };
  const rows = [{ n: "1", file }, { n: 2, file }];
  const { raw } = readInput(z.object({ rows: z.array(z.object({ n: z.number(), file: z.any() })) }), { rows }) as { raw: { rows: typeof rows } };
  expect(raw.rows[0]).toEqual({ n: 1 as any, file });
  expect(raw.rows[0]!.file).toBe(file);
  expect(raw.rows[1]).toBe(rows[1]!);
  expect(rows[0]!.n).toBe("1");

  const many = Array.from({ length: 20_000 }, (_, i) => String(i));
  const start = performance.now();
  expect(readInput(z.object({ many: z.array(z.number()) }), { many }).parsed).toEqual({ many: many.map(Number) });
  expect(performance.now() - start).toBeLessThan(300);
});

test("a union, and a value a transform made, aren't converted", () => {
  expect(failure(z.object({ v: z.union([z.number(), z.boolean()]) }), { v: "3" }).code).toBe("VALIDATION");
  const list = z.object({ days: z.preprocess((text) => String(text).split(","), z.array(z.number())) });
  expect(failure(list, { days: "1,2" }).fieldErrors).toHaveProperty("/days/0");
});

test("methods, streams and stores all read it", async () => {
  const base = { description: "Say the days", inputSchema: Days, outputSchema: z.number() };
  const app = await testRuntime({ shop: definePlugin({
    namespace: "shop", collections: { items: z.object({ count: z.number() }) }, generate: ["items"],
    methods: {
      days: method({ ...base, effect: "read", execute: ({ days }) => days }),
      live: stream({ ...base, execute: async function* ({ days }) { yield days; } }),
    },
  }) });
  try {
    expect(await app.call("shop.days", { days: "7" })).toBe(7);
    expect(await app.call("shop.live", { days: "7" })).toEqual({ items: [7], done: true });
    const { id } = (await app.call("shop.items.create", { count: "1" })) as { id: string };
    expect(await app.call("shop.items.update", { id, count: "2" })).toMatchObject({ count: 2 });
  } finally { await app.close(); }
});
