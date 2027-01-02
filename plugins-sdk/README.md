# @repogo/plugins

A plugin runs on the machine that runs the RepoGo host. Cards, coding agents,
the voice agent, schedules and other plugins call its methods. You can also
expose selected methods over HTTP. Plugins run as you and can read files and
run commands. Install only code you trust.

- [Quick start](#quick-start)
- [Where plugins live](#where-plugins-live)
- [Methods](#methods): reads, writes, destructive methods, streams, cached reads, [serving over HTTP](#serving-over-http)
- [Data](#data): namespaces, collections, kv, streams, buckets, uploads
- [Workflows](#workflows)
- [Crons](#crons)
- [Logging](#logging)
- [The context](#the-context)
- [Events](#events)
- [How cards and agents reach a plugin](#how-cards-and-agents-reach-a-plugin), and [HTML pages](#html-pages)
- [Errors and approvals](#errors-and-approvals), and [asking the user](#asking-the-user) from your code
- [Testing](#testing)

## Quick start

`repogo plugins new <name>` writes a starter, `app.ts` with one read, a page
showing it, a test, and a link from the Plugins tab (`plugin.ui`); add
`--title` for the name devices show, `--no-page` for a plugin only agents
call. A plugin by hand is one file:

```ts
// ~/.repogo/plugins/notes/app.ts
import { definePlugin, method, z } from "@repogo/plugins";

export default definePlugin({
  description: "Notes for any project",
  namespace: "notes",
  collections: { notes: z.object({ text: z.string(), done: z.boolean().default(false) }) },
  generate: ["notes"],
  methods: {
    open: method({
      description: "Notes not done yet, newest first",
      effect: "read",
      inputSchema: z.object({ limit: z.number().int().min(1).max(100).default(20) }),
      outputSchema: z.array(z.object({ id: z.string(), text: z.string() })),
      execute: async ({ limit }, ctx) => {
        const notes = await ctx.collections.notes.list({ where: { done: false }, limit });
        return notes.map(({ id, text }) => ({ id, text: text.slice(0, 200) }));
      },
    }),
    clear: method({
      description: "Delete up to 500 of the newest notes",
      effect: "destructive",
      approve: "Delete up to 500 of the newest notes?",
      inputSchema: z.object({}),
      outputSchema: z.object({ deleted: z.number() }),
      execute: async (_, ctx) => ({ deleted: await ctx.collections.notes.deleteMany({ limit: 500 }) }),
    }),
  },
});
```

On the next load, the host registers the plugin and creates its storage.

- `notes.open` and `notes.clear`, the methods it wrote;
- `notes.notes.list`, `.get`, `.create`, `.update` and `.delete`, generated for the collection it names in `generate`;
- a `data.db` in `~/.repogo/plugin-data/notes/`.

Add the package to `~/.repogo/plugins/package.json` (`bun add @repogo/plugins`) for
types and editor help. The host runs plugins with its own copy of this package,
so check its version before using new options. Plugins run on
[Bun](https://bun.sh); install it on the environment.

## Where plugins live

Plugins live only on the environment, in folders the user put there. A project
can't ship plugin code: the host never imports a repo's `.repogo/plugins`, so
cloning or opening a project never runs anything in it. A plugin about one
project (its keys, its database, its plans) is still an environment plugin: it
reads that project from `ctx.project.path`, and says so instead of acting when
it's called from a project it doesn't fit. See [The calling project](#the-calling-project).

A project ships no pages either: the app loads `.ui` and `.html` pages only
from `~/.repogo/plugins`, so a cloned repo can't put its own page, and the
script an `.html` page runs, in front of the user. A page about one project
lives beside its plugin and takes the project as state (`?project=…`).

A plugin's name is its folder's: lowercase letters, digits and hyphens, starting with a letter. It's
the id cards, crons and URLs call it by. What a device shows is its own:

```ts
export default definePlugin({
  title: "Ship",                  // the name shown; the folder's when unset
  icon: { name: "package", color: "green" },
  // icon: { site: "vercel.com" }, // or a site's favicon as the tile
  // icon: { image: "icon.png" },  // or a picture: a file in its folder (PNG, JPEG or WebP, ≤ 64 KB) or an https URL
  description: "CI, push and GitHub for main", // under its name on a device, and to the agent
  methods: {},
});
```

The icon is drawn as a card Item's tile: `name` is a Lucide
name (lucide.dev), the same on every platform, on a tile of `color` (the cards'
named colours). `sfIcon` (an SF Symbol) and `androidIcon` (a Material Symbol)
draw in its place on Apple's platforms and on Android, as they do in a card. A `site` or
`image` is the tile itself.

Renaming the title never breaks a call; renaming the folder does. An image
file outside the folder, of another type or over 64 KB, or a URL that isn't
https, is left out.

The environment's plugins run together in one Worker, so a plugin's blocking code
stalls the others: use async APIs. Each loads on its own: one that fails to
load (a throw at import, no default export, a destructive method without an
`approve`, an option or field that doesn't exist, data without a `namespace` or
`generate`, a method named like a generated one, an
`app.ts` still importing after 10 s) is left out whole, and the rest load. Its
calls and crons answer `The plugin <name> failed to load: …`, the `plugins`
tool lists it with `load_error`, and its logs hold the error, until it's fixed.

Pages beside an environment plugin (`pages/*.ui`, `pages/*.md` or
`pages/*.html`) open from any project as
`~/.repogo/plugins/<name>/pages/<page>.ui`. A `.ui` page is card markup with
no fence; a `.md` page is writing with cards; an `.html` page is for what
cards can't draw ([HTML pages](#html-pages)).

In the app, `~/.repogo/plugins/plugin.ui` is the Plugins tab in
every project; a project's `.repogo/plugin.ui` is never read. If it doesn't
exist, the tab is absent. It is plain card markup without a code fence. Read and preserve existing
entries, and link to plugin pages with `page:` actions.

A user-facing plugin needs both its saved page and a link from `~/.repogo/plugins/plugin.ui`. Saving a file in a pages folder or naming it `index.ui` does not add it to the tab. Plugin discovery can list a page without a navigation entry; verify `plugin.ui` links to the existing page.

## Methods

Use `method` for a single answer and `stream` for a series of items.
Both require `description`, `inputSchema`, `outputSchema` and `execute`.
Only `method` takes `effect` (required), `approve`, `cache` or `http`.
Examples below assume you import the helpers you use from `@repogo/plugins`.
Entries such as `tail: stream(…)` go inside `methods`.

| Option | What |
| --- | --- |
| `description` | What it does, in a line. Agents choose a method by it |
| `effect` | `"read"`, `"write"` or `"destructive"`, below. A stream is always a read |
| `inputSchema` | A `z.object`. The call's input is checked against it, and defaults filled in, before `execute` sees it. Text such as `"30"` or `"true"` is taken where a number or a boolean is asked for |
| `outputSchema` | What it answers, in anything JSON can carry. A stream's is each item |
| `execute(input, ctx)` | Runs it and returns the result; a stream's yields items |
| `project` | `"required"`, `"optional"` or omitted. See [The calling project](#the-calling-project) |
| `strictOutput` | `true` makes a result that doesn't match an error |
| `approve` | The question asked before it runs ([Errors and approvals](#errors-and-approvals)) |
| `cache` | Keeps a slow read's answers |
| `http` | Serves it over [plain HTTP](#serving-over-http) |

| Effect | Does | Who runs it |
| --- | --- | --- |
| `read` | SDK writes throw. Keep commands and API calls read-only too | Cards on their own, and again whenever data it read changes |
| `write` | Reads and writes | Only when someone acts: a tap, an agent, a cron, other code |
| `destructive` | Writes what can't be undone; needs an `approve` | Direct calls ask first. See the rules for `ctx.call` below |

Mark every method that only reads `effect: "read"`: that's what lets a card
show it and keep it current. Mark what can't be undone (a delete, a send, a
deploy) `effect: "destructive"` with an `approve` question; a destructive method
without one doesn't load. A method with an `approve` asks before it runs, from
a tap or an agent ([Errors and approvals](#errors-and-approvals)), and never
runs from a cron.

A matching answer is the value Zod parsed. A plain `z.object` fills defaults
and removes extra fields. A mismatch returns the original value, including
extra fields, and logs a warning once per method or stream per load. Neither
a mismatch nor an error replaces a saved answer. Set `strictOutput: true`
to throw `INTERNAL` on a mismatch or end a stream at that item. A write
has already run by then. Avoid repeating it just to correct its output.

A method with nothing to say returns nothing, and its `outputSchema` is
`z.null()`. A schema JSON can't carry, such as `z.date()`, fails the load: answer a date as
an ISO string or milliseconds. When the shape is another service's, name the
fields you use rather than answering all of it; `z.looseObject` keeps the ones
it doesn't name. `z.union` takes the first
member that fits and drops the fields it doesn't name, so for answers that come
in several shapes use `z.discriminatedUnion`, or one object with optional
fields.

A query that returns a list takes `limit`, with a default and a maximum in its
schema, and returns only what a card or the voice agent shows of each item:
ids, titles, status. A `get` returns one in full, and long text (a body, a log)
is cut short in the list. Answers stay small, so cards draw fast and an agent
or the voice agent reads the whole of one.

A **stream** yields items while its card is visible. The worker batches
updates (100 ms by default), keeping the last 500 items in a batch. `ctx.signal` aborts when the card goes, so hand it to what you
start. Give items an `id`. An agent calling a stream, or `ctx.call` on one,
gets `{ items, done }`: what arrives within 5 seconds, at most 200 items, with
`done` false when it was cut off.

```ts
tail: stream({
  description: "Follow the main run log",
  inputSchema: z.object({}),
  outputSchema: z.object({ id: z.string(), text: z.string() }),
  execute: async function* (_, ctx) {
    for await (const line of ctx.streams.runs.follow("main", { signal: ctx.signal })) {
      yield { id: line.id, text: line.data.text };
    }
  },
}),
```

The example uses the `runs` store in [Streams](#streams). A method declared
with `stream` can also yield from a subprocess or network request.

### Cached reads

Add `cache: { fresh: "1m" }` to a slow read and give the plugin a `namespace`.
Use it for external data. Cached reads track the saved answer, so writing to
a store used by `execute` does not automatically refresh that answer.

- A first call waits. Concurrent requests for the same key share the work.
- After `fresh`, callers get the saved answer while a background check runs.
  Cards refresh if the saved answer changes. There is no periodic fetch.
- After a day or `fresh`, whichever is longer, callers wait again. If the
  check throws, they get the saved answer. A failed check is logged and
  delays the next check by `fresh` when there is a saved answer.
- `timeout` defaults to `"1m"`. Pass `ctx.signal` to cancellable work.
- Keys include the method, output schema and parsed input. With `project`,
  each project and calls without a project have separate entries. Use
  `shared: true` only for answers that are identical across projects.
  Without `project` all projects share answers and `shared` must be omitted.
- The cache lives in `data.db`. It skips answers whose serialized JSON exceeds
  1,000,000 UTF-16 code units. A save removes entries last checked over 30 days ago.

### Serving over HTTP

A method answers plain HTTP
when its `http` option names an address, with who may call it there. A stream
or a method with an `approve` is never served, since no one is there to watch
or answer.

```ts
today: method({
  description: "Today’s sales from the shop API",
  effect: "read",
  cache: { fresh: "5m" },
  http: { device: "key" },
  inputSchema: z.object({}),
  outputSchema: z.object({ total: z.number() }),
  execute: async (_, ctx) => {
    const response = await fetch("https://shop.example/sales/today", { signal: ctx.signal });
    if (!response.ok) throw new Error("Could not read sales");
    return z.object({ total: z.number() }).parse(await response.json());
  },
}),
```

| Address | Where | Reached at |
| --- | --- | --- |
| `device` | This machine's loopback and its Apple containers' gateways, port 47444; Docker Desktop's containers reach it through `host.docker.internal` | `http://127.0.0.1:47444/<plugin>/<method>` |
| `public` | The environment's own name, through the tunnel | `https://h-<host id>.repogo.dev/<plugin>/<method>` |

| Access | Who may call |
| --- | --- |
| `key` | Only a caller sending the plugin's key as `Authorization: Bearer <key>`, which the host checks before the method runs |
| `open` | Anyone who reaches the address. On `device` the network is the boundary; on `public` it's anyone with the URL, since a method doesn't see the request's headers to check a signature |

The `public` address is off until the user turns on Public Plugins in the app,
in the environment's settings; until then it answers 404. `device` always works.

An address a method doesn't name answers 404, as do a method that doesn't exist and a missing or wrong key, so callers
can't learn which plugins are installed.

`repogo urls shop` lists each of a plugin's methods served over HTTP with its
URLs, filled in with this host's id.

Each plugin has one key, for all its methods that take one, at both
addresses. `repogo keys shop` prints it, making it the first time; running it
again shows the same key. `repogo keys shop --new` replaces it, and the old
one stops working at once; `repogo keys shop --delete` leaves the methods
answering no one. RepoGo's tools for agents and a plugin's `ctx.host` can't
reach keys, though anything that runs commands as you can run `repogo keys`,
as it can read your plugins' own secrets. The method itself never sees the key.

A POST's JSON body is the input as it is. A GET's query is the input, as
strings, converted where the schema asks for a number or a boolean, and only a `read` may be called that way:
link previews and crawlers fetch any URL they're shown, so a write answers
405 to a GET. The answer is the result as JSON, or `{ error, fields }` with
400 for `VALIDATION`, 403 for `FORBIDDEN` or 404 for `NOT_FOUND`. Any
other error, such as a failed `fetch`, answers 500 `Internal server error`,
since its text may hold a token or a path; the host logs the real one. The
device address takes calls only from this machine and its containers'
networks, and refuses a browser's, since any web page can reach loopback:
call it by an address, `localhost` or `host.docker.internal`, not another name.

A body that isn't JSON answers 400, as does one over 1 MB at the device
address (413 at the public one), and the public address answers 429 to a
caller sending too many. A plugin folder that fails to load answers 502. HEAD is a
GET, and a query key given twice keeps its first value. HTTP calls have no
project, so a method with `project: "required"` can't have `http`. `ctx.caller` is `http` for a public call and `device`
for one at the device address.

When an HTTP caller hangs up, or the public address stops waiting after 60
seconds, `ctx.signal` aborts: hand it to `fetch` and `Bun.spawn` so the work
stops. The public address runs at most 32 calls at once and answers 503 to
another; a call counts until its method returns, so one that ignores the
signal keeps its place until it's done.

An HTTP method has its normal permissions but no calling project. One that starts an agent,
runs an action or calls another method lets its caller do the same. Every
container on this machine reaches every method open to `device`, and so does
every account and app on it. Open only what you'd show anyone who can reach
the address: reads, never a send or a delete.

**A plugin elsewhere that stands in for one here.** `GET /<plugin>` at the
device address lists the methods it serves there with no key, with their
schemas, and `remotePlugin` builds a plugin from it. In a container, a plugin
of the same name whose `app.ts` is only this serves the Mac's plugin, and its
pages, copied or mounted, work unchanged; the code, keys and data stay on the Mac:

```ts
import { remotePlugin } from "@repogo/plugins";
export default await remotePlugin("http://192.168.64.1:47444", "shop");
```

It reads the list when the plugin loads, so it fails to load while the Mac
can't be reached. A page's button for a method the Mac doesn't serve there
fails, as it would for any missing method.

**Never block.** Every plugin runs on one shared thread, so a method that
blocks holds up every other plugin's cards, calls and crons until it
returns, and one stuck in a loop holds them up for good. Run commands with
`Bun.spawn` and `await` them, handing on `ctx.signal`; never `Bun.spawnSync`,
`execSync` or `execFileSync`. Read large files with `await Bun.file(path).text()`
rather than `readFileSync`, and split long CPU work into awaited chunks or a
separate process. Waiting is fine: an `await` that takes minutes holds up
nothing.

```ts
const proc = Bun.spawn(["xcode-select", "-p"], { stdout: "pipe", signal: ctx.signal });
const [out, code] = await Promise.all([new Response(proc.stdout).text(), proc.exited]);
```

## Data

Declare stores at the top level of `definePlugin`. The following examples
pair each declaration with code for a write method. Store names are dynamic.
Use the declared names in `ctx` and check them in tests.

| Kind | Holds | `ctx` | On disk |
| --- | --- | --- | --- |
| `collections` | Records: tasks, notes, settings rows | `ctx.collections.<name>` | Rows in `data.db` |
| `kv` | Keys to values, which may expire | `ctx.kv.<name>` | Rows in `data.db` |
| `streams` | Append-only lines per key: a run's log, a job's output | `ctx.streams.<name>` | `streams/<name>/<key>/*.jsonl` |
| `buckets` | Files, each with its meta | `ctx.buckets.<name>` | `buckets/<name>/<id>/` |

SDK writes validate data. A card subscribed to an uncached read refreshes
when an SDK write touches the data that read used.

### Namespaces

Use lowercase letters, digits, dots and hyphens in `namespace`, starting with a letter. It names where a plugin's data lives: the folder
`~/.repogo/plugin-data/<namespace>/`, holding `data.db` and its streams' and
buckets' files. A plugin with any collection, kv, stream, bucket, cached read
or workflow must name one, or it fails to load. Plugins naming the same namespace share its
data, in any project, so they must declare the same schemas.

Choose distinct store names. The SDK replaces punctuation with underscores
in SQLite table names, so `run-log` and `run_log` can refer to the same
table. Avoid names reserved for SDK tables such as `cached_answers`.

Use schemas that accept their own saved values unchanged. Collection updates
and bucket metadata edits validate the merged record, including fields you
didn't edit. A transform that appends `!` can change `a!` into `a!!` on an
unrelated update. Do that conversion before writing instead.

By convention a project's own data is `<project>.<name>` (`myproject.notes`),
and data meant for every project a bare name (`todos`). That's only a
convention: the same namespace is the same data. Data stays put when a project
moves. A plugin without storage, cached reads or workflows needs no data folder.

### Collections

```ts
collections: { tasks: z.object({ title: z.string(), status: z.enum(["open", "done"]).default("open") }) }
```

```ts
const task = await ctx.collections.tasks.create({ title: "Ship it" }); // { id, title, status, createdAt, updatedAt }
await ctx.collections.tasks.get(task.id);                                // or null
await ctx.collections.tasks.update(task.id, { status: "done" });         // only the fields given change
await ctx.collections.tasks.list({ where: { status: "open" }, orderBy: "updatedAt", order: "desc", limit: 50 });
await ctx.collections.tasks.delete(task.id);
await ctx.collections.tasks.deleteMany({ where: { status: "done" }, offset: 100, limit: 500 }); // done ones past the newest 100, 500 at a time
```

`list` is newest first by default, at most 100 unless `limit` says. The
generated `list` cards and agents call takes `limit` (up to 500), `offset`,
`orderBy` and `order` but no `where`: write a `read` method to filter.
`where` matches top-level fields exactly; `null` matches a missing one.
`orderBy` is `id`, `createdAt`, `updatedAt` or one of the record's own fields, and
`offset` passes over that many first. `deleteMany` takes the same options and
deletes exactly what `list` would return, in one transaction, returning how many.

### KV

```ts
kv: { state: z.object({ step: z.string() }) }
```

```ts
await ctx.kv.state.set("run-42", { step: "build" }, { ttl: "1h" }); // ttl: "30s", "5m", "1h", "7d" or ms
await ctx.kv.state.get("run-42");                                     // { step: "build" }, or null
await ctx.kv.state.entry("run-42");                                   // { key, value, expiresAt, createdAt, updatedAt }
await ctx.kv.state.list({ prefix: "run-", limit: 100 });              // entries in key order
await ctx.kv.state.delete("run-42");
```

Use a JSON value, including a scalar if needed. Generated `get({ key })` returns the whole entry or null. The store’s `get(key)` returns its value or null. A key past its
`ttl` reads as missing at once; a sweep every few seconds deletes it and
refreshes cards. Setting a key again without a `ttl` keeps it until deleted.

### Streams

```ts
streams: {
  runs: z.object({ level: z.string(), text: z.string() }),
  audit: { item: z.object({ text: z.string() }), retain: { age: "90d", bytes: 500_000_000 } },
}
```

A stream is append-only JSON lines, split by key: one key per workflow run, job
or day. Each line on disk is `{ offset, at, data }`, in
`streams/<name>/<key>/<first offset>.jsonl`, a new file each megabyte, so you
can `tail` and grep them.

```ts
await ctx.streams.runs.append("run-42", { level: "info", text: "built" }); // { id: "run-42:0", key, offset, at, data }
await ctx.streams.runs.read("run-42", { from: 0, limit: 100 });
await ctx.streams.runs.end("run-42");   // followers stop and appends fail
for await (const line of ctx.streams.runs.follow("run-42", { signal: ctx.signal })) { console.log(line.data); }
await ctx.streams.runs.keys();          // [{ key, lines, bytes, endedAt, updatedAt }], newest first
await ctx.streams.runs.delete("run-42");
```

`follow` replays the last 100 lines (or from `from`, or the last `last`), then
yields each new one, until the key ends or the signal aborts. Keys start with a letter or digit and can include letters, digits, dots,
dashes and underscores. The limit is 128 ASCII characters.

The defaults are seven days since the last append or end, and 50 MB per
key. Trimming removes whole old segments and keeps the current segment.
`retain: { age?, bytes? }` replaces both defaults. An omitted limit is off.
Use `retain: "forever"` to disable both. Reads skip uncommitted lines.
Deleting a key removes its history. Recreating it starts at offset zero.

### Buckets

```ts
buckets: { photos: z.object({ caption: z.string().optional(), tags: z.array(z.string()).optional() }) }
```

A bucket keeps files, one folder per file named by its id, holding the file
under its own name and its `meta.json`:

```
buckets/photos/
  01a14cd8-ad7a-7000-8773-aa8bff079ece/
    beach.jpg
    meta.json        {"caption": "Sunset", "folder": "2026"}
```

The folders are the truth. Anyone may add a file by making a folder with the
file in it, and change its meta by writing `meta.json`: an agent with its file
tools, a script, Finder. The host indexes the bucket for `list` and `search` when
the folder changes, and rescans it each minute. Meta may be missing or `{}`;
its one reserved field, `folder`, places the file in a folder of the bucket's
own. Each file reads with a `status`:

| `status` | Meta | `problem` |
| --- | --- | --- |
| `ok` | Matches the schema | null |
| `empty` | None, or `{}` | null |
| `invalid` | Fails the schema; kept as written | Why |
| `malformed` | Not a JSON object, or the folder doesn't hold exactly one file | Why |

```ts
const bytes = await Bun.file("beach.jpg").bytes();
const file = await ctx.buckets.photos.put({ name: "beach.jpg", body: bytes, folder: "2026", meta: { caption: "Sunset" } });
// { id, name, folder, path, size, type, meta, status, problem, revision, createdAt, updatedAt }
await ctx.buckets.photos.get(file.id);
await ctx.buckets.photos.list({ folder: "2026", status: "ok", limit: 100 }); // newest first
await ctx.buckets.photos.search("sunset trip");                            // name, folder and meta; words as prefixes
await ctx.buckets.photos.update(file.id, { tags: ["trip"], caption: null }, { revision: file.revision });
await ctx.buckets.photos.move(file.id, { name: "sunset.jpg", folder: "best" });
const image = await ctx.buckets.photos.file(file.id); // a BunFile
await ctx.buckets.photos.delete(file.id);
```

`body` is a string, bytes or a `Blob` (`Bun.file(path)` copies a file). `path`
is the file on disk. `update` merges into the meta, `null` removing a field, and
checks it against the schema; with `revision`, it fails if the file changed
since you read it. Writes through `ctx` are checked; files written by hand are
indexed with their `status` instead.

### Uploads

A card's `<Upload>` lets the user take a photo, record a video, or pick
photos or files on their phone, and hands them to one of your methods as
`files`. Import `upload` from `@repogo/plugins` and declare a bucket such as `buckets: { receipts: z.object({}) }`.

```ts
ingest: method({
  description: "Keep receipts in a month's folder",
  effect: "write",
  inputSchema: z.object({ files: z.array(upload()), month: z.string() }),
  outputSchema: z.object({ added: z.number() }),
  execute: async ({ files, month }, ctx) => {
    for (const file of files) {
      await ctx.buckets.receipts.put({ body: Bun.file(file.path), name: file.name, folder: month });
    }
    return { added: files.length };
  },
}),
```

Each file is `{ id, name, type, size, path }`. `type` is its MIME type, and
`path` is where the host staged it on the environment. The phone sends the
bytes before the call, encrypted like every call, and the call starts once
they've all arrived. A staged file is deleted a day after its last use, so
copy what you keep: into a bucket, as above, or wherever you like. `files` is
always an array, even for one file.

`upload()` accepts only files the host attached to the running call. Input
written by hand, such as an agent's `plugin_call` with a made-up `path`, fails
validation, and so does a call that sends its own `files` alongside the
upload's. A method the upload's method calls with `ctx.call` may pass the
files on. In tests, `app.call("receipts.ingest", { month: "may" }, { files })`
stands in for the host.

### Generated methods

Every collection, kv, stream and bucket a plugin names in `generate` gets
methods named `<plugin>.<name>.<method>`, so a plugin that only declares data can be read and
changed by agents and cards with no code of its own:

| Kind | Queries | Mutations | Stream |
| --- | --- | --- | --- |
| Collection | `list`, `get` | `create`, `update`, `delete` (asks) | |
| KV | `get`, `list` | `set`, `delete` (asks) | |
| Stream | `read`, `keys` | `append`, `end`, `delete` (asks) | `tail` |
| Bucket | `list`, `search`, `get` | `put`, `update`, `move`, `delete` (asks) | |

Call generated methods with objects. For example, a collection takes
`create({ title })`, `update({ id, title })` and `get({ id })`. KV takes
`set({ key, value, ttl? })`. Use `append({ key, data })` and
`tail({ key, from?, last? })` on a stream. Bucket metadata changes use
`update({ id, meta, revision? })`. Qualify the full name in `ctx.call`,
for example `ctx.call("notes.notes.get", { id })`.

A bucket's `put` takes `text`, or `from`, an absolute path to copy: a file in
the calling project outside its dot folders, or one the call's `<Upload>`
staged. Without a calling project, use `text` or a staged upload. A plugin’s
own code can still call `put({ body: Bun.file(path) })` for any file it can
read. An explicit method with a generated method’s name fails the load.

With a one-object method, stream or workflow, a plugin that declares stores
must set `generate`. Use `[]` for none. Always set it on a new data-only
plugin too. Omitting it there selects the older rules and exposes every
store except those in `private`. A store left out of `generate` can still
be used by code in another plugin that shares the namespace.

## Workflows

> **Experimental.** Workflows are new and may change in ways that need edits
> to your plugins: their methods, statuses and options aren't settled yet.

A workflow keeps progress across host restarts. Define it beside `methods`;
`workflow` takes the same required options as `method`, but no `effect`:

```ts
import { definePlugin, workflow, z } from "@repogo/plugins";

export default definePlugin({
  namespace: "myproject.reports",
  kv: { reports: z.object({ title: z.string() }) },
  generate: [],
  workflows: {
    report: workflow({
      description: "Fetch a JSON report and keep its title",
      inputSchema: z.object({ url: z.url() }),
      outputSchema: z.object({ title: z.string() }),
      timeout: "30d", maxOffline: "14d", retention: "30d", // the defaults
      execute: async ({ url }, ctx) => {
        const report = await ctx.step({
          name: "fetch", effect: "read", attempts: 3, timeout: "30s",
          execute: async ({ signal }) => {
            const response = await fetch(url, { signal });
            if (!response.ok) throw new Error(`HTTP ${response.status}`);
            return z.object({ title: z.string() }).parse(await response.json());
          },
        });

        await ctx.sleep("5m");

        return ctx.step({
          name: "save", effect: "write",
          execute: async () => {
            await ctx.kv.reports.set("latest", report);
            return report;
          },
        });
      },
    }),
  },
});
```

For a plugin folder named `reports`, the host generates:

- `reports.report.list({ limit?, status?, path?, openFirst?, cursor? })`: bounded summaries (20 unless `limit` says, at most 100) and a next cursor, from every project, newest started first; `path` keeps to one, and `openFirst: true` puts unfinished runs first, then the last to end. Each has its project's folder as `path`, null for none, and `endedAt` once it ends. A status is `pending`, `running`, `waiting`, `attention`, `completed`, `failed`, `cancelled`, `expired`, `unknown` or `blocked`.
- `reports.report.get({ id })`: one summary, input, result, error, the `actions` it accepts now (`cancel`, `retry`, `restart`) and the latest 20 operations (steps and sleeps), each with `startedAt` and `endedAt`.
- `reports.report.start({ input, key? })`: persist and queue a run; returns its summary immediately.
- `reports.report.cancel({ id })`: persist cancellation intent and abort active work.
- `reports.report.cancelAll({ status?, all? })`: cancel every unfinished run, or only those in one status; returns `{ cancelled }`. For a workflow with `project`, it cancels the calling project's runs, or with `all: true` every project's.
- `reports.report.retry({ id })`: retry a safely failed read step.
- `reports.report.restart({ id })`: start a run that needs attention over from the beginning, on the current code.

These use the existing plugin methods, `ctx.call`, cards and subscriptions.
Only `start` can require a project. Any project can read or act on a run
by id. The namespace is required. `approve` on the workflow asks before its start,
filled from the run's input, and a plain question comes before a restart;
it does not preapprove later host actions. A result that doesn't match the
`outputSchema` fails the run. An unattended workflow refuses
plugin methods that ask. The caller is preserved, and
with `project` on the workflow so is the project it was started from. A start
`key` answers the run already started with it while that run is retained, and
fails with different input. With `project`, each project has its own keys.

Await each step and use a unique, stable name. Keep effects inside step callbacks:
the handler runs from the beginning after recovery, and completed callbacks
return their recorded JSON instead of running again. Steps are sequential;
nesting, overlap and reusing a name fail the run. Return JSON, including an
explicit `null` for a step with no result. Large payloads belong in buckets;
a journal record is limited to 1 MiB, a run journal to 64 MiB. `get` returns null for an input or result whose serialized JSON exceeds
16,384 UTF-16 code units. Check `inputTruncated` and `resultTruncated`.

Use `await ctx.sleep("5m")` between steps for a durable wait. No ID is needed:
the runner identifies each sleep by its position among the workflow's operations.
It saves an absolute wake time, releases the executor, and resumes without
repeating completed steps. Loops and consecutive sleeps each get a separate
position. The first recorded duration wins on replay, even when the expression
that supplied it later changes. Durations follow the SDK convention (strings
like `"5m"` or milliseconds), must be positive, and cannot exceed 365 days.

Always await sleep at the workflow level, outside step callbacks; do not catch
its internal waiting signal or detach background workflow operations. Branch
using recorded step results so replay follows the same operation order.
The original run timeout and `maxOffline` still apply during sleep. A sleep
past the run deadline expires at that deadline; an unavailable environment
resumes only when available and within those limits. `list`/`get` show
`waiting` with `nextAttemptAt` as the wake time, and detail rows identify sleeps
with `kind: "sleep"`. Terminal runs have no pending wake time.

`attempts` counts the first invocation, defaults to 1 and is at most 100. Only
steps with `effect: "read"` may automatically retry; they cannot write SDK data
or call methods that do. Within read steps, use `ctx.mcp` for read-aware host
access; generic `ctx.host`, notifications and agent starts are refused. A read
step's `backoff: { initial, factor, max }` defaults to full jitter with initial `2s`,
factor 2 and maximum `1m`. Steps save JSON. Only the final workflow result has an `outputSchema`. Import `NonRetryable` and throw it for a permanent failure.
Step `timeout` defaults to `5m`. `execute` receives `signal`, `attempt`,
`attempts`, `runId`, `stepId` and an `idempotencyKey` stable across its attempts.
Pass its signal to fetch or subprocess APIs. A timeout aborts cooperatively;
a callback must settle before another attempt can begin.

Write steps get one attempt. An interrupted or timed-out write becomes
`unknown`: its external effect may have happened, and it is never automatically
repeated. Reconcile that effect before starting new work. Cancellation cannot
roll back remote effects. Manual retry only extends the budget of a failed
read, keeps its completed prefix and original lifetime, and rejects cancelled,
expired, unknown, permanent-failure and invalid-result runs.

### When you edit a workflow

An edit does not cancel an active executor. Each new executor loads the
current code and replays recorded operations.

- Keep finished steps in order with the same names and policies. You can
  change a callback or append a step. Existing results are reused. Changing
  a recorded step’s retry or timeout policy can fail replay.
- An edit the recorded steps can't follow, such as a renamed, removed or
  reordered step, stops the run in `attention`: not finished, and not run
  again on its own. Its `error` says which step it expected. `restart` starts
  it over on the current code, running finished steps again, with the same id,
  key and input and a fresh `timeout`. `cancel` or
  `cancelAll({ status: "attention" })` drops it.

Nested workflow starts from inside a run are not supported.

The host resumes work without an open phone or page. `timeout` is a wall-clock
run lifetime, including waits. `maxOffline` expires work when the environment
or workflow service has been unavailable for that long. A persistent network
outage is also tracked when the environment has no nonlocal network address;
this passive check does not probe external services or prove internet access.
Individual API failures use the step's retry budget. The host records expiry on its next wake.
Shutdown suspends work without recording user cancellation. A finished run's
journal stays until its `retention` passes. Admission refuses new runs above
its storage budget rather than evicting active history. Missing or corrupt
journals block execution. The default environment-wide budget is 512 MiB.
Each unfinished, blocked or attention run reserves 130 MiB for its journal and
one snapshot of its state, including while sleeping. This admits at most three
unfinished runs, fewer when retained history consumes the remaining space;
admission reports storage full. Checkpoint replacement temporarily keeps both
snapshots, so peak disk use can exceed that reservation. The admission budget
is not a free-disk guarantee.

For integration tests, import `testWorkflowRuntime` from
`@repogo/plugins/testing` and pass the fixture's plugins directory. It uses real
temporary storage and a subprocess per run, as the host does. Call the same lifecycle methods,
use `await app.wait("reports.report", id)` to await a terminal/blocked run, and
`await app.close()` afterward. The plain `testRuntime({ plugin })` helper
does not execute durable workflows.


## Crons

What runs with no one looking is listed in one file the user owns,
`~/.repogo/crons.json`, not in a plugin's code: a repo you clone can't schedule
itself. Each line names a plugin, one of its methods and a schedule:

```json
[
  { "plugin": "incidents", "method": "watch", "schedule": "*/5 * * * *" },
  { "project": "~/code/shop", "plugin": "backup", "method": "run", "schedule": "0 3 * * *", "timezone": "America/New_York" },
  { "plugin": "digest", "method": "send", "schedule": "0 9 * * 1-5", "enabled": false }
]
```

| Field | What |
| --- | --- |
| `plugin`, `method` | The plugin's folder name and one of the methods it wrote (not a generated or workflow one), called with `{}` as a tap would |
| `project` | The folder of the project it runs for, absolute or starting `~/`; needed for a method with `project: "required"`. The host also accepts `path`. If both names are present their values must agree |
| `schedule` | A cron: five fields (minute hour day-of-month month day-of-week), or six with seconds first (`*/5 * * * * *`); each `*`, a number, a range, a list or a step |
| `timezone` | Defaults to the environment's |
| `enabled` | `false` keeps the line without running it |

The host reads the file every minute and when the agent lists plugins.
A worker opened only for schedules imports just the plugins they name, and
any other plugin the first time one of them calls it with `ctx.call`.

Use numbers for months and weekdays. Sunday is 0 or 7. If both day fields
are restricted, either may match. The scheduler skips overlapping runs and
runs more than two minutes late. It never retries a failed call or replays
a backlog.

Invalid JSON or unknown fields pause the file. A bad schedule, an invalid
method or a duplicate method for the same project has its own `error` in
`plugins`. Other valid entries can still run. Each job reports `nextRunAt`,
`lastRunAt`, `lastError`, `lastDurationMs` and `runs`. A read that checks
`ctx.plugins()` subscribes to changes when a job starts or ends.

Schedule something only when the user asks for it. Plugins share a thread: code
that blocks it holds up every other cron, and the host's log names the crons
that were running when it happened.

## Logging

Write `console.log` (or `warn`, `error`, `debug`); nothing else is needed. The
host keeps every line with the plugin, the method and the call that wrote it,
who called (`card`, `agent`, `cron`, `code`, or `http` and `device` for HTTP), and the chat for an agent's call, plus
the arguments as JSON. An error a method throws, or one nothing caught, is
kept too, with its stack. Read them with the agent's `plugins_logs` tool, or
from a plugin with `ctx.host("plugins.logs", …)` for a card to show:
`plugin`, `level` (that level and worse), `method`, `since`, `until`, `query`
(a substring) and `limit` narrow it. The `plugins` tool shows each plugin's
`errors` in the last hour. Lines older than 7 days go, and the oldest hours of
the noisiest plugin once the log passes 2 GB. A line is cut at 8 KB: a payload
belongs in the plugin's own data, not its log.

## The context

Every method and handler gets `ctx`:

| Field | What |
| --- | --- |
| `plugin` | The plugin's name |
| `caller` | Who started the call: `card`, `agent`, `cron`, `code`, or a request at the public (`http`) or device (`device`) address |
| `project` | The calling project, `{ path }`; only in a method with `project`, see below |
| `collections`, `kv`, `streams`, `buckets` | The plugin's data |
| `call(method, input)` | Runs a method of a plugin in the same folder; `"open"` is this plugin's own |
| `plugins()` | The plugins in the same folder, with their methods |
| `host(method, params)` | Runs a host method available to plugins (`git.status`, `chats.list`, `actions.run`, …); others fail with `FORBIDDEN`, and so does a host write called from a read. One that doesn't exist fails with `INTERNAL`. It's how a host read reaches a card, which can't call the host's methods itself |
| `mcp(server, tool, input)` | Runs a tool of an MCP server the user connected in RepoGo and switched on for the calling project; only in a method with `project`, see below |
| `notify({ title, body, page?, url?, collapse?, priority? })` | Alerts every paired phone; a tap opens `url` (an `https` or `itms-services` link) if set, else `page`, and alerts sharing `collapse` replace each other. `priority: "high"` is for what the user must act on soon (a site down): Time Sensitive on iOS, breaking through Focus, and the "Needs you" channel on Android |
| `activity({ id, title, body?, page?, symbol?, tint?, label?, compactLabel?, progress?, timer?, status? })` | Shows or updates a Live Activity on every paired phone; see below |
| `ask({ title, options?, card?, timeout? })` | Asks the user on their phones and waits: the option picked and the card's state; see [Asking the user](#asking-the-user) |
| `agent(prompt, { agent, project?, title?, timeout?, permissionMode? })` | Starts a chat with `prompt` and waits for the agent's whole answer: `{ chatId, text }`; see below |
| `signal` | Aborts when a stream's card goes, or when an HTTP caller leaves before a read or write answers |

A card does not automatically refresh when data read by `ctx.host` changes.
`ctx.plugins()` returns the loaded plugins. Method details have `inputSchema`
and `outputSchema`, `strictOutput` and cache durations in milliseconds.
The raw manifest spells open HTTP access `"none"`. Use `"open"` in a new
method definition.

### The calling project

Every plugin serves every project. A method that works on the one it was called
from says so with `project`, and then finds it in `ctx.project`:

```ts
folder: method({
  description: "Show the calling project folder",
  project: "required",
  effect: "read",
  inputSchema: z.object({}),
  outputSchema: z.object({ path: z.string() }),
  execute: (_, ctx) => ctx.project,
}),
```

| `project` | `ctx.project` | `ctx.mcp` | `ctx.agent` | Called with no project |
| --- | --- | --- | --- | --- |
| `"required"` | `{ path }` | Yes | Runs there unless told where | Refused before it runs |
| `"optional"` | `{ path }`, or null | Fails when null | Needs its own `project` when null | Runs |
| Left out | Not there | Not there | Needs its own `project` | Runs |

A chat, a page and a schedule's line may each have a project; an HTTP call and
an app at the plugin's own MCP address have none. Home isn't one. The host
fills the project in, so it's never an input: it decides which MCP servers and
files a call reaches, which isn't the caller's to choose. A plugin that also
takes a project by name has an input of its own for that.

`ctx.call` passes the project on only from a method that has the setting, so
what a method calls works the same from a schedule as from a chat. Handlers in
`on` get none. `ctx.notify`, `ctx.activity` and `ctx.ask` need no setting.

The folder may be a worktree's, which goes away, so don't keep it as an id. In a
helper of your own, `Context` is what every method has, `Context<"required">`
and `Context<"optional">` what those have.

### An agent's answer

`ctx.agent` asks an installed agent and waits for its reply. Use an agent
name from `agents.list`. Here a project check looks for a failed build marker.

```ts
watch: method({
  description: "Investigate a failed build",
  effect: "write",
  project: "required",
  inputSchema: z.object({ agent: z.string() }),
  outputSchema: z.string().nullable(),
  execute: async ({ agent }, ctx) => {
    if (!await Bun.file(`${ctx.project.path}/build.failed`).exists()) return null;
    const { text, chatId } = await ctx.agent("Explain why the build failed.", { agent });
    ctx.notify({ title: "Build failed", body: text, page: `chat:${chatId}`, priority: "high" });
    return text;
  },
}),
```

To schedule this example, give `agent` a default so the method accepts `{}`.
The chat uses the calling project unless you supply a folder in the agent options. It is a normal
chat in the list, whoever called the plugin. It waits up to `timeout`
(10 minutes unless said) and then throws, naming the chat, which keeps
running. The same two host methods are there by hand: `ctx.host("chats.start", …)`
and `ctx.host("chats.wait", …)`, for a chat you want to link to rather than wait for.
Give `chats.start` a `parent_id`, a chat's id as `chats.wait` or `chats.list` answers it, to
start the chat under that one: it stays out of the list and shows in the parent's Threads.

### Live Activities

`ctx.activity` puts a card on the Lock Screen and in the Dynamic Island.
Its `title`, `body` and `page` are a notice's, and the plugin sets
everything else too. Send the whole state each time: the same `id` updates
it, a field left out takes its default, and `status: "done"` or `"failed"`
ends it with that state, left up for 15 minutes:

```ts
// In the execute of a write that deploys `project`:
const steps = ["Build", "Test", "Deploy", "Verify"];
const page = `~/.repogo/plugins/deploys/pages/index.ui?project=${project}`;
const show = (current: number, body: string) =>
  ctx.activity({ id: `deploy:${project}`, title: `Deploying ${project}`, body, page,
    symbol: "shippingbox", progress: { kind: "steps", steps, current } });
await show(0, "Building");
// …
await ctx.activity({ id: `deploy:${project}`, title: `${project} is live`, body: "web.app", page,
  status: "done", symbol: "globe", tint: "blue", label: "Live",
  progress: { kind: "steps", steps, current: steps.length } });
```

| Field | Unless said |
| --- | --- |
| `body` | No line under the title |
| `page` | A tap opens the app |
| `symbol` | `circle.dotted`; a check once done, a cross once failed |
| `tint` | White; green once done, red once failed |
| `label` | "2 of 4", "40%", "Done" or "Failed"; `""` hides it |
| `compactLabel` | The `label`, else "2/4" or "40%" |
| `progress` | None. `{ kind: "steps", steps, current }` draws a segment per step, the ones before `current` complete; `{ kind: "bar", value }` a bar from 0 to 1 |
| `timer` | `{ kind: "elapsed" }` from the first start. `{ kind: "countdown", endsAt }` counts down to a Unix ms time and ends nothing; `{ kind: "none" }` hides it |

- The phones get the latest state at most every 5 seconds; a start and an end go at once.
- A state that comes to more than Apple's 4 KB as a push is refused.
- A plugin shows at most two at once; one left without an update for an hour stops counting.
- A read can't call it, as it can't write.
- The text reaches Apple and RepoGo's relay as is, as a `notify` alert's does: keep secrets out of it.

### MCP servers

Use `ctx.mcp` with the server key shown in RepoGo. It uses the connected
account and returns the tool’s structured content, or its text if there is
none. It parses text that contains JSON.

For example, suppose a server named `shop` offers a `list_customers` tool.
Check the response before reading it. `ctx.mcp` returns `unknown`.

```ts
const customers = z.array(z.object({ id: z.string(), email: z.string().nullable() }));
const listCustomers = method({
  description: "The newest customers",
  project: "required",
  effect: "read",
  inputSchema: z.object({ limit: z.number().int().min(1).max(100).default(20) }),
  outputSchema: customers,
  execute: async ({ limit }, ctx) => {
    const list = await ctx.mcp("shop", "list_customers", { limit });
    return z.object({ data: customers }).parse(list).data;
  },
});
```

A read may run only the server's read-only tools, as a card's `Data` may. A
tool marked destructive runs only from a method with an `approve`, or one
called from it with `ctx.call`: the user's answer to that question is its
yes. A refusal throws `FORBIDDEN`; a tool's own error throws `INTERNAL` with
its message. Only servers switched on for the calling project answer, so the
method has `project`, and a cron's line names one.

## Events

Handlers in `on` run after the events they name:

```ts
on: {
  "photos.created": async (file, ctx) => { /* caption it */ },
  "tasks.updated": async ({ before, after }, ctx) => { /* … */ },
}
```

| Source | Events |
| --- | --- |
| Collection | `<name>.created` (the record), `<name>.updated` (`{ before, after }`), `<name>.deleted` (the record) |
| KV | `<name>.created`, `<name>.updated`, `<name>.deleted` (the entry) |
| Bucket | `<name>.created`, `<name>.changed` (file content changed), `<name>.metaChanged`, `<name>.deleted` (the file) |
| Successful non-stream method | `<method>` (`{ input, result }`) |

Names leave out the plugin's own, and one nothing sends fails the load.

Changes to a bucket's folder made by hand emit too, once the host sees them;
streams emit none. Shared KV stores and buckets can also notify other plugins
using the same store in the worker. A slow handler can delay a call.
Events run in memory: none is retried, and a handler that throws is logged.

## Serving as an MCP server

Set `mcp` to serve a plugin to connected apps. You can include instructions.

```ts
export default definePlugin({
  title: "Deploys",
  mcp: { instructions: "Ship and roll back this team's services." },
  methods: { /* … */ },
});
```

Its address is `https://h-<host id>.repogo.dev/mcp/<plugin>` (`plugins.get`
answers it as `mcp_url`). An app added there signs in through RepoGo, and the
phone shows that it wants this plugin only; the app's access reaches nothing
else. Each method and generated method is a tool, but for one with
`project: "required"`, since the app calls from no project. It is named without the plugin
(`tasks_list`), with its input as the schema. Reads carry a read-only hint. Methods with an approval question carry a destructive hint. A method
with `approve` asks the user on their phone, and the call waits for the answer. A stream answers what arrives in its first seconds. It is
served only while the user has Connected Apps switched on for the environment.

## How cards and agents reach a plugin

**Agents** use two tools. `plugins` lists every plugin with a line per method
(its effect, whether it asks first, its input's fields, optional ones ending
in `?`, and what it answers, a list in brackets), and every line of `~/.repogo/crons.json` with how it's going.
`plugins` with `plugin` set answers that plugin in full: each method's input
and output JSON Schema, `approve`, its `storage` (each bucket's and stream's
folder), the pages that show its methods, and the cron lines naming it.
`plugin_call` runs one. Inspect a method's schemas before naming it in a card:
the output's are the fields a card reads. Do not execute writes just to
check a card; run them only when the user's task calls for that action.

**Cards** name methods as `plugin:<plugin>.<method>`. A `Data` element runs a
read, or follows a stream, and redraws when its data changes. `Button`,
`Item` and `Swipe` actions call methods; on iOS and Android, `Toggle` can call
one on a user flip. `Upload` calls a plugin method with staged files. Params must match
the discovered input schema. These fragments assume `q` and `note` are supplied
by the enclosing card:

```xml
<Data name="photos" method="plugin:gallery.photos.search">
  <Param name="query" value="{{q}}"/>
  <List>
    <Section label="Photos">
      <Each in="photos" as="p"><Item label="{{p.name}}" subtitle="{{p.meta.caption}}"/></Each>
    </Section>
  </List>
</Data>
<Button label="Mark done" action="plugin:notes.notes.update">
  <Param name="id" value="{{note.id}}"/>
  <Param name="done" value="true" type="boolean"/>
</Button>
```

### Saving from a switch

Prefer SDK storage for plugin-owned data. A store named in
`generate` gets methods; ordinary saves do not need a custom write method. For example:

```ts
// ~/.repogo/plugins/preferences/app.ts
import { definePlugin, z } from "@repogo/plugins";

export default definePlugin({
  namespace: "myproject.preferences",
  kv: { flags: z.boolean() },
  generate: ["flags"],
});
```

On iOS and Android this card saves through the generated `preferences.flags.set` method:

```xml
<Toggle name="alerts" label="Notifications" value="false"
        action="plugin:preferences.flags.set">
  <Param name="key" value="alerts"/>
  <Param name="value" value="{{alerts}}" type="boolean"/>
</Toggle>
```

The example starts at a literal `false`; it does not load a saved value.
`Toggle.value` is not a data binding. A page parameter with the declared state
name can supply an initial value; read existing settings before opening the
page with that parameter. User edits then take precedence.

Only a user flip calls the method, with the new value. The switch is disabled
while saving or awaiting confirmation. Failure or cancelled confirmation rolls
back its own edit; a newer edit is preserved. Errors appear beside the control.
An optional local `then` runs after success. Without `action`, a Toggle stays
local. The desktop app doesn't run a Toggle's action yet: there it changes only
the card's own state.

Inside plugin code, `ctx.kv.flags.set("alerts", true)` saves the same value.
The generated `preferences.flags.get({ key: "alerts" })` returns an entry with
`value` and timestamps, while `ctx.kv.flags.get("alerts")` returns the value alone.

### HTML pages

Prefer a `.ui` page: its controls are the app's own. Write `pages/<page>.html`
for what cards can't draw, such as a chart of your own or a canvas. A card
opens it with `page:~/.repogo/plugins/<name>/pages/<page>.html`. It is a whole
document that may load from the web, and it has no Tailwind or icons built in.

Its `data-` attributes do what a card's do, with the same methods, actions,
tests and `{{…}}` filters. HTML an agent draws in a chat reply takes the same
ones:

```html
<div data-state="q="></div>
<input data-bind="q" placeholder="Search">
<div data-load="plugin:notes.search" data-name="notes"
     data-input='{"query":"{{q}}"}' data-debounce="300">
  <p data-loading>Loading…</p>
  <p data-empty>No notes</p>
  <p data-failed="problem">{{problem.message}}</p>
  <template data-each="notes" data-as="note">
    <p>{{note.title}}
      <button data-action="plugin:notes.archive" data-input='{"id":"{{note.id}}"}'>Archive</button></p>
  </template>
</div>
```

| Attribute | Does |
| --- | --- |
| `data-load`, `data-name` | Reads a method and keeps it live; the name its answer is read by, which is required. At most 16 loads a page |
| `data-input` | The input of a load or an action, as JSON. `{{…}}` inside quotes is text; outside them it goes in as the value it is, as a number, `true` or `false`, or a list needs: `{"q":"{{q}}","days":{{days}}}` |
| `data-when`, `data-debounce`, `data-keep` | As on a card's `Data` |
| `data-loading`, `data-empty`, `data-failed="problem"` | Shown in that phase of the load around them |
| `<template data-each="path" data-as="row">` | Repeats its content per element. `data-key` is `id` unless said |
| `data-action` | What a tap on a button, or a form's submit, runs: `plugin:`, `mcp:`, `set:`, `toggle:`, `copy:`, `share:`, `open:` or `file:`. A form sends its fields by `name` |
| `data-then` | A `set:` or `toggle:` once the action succeeds |
| `data-state="name=value"`, `data-bind="name"` | Declares a state, one per element; ties a field to it |
| `data-if`, `data-else-if`, `data-else` | On siblings: the first that passes shows |
| `data-show`, `data-selected`, `data-enabled` | As on a card's elements |

The page's element gets `data-status` (`running`, `done`, `failed` or
`declined`) for its styles, and why a run failed is written under it. `send:`,
`append:`, `chat:` and `page:` work in a chat reply and not on a plugin's page,
which has no chat to act on.

**From a script**, `window.repogo` does the same:

```js
const stop = repogo.load("plugin:notes.search", { query: "" }, (notes, error) => draw(notes, error));
const answer = await repogo.call("plugin:notes.stats", { days: 7 });
if ("error" in answer) console.error(answer.error.message);
button.onclick = () => repogo.call("plugin:notes.archive", { id });
copyButton.onclick = () => repogo.action("copy:Done");
repogo.onTheme((theme) => { /* the app's colors, now and on each change */ });
```

`load` keeps a read live until the function it returns is called. `call` and
`action` answer `{ result }` or `{ error: { code, message, field_errors? } }`
and don't reject for a refusal. A script reads whenever it likes. Anything
else runs only as the user taps or types in the page, and otherwise answers
`NEEDS_TAP`. The types are in `page/repogo.d.ts`.

**Approvals are the app's.** A page never confirms a call. When a tap runs a
method with an `approve`, the app asks its question, and a no leaves
`data-status="declined"`, or answers a script `DECLINED`. A method whose code
calls `ctx.ask` shows its sheet over the page while it runs.

## Errors and approvals

Throw `new MethodError(code, message, fieldErrors?)` for a failure the caller
should read: `VALIDATION`, `NOT_FOUND`, `FORBIDDEN` or `INTERNAL`.
`fieldErrors` maps a JSON pointer (`"/minutes"`) to its message, and reaches an
HTTP caller as `fields`. Input that fails its schema answers `VALIDATION` with
a message per field. Anything else thrown is
`INTERNAL` with its message. An HTTP caller gets only the first three in their
words; `INTERNAL` reaches it as `Internal server error`
([Serving over HTTP](#serving-over-http)).

A method's `approve` is the question asked before it runs. `{{field}}` in it
is filled from the call's input, so it can say what it acts on:
`approve: "Restart {{machine}}?"`. A `destructive` method must have one.

- **A tap on a card or an HTML page** always asks it first, in the app.
- **An agent's `plugin_call`** asks it in the chat, as a tool approval, and runs
  the method only on the user's yes, in every permission mode.
- **An app outside RepoGo** asks it on the user's phone.
- **The voice agent** asks before every call that isn't a `read`, with or
  without an `approve`.
- **Plan mode:** an agent's call to any method that isn't a `read` is refused,
  with or without an `approve`.
- **Code:** `ctx.call` from plugin code skips it, but a workflow or a cron, with
  no one there to answer, refuses methods that ask, however deep the call.
  Put `approve` on the method called directly. A nested question does not
  grant approval for destructive MCP tools. A cron can use `ctx.ask` for a
  choice inside a write method.

`approve` is one line and a yes or no. For your own buttons, or for something
the user fills in, ask from the code with `ctx.ask`
([Asking the user](#asking-the-user)).

In full access an agent can run commands without asking, so there the
question catches a careless call rather than stopping a determined one.

### Asking the user

A plugin's own code can put a question on the user's phones and wait for the
answer, from a method, a cron or an HTTP call:

```ts
const answer = await ctx.ask({
  title: "Name the new environment",
  card: `<Input name="name" label="Name"/>
         <Select name="region" label="Region" options="us-east|eu-west"/>`,
  options: [{ id: "create", label: "Create" }, { id: "cancel", label: "Cancel", role: "cancel" }],
  timeout: "30m",                          // default 10m, at most a day
});
// { option: "create", state: { name: "Studio", region: "us-east" }, cancel: false }

const { cancel } = await ctx.ask({ title: "Redeploy main?" });  // false only for Allow
```

- **`options`** are the buttons, in order: the first without a `role` is the
  main one, `destructive` draws as a warning, and `cancel` is the way out.
  Left out, they are Allow and Deny. A Cancel is added when none is the way
  out, so there always is one. Up to six.
- **`card`** is the sheet's body, in card markup: what to show and fields to
  fill in. The answer's `state` is every state name in it and its value, as
  text. A question's card only shows and collects, so it takes a short list
  of elements: `Text`, `Badge`, `Icon`, `Divider`, `Spacer`, `Progress`,
  `Col`, `Row`, `Grid`, `List`, `Section`, `Item`, `Button`, `If` / `ElseIf` /
  `Else`, `State`, and the fields `Input`, `TextArea`, `Select`, `Radio`,
  `Tabs`, `Toggle` and `Slider`. Anything else is refused when you ask: no
  `Image`, `Markdown` or `Data`, whose addresses could carry what the user
  typed off the phone, no action but `set:` and `toggle:`, and no field named
  like a secret.
- **Rules are the fields' own attributes.** `required="true"` on any field;
  `min` and `max` on a number (`<Input type="number">`, a `Slider`); a
  `Select`, `Radio` or `Tabs` takes only its `options`. A required `Toggle`
  must be on, as a required check box must be ticked ("I understand this
  deletes the data"). The host checks every
  answer against them and sends a bad one back to the sheet with the field
  marked, so your code only gets answers that passed. The way out skips them.
  A required field can't be hidden (`show=`, inside an `If`).
- **The answer** names the option's `id`, never its label. A no, a wait that
  ran out and a question the host withdrew all answer `cancel: true` with the
  way out's `id` and an empty `state`; `reason` says which when nobody picked
  (`expired`, `cancelled`, or `busy` when the plugin already has three open).
  Nothing throws for a no. `by` is the device that answered.
- **Check the state.** It is what the user typed, as text: parse it as any input.
- **Not from a read or a stream:** a card showing one would ask on every refresh.
- **Never ask for a key or a password.** An answer isn't stored as a secret is.
- **Two askers, two questions.** A method's `approve` is the caller asking
  the user's leave to run it: an agent's call asks in its chat, a card's tap
  on the spot. `ctx.ask` is the plugin asking for a choice or input once it
  runs, on the sheet. A method may have both when they ask different things
  ("Run the release?" then "Submit, or Submit and Expedite?"); asking the same
  thing twice is the mistake.
- **Only a paired device answers,** by a tap on its sheet: not an agent, the
  command line or another plugin.
- **A tap's question goes to the device that tapped.** When a card, a page or
  the phone's voice agent started the call, only that device sees and answers
  the sheet, and it is alerted only when its app isn't connected. An agent's
  call, a schedule or a webhook has no such device: every phone is asked.
- **A question ends with the host.** It is saved, so it is answered once and
  kept as history for 30 days, but a host restart ends it as a cancel: the
  call that waited is gone. In a workflow ask inside a write step and return
  the answer as JSON. Replay reuses a completed step. Interruption before
  the result is saved can leave the write’s outcome unknown.
- **An HTTP caller rarely waits.** A webhook should answer its caller and
  start a workflow that asks.

## Testing

`@repogo/plugins/testing` runs plugins as the host does, with real data in a
temporary folder; `host` and `mcp` stand in for the host's methods and the
user's MCP servers:

```ts
import { expect, test } from "bun:test";
import { testRuntime } from "@repogo/plugins/testing";
import notes from "./app";

test("notes clear needs approval", async () => {
  const app = await testRuntime({ notes });
  try {
    await app.call("notes.notes.create", { text: "hi" });
    await expect(app.call("notes.clear", {}, { confirmed: false }))
      .rejects.toMatchObject({ code: "CONFIRM" });
    expect(await app.call("notes.open")).toHaveLength(1);
    expect(await app.call("notes.clear", {}, { confirmed: true })).toEqual({ deleted: 1 });
  } finally {
    await app.close();
  }
});
```

`project` is a folder to call from; without it, calls have no project. `call`
takes `{ confirmed?, caller?, project?, chat?, files? }`; leaving
`confirmed` out runs a method with an `approve` without asking, as `ctx.call` does.

Use `app.setCrons([{ plugin: "notes", method: "open", schedule: "* * * * *" }])`
and `await app.tickCrons(Date.now() + 60_000)` to test a schedule. Test entries
use `root` for the project. Inspect `app.notices`, `app.logs` and `app.manifest()`.

`ctx.ask` reaches the host as `approvals.ask`, so `host` answers for the user.
`decision` is `allowed`, `denied`, `expired`, `cancelled` or `busy`:

```ts
import { testRuntime } from "@repogo/plugins/testing";
import lab from "./app";

const app = await testRuntime({ lab }, {
  host: (method) => method === "approvals.ask"
    ? { decision: "allowed", option: "create", state: { name: "Studio" } }
    : null,
});
try {
  // Call your method here and check its result.
} finally {
  await app.close();
}
```

## Plugins written before 0.2

The positional forms still run. A positional method defaults to a write,
and its output schema describes the answer without parsing it. Its optional
`approveUpTo` can skip an agent’s question in more permissive chat modes.
A tap still asks. New definitions use one object.

| Before | Now |
| --- | --- |
| `method(input, run, { output, … })` | `method({ inputSchema: input, outputSchema: output, execute: run, … })`, with `description` and `effect` |
| `cached(input, run, { fresh, shared, timeout })` | `method({ effect: "read", cache: { fresh, shared, timeout }, … })` |
| `stream(input, run)`, `workflow(input, run, options)` | `stream({ … })`, `workflow({ … })` |
| `ctx.step.run(name, run, { kind: "query" })` | `ctx.step({ name, effect: "read", execute: run })`; `"mutation"` is `"write"` |
| `private: ["audit"]` | `generate`, naming the others |
| `http: true`, `"none"` | `http: { public: "key" }`, `"open"` |
| `ctx.choose(title, options)`, `ctx.approve(title)` | `ctx.ask({ title, options })` |
| `ctx.log(…)` | `console.log(…)` |
| `ctx.emit(event, payload)` | Call the method the handler would run |
| `ctx.root` | `project: "required"` or `"optional"`, then `ctx.project.path` |
| `cache`'s `shared: true` | Nothing, unless the method has `project` |
| `approveUpTo` | None: an `approve` asks in every mode |

A workflow in the older form counts as `project: "optional"`. Calls entirely
in the positional form keep their implicit MCP confirmation when a nested
method declares `approve`. Put the question on the entry method when migrating.

`remotePlugin` is unchanged. A plugin may mix both forms; the first one-object method, stream, workflow
or `generate`, brings the new rules for the whole plugin: `generate` in place of
`private`, and no field or event that doesn't exist.
