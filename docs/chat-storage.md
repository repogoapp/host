# How chats are saved

Read this before changing anything in `internal/store`, `internal/chatsync`, or how a chat's messages are read. [chat-switching.md](chat-switching.md) covers what forking, switching agents and queueing do; this covers where it all ends up. `HOST-MIGRATIONS.md` covers changing a schema.

## The short version

- **The agents' own session files are the transcript.** Claude and Codex write theirs; RepoGo reads them and never edits their messages. For Grok and Antigravity, RepoGo writes the chat's file itself, a line at a time (`~/.repogo/<agent>/chats/`, `agents/acp/transcript.go`).
- **`cache.db` is a copy of those files** that can be read quickly. It can be deleted at any time and is rebuilt.
- **`state.db` is what no agent's file says**: which sessions make up a chat, what is pinned, what is queued. It can't be rebuilt.
- **`forks/` holds history that a fork's own session lacks.** It can't be rebuilt either.

A chat is therefore not a row in one table. It is an ordered list of pieces of session files, kept in `state.db`, and the import puts those pieces together into one run of rows in `cache.db`.

| In `~/.repogo/` | Holds | If it's lost |
| --- | --- | --- |
| `cache.db` | `sessions`, `events`, search, subagents, projects | Rebuilt from the agents' files, `state.db` and `forks/` |
| `state.db` | `chat_sessions`, marks, events RepoGo adds, queues, receipts | Switched chats fall apart into separate ones; pins, titles, parents and queues are gone |
| `forks/*.json` | The part of a fork's history its session doesn't have | The fork shows "missing history" where that part was |

## The ids

| Name | Looks like | What it is |
| --- | --- | --- |
| Session id | `6176d74b-…` | The agent's own id for its session |
| Native id | `claude:6176d74b-…` | Agent and session id. `agent.ChatID` builds it |
| Assigned id | 32 hex characters, no colon | The chat's permanent id, `chat_sessions.chat_id`. Made by `ids.New` when the chat is first listed |
| Alias | `claude:6176d74b-…` | The native id of the chat's **first** session. Stays the same however often the chat changes agents |
| Placeholder | `claude:fork-<32 hex>` | Stands in for a session in a fork no agent has started yet |
| Position | `0`, `1`, `2`… | Which agent visit of the chat, counting from the first |
| Index | `events.idx` | A row's place in the whole chat, dividers included |

Things that catch people out:

- **Apps still see the alias.** `chats.list`, live rooms, marks, queues and reminders all use it. Both forms are accepted in a request; `rpc/chats/identity.go` turns either into the alias before anything else runs.
- **The alias's agent is not the agent that has the chat.** `claude:abc` can be on Codex by now. Never read the current agent out of a chat id: use `Store.WatchSource` or `CurrentSession`.
- **A session that has left the chat can't act for it.** `HookAlias` answers `""` for it, so hooks and status from a session someone carried on in a terminal are dropped.

## `chat_sessions`: which sessions make up a chat

One row per visit. A visit is a half-open range `[start_idx, end_idx)` of one session's **parsed events**, counted before RepoGo adds dividers.

| Column | Meaning |
| --- | --- |
| `chat_id`, `position` | The key. Position 0 owns the permanent id, the alias and the creation time |
| `agent`, `session_id` | Whose session, and which |
| `started_at` | When the visit began, ms |
| `start_idx`, `start_chain` | Where in the session the visit starts, and the hash of everything before that |
| `end_idx`, `end_chain` | Where it ends, and the hash up to there. `NULL` while this visit has the chat |
| `end_size`, `end_mtime` | The file's bytes and last write when the agent left, so its return can tell whether anyone touched it |
| `from_model`, `to_model` | For the divider the apps draw |
| `before_agents` | Only on a fork with a file in `forks/`: the agents whose whole visits the file holds, separated by spaces. Empty still means there is a file, with part of one visit; only `NULL` means there is none |

The indexes hold the rules, so a bug fails loudly instead of saving a broken chat:

- A chat has exactly one open visit.
- A session is open in at most one chat.
- A session can be the start of only one chat. It can come back in later visits of the same chat.

### Example: Claude, then Codex, then Claude again

| position | agent | session | start_idx | end_idx |
| --- | --- | --- | --- | --- |
| 0 | claude | A | 0 | 40 |
| 1 | codex | B | 0 | 21 |
| 2 | claude | A | 40 | NULL |

Claude's session A was unchanged, so it was resumed and its second visit starts where the first ended. The chat's rows are:

```text
0-39    A[0:40]
40      divider, claude -> codex
41-61   B[0:21]
62      divider, codex -> claude
63-     A[40:]
```

Turn and call ids from the first visit are kept as they are, since clients already hold them. Later visits get their number in front, `1:<turn>` and `2:<turn>`, because two agents could use the same id. In a fork, the visits in its file count too.

### Example: forks of that chat

**On Claude**, the agent that has it. Claude's session is copied to A′. It has all of A, but Codex's work was never in it. So the rows before Claude's last visit go in a file:

| position | agent | session | start_idx | end_idx | before_agents |
| --- | --- | --- | --- | --- | --- |
| 0 | claude | A′ | 40 | NULL | `claude codex` |

**On Grok**, which was never there. No session can be copied, so the file holds everything and the chat starts on a placeholder. The first message opens Grok's session:

| position | agent | session | start_idx | end_idx | before_agents |
| --- | --- | --- | --- | --- | --- |
| 0 | claude | `fork-…` | 0 | 0 | `claude codex` |
| 1 | grok | C | 0 | NULL | |

**A chat only one agent ever had**, forked on that agent, is an ordinary chat: the agent's copy holds everything, `before_agents` is `NULL` and there is no file.

## `forks/`: history a session doesn't have

One file per fork, `<agent>-<session id>.json`, mode 0600:

```json
{
  "version": 1,
  "from_chat": "claude:abc",
  "session": "claude:fork-…",
  "cwd": "/path/to/project",
  "events": [{ "kind": "user_message", "turn": "…", "text": "…", "at": 1798650000000 }]
}
```

- `events` are the cache's rows as stored: same turn ids, same call ids, same times. Only the session is new.
- A tool call records which agent made it (`source_agent`), since a fork's first agent can be another one.
- "Forked" lines are not in the file. `state.db` places them (`chat_events`).
- **A file never changes** once written, and goes only with its fork. Because of that the last one read is kept in memory.
- It is trusted only if the version, the session and the number of dividers match `before_agents`. Otherwise the chat shows a missing-history line instead of guessing.
- It has the user's messages in it. Don't log it or paste it anywhere.

## The other `state.db` tables a chat uses

| Table | Key | Holds | Only writer |
| --- | --- | --- | --- |
| `chat_marks` | alias | Resolved, pinned, parent chat, and `title` once no single agent's file can name the chat | `marks.go`, and `keepTitle` in the import |
| `chat_events` | alias, time, type | "Forked" lines, each with the settings the fork started with. The import places each among the rows by its time, and while one is the last row its settings win over the session's (`startsWith`) | `RecordFork` |
| `queued_turns` | turn id | Messages waiting: the whole request as JSON, `held`, and `problem`, why it couldn't start | `SaveQueue` |
| `chat_queues` | alias | A revision that moves with each queue change, so a device knows to fetch again | `SaveQueue` |
| `idempotency_keys` | scope, method, key | Answers kept a day so a repeat runs once. A switch keeps its receipt here under `chats.switch_agent` | `idempotency.go` |
| `turn_chats` | turn id | Which chat a turn opened, kept a day | `idempotency.go` |
| `voice_numbers` | number | The chat's number for the voice agent, never reused | `voice.go` |

Switch dividers and missing-history lines are not stored in `state.db`. `assemble` makes them from `chat_sessions` each time.

## `cache.db`

- `sessions` has one row per chat in the list, keyed by the alias. For a switched chat the row is still the first session's, but model, status and settings are the current agent's.
- **A row's permission, mode, effort and fast mode are the last turn's, and a rebuild reads them from the chat's file.** Claude and Codex write them in theirs. Grok and Antigravity don't, so RepoGo puts them on the `model` line it writes each turn. A chat whose file has none has no permission until its next message.
- `events` has one row per message, call, result or divider, keyed by `(sid, idx)`. `sid` can change on a rebuild; never save it elsewhere.
- `events.chain` is the hash of every row up to and including that one. Two transcripts agree on their first *n* rows exactly when their chains agree at row *n*−1. An import uses it to rewrite only from the first row that changed, and a visit's `start_chain` and `end_chain` are the same hash.
- `generation` goes up when rows a device holds were rewritten, so it reloads. `rev` goes up on any change worth telling it. `sync_meta.epoch` is new for each cache file, which makes devices start over.
- The file is attached to the same connection as `state.db` (named `state` in SQL), so one transaction can write both. They are still two files: after a power cut mid-commit one can be ahead. That's safe because a restart reads every switched chat again.

## How a chat gets in

1. **A sweep** (`chatsync.Once`: at start, every 30 s, on hooks, on pull to refresh) lists every session file. One whose size and time haven't changed is skipped.
2. **Sessions that belong to a switched chat are taken out first** (`syncJoined`), so none shows up as a chat of its own. Each such chat is put together by `SyncJoined` → `assemble`.
3. **The rest go through `SyncBatch`.** A fork with a file gets its file's rows in front (`forkHistory`). A new chat gets its assigned id in the same transaction.
4. **While a chat is open on a device**, `chatlive` tails only the current session's file and writes the same way. The closed visits' rows come from the cache.
5. **Placeholders** have no file for a sweep to find, so `listPlaceholders` puts them back when the store opens on a rebuilt cache.

`HoldDiscovery(agent, folder)` holds back *new* sessions for one agent in one folder while a fork or switch opens one, so a sweep can't list it as a separate chat before it is claimed.

