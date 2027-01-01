# RepoGo host (Go)

Applies to everything in this repo. Checked out as `apps/host` inside the RepoGo
app repo, that repo's root `AGENTS.md` and internal notes apply too.

One Go module (`github.com/repogoapp/host`): the `repogo` host binary and the three hosted
services, the relay (`hrelay`), the push service (`push`) and the tunnel gateway (`tunnelgateway`). `README.md` is the
public, customer-facing page. No hosted database and three small services are the point; keep
it that way.

## Never

- Do not build or test unless asked; say what you changed and what you did not run.
- Do not read, print, or echo env files, secrets, or credentials.
- Do not break a shipped phone or a released host: a phone talks to hosts older and newer than
  itself, so every change to a method or event must work in both directions
  (`HOST-MIGRATIONS.md`, "The wire"). Inside the host, replace the old path and delete it; no
  shim outlives the phones that need it.
- Do not rename or retype a `state.db` column: `openState` refuses to start on a column whose
  shape differs from `state.sql`, and a rename leaves the old rows in a column nothing reads.
  Add only nullable columns (it adds them on start); fix a misleading name in code and its
  `state.sql` comment instead, as `project_marks.pinned_at` is read only as "pinned". A column or
  table `state.sql` no longer names is kept and logged, never dropped, so a host an update
  rolled back to still starts with a newer host's rows intact. When a real reshape can't be
  done that way, add a `user_version` migration runner then, append-only, not before.
  `HOST-MIGRATIONS.md` covers all three databases and keeping old and new phones working.

## Chats: read first

- `docs/chat-storage.md` before changing `store`, `chatsync` or how messages are read: the ids, `chat_sessions`, `forks/`, the import, deletes.
- `docs/chat-switching.md` before changing sends, forks, agent switches or the queue: the cases, why each works as it does, known limits, what to test.

Update them in the same change.

## Testability

Everything shipped must be testable with repeatable tests on temporary data, never
the developer's real accounts or `~/.repogo`. Entry points: `go test ./...`
here (including `internal/rpc/conformance`) and, in the app repo,
`swift test --package-path ../swift/Packages/RemoteTransport`. The tests that read
the iOS client (`../swift`) skip in a host-only clone. The emit catalog test reads
the client, so renaming an event means changing both sides.
Changing an event's fields means `go test ./internal/emit -update`: it rewrites
`docs/events`, which RemoteTransport's tests decode with the app's types. The
same holds for methods: `go test ./internal/rpc/conformance -update` rewrites
`docs/host-methods.md`, `docs/methods`, and RemoteTransport's
`HostContract/HostAPI.swift`: params and result as Swift types for the methods in
`clientcontract.methodExports` (all of them cost the App Clip about 1 MB). Those
only the full app names (`appOnlyExports`), the events only it subscribes to
(`appOnlyEvents`) and the types only they reach go to a target of their own instead,
`Packages/RemoteTransport/Sources/HostAppContract/HostAPI+App.swift`, which the Clip doesn't link. Export a
new method or event, list it there too if the Clip never names it, then rerun `-update`. The same run writes the Android
client's `HostAPI.kt` (events included) and the desktop client's `HostAPI.ts` from the same types and names.

## Code standards

The least code that does the job. Read the nearest existing examples and match
them; comments explain why, in one line, only where it isn't obvious.

1. Comments state a reason, never a history ("used to", "no longer", "previously").
2. No comment longer than five lines; a longer decision goes in the work's plan.
3. The second copy is the trigger: needing something twice moves the first to a shared place.
4. No code behind a constant `false`, no fields nobody sets or reads, no nil-defaulting of injected deps.
5. Docs move with code: `docs/host-methods.md`, `docs/host-events.md` and the Roles table match `ls internal` and the router. This repo is public: `README.md`, comments and docs carry no plan numbers, internal paths or references to other RepoGo repos.

## Roles — one sentence per layer

