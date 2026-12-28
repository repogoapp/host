import { z } from "zod";
import { fieldMessages, MethodError } from "./errors";
import { record } from "./logs";

/** Issues named in the message; the rest are counted. */
const shownIssues = 5;

/**
 * Checks what a method answers. A match comes back as `schema` parsed it, so
 * callers get exactly what it says. A mismatch throws when `strict`; otherwise
 * it is logged once and the value goes out as it came, through `unmatched`.
 */
export function outputCheck(name: string, schema: z.ZodType, strict: boolean, unmatched: (value: unknown) => unknown = (value) => value): (value: unknown) => unknown {
  let warned = false;
  return (value) => {
    const parsed = schema.safeParse(value ?? null, { reportInput: true });
    if (parsed.success) return parsed.data;
    // INTERNAL, not a ZodError's VALIDATION: the caller's input was fine, and the method ran.
    const error = mismatch(name, parsed.error);
    if (strict) throw error;
    if (!warned) record("warn", [error.message]);
    warned = true;
    return unmatched(value);
  };
}

/** Never the values, which may be private; a check of the plugin's own may put one in its message. */
function mismatch(name: string, error: z.ZodError) {
  const fields = fieldMessages(error, issue => {
    const message = issue.code === "invalid_type"
      ? z.locales.en().localeError!({ ...issue, input: issue.input })
      : undefined;
    return typeof message === "string"
      ? message.replace(/^Invalid input: /, "") : "doesn't pass its check";
  });
  const named = Object.entries(fields).map(([path, problem]) => `${path} ${problem}`);
  const more = named.length > shownIssues ? `, and ${named.length - shownIssues} more` : "";
  return new MethodError("INTERNAL", `${name} ran, but its result doesn't match its outputSchema: ${named.slice(0, shownIssues).join(", ")}${more}`, fields);
}

/** The same, for each item a stream yields. */
export async function* checkedItems(items: AsyncIterable<unknown>, check: (value: unknown) => unknown) {
  for await (const item of items) yield check(item);
}
