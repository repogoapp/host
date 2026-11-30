import { expect, test } from "bun:test";
import { testRuntime } from "@repogo/plugins/testing";
import plugin from "./app";

test("status answers", async () => {
  const app = await testRuntime({ "__name__": plugin });
  expect(await app.call("__name__.status")).toMatchObject({ ok: true });
  await app.close();
});