| Package | Role | Smell |
| --- | --- | --- |
| `jsonrpc`, `handshake`, `wirecodec`, `tunnelwire` | Wire structs, codes and the per-message codec, no other behaviour; `tunnelwire` is what the host and the tunnel gateway say to each other | any import |
| `chatwire`, `wirejson` | What leaves the host: a chat's transcript as the phone receives it, and required arrays at JSON boundaries | parsing transcripts |
| `wsserver`, `wsconn`, `passthrough`, `hosttls`, `redial`, `hostclient`, `api` | Move bytes: server (and its `/stream` media sockets, direct or through the relay), shared WebSocket connection, the relay that pipes phones' TLS and the host's link to it, the host's pinned TLS key, the one reconnect loop, the Go client (`repogo watch`, tests), loopback HTTP onto `rpc` | knows what a chat is |
| `pushservice` | A push as one signed HTTPS request: the host's client and the service's handler | the phone's grant, delivery |
| `pushgate` | The sending side of a push, in the push service and, for older hosts, the relay: the phone's grant, rate limits, APNs and FCM, Play Integrity | host state |
| `tunnelgateway` | The gateway's side of a tunnel: each host's socket and its proof, forwarding visitors' requests and WebSockets, the response cache, rate limits, the Upstash rows | host state, imports from the host beyond `tunnelwire` |
| `appattest` | Verify Apple app attestation and assertions for push authorization | app or host state |
| `pushseal` | Seal a push for one phone's key (`docs/push-seal.md`); the phones open it | imports from the host, keys of its own |
| `rpc`, `rpc/<family>` | One method → one core call; typed params and result, access and lifetime on the `rpc.Add` line. Thin | logic a second transport would copy |
| `rpc/registry` | Wiring table only; every service required | needs helper funcs |
| `host` | Build and wire every service (`New`), admit devices (`Listen`), run owned workers (`Start`), stop admission, cancel, wait, then close storage (`Close`) | a second assembly anywhere else |
| `testhost` | `host.New` on temporary dirs with process-level integrations stubbed | wiring of its own |
| `chatswitch` | Decide whether an explicit provider change can proceed | transport, storage or provider calls |
| `chat` | Chat workflows: send, start, fork, resolve, delete, ship | a transport type |
| `repogo` | Flags, runtime file, production `host.Config`, update/restart, start | over ~200 lines |
| `hostinfo`, `hostsetup`, `hostupdate`, `release`, `service` | The host itself: health, whether the machine is ready, verified releases, self-update with rollback, the background service | chat or project state |
| `agent` | Turn lifecycle and shared CLI mechanics | provider registry or provider dispatch |
| `claudecode`, `codexappserver` | One CLI's own protocol, typed; no RepoGo types | anything the adapter converts |
| `stdiorpc` | Own a child process and newline-delimited JSON-RPC framing | provider methods or chat semantics |
| `agents`, `agents/<provider>` | Construct fresh providers; own each provider's protocol/configuration and home resolution | a shared service importing a provider |
| `clitool`, `clilogin`, `binfetch`, `nodejs`, `agentcatalog`, `agentusage` | The CLIs on this machine: find, install, update and sign in; what each offers (models, modes) and how much of its limits is spent | running a turn |
| `clientprompt`, `catalog`, `toollabel`, `turnsummary` | What a chat shows: the system prompt for the client's renderer, what an environment or project offers to call as text, tool-call labels, the turn's summary for chat lists, voice and alerts | a transport type |
| `session` | Shared transcript reading, tailing, and caching; provider interfaces | provider-specific parsing or kind dispatch |
| `store` | `cache.db`, the disposable SQLite cache of what `session` parsed (drop and reparse, never migrate), and `state.db`, what the user made (added to, never wiped; one writer per table). `forks/` holds a file for each fork whose session lacks part of its chat: the import joins the two, so it is as permanent as `state.db`, and goes only when its fork is deleted | a version ledger; state in the cache |
| `store` (projects) | The project list's order: by `used_at` (last prompt or pick), then never-used by `activity_at`; pinned projects are always listed, and devices order the pins themselves. A name or pin carries the time the device set it (`name_updated_at`, `pinned_updated_at`); an older write is ignored, and devices show the newest across a project's checkouts | ordering pins on the host; a name or pin without its time |
| `schedule` | The user's schedules: validates them, computes each next run, and on a minute ticker starts every due one as a new chat; rows in `state.db` through `store` | writing SQL itself |
| `chatsync`, `chatlive`, `projectwatch`, `projectsync` | Triggers that call `store.Sync`; the store's one listener announces chat rows. No parsing | a caller publishing a chat row itself |
| `git`, `github` | Git reporting and shipping, `gh` wrapper and PRs. One git runner in `git` | a second `exec.Command("git"` |
| leaf services (`approvals`, `files`, `device`, `notify`, `push`, `liveactivity`, `ports`, `forward`, `terminal`, `actions`, `apps`, `hints`, `envsource`, `connect`, `mcp`, `repogomcp`, `plugins`, `tunnel`, `handoff`, `power`, `procscan`, `project`, `projectagent`, `reminder`, `remotehost`, `screens`, `simulators`, `micdriver`, `assistants`, `stepactivity`, `thumbnail`, `uploads`) | One resource each | |
| `shipping` | The usage ledger (`usage.db`, one row per API request, kept after transcripts go; not disposable, a `user_version` bump re-reads every file) and its history and yearly report; provider folders own transcript token parsing | resolving provider homes itself |
| `emit`, `errkind`, `outcome`, `par`, `sqlitedb`, `syscmd`, `proctree`, `ids`, `randhex`, `redact`, `idempotency`, `apphome`, `devlog` | Shared plumbing, one way each: device events, error kinds, what a plugin method or MCP tool answers, fan-out, SQLite pragmas, short system tools, a command as the head of its own process tree, opaque host IDs, random hex for tokens, masking secrets in text the host keeps or shows, running a request a caller may send again once, `~/.repogo`, dev log copies | a second way to do the same |
| `wiredoc`, `clientcontract`, `lint`, `testwait` | Development only: the generated wire docs and the clients' contracts (Swift, Kotlin and TypeScript), the code standards as tests, polling in tests | imported by production code |

