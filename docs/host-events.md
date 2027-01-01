# Host events

Generated from the Go event catalog by `go test ./internal/emit -update`. Each is a JSON-RPC notification whose method is the heading and whose params are the fields.
Fields are additive only: a breaking change is a new method.

## `actions.changed`

Signal: not replayed; a missed one is recovered by refetching.

- `path` string
- `revision` int
- `actions` [object{Action}]
- `runs` [object{Run}]

## `approvals.changed`

Signal: not replayed; a missed one is recovered by refetching.


## `apps.changed`

Signal: not replayed; a missed one is recovered by refetching.

- `epoch` string
- `revision` int
- `apps` [object{App}] (omitted when empty) (nullable)
- `installs` [object{Install}] (omitted when empty) (nullable)
- `builds` [object{Build}] (omitted when empty) (nullable)
- `phones` [object{Phone}] (omitted when empty) (nullable)
- `removed` object{Removed} (omitted when empty) (nullable)

## `assistants.changed`

Signal: not replayed; a missed one is recovered by refetching.

- `assistants` [object{Assistant}]

## `browser.request`

Signal: not replayed; a missed one is recovered by refetching.

- `request_id` string
- `cwd` string
- `expires_at` string
- `action` object{Action}

## `chats.appended`

Signal: not replayed; a missed one is recovered by refetching.

- `active_agent` string (omitted when empty)
- `agent_position` int (omitted when empty)
- `chat_id` string
- `events` [object{Message}]
- `cwd` string
- `agent` string
- `generation` int
- `cache_epoch` string (omitted when empty)
- `event_count` int
- `next_index` int
- `first_index` int
- `has_before` bool
- `turn_live` bool (omitted when empty)

## `chats.approval`

Stateful, key `approval`: the last one is handed to a device joining the room; `revision` orders them within an `epoch`.

- `chat_id` string
- `turn_id` string
- `approval` object{Approval} (nullable)
- `epoch` string
- `revision` int

## `chats.attention`

Signal: not replayed; a missed one is recovered by refetching.

- `chat_id` string
- `turn_id` string
- `kind` string
- `approval` object{Approval} (omitted when empty) (nullable)
- `call_id` string (omitted when empty)
- `error` string (omitted when empty)
- `summary` string (omitted when empty)
- `answerable` bool
- `viewed` bool (omitted when empty)

## `chats.changed`

Signal: not replayed; a missed one is recovered by refetching.

- `id` string
- `host_id` string (omitted when empty)
- `agent` string
- `title` string
- `cwd` string
- `created_at` int
- `updated_at` int
- `activity_at` int
- `status` string
- `status_at` int
- `last_turn_started_at` int (nullable)
- `last_turn_finished_at` int (nullable)
- `summary` string (omitted when empty)
- `last_user_message_preview` string (omitted when empty)
- `revision` int
- `resolved_at` int (omitted when empty) (nullable)
- `pinned_at` int (omitted when empty) (nullable)
- `parent_id` string (omitted when empty)
- `context_used` int (omitted when empty)
- `context_size` int (omitted when empty)
- `model` string (omitted when empty)
- `model_label` string (omitted when empty)
- `permission_mode` string (omitted when empty)
- `mode` string (omitted when empty)
- `reasoning_level` string (omitted when empty)
- `fast_mode` bool (omitted when empty) (nullable)
- `voice_number` int (omitted when empty)
- `queued_count` int (omitted when empty)
- `queue_revision` int (omitted when empty)
- `match` string (omitted when empty)
- `match_index` int (omitted when empty) (nullable)
- `search_rank` int (omitted when empty)

## `chats.removed`

Signal: not replayed; a missed one is recovered by refetching.

- `chat_id` string

## `chats.streaming`

Stateful, key `streaming`: the last one is handed to a device joining the room; `revision` orders them within an `epoch`.

- `chat_id` string
- `turn_id` string
- `text` string
- `prompt` string (omitted when empty)
- `attachments` [object{Attachment}] (omitted when empty) (nullable)
- `offset` int (omitted when empty) (nullable)
- `done` bool
- `started_at` int (omitted when empty)
- `first_frame_at` int (omitted when empty)
- `thinking` bool (omitted when empty)
- `ended_at` int (omitted when empty)
- `stop_reason` string (omitted when empty)
- `epoch` string
- `revision` int

## `chats.subagents`

Signal: not replayed; a missed one is recovered by refetching.

- `chat_id` string
- `calls` [object{SubagentCall}]

## `chats.tool`

Signal: not replayed; a missed one is recovered by refetching.

