-- state.db: what the user made or chose, which no transcript holds. Never
-- deleted. Runs on each open; new data is a new table or a new nullable
-- column, nothing is renamed or retyped, and the open checks every column
-- (state.go). Plan 374.

-- The cache can disappear or assign a different sid to the same transcript.
-- Position zero owns the permanent id, original alias and creation time.
CREATE TABLE IF NOT EXISTS chat_sessions (
  chat_id     TEXT NOT NULL,
  position    INTEGER NOT NULL CHECK (position >= 0),
  agent       TEXT NOT NULL,
  session_id  TEXT NOT NULL,
  started_at  INTEGER NOT NULL,
  start_idx   INTEGER NOT NULL CHECK (start_idx >= 0),
  start_chain INTEGER NOT NULL,
  end_idx     INTEGER,
  end_chain   INTEGER,
  end_size    INTEGER, -- file bytes and last write at handoff, for safe reuse
  end_mtime   INTEGER, -- Unix nanoseconds
  from_model  TEXT, -- outgoing model at handoff, NULL for a range without a snapshot
  to_model    TEXT, -- incoming selection, empty for the provider default
  before_agents TEXT, -- on the first range of a fork with a file in forks/, the agents whose whole visits it holds
  PRIMARY KEY (chat_id, position),
  CHECK (end_idx IS NULL OR end_idx >= start_idx),
  CHECK ((end_idx IS NULL) = (end_chain IS NULL))
) WITHOUT ROWID;

-- A session can start only one chat, but may return in later ranges.
CREATE UNIQUE INDEX IF NOT EXISTS idx_chat_sessions_root
  ON chat_sessions(agent, session_id) WHERE position = 0;
CREATE INDEX IF NOT EXISTS idx_chat_sessions_joined
  ON chat_sessions(chat_id) WHERE position = 1;
CREATE UNIQUE INDEX IF NOT EXISTS idx_chat_sessions_owner
  ON chat_sessions(agent, session_id) WHERE end_idx IS NULL;
CREATE UNIQUE INDEX IF NOT EXISTS idx_chat_sessions_current
  ON chat_sessions(chat_id) WHERE end_idx IS NULL;
CREATE INDEX IF NOT EXISTS idx_chat_sessions_session
  ON chat_sessions(agent, session_id);

-- What RepoGo knows about a chat that its transcript doesn't. NULL is not
-- set; an all-NULL row is deleted. One writer: updateChatMarks (marks.go).
CREATE TABLE IF NOT EXISTS chat_marks (
  agent       TEXT NOT NULL,
  session_id  TEXT NOT NULL,
  resolved_at INTEGER,
  pinned_at   INTEGER,  -- pinned to the top of the list
  parent_id   TEXT,     -- the chat whose agent started this one, as a ChatID
  title       TEXT,     -- set once a chat has been handed off: no one agent's file names it
  PRIMARY KEY (agent, session_id)
);

-- What RepoGo did to a chat that its transcript doesn't say, such as a fork:
-- the import places each among the chat's rows by its time. One writer:
-- RecordFork (chatevents.go).
CREATE TABLE IF NOT EXISTS chat_events (
  agent      TEXT    NOT NULL,
  session_id TEXT    NOT NULL,
  at         INTEGER NOT NULL,  -- unix ms
  type       TEXT    NOT NULL,  -- a ChatEventType
  data       TEXT    NOT NULL,  -- JSON, shaped by type
  PRIMARY KEY (agent, session_id, at, type)
) WITHOUT ROWID;

-- The user's name for this host, shared by every device. One row; none is
-- unnamed, and the host answers the machine's own name. The last rename to
-- arrive wins. One writer: SetHostName (hostname.go).
CREATE TABLE IF NOT EXISTS host_name (
  id   INTEGER PRIMARY KEY CHECK (id = 1),
  name TEXT NOT NULL  -- never ''; a clear deletes the row
);

-- Host options the user set from a paired phone, by key (hostoptions). Only
-- keys hostoptions registers are written; no row is the key's default.
-- One writer: SetOption (options.go).
CREATE TABLE IF NOT EXISTS options (
  key        TEXT    PRIMARY KEY,
  value      TEXT    NOT NULL,  -- JSON
  changed_at INTEGER NOT NULL,  -- unix ms
  changed_by TEXT    NOT NULL   -- the device that set it
) WITHOUT ROWID;