Errors: a core sentinel says its kind with `errkind.New` (invalid, not found,
denied, unavailable); `rpc.Code` maps the four kinds onto the wire, so the router
never names a package's errors. Client mistakes are invalid, never a silent OK.
Every service is required: `host.New`, `chat.New` and `registry.New` refuse a
missing dependency by name, and tests get the whole graph from `internal/testhost`,
which builds through `host.New`.

Methods: `rpc.Add(r, "family.method", d.handler, opts...)` with a handler
`func(ctx, rpc.Caller, Params) (Result, error)`. Params and results are named,
exported types (`<Method>Params`, `<Method>Result`, `rpc.None`, `rpc.Ack`); a
family with many keeps them in `types.go`. `rpc.Local` and `rpc.Paired` declare
who may call; `rpc.Detached` marks a mutation that must finish if the caller
leaves; `rpc.Tool` describes it to cards and plugins, and `rpc.Plugins` lets a
plugin's `ctx.host` call it without that (`mcp.call` behind `ctx.mcp`). Changing a method's types means `go test ./internal/rpc/conformance -update`.

Method names are `family.name`, one dot, in lowercase with `_` between words:

- The family's own records take a bare verb: `projects.list`, `reminders.create`, `ports.kill`.
- Anything else in the family is verb, then noun: `plugins.create_key`, `tools.rename_account`, `mcp.set_enabled`.
- Reading that other thing is the bare noun: `mcp.tokens`, `plugins.keys`, `git.branches`.
- One record is read with `get`, and a family that is one document (`limits`, `catalog`) with `read`; a change is `create`, `update` or `delete`, not `save`.

Shipped apps call methods by name, so a name never changes once shipped. A few
came before this rule and stay as they are: `github.pr_create`,
`pair.reusable_revoke`, `chats.tools_subscribe`, `schedules.save`, `chats.info`,
and the three-part `env.sources.*`, `screens.desktop.*` and
`screens.recording.*`.

Who may call a method is said once, on its `rpc.Add` line, and checked once,
in `Spec.allows` on the router's path: no other package keeps a list of
method names. `rpc.MCP` offers a Tool to agents as an MCP tool, this host's
and other hosts' through `hosts.call`; a Tool without it is for cards and
plugins only (actions, git, limits). `rpc.NotFromChild` refuses it to a chat
another chat started; `rpc.NotRemote` refuses it to another host's agent, for
a method that reads the caller's chat ID as one on this host. The host sets
the caller's `Agent` (`ChatID`, `HostID`, `Child`) and `Plugin`, never from
params. A check that needs the params, such as an agent messaging its own
chat, is the handler's. RepoGo's own four MCP tools (`browser`, `plugins`,
`plugin_call`, `mcp_tools`) aren't host methods and check themselves; they are
the only exception, so anything new an agent calls is a method with `rpc.MCP`.