- `chat_id` string
- `call_id` string
- `name` string
- `state` string
- `input` json (omitted when empty) (nullable)
- `output` string (omitted when empty)
- `result` object{ToolResult} (omitted when empty) (nullable)

## `connect.changed`

Signal: not replayed; a missed one is recovered by refetching.

- `flow` object{Flow}

## `devices.changed`

Signal: not replayed; a missed one is recovered by refetching.


## `forward.pipe_closed`

Signal: not replayed; a missed one is recovered by refetching.

- `pipe_id` string

## `forward.pipe_data`

Signal: not replayed; a missed one is recovered by refetching.

- `pipe_id` string
- `data` base64 (nullable)

## `fs.changed`

Signal: not replayed; a missed one is recovered by refetching.

- `path` string
- `changes` [object{FileChange}]
- `truncated` bool (omitted when empty)

## `git.changed`

Signal: not replayed; a missed one is recovered by refetching.

- `projects` [object{Project}]

## `host.battery`

Signal: not replayed; a missed one is recovered by refetching.

- `present` bool
- `percent` int
- `charging` bool
- `plugged_in` bool

## `host.name_changed`

Signal: not replayed; a missed one is recovered by refetching.

- `name` string
- `default_name` string

## `host.options_changed`

Signal: not replayed; a missed one is recovered by refetching.

- `external_mcp` bool
- `public_plugins` bool (omitted when empty) (nullable)
- `relay` bool (omitted when empty) (nullable)
- `tailscale` bool (omitted when empty) (nullable)
- `lan` bool (omitted when empty) (nullable)
- `notifications` bool (omitted when empty) (nullable)
- `updates` bool (omitted when empty) (nullable)

## `host.setup_changed`

Signal: not replayed; a missed one is recovered by refetching.

- `host` object{Release}
- `tools` [object{Install}]
- `agents` [object{Catalog}]
- `github` object{CloneFolder}
- `options` object{Options} (omitted when empty) (nullable)

## `hosts.changed`

Signal: not replayed; a missed one is recovered by refetching.


## `mcp.changed`

Signal: not replayed; a missed one is recovered by refetching.

- `servers` [object{Server}]
- `builtins` [object{Builtin}]

## `mcp.sign_in_answered`

Signal: not replayed; a missed one is recovered by refetching.

- `id` string
- `allowed` bool
- `by` string

## `mcp.sign_in_completed`

Signal: not replayed; a missed one is recovered by refetching.

- `id` string

## `mcp.sign_in_started`

Signal: not replayed; a missed one is recovered by refetching.

- `id` string

## `pair.completed`

Signal: not replayed; a missed one is recovered by refetching.

- `invite_id` string

## `plugins.data`

Signal: not replayed; a missed one is recovered by refetching.

- `subscription` string
- `revision` int
- `result` json (omitted when empty) (nullable)
- `items` json (omitted when empty) (nullable)
- `done` bool (omitted when empty)
- `error` object{Failure} (omitted when empty) (nullable)

## `plugins.logged`

Signal: not replayed; a missed one is recovered by refetching.

- `plugins` [string] (nullable)

## `projects.changed`

Signal: not replayed; a missed one is recovered by refetching.

- `projects` [object{Project}]
- `removed` [string]

## `schedules.changed`

Signal: not replayed; a missed one is recovered by refetching.

- `schedules` [object{Schedule}]

## `screens.changed`

Signal: not replayed; a missed one is recovered by refetching.


## `screens.desktop_changed`

Stateful, key `desktop`: the last one is handed to a device joining the room; `revision` orders them within an `epoch`.

- `screen` string
- `desktop` object{DesktopView}
- `epoch` string
- `revision` int

## `screens.view_changed`

Stateful, key `view`: the last one is handed to a device joining the room; `revision` orders them within an `epoch`.

- `screen` string
- `controls` [string]
- `buttons` [string]
- `state` object{State} (omitted when empty) (nullable)
- `recording` bool (omitted when empty)
- `epoch` string
- `revision` int

## `terminals.changed`

Signal: not replayed; a missed one is recovered by refetching.

- `cwd` string
- `sessions` [object{Info}]

## `terminals.exit`

Signal: not replayed; a missed one is recovered by refetching.

- `session_id` string
- `exit_code` int

## `terminals.output`

Signal: not replayed; a missed one is recovered by refetching.

- `session_id` string
- `data` base64 (nullable)

## `tools.accounts_changed`

Signal: not replayed; a missed one is recovered by refetching.

- `kind` string

## `tunnels.changed`

Signal: not replayed; a missed one is recovered by refetching.

- `tunnels` [object{Tunnel}]
- `connected` bool
