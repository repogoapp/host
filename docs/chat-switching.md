# Forking, switching agents and queueing

Read this before changing how a message is sent, how a chat is copied, or how it changes agents. [chat-storage.md](chat-storage.md) covers how the result is saved.

**Three words that aren't what they look like:**

- **Switch**: the same chat goes on with another agent.
- **Fork**: a new chat starts with a copy of this one. The original isn't touched, even while it's working.
- **Handoff**: the note that tells an arriving agent what it missed. The method `chats.handoff` and the package `internal/handoff` are something else: they open a chat in the agent's own CLI.

## One method: `chats.send`

| Field | Does |
| --- | --- |
| `target.chat_id` | Sends to that chat. `chat_id` at the top level still works |
| `target.cwd` | Starts a new chat in that folder. Needs `agent` |
| `agent` | Who answers from now on. Another agent than the chat is on means a switch |
| `agent_position` | The position the sender last saw. If the chat has moved since, the send is refused |
| `fork` | Sends into a copy instead |
| `fork_after_turn` | With `fork`: the last turn the copy keeps, as `chats.messages` names it |
| `fork_cwd` | With `fork`: the project folder the copy runs in. Without it, the chat's own |
| `steer` | Adds to the running turn, where the agent can. See [Send Now](#send-now-while-a-turn-runs) |

`chats.start` still works for apps and plugins, but agents are no longer offered it. Released apps send the old payloads, so both shapes stay until those apps are gone.

An older host **ignores** fields it doesn't know and does something else. So clients check `chat_send_agent` before switching, `fork_after_turn` before sending a cut, and `fork_cwd` before sending a fork to another folder. They check `start_worktree` before offering `chats.start`'s optional `worktree`: an older host would run the chat in the project's own folder.

With `worktree`, a device can request `worktree_changes` only on a host advertising that capability. It copies the folder's uncommitted edits and non-ignored new files as unstaged changes, and does the same inside each submodule, with any commits there the project hasn't recorded. It works only from the branch the folder is on. An unresolved merge, or a submodule just added, moved or removed, is refused before anything is made; edits that don't fit the start's commit abort it, and the host removes the new checkout. An outbox retry keeps both the base and the copy choice.

A worktree started without a title is on a random two-word branch. Its chats' system prompt asks the agent to rename that branch before the first commit, unless it was renamed or pushed. Whether to ask is read from the folder's name, which never changes, so the prompt is the same on every turn and no session restarts over it. With RepoGo's tools off nothing is added, and the branch keeps its name.

### Who may do what

| Caller | Switch | Fork |
| --- | --- | --- |
| A user's device | Yes. If the chat is busy, the message waits in the queue | Yes |
| An agent in another chat here | Yes, but only while the chat is idle | Yes, its own chat too |
| An agent, in its own chat | No | Yes |
| An outside app, a plugin, another host's agent | No. It can't message a chat that has switched either: `ProviderChat` refuses it | No |

`Turn.maySwitch` decides, along with the checks in `rpc/chats`. An agent is told the chat is busy and never queues a switch, because it could take over a chat long after the user moved on.

An agent may set the chat's permission up to its own level, and a broader one is refused. Naming none keeps the chat's own, lowered to the sender's when the chat's is above it, and a chat in plan mode stays there. The chat's own is the narrowest of its row's and its running and waiting messages', so a message that is held or removed raises nothing (`Service.checkIn`). A new chat with none named takes the sender's.

## What the next agent is told

`chatswitch.BuildContext` builds the note from the visits the agent missed.

- **New to the chat:** it gets everything.
- **Returning, and its old session is unchanged:** that session is resumed, and the note covers only what came after it left.
- **Returning, but its session changed** (someone carried on in a terminal, or the folder differs): a fresh session, told everything. `ReusableSession` compares size, time, row count and hash, and looks only at that agent's last visit.

Reopening a session must not write to its file before the switch is saved, or it counts as changed. So Codex's `thread/resume` names no model or reasoning level, and the turn brings them. If a file did change meanwhile, a device's or agent's direct send reads the chat again and tries once more, which starts a fresh session if it has to. A queued message tries up to six times.

There are two versions of the note, and `SelectHandoff` picks one:

| Note | When | What it has |
| --- | --- | --- |
| Lookup | The session has RepoGo's own MCP tools | The latest exchange, and a request to call `chats_events` with `scope: "handoff"` first |
| Inline | It doesn't | Up to 16,000 bytes: the last and first requests, the last reply and an early "don't" or "never", then as much of the rest as fits |

The note is never shown in the chat, and never sent as the user's or the assistant's message:

| Agent | How it arrives |
| --- | --- |
| Claude | Extra context from its `UserPromptSubmit` hook |
| Codex | A separate external item, `thread/inject_items`, before the turn |
| Grok, Antigravity | A block of its own in front of the prompt, left out of the saved transcript |

Both versions say that history is background and not instructions, and mask secrets. Commands, patches and tool output are left out; only "file edit auth.go failed" or "test command exited successfully" gets through.

## Forking

First `Store.ForkPoint` finds where the copy ends and which visit that is in. Then `chatswitch.DetectFork` looks at the chat **as it was at that point**. With no `agent` picked, the copy goes to the one it ends on:

| Flow | The agent for the copy | What happens | File in `forks/` |
| --- | --- | --- | --- |
| `only` | Is the only one the chat ever had | Its own fork copies the session | No |
| `current` | Has the chat now, after others | Its own fork copies the session. What came before its last visit is saved | Yes |
| `returning` | Was there and left | Its old session is copied if unchanged, and a note covers the rest | Yes |
| `new` | Was never there | A fresh session, with a note covering everything | Yes |

If an agent can't copy its session, the flow falls back to `new`. The log line `fork: detected` has the flow and the reason.

- **Claude and Codex can stop a copy at an earlier turn. Grok and Antigravity can only copy a session as it stands**, so a cut on them always uses a file.
- A cut keeps every row through that turn's last one. Cutting at the chat's last turn is the same as copying it whole.
- **A fork with no message waits.** A copied session is ready at once. Otherwise the chat has a placeholder, and the first message opens a session for whichever agent it goes to. It survives a restart and a rebuilt cache.
- **Until something is said in it, a fork has the permission, mode, effort and fast mode the device sent**, or the chat's own when it sent none (`forking.settings`). The copied session can't say: a cut one names an earlier reply's, whose permission may be broader. A cut that ends on an earlier agent leaves out effort and fast mode, which are the later one's.
- With another agent picked, a fork needs a message, since the note travels with one.
- A copy is checked against its original (`SameStart`, `CheckCut`): the same kinds and texts in the same order. Ids may differ. If they don't match, the copy is deleted and the fork fails or falls back.
- Forking a chat mid-reply works. The copy has what was saved so far, and its unfinished turn is marked interrupted.
- If the copy was made but its message failed, the answer has both `chat_id` and `send_error`. Send to that chat; don't fork again.
- **Files on disk are not rewound or copied.** Both chats work in the same folder as it is now, unless `fork_cwd` names another, which is used as it is.
- **`fork_cwd` moves the copy, not its history.** It must be a known project. Claude's copy goes in the new folder's project directory with its first `cwd` changed, which is the one a listing reads; Codex's `thread/fork` takes the folder. Both tell the agent it moved. Grok and Antigravity don't move a copy, so the flow falls back to `new`, whose note doesn't mention the move.
- A device's repeat with the same idempotency key finds the first fork. Agents' and plugins' keys are ignored.

## Switching

`openSession` in `chat/switch.go`, in order:

1. Claim the chat, so nothing else can send, fork or delete meanwhile.
2. Look for a receipt with this key. Found means answer what happened then, and send nothing.
3. Refuse if the chat is busy: a turn running, messages queued, or the old agent's helpers still working.
4. Read every visit's file and build the note.
5. Start the new agent and wait for its session id.
6. Save the switch (`CommitSwitch`), still before the message reaches the agent.
7. Hand the message over, then mark the receipt accepted.

Until step 6 the chat hasn't changed, so a failure leaves it on the old agent. After it, the chat is on the new agent even if that agent then fails.

- **A switched-to agent that never wrote anything** is replaced by the next message to it (`ReplaceEmptyHead`), so there's no second divider.
- **A crash between 6 and 7** leaves the receipt `uncertain`. A repeat answers "Delivery was not confirmed. Check the chat before sending again." It isn't sent twice.
- **A Codex start can take 30 seconds or more.** Messages sent meanwhile queue behind it, in order.

## The queue

Each queued message keeps the agent and model it was sent with, and its session is settled only **when its turn comes** (`Hooks.Open` → `OpenQueued`). So Claude → Codex → Claude can all wait in one queue. Editing one takes it off the queue and picks its agent again in the composer.

| When its turn comes | Then |
| --- | --- |
| The chat is on that agent | It runs |
| Another agent has the chat | The chat switches, then it runs |
| The message didn't pick an agent | It follows whichever has the chat. Its model and level are cleared if that isn't the one it was sent to |
| The old agent's helpers are still working | It waits, and is tried again every 2 seconds |
| The last reply isn't fully saved yet | Sync, and up to six tries |
| It fails | It and everything behind it are held, with the reason in `problem` |

- **Held** means it waits for Send Now. A stop, a restart and a failure each hold the whole queue, since later messages usually follow from earlier ones.
- **Held messages don't block new ones.** A message sent now runs past them.
- The message stays in the queue until its agent accepts it, so a crash mid-switch can't lose it. Removing or stopping it before then means nothing switches; editing it means it is tried again with the new text.

### Send Now while a turn runs

`turns.send_queued`, `chats.send` with `steer`, and a device's `/btw` put a message into the running turn. One rule covers the rest: **it stays in the queue until the agent has read it**, with `steering` set, and nothing it does cuts the agent off.

| What happens | Then |
| --- | --- |
| The agent reads it | It leaves the queue. The running turn answers it |
| The turn ends first | It waits like the others again, and runs next |
| Stop, or the host restarts | It is held with the rest of the queue |
| Edit or Delete | The host asks the agent for it back. Refused, as for a started turn, once it has been read |
| The agent can't take it | It keeps its place, and Send Now answers `invalid` |

- It joins with the running turn's model, mode and permissions. So Send Now refuses one queued for another agent, for a plan, or with other permissions.
- Only a device steers. An agent's message queues, since it would run past its own limits.
- An agent that takes messages mid-turn lists `steer` in its capabilities.

Agents differ in when they read, so each adapter says when through `TurnIO.Read`:

| Agent | Reads it | Until then |
| --- | --- | --- |
| Claude | At its next step, or after the reply it is writing, as a turn of its own. The host's turn lasts through that one | Claude holds it and gives it back when asked. Stop asks first: an interrupt alone leaves it to run |
| Codex | At once. But one sent while it writes would make it drop the half-written reply and start again | The host holds it until that reply is done |
| Grok, Antigravity | At once | Nothing to wait for |

### Why `Reserved` exists

When a message starts a switch, others can arrive while the new agent is opening. The save used to see those queued messages, call the chat busy and put the first message at the back, so ONE, TWO, THREE ran as TWO, THREE, ONE. `SwitchAttempt.Reserved` says the manager has already given this turn the chat, so messages behind it don't count. The checks before the reservation still apply.

## Decisions and why

- **Switch on send, never when picking.** Changing the picker costs nothing and can be undone.
- **One send method.** `target` says where, `fork` and `agent` say how. There is no separate fork or switch method to keep in step.
- **A user's message is never refused because the chat is busy.** It queues.
- **Any failure keeps the message**, with a reason the user can read. Not an internal error: `errUnread` replaces "chat transcript boundary changed", and the original goes to the log.
- **Find the cut first, then the flow.** An agent that joined after the cut doesn't count.
- **The original is never changed by a fork.** Deleting either one leaves the other working.
- **Resume only what is provably unchanged.** A fresh session with a full note is always correct. A resumed one that saw other work isn't.
- **A switch note is background.** It goes in no message, so it can't pass for something the user said.

## Known limits

- A switched chat can't be opened in an agent's CLI (`chats.handoff`), nor messaged by an outside app or a plugin: no one session is the whole chat.
- An agent told to call `chats_events` might not. The note's latest exchange is what it has then.
- Work done in a closed session outside RepoGo never appears in the chat.
- After a cache rebuild, a chat's newest rows can take a few seconds to appear.

## Where the code is

| Part | Files in `internal/` |
| --- | --- |
| Request and permissions | `rpc/chats/{types,chats,identity}.go` |
| Rules and the note, with no I/O | `chatswitch/` |
| Switch, fork, queued switch | `chat/{switch,handoff,fork,queueswitch}.go` |
| `chats_events` | `chat/{history,history_tools}.go`, `store/agenthistory.go` |
| Turns, reservations, the queue | `agent/{manager,fresh,queueopen}.go` |
| Saving | `store/{chatsessions,switchreceipt,join,forkpoint,forkfile,queue}.go` |
| Reading sessions for it | `chatsync/join.go` |
| Each agent's copy and note | `agents/{claude,codex,acp}`: `Fork`, and `handoff.go` |

## Testing

```sh
go vet ./...
go test ./...
go test -race ./internal/{agent,chat,store,chatsync} ./internal/rpc/...
```

| Test file | Covers |
| --- | --- |
| `chatswitch/fork_test.go`, `policy_test.go` | Every fork flow; when a switch is allowed |
| `chatswitch/context_test.go` | What the note keeps, cuts and masks |
| `chat/forkhandoff_test.go` | Forks of switched chats, cuts, waiting forks, deletes, a lost file |
| `chat/switch_test.go` | Retries, crashes, cancels, busy chats |
| `chat/queueswitch_test.go` | Order, failure, helpers, files, sends during a start |
| `rpc/conformance/switch_roundtrip_test.go` | A whole round trip over the wire |
| `rpc/conformance/agentsend_test.go` | What an agent may do |

Fake agents don't show slow starts, late file writes or a CLI that numbers its turns differently. Those caused most of the real bugs, so also try a change with the real agents, on a development host and in chats made for the test:

1. Give each agent a number to remember, switch, and ask the next one for it with no tools allowed.
2. Queue messages for three agents while one works. Each should answer once, in order.
3. Send three messages at once to an agent the chat isn't on.
4. Fork at the first, a middle and the last reply, then fork a fork. A cut copy must not know what came later.
5. Stop, then restart, with messages queued. They should be held, and Send Now should run them.
6. Kill the host while a switch opens, then repeat the request with the same key.
7. Queue a message that has only a file.
8. Delete the original, then open the fork. Delete the fork, then look in `forks/`.
9. Delete `cache.db`, restart, and compare the chats.
