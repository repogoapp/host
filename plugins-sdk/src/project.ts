import { homedir } from "node:os";
import { isAbsolute, relative, sep } from "node:path";
import { MethodError } from "./errors";

/** Whether a method needs the caller's project: `required` refuses a call without one, `optional` may get null. */
export type ProjectUse = "required" | "optional";

/** The caller's project. Its folder may be a worktree's, which goes away, so don't keep it as an id. */
export type Project = { path: string };

/** The running method, as `ctx.project` reads it: what it declared, and the project it may see and pass on. */
export type ProjectScope = { name: string; use: ProjectUse | null; path: string | null };

/** The project at a call's folder. Home, or a folder holding it, is none: that is where a call without one runs. */
export function projectAt(root: string | undefined): string | null {
  return root === undefined || covers(root, homedir()) ? null : root;
}

/** Whether path is base or under it. */
function covers(base: string, path: string) {
  const rel = relative(base, path);
  return rel === "" || (!isAbsolute(rel) && rel !== ".." && !rel.startsWith(".." + sep));
}

export function needsProject(name: string) {
  return new MethodError("VALIDATION", `${name} works on a project, and this call has none: call it from a chat, page or schedule in one.`);
}

/** Bun doesn't check types, so code that uses the project undeclared is told the line to add. */
export function undeclared(name: string, what: string) {
  return new MethodError("INTERNAL", `${name} uses ${what}, so its definition needs project: "required", or "optional" if it also works without one.`);
}