-- What the user set on a project. NULL is not set; an all-NULL row is deleted.
-- One writer: updateProjectMarks (projectmarks.go).
--
-- The name and the pin each carry the time they were set, in ms, stamped by
-- the device that set them. Every device writes a change to each checkout of
-- the project and shows the newest, so a host that missed one is outvoted; a
-- write older than the stored time is ignored. A cleared name ('') or an
-- unpin keeps its time, so an older value can't come back.
CREATE TABLE IF NOT EXISTS project_marks (
  path              TEXT PRIMARY KEY,
  picked_at         INTEGER,  -- picked or made in the folder picker
  pinned_at         INTEGER,  -- set while pinned; only being set is read
  name              TEXT,     -- the user's name for it; '' is cleared
  name_updated_at   INTEGER,  -- when name was set; NULL never
  pinned_updated_at INTEGER   -- when pinned_at was set or cleared; NULL never
) WITHOUT ROWID;

-- Each chat's number for the voice agent: a number the user has heard must
-- survive a rebuild, and AUTOINCREMENT never hands out a deleted chat's.
-- Assigned by the import (voice.go).
CREATE TABLE IF NOT EXISTS voice_numbers (
  number     INTEGER PRIMARY KEY AUTOINCREMENT,
  agent      TEXT NOT NULL,
  session_id TEXT NOT NULL,
  UNIQUE (agent, session_id)
);
-- Spoken names, dropped for voice_numbers: openState refuses a table it does
-- not make.
DROP TABLE IF EXISTS voice_handles;

-- Turns waiting behind a chat's running turn, so a restart keeps them. Keyed
-- by the Manager's chat id: a new chat's queue exists under a temporary id
-- before the agent names its session. One writer: SaveQueue (queue.go).
CREATE TABLE IF NOT EXISTS queued_turns (
  turn_id   TEXT    PRIMARY KEY,
  chat_id   TEXT    NOT NULL,
  position  INTEGER NOT NULL,
  queued_at INTEGER NOT NULL,
  -- Restored after a restart: waits for Send Now instead of running.
  held      INTEGER NOT NULL DEFAULT 0,
  -- agent.TurnRequest as JSON: the prompt, its settings and attachment paths.
  request   TEXT    NOT NULL,
  problem   TEXT,   -- why the turn could not start, NULL for one only waiting
  steering  INTEGER -- 1 while sent into the running turn and not read yet, else NULL
);
CREATE INDEX IF NOT EXISTS idx_queued_turns_chat ON queued_turns(chat_id, position);

-- Moves on every change to a chat's queue and is kept when the queue empties,
-- so a device refetches the turns only when they changed.
CREATE TABLE IF NOT EXISTS chat_queues (
  chat_id TEXT    PRIMARY KEY,
  rev     INTEGER NOT NULL
) WITHOUT ROWID;

-- A prompt this host runs on its own at a set time, each run a new chat.
-- One writer: the schedule methods in schedules.go.
CREATE TABLE IF NOT EXISTS schedules (
  id          TEXT    PRIMARY KEY,
  title       TEXT    NOT NULL,
  prompt      TEXT    NOT NULL,
  path        TEXT    NOT NULL,  -- the project
  agent       TEXT    NOT NULL,
  config      TEXT    NOT NULL,  -- agent.TurnConfig as JSON
  frequency   TEXT    NOT NULL,  -- hourly | daily | weekly
  hour        INTEGER NOT NULL,
  minute      INTEGER NOT NULL,
  weekday     INTEGER NOT NULL,  -- 1..7, Sunday = 1
  timezone    TEXT    NOT NULL,  -- IANA
  enabled     INTEGER NOT NULL,
  -- Nothing due at or before the last save runs, so an edit never fires a
  -- time already passed.
  saved_at    INTEGER NOT NULL,
  -- The last due time taken. A due time is taken once, so a restart or a
  -- second tick never runs it twice.
  last_due_at INTEGER
) WITHOUT ROWID;