### When a file isn't what it was

`visits` checks each visit's hashes before using it.

- **More was added after an agent left** (the user carried on in a terminal): it stays out of the chat. The range ends where it ended.
- **A tool result arrived late** and changed a row before the cut: the file is read again up to `end_size`, which still gives the old rows.
- **The file reads another way** (a newer host parses it differently): the import finds the visit again by time (`refit`). Its events are the ones made from its `started_at` until the next visit's, and a finished visit is read from the file as it was at `end_size`. The new indexes and hashes are saved in `chat_sessions`, so everything else that reads the ranges agrees with the file again.
- **A finished visit can't be found that way** (the file is shorter than it was, or has nothing from then): the cached rows stay. After a rebuild, a missing-history line stands in for them. The visit that has the chat now always goes on.
- **Outside an import** (a handoff, a switch being saved, a fork's copy) a mismatch is still `ErrBoundary`, "chat transcript boundary changed", and nothing is saved. Never widen a range to make that error go away: it can put another conversation's messages in the chat.
- **The file has fewer rows than an earlier visit left in it:** it was read while being written. The import is refused, nothing saved changes, and the next read tries again.
- **The file is gone:** the cached rows stay. After a rebuild without the file, a missing-history line stands in for it.

## Saving a switch

`CommitSwitch` does all of this in one transaction, or none of it:

1. Checks that the chat is still on the agent and position the caller saw.
2. Checks that the target session isn't used anywhere else.
3. Closes the open visit with its index, hash, size and time.
4. Adds the new visit.
5. Clears the old agent's model, settings and status from the chat's row.
6. Saves the receipt.
7. Writes the chat's rows again with the divider.

It runs after the new agent has given its session id and **before** the message is handed to it. So a failed save never leaves an agent working on a chat that doesn't know about it.

The receipt says how far it got: `unsent` → `uncertain` → `accepted`. It's `uncertain` from just before the message is handed over, so a crash there never leads to sending it twice.

## Deleting

| What | What goes | What stays |
| --- | --- | --- |
| A chat one agent has had | Its session file and its rows | |
| A switched chat | Each session file that is unchanged since it left the chat | A session continued elsewhere since |
| A fork | As above, plus its file in `forks/` | The original and its files |
| The original of a fork | As above | The fork: it has its own session and its own file |
| A fork of a fork | Its own file | Both chats before it |

- `dropFork` is the only thing that removes a file from `forks/`, and only for a deleted fork.
- **Held messages go with the chat.** `Manager.DeleteChat` keeps anything from starting while the files go, then drops them. If the delete fails, they stay.
- A chat can't be deleted while a turn runs (`ErrWorking`) or a queued message that isn't held is about to start (`ErrStarting`).
- Dropped messages end without a status: saving one would put the deleted chat back in the list.
- `Prune` drops chats whose session file is gone from disk. It skips switched chats and forks with a file, since RepoGo still has part of their history. The chat's marks go with it, but never its assigned id: the file may come back.
- Chats the deleted one had started lose their parent and return to the list.

## Decisions

- **One table for identity and order.** Position 0 already has everything a separate `chats` table would.
- **Ranges and hashes, not copied messages.** The agents' files stay the source. Copying is only for forks, where no session has the rows.
- **Fork history is a file, not a table.** It is written once, read whole, belongs to one chat, and can be deleted with it. It is also in reach of the sync, which has to rebuild from it.
- **Copied rows keep their event and turn ids.** Only the session differs, so nothing has to map old ids to new ones.
- **The alias stays the public id.** Shipped apps hold it, and it works on hosts from before assigned ids.
- **Titles move to `chat_marks` at the first switch.** Before that, the title is in the agent's own file, so its CLI shows it too.

## Before you change it

- `state.sql`: new tables, or new **nullable** columns. Never rename or retype. Keep one writer per table.
- `schema.sql`: change freely, but every host then reads all its transcripts again.
- `forkFile`: files already on disk are version 1 and can't be rebuilt. A new shape needs a new version and a reader for the old one.
- A change to how an agent's file is parsed changes its rows, and so the hashes saved in `chat_sessions`. The import refits those by time, so an event must keep the time its agent gave it. `store/reparse_test.go` has the kinds of change that are covered; add yours if it is another.
- Test a rebuild: close the store, delete `cache.db`, open, sync, and compare the rows.

Tests to read first: `store/join_test.go`, `store/reparse_test.go`, `store/chatsessions_test.go`, `chat/forkhandoff_test.go`.

## Looking at real data

Read only, and without printing messages:

```sh
sqlite3 -readonly ~/.repogo/state.db "
  SELECT chat_id, position, agent, start_idx, end_idx, before_agents
  FROM chat_sessions
  WHERE chat_id IN (SELECT chat_id FROM chat_sessions WHERE position = 1)
  ORDER BY chat_id, position"
```

Never edit `state.db` or `forks/` by hand while the host runs, and don't copy one without the other.
