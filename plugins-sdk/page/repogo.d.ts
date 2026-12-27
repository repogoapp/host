// Written by RepoGo's apps/page-bridge (bun run build), from src/api.ts. Don't edit.

// `window.repogo`: what the RepoGo app gives an HTML page's own scripts: an
// .html page a card's page: link opens, and HTML drawn in a chat reply. Not on
// web pages or browser tabs. Calls go through the app to the environment's
// plugins and MCP servers, the same way cards do.
//
// It has the attributes' own verbs: `load` is `data-load`, `action` is
// `data-action`, and `call` reads or runs a method once.
//
// A script may read whenever it likes. Anything else (a method that changes
// something, sending a message, opening a page or a file) runs only while
// the user is touching the page, as its button would: at any other time it
// answers `{ error: { code: "NEEDS_TAP" } }`.
//
// Reference it from a page's script:  /// <reference path="…/repogo.d.ts" />
//
// `repogo.ts` is held to these types, and the plugins SDK's `repogo.d.ts` is
// this file as written by the build.

/** A plugin's refusal: a code, a sentence, and messages by input field ("/title"). */
export type RepogoError = {
  code: string;
  message: string;
  field_errors?: Record<string, string>;
};

/** A method's answer: its result, or the plugin's error. */
export type RepogoAnswer<T = unknown> = { result: T } | { error: RepogoError };

export type Repogo = {
  /**
   * `data-load`, from a script. Keeps a read live: `onData` runs with its
   * answer now, and again each time it changes, from any page, card or
   * agent. A plugin's method is pushed as it changes; an MCP tool is read
   * again on reconnect and after a write. Returns a function that ends it;
   * leaving the page ends it too.
   */
  load<T = unknown>(
    method: string,
    input: Record<string, unknown>,
    onData: (result: T | null, error: RepogoError | null) => void,
  ): () => void;
  load<T = unknown>(method: string, onData: (result: T | null, error: RepogoError | null) => void): () => void;

  /**
   * Reads or runs a method once, named as a card names it (`plugin:notes.list`,
   * `mcp:linear.get_issue`). Resolves with its result or its refusal; never
   * rejects for a refusal. A method the plugin guards with a question is
   * asked by the app, never by the page: a no answers
   * `{ error: { code: "DECLINED" } }`.
   */
  call<T = unknown>(method: string, input?: Record<string, unknown>): Promise<RepogoAnswer<T>>;

  /**
   * `data-action`, from a script: what a button can do, written the same way
   * (`send:Deploy it`, `append:…`, `copy:…`, `share:…`, `open:https://…`,
   * `file:docs/a.md`, `page:…`, `chat:<id>`, or a method, which is `call`).
   * Resolves `{ result: null }` once done. A page's own state (`set:`,
   * `toggle:`) is the page's to change.
   */
  action<T = unknown>(action: string, input?: Record<string, unknown>): Promise<RepogoAnswer<T>>;

  /**
   * Calls `apply` with the app's theme now and on every change. Returns a
   * function that stops it. On a plugin's page; one in a chat
   * reply has the colors as `--theme-*` CSS variables instead.
   */
  onTheme(apply: (theme: Record<string, unknown>) => void): () => void;

  /** @deprecated `load`, under its earlier name. */
  subscribe: Repogo["load"];
  /** @deprecated `action("open:…")` opens a web page; this opens it in the project's browser, on a tap. */
  browse(url: string, options?: { newTab?: boolean }): void;
  /** @deprecated `action("file:…")`. Opens a file in the app's viewer, on a tap. */
  openFile(path: string, options?: { line?: number }): void;
};

declare global {
  interface Window {
    /** Present only on a project's own pages inside the RepoGo app. */
    repogo?: Repogo;
  }
}