-- One run of a project's action, so every device sees what is running, who
-- started it and how the last one ended. pid with pid_started names the
-- process across a host restart, since pids are reused. One writer:
-- actionruns.go.
CREATE TABLE IF NOT EXISTS action_runs (
  id          TEXT    PRIMARY KEY,
  path        TEXT    NOT NULL,  -- the project
  action      TEXT    NOT NULL,  -- its name in actions.json
  cmd         TEXT    NOT NULL,  -- as it ran; the file may change after
  mode        TEXT    NOT NULL,  -- blocking | detached | terminal
  device_id   TEXT    NOT NULL,  -- the device that started it
  pid         INTEGER NOT NULL,
  pid_started INTEGER NOT NULL,  -- the process's start time, ms; 0 unknown
  session_id  TEXT    NOT NULL,  -- a terminal run's tab, else ''
  status      TEXT    NOT NULL,  -- running | exited | stopped | timed_out | lost
  started_at  INTEGER NOT NULL,
  ended_at    INTEGER,
  exit_code   INTEGER            -- NULL unless it exited and the host saw the code
);
CREATE INDEX IF NOT EXISTS idx_action_runs ON action_runs(path, action, started_at);

-- How many times each of a project's actions has run, and when it last
-- started. action_runs keeps only the newest few, so the count lives here; a
-- first count starts from the runs still kept. One writer: actionruns.go.
CREATE TABLE IF NOT EXISTS action_counts (
  path        TEXT    NOT NULL,  -- the project
  action      TEXT    NOT NULL,  -- its name in actions.json
  runs        INTEGER NOT NULL,
  last_run_at INTEGER NOT NULL,
  PRIMARY KEY (path, action)
) WITHOUT ROWID;

