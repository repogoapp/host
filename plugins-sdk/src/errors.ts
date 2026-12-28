import { z } from "zod";

/** CONFIRM: the method asks first; its message is the question to put to the user. */
export type ErrorCode = "VALIDATION" | "NOT_FOUND" | "FORBIDDEN" | "CONFIRM" | "INTERNAL";

/** What a failed call returns: a code, a sentence, and per-field messages keyed by JSON pointer ("/minutes"). */
export type CallError = { code: ErrorCode; message: string; fieldErrors?: Record<string, string> };

export class MethodError extends Error {
  constructor(
    readonly code: ErrorCode,
    message: string,
    readonly fieldErrors?: Record<string, string>,
  ) {
    super(message);
  }
}

/** Keep the first issue per field, with input and output choosing their own wording. */
export function fieldMessages(error: z.ZodError, message: (issue: z.core.$ZodIssue) => string) {
  const fields: Record<string, string> = {};
  for (const issue of error.issues) fields["/" + issue.path.join("/")] ??= message(issue);
  return fields;
}

export function toCallError(error: unknown): CallError {
  if (error instanceof MethodError) {
    return { code: error.code, message: error.message, ...(error.fieldErrors ? { fieldErrors: error.fieldErrors } : {}) };
  }
  if (error instanceof z.ZodError) {
    const fieldErrors = fieldMessages(error, issue => issue.message);
    // One field's message is the whole error: the schema's own words, as the author wrote them.
    const messages = Object.values(fieldErrors);
    const message = messages.length === 1 ? messages[0]! : "Check the highlighted fields.";
    return { code: "VALIDATION", message, fieldErrors };
  }
  return { code: "INTERNAL", message: error instanceof Error ? error.message : String(error) };
}
