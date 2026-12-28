import { z } from "zod";
import type { MethodDefinition, PluginDefinition } from "./define";

// Bun runs a plugin without checking its types, so each definition is checked
// as the plugin loads: a mistake is its load error, saying what to change.

const common = ["description", "project", "inputSchema", "outputSchema", "execute"];

/** Checks what every kind of definition has, and that it has nothing but that and `options`. */
export function checkDefinition(kind: "method" | "stream" | "workflow", definition: object, options: string[]) {
  const { description, project, inputSchema, outputSchema, execute, strictOutput, approve } = definition as Record<string, unknown>;
  const fail = failure(kind, definition);
  for (const key of Object.keys(definition)) {
    if (![...common, ...options].includes(key)) throw fail(`has no option ${key}; it takes ${[...common, ...options].join(", ")}`);
  }
  if (!text(description)) throw fail("needs a description: what it does, in a line");
  if (project !== undefined && project !== "required" && project !== "optional") throw fail('names its project as "required" or "optional", or leaves it out');
  if (!(inputSchema instanceof z.ZodType)) throw fail("needs an inputSchema, such as z.object({})");
  if (!(outputSchema instanceof z.ZodType)) throw fail("needs an outputSchema: what it answers, such as z.object({ ok: z.boolean() })");
  if (typeof execute !== "function") throw fail("needs an execute function");
  if (approve !== undefined && !text(approve)) throw fail("has an empty approve; write the question to ask");
  if (strictOutput !== undefined && typeof strictOutput !== "boolean") throw fail("sets strictOutput to true or false");
  if (!takesObject(schemaJSON(inputSchema, "input"))) throw fail("takes its input as an object: inputSchema is z.object({ … })");
  try {
    z.toJSONSchema(outputSchema, { io: "output" });
  } catch (error) {
    throw fail(`answers JSON, which its outputSchema can't say: ${(error as Error).message}`);
  }
}

export function checkMethod(definition: MethodDefinition<any, any, any>) {
  checkDefinition("method", definition, ["effect", "strictOutput", "approve", "cache", "http"]);
  const { effect, approve, cache, http, project } = definition;
  const fail = failure("method", definition);
  if (!["read", "write", "destructive"].includes(effect)) throw fail('needs an effect: "read", "write" or "destructive"');
  if (effect === "destructive" && !approve) throw fail('is destructive, so it needs an approve question, such as "Delete {{id}}?"');
  if (effect === "read" && approve) throw fail("is a read, which cards run on their own, so it can't have an approve");
  if (effect !== "read" && cache) throw fail("changes data, so it can't have a cache");
  if (cache) {
    for (const key of Object.keys(cache)) {
      if (!["fresh", "shared", "timeout"].includes(key)) throw fail(`has no cache option ${key}`);
    }
  }
  if (cache?.shared !== undefined && typeof cache.shared !== "boolean") throw fail("sets its cache's shared to true or false");
  if (cache?.shared !== undefined && !project) throw fail("already shares its saved answer with every project; drop shared");
  if (!http) return;
  if (project === "required") throw fail("needs a project, which an HTTP call never has: drop http, or make project optional");
  if (approve) throw fail("asks first, and no one is there to answer over HTTP: drop approve or http");
  const addresses = Object.entries(http);
  if (!addresses.length || addresses.some(([at, access]) => !["device", "public"].includes(at) || !["key", "open"].includes(access as string))) {
    throw fail('names its HTTP addresses as { device?, public? }, each "key" or "open"');
  }
}

function failure(kind: string, definition: object) {
  const { description } = definition as { description?: unknown };
  return (problem: string) => new Error(`${text(description) ? `the ${kind} "${description}"` : `a ${kind} with no description`} ${problem}`);
}

function text(value: unknown): value is string {
  return typeof value === "string" && value.trim() !== "";
}

/** Whether a schema takes objects only; one that says nothing of its type, such as z.any(), isn't an object's. */
function takesObject({ type, anyOf, oneOf, allOf }: z.core.JSONSchema.BaseSchema): boolean {
  const object = (schema: z.core.JSONSchema._JSONSchema) => typeof schema === "object" && takesObject(schema);
  return type === "object" || Boolean((anyOf ?? oneOf)?.every(object) || allOf?.some(object));
}

const pluginFields = ["title", "icon", "description", "mcp", "namespace", "collections", "buckets", "kv", "streams", "methods", "workflows", "on", "generate"];

/** A field that would do nothing fails the load. */
export function checkFields(name: string, plugin: PluginDefinition) {
  for (const field of Object.keys(plugin)) {
    if (!pluginFields.includes(field)) throw new Error(`plugin ${name} has no field ${field}; it takes ${pluginFields.join(", ")}`);
  }
}

/** The stores that get methods of their own: those `generate` names. */
export function generatedStores(name: string, plugin: PluginDefinition, stores: string[]): string[] {
  const { generate } = plugin;
  if (!generate) {
    if (!stores.length) return [];
    throw new Error(`plugin ${name} keeps ${stores.join(", ")}: name the ones cards and agents call directly in generate, such as generate: ["${stores[0]}"], or [] for none`);
  }
  checkStores(name, stores, generate, "in generate");
  return generate;
}

export function checkStores(name: string, stores: string[], selected: string[], source: "in generate" | "as private") {
  for (const store of selected) {
    if (!stores.includes(store)) throw new Error(`plugin ${name} lists ${store} ${source}, but keeps no collection, kv, stream or bucket by that name`);
  }
}

/** The wire tolerates unrepresentable types in inputs and positional outputs. */
export function schemaJSON(schema: z.ZodType, io: "input" | "output") {
  return z.toJSONSchema(schema, { io, unrepresentable: "any" });
}