Handlers and core packages: a handler translates and makes one call; the
work lives in the core package any surface can call (`rpc/hosts` and
`remotehost`, `rpc/tunnels` and `tunnel`).

| Code | Lives in | Example |
| --- | --- | --- |
| Params, results, `Register`, handlers | `rpc/<family>/`; `types.go` once there are many | `hosts.list`, `hosts.call` |
| Wire-only helpers: the caller, idempotency, the answer's shape | Below the handlers, unexported | `keyScope`, `from` (`rpc/chats`) |
| Domain logic | The core package, exported | `remotehost.Service.List`, `repogomcp.Server.RemoteCall` |
| Parsing and decisions | The core package, unexported and pure, tested with plain inputs | `remotehost.classify`, `parseSSHConfig` |
| Side effects (exec, network, files) | Behind the core package's `Deps`, the real ones in one constructor | `remotehost.System` |

A handler turns the caller and params into the core call's inputs, makes one
core call, and shapes the result: no loops over data, no exec, SQL or file
access, and no rules about who may do what. Logic `repogo call`, an MCP tool
or a plugin would need too is in the wrong place. A core file reads top to
bottom: the types callers see, `Deps`, the exported entry points, then the
unexported helpers, with the real `Deps` last. Helpers come in the order the
entry points first reach them, reading those top to bottom; one that several
share sits where the first reaches it.

Tools and commands: one host method, reached three ways (the phone over RPC,
agents over MCP, people over the `repogo` CLI), as `repogo screens` does.

1. The method is the only behaviour. The MCP tool and the CLI command call it
   and add none: parse, call, print.
2. MCP names are the method with each `.` as `_`: `screens.open_url` is
   `screens_open_url`. Model APIs refuse `.` and `/` in tool names, and a
   rename breaks shipped prompts and users' permission rules, so the names
   stay. Map a tool back through the tool list (`hostTool`), never by
   reversing the name: method names hold `_` too.
3. CLI commands are the method with each `.` as a word and `_` as `-`:
   `repogo screens open-url`, `repogo screens recording start`. A shorter
   alias may sit beside that name, not instead of it. `screens fold`
   (`screens.set`) and `screens screenshot` (`screens.save_screenshot`) came
   before this rule; add the full names when next touched.
4. Params are flags of the same name, `_` as `-`: `screen` is `--screen`,
   `from_x` is `--from-x`. Positional shortcuts (`tap 120 340`) may be added,
   never instead.
5. One answer: the CLI prints text by default, and `--json` prints the
   method's result exactly, as the MCP tool returns it.
6. Effects carry over: a destructive method asks in the CLI unless `--yes`,
   as it asks for approval over MCP.
7. Every `rpc.Tool` method should have a command; a tool without one is a
   gap to fill, not a choice. Commands about the host itself (`start`, `stop`,
   `install`, `pair`) need no tool.

Order: a family's `Register` is the one place its methods are ordered. Reads
come first, so the records are met before what changes them: `list`, `get`,
then the family's other reads. Then `create`, `update` and `delete`, then its
other actions. Two methods where the second undoes the first on the same
thing are a pair and stay side by side, the opener first (`subscribe` and
`unsubscribe`, `attach` and `detach`, `boot` and `shutdown`), even when the
opener is a read: `apps.list` starts the watching `apps.unwatch` ends. A
lifecycle with steps between keeps them as they happen, its opener first and
its closer last (`tools.install`, `update`, `uninstall`). Methods that only
share a verb are no pair: `chats.start` starts a chat, `chats.stop` ends a
turn. A new method that fits none of this goes after the family's last. The
lint test checks the named verbs and the pairs (`TestFamiliesAreOrdered`). A
family already in another order is put right when it's next changed in
earnest, not for its own sake. `Router.Specs()` lists families by
name and each family's methods in the order `Register` adds them, so
`host-methods.md`, the MCP tools file and the Swift contract read like
`Register`; moving an `rpc.Add` line moves them too, so regenerate. In the
Swift contract each type follows the method that first uses it: a method's
params, its result, then the types they hold. Hand-written lists of a family's
methods (`types.go`, `methodExports`, the client's API types and test
decoders) follow the same order, families A–Z with a blank line between.
Code that runs steps in sequence (a test that must create a branch before
switching to it, a store) keeps its own order.