-- A one-shot alert to the phones at a set time, set by the user or by an
-- agent through RepoGo's MCP. A fired row is deleted. One writer:
-- reminders.go.
CREATE TABLE IF NOT EXISTS reminders (
  id         TEXT    PRIMARY KEY,
  text       TEXT    NOT NULL,
  due_at     INTEGER NOT NULL,
  chat_id    TEXT    NOT NULL,  -- the chat a tap opens, else ''
  path       TEXT    NOT NULL,  -- the project, else ''
  set_by     TEXT    NOT NULL,  -- 'user', or the chat whose agent set it
  created_at INTEGER NOT NULL
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_reminders_due ON reminders(due_at);

-- Each environment plugin's key for its HTTP methods that take one, kept
-- readable so the phone can show it again. One writer: pluginkeys.go.
CREATE TABLE IF NOT EXISTS plugin_keys (
  plugin     TEXT    PRIMARY KEY,
  key        TEXT    NOT NULL,  -- rgk_ and 43 base64url characters
  created_at INTEGER NOT NULL   -- ms; when it was made or last replaced
) WITHOUT ROWID;

-- Each app outside RepoGo signed in to the environment's MCP server, by a
-- sign-in the phone approved. Only its tokens' hashes are kept; the app
-- holds the tokens. One writer: mcptokens.go.
CREATE TABLE IF NOT EXISTS mcp_tokens (
  id              TEXT    PRIMARY KEY,
  name            TEXT    NOT NULL,  -- the app's own, such as "Claude"
  hash            BLOB    NOT NULL,  -- SHA-256 of the access token
  permission_mode TEXT    NOT NULL,  -- the most a chat it starts or messages may get
  created_at      INTEGER NOT NULL,  -- ms
  last_used_at    INTEGER,           -- ms; null until it's used
  -- The access token (hash above) works until expires_at; the app trades
  -- its refresh token for a new pair, which retires it (mcp_retired_refresh).
  expires_at         INTEGER NOT NULL,  -- ms
  refresh_hash       BLOB    NOT NULL,  -- SHA-256 of the refresh token
  refresh_expires_at INTEGER NOT NULL,  -- ms; unused this long, the app signs in again
  scope              TEXT    NOT NULL,  -- the server it signed in to: '' RepoGo's, 'plugin:<name>' that plugin's
  tools              TEXT    NOT NULL   -- JSON array of what it may call there: ["*"] everything (repogomcp/grants.go)
) WITHOUT ROWID;
CREATE UNIQUE INDEX IF NOT EXISTS idx_mcp_tokens_hash ON mcp_tokens(hash);

-- Every refresh token an app traded, kept until the app is signed out, so
-- any of them coming back is caught as a copy, however many trades later.
-- Deleted with its app in one transaction (no foreign keys here).
-- One writer: mcptokens.go.
CREATE TABLE IF NOT EXISTS mcp_retired_refresh (
  hash       BLOB    PRIMARY KEY,  -- SHA-256 of the traded refresh token
  token_id   TEXT    NOT NULL,     -- mcp_tokens.id
  retired_at INTEGER NOT NULL      -- ms; when it was traded
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_mcp_retired_refresh_token ON mcp_retired_refresh(token_id);

-- A request a phone may send again after its reply was lost, kept a day so
-- the repeat gets the first answer instead of running twice. A switch
-- keeps its delivery state from the moment the new range commits.
-- One writer: idempotency.go.
CREATE TABLE IF NOT EXISTS idempotency_keys (
  scope        TEXT    NOT NULL,  -- 'device:<id>'
  method       TEXT    NOT NULL,  -- 'chats.start'
  key          TEXT    NOT NULL,  -- the caller's
  request_hash BLOB    NOT NULL,  -- SHA-256 of the request without its key
  result       BLOB    NOT NULL,  -- the answer's JSON
  created_at   INTEGER NOT NULL,  -- ms
  PRIMARY KEY (scope, method, key)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_idempotency_keys_age ON idempotency_keys(created_at);

-- The chat each turn opened, kept a day, so turns.get still answers after
-- the agent manager forgets an ended turn. One writer: idempotency.go.
CREATE TABLE IF NOT EXISTS turn_chats (
  turn_id    TEXT    PRIMARY KEY,
  chat_id    TEXT    NOT NULL,  -- '<agent>:<session>'
  created_at INTEGER NOT NULL   -- ms
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_turn_chats_age ON turn_chats(created_at);

-- Each app seen on a simulator or phone: how many builds of it went there and
-- how many times it was opened, counted by its install and launch marks
-- changing. One writer: appdevices.go.
CREATE TABLE IF NOT EXISTS app_devices (
  device_id     TEXT    NOT NULL,  -- simulator UDID, iPhone identifier or Android serial number
  app_id        TEXT    NOT NULL,  -- bundle ID or package
  kind          TEXT    NOT NULL,  -- simulator | phone
  platform      TEXT    NOT NULL,  -- ios | android
  device_name   TEXT    NOT NULL,
  version       TEXT    NOT NULL,
  install       TEXT    NOT NULL,  -- what a new build changes; '' once it's gone from the device
  builds        INTEGER NOT NULL,
  last_build_at INTEGER NOT NULL,  -- ms; 0 when unknown
  launch        TEXT    NOT NULL,  -- what a new launch changes; '' before the first seen
  opens         INTEGER NOT NULL,
  opens_from    TEXT    NOT NULL,  -- device: the device's own count | seen: the host's
  last_used_at  INTEGER NOT NULL,  -- ms; 0 when unknown
  checked_at    INTEGER NOT NULL,  -- ms
  configuration TEXT,              -- debug | release; NULL when the phone doesn't say
  PRIMARY KEY (device_id, app_id)
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_app_devices_app ON app_devices(app_id);

-- Each build of a project's app the host started, the newest few for each app
-- on each device: what code is there. One writer: appbuilds.go.
CREATE TABLE IF NOT EXISTS app_builds (
  id            TEXT    PRIMARY KEY,  -- its action run's
  platform      TEXT    NOT NULL,     -- ios | android
  app_id        TEXT    NOT NULL,     -- bundle ID or package
  device_id     TEXT    NOT NULL,     -- as app_devices has it
  project       TEXT    NOT NULL,     -- the folder it was built from
  code          TEXT    NOT NULL,     -- the app's code as it started, hashed; '' when unknown
  commit_id     TEXT    NOT NULL,     -- '' outside git
  branch        TEXT    NOT NULL,
  configuration TEXT    NOT NULL,     -- '' for the project's default
  step          TEXT    NOT NULL,     -- building | installing | opening | done | failed | stopped
  started_at    INTEGER NOT NULL,     -- ms
  installing_at INTEGER NOT NULL,     -- ms; 0 until it gets there
  installed_at  INTEGER NOT NULL,     -- ms; 0 until it gets there
  ended_at      INTEGER NOT NULL      -- ms; 0 while it runs
) WITHOUT ROWID;
CREATE INDEX IF NOT EXISTS idx_app_builds ON app_builds(platform, app_id, device_id, started_at);
