import type { z } from "zod";

/**
 * Retry only unambiguous number and boolean text sent by pages or agents.
 * `raw` keeps just the supplied fields after conversion. `parsed` includes
 * schema defaults and transforms.
 */
export function readInput(schema: z.ZodType, input: unknown): { raw: unknown; parsed: unknown } {
  const sent = input ?? {};
  const first = schema.safeParse(sent);
  if (first.success) return { raw: sent, parsed: first.data };
  const raw = convertText(sent, first.error.issues);
  if (raw === sent) throw first.error;
  // Its error, not the first one: a converted number may still be over a limit.
  return { raw, parsed: schema.parse(raw) };
}

/** `sent` with the text the issues name converted, or `sent` itself when none can be. Copies only what changes, once. */
function convertText(sent: unknown, issues: z.core.$ZodIssue[]): unknown {
  const root: Container = { sent };
  const copies = new Set<unknown>();
  for (const issue of issues) {
    if (issue.code !== "invalid_type") continue;
    const path = ["sent", ...issue.path];
    const value = fromText(path.reduce<unknown>(child, root), issue.expected);
    if (value === undefined) continue;
    const field = path.pop()!;
    let parent = root;
    for (const key of path) {
      if (!copies.has(parent[key])) copies.add((parent[key] = copy(parent[key] as Container)));
      parent = parent[key] as Container;
    }
    parent[field] = value;
  }
  return root.sent;
}

type Container = Record<PropertyKey, unknown>;

const child = (value: unknown, key: PropertyKey) => (typeof value === "object" ? (value as Container | null)?.[key] : undefined);
const copy = (value: Container) => (Array.isArray(value) ? [...value] : { ...value }) as Container;

function fromText(value: unknown, expected: string): number | boolean | undefined {
  if (typeof value !== "string") return undefined;
  if (expected === "number" && /^-?\d+(\.\d+)?$/.test(value)) return Number(value);
  if (expected === "boolean" && (value === "true" || value === "false")) return value === "true";
  return undefined;
}
