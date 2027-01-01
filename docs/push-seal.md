# Sealed pushes

Every push the host sends is sealed for the phone it goes to: alerts, Live Activities (iOS) and Live Updates (Android). RepoGo's push service (its relay, for older hosts), Apple and Google pass ciphertext, and a phone that sent no key gets nothing. `internal/pushseal` seals; the iOS and Android apps open. `internal/pushseal/testdata/vectors.json` pins exact outputs for their tests.

## The key

- The phone makes 32 random bytes per host and sends them with `devices.push_key`, a paired method: it travels only over the phone's end-to-end TLS channel to the host, never readable by the relay.
- The host keeps it in its 0600 identity file (`push_key` on the peer). Revoking the phone deletes it.
- **Rotation.** Once its key is 30 days old, a phone sends a new one at its next hello. Until the host confirms it, the old one stays current and the new one is offered again at each hello; it already opens what a host that took it seals. When the host confirms it, the phone first saves the old key aside, then makes the new one current; if the save fails nothing moves and the next hello tries again. The new key's 30 days start then, and the old key is kept 48 hours more, for pushes sealed with it still on their way and Live Activities that reopen their box each time they draw. The host needs nothing new: it takes a new key at any time and seals with it from then on. A phone rotates only when it connects, so one that stays away keeps its key longer.
- `enc = HKDF-SHA256(secret, salt empty, info "repogo-push-seal-v1 enc")`, 32 bytes.
- `kid` is the first 4 bytes of `SHA-256("repogo-push-seal-v1 kid" ‖ secret)` in hex. `devices.hello` answers it as `push_key_id`, so a phone sends its key only when they differ or its key is due.

## Negotiation

- The phone sends feature `push_seal` in `devices.hello`: 1 opens Live Activity and Android boxes, 2 also has an iPhone's notification service extension open alerts, 3 also opens deflated boxes and saves the reply a turn's end alert carries. The host answers the level it seals for, now 3; an older host answers nothing, and the phone sends no key.
- **Nothing goes out in the clear.** A phone gets Live Activity or Live Update pushes only when the host holds its key and its `push_seal` is at least 1, and alerts only at 2 on iOS (its notification service extension) or 1 on Android. Any other phone, an app from before sealing included, gets no pushes from this host.
- A hello without the feature drops the key.

## The box

`{"v": 1, "kid": "<8 hex>", "box": "<base64url, no padding>"}`

- `box` = `nonce(12) ‖ ciphertext ‖ tag(16)`, AES-256-GCM under `enc`, a random nonce each time.
- Plaintext: `format(1) ‖ length(2, big-endian) ‖ body ‖ zeros to a multiple of 32 bytes`. Format `0x01`'s body is JSON; format `0x02`'s is the JSON deflated (raw DEFLATE, RFC 1951), sealed only for a phone at `push_seal` 3, which opens it to at most 1 MB.
- Associated data: `"repogo-push-seal-v1"`, then host id, purpose and bind, each prefixed with its 2-byte big-endian length.

| Purpose | Bind | JSON |
| --- | --- | --- |
| `agents.state` | empty | `working`, `needs_you`, `finished`, `chats` (up to 4 `{title, status}`), `at` (Unix ms) |
| `steps.attrs` | empty | `key`, `project` |
| `steps.state` | the activity's key | the step state, plus `at` |
| `fcm` | empty | the data map the Android app reads: a Live Update's or an alert's fields |
| `alert` | empty | an iOS alert's `title`, `subtitle`, `body`, `thread`, `fields`, and a turn's end `reply` (below) |

## On the wire

- **iOS:** `content-state` is `{"sealed": <box>}`. An agents start keeps `attributes: {"host_id"}`; a steps start sends `attributes: {"host_id", "sealed": <box>}`, and its alert is `RepoGo` / `An activity started`.
- **Android:** the data map is `{"host_id", "v": "1", "kid", "box"}`, for Live Updates and alerts alike: an Android app at `push_seal` 1 opens both. Android skips level 2 (the iPhone's extension): its app advertises 1, or 3 once it opens deflated boxes and saves a turn's reply.
- **iOS alerts,** for a phone at `push_seal` 2 (its notification service extension opens them): `aps` is `{"alert": {"title": "RepoGo", "body": "New notification"}, "sound": "default", "mutable-content": 1}`, beside it `host_id` and `sealed`, a box of purpose `alert` holding `title`, `subtitle`, `body`, `thread` and the tap `fields`. An alert that waits on the user (an approval, a question, a plugin's `priority: "high"`) also carries `"interruption-level": "time-sensitive"`, so it breaks through Focus; Android's `priority: "high"` stays inside the box. A turn's end also carries `"content-available": 1`, so iOS wakes the app to fetch the chat's new rows; the app keeps its own record of the boxes it fetched for, apart from the extension's. The collapse id is `hex(HMAC-SHA256(HKDF(secret, info "repogo-push-seal-v1 collapse"), id))`, first 16 bytes. An iPhone at 1 gets no alerts.

## What the phones refuse

- A box that doesn't open is never shown: cards draw "Open RepoGo to see activity", Android drops the message.
- Once a host has held one of the phone's keys, plaintext Live Activity states and Android messages from it are refused, since the relay could have written them. That lasts until a hello says the host no longer seals: a host that lost the key sends nothing until it has one again. Android also drops plaintext naming no host, or a host it isn't paired with.
- An alert carries when it was sent (`at`; Android's map, `timestamp`) inside the box. An alert with no time, one sent more than a day ago, or a box already opened, is a replay: an iPhone shows it as the fixed text, Android drops it. Both remember opened boxes, by their nonce bytes, for a day plus five minutes of clock skew, across restarts. Live Activity states are ordered by their own `at`, Android's Live Updates by generation and revision, so a late end still clears its card.
- What a tap acts on (chat, page, link) comes only from the box: an iPhone drops the fields the relay sent beside it.
- An iPhone can't refuse a plaintext alert: iOS draws an alert itself, and runs the notification service extension only when the push sets `mutable-content`, which a relay can leave off. So the relay, or anyone holding its push credentials, can always show made-up alert text. It can't read sealed content or make a tap do anything: what a tap opens comes only from the box. Step 8 stops the app from acting on plaintext at all; it doesn't stop iOS from showing it.

## Design limits

- **No forward secrecy.** One secret seals every push for a phone and host until it changes. Whoever takes it, from the phone or the host, can open the pushes they captured that were sealed with it. Rotation bounds that to about a month of pushes, and only once the old key is gone from the phone and the host, backups of the host's identity file included; it doesn't help against someone who still controls either end.
- **Spoofed alerts on iOS.** A relay can show an alert with text of its choosing; it can't read sealed pushes or decide what a tap opens.
- **A new TLS key means pairing again.** Rotating the host's TLS certificate doesn't teach paired phones the new pin.

## What stays visible

The start alert's fixed text; that an iOS alert may wake the app (`content-available`) or is urgent (`interruption-level`); `event`, `timestamp`, `stale-date`, `dismissal-date`, `attributes-type`, `input-push-token`; the host id, token, grant, topic and environment; when and how often pushes go, and on Android their priority; the size to the nearest 32 bytes.

## A turn's reply in its alert

A turn's end alert to an iPhone at `push_seal` 3 carries the turn's rows, so the phone saves them without waking to fetch. The host waits up to 4 s for the turn's final message to be saved, then seals the alert deflated (format `0x02`) with `reply`: `{"cache_epoch", "host_version", "page"}`, `page` being `chats.messages` from the first row after the prompt (from the `agent_turn` row for a turn the agent began). It sends the alert alone, plain format `0x01`, when the rows weren't saved in time, the turn failed or was stopped, or the alert with them is over 4 KB. An Android phone at `push_seal` 3 gets the same in its data map's box, deflated: `reply`, the JSON above as a string, which the app saves as the push arrives. An iPhone's notification service extension leaves the reply in the App Group for the app, which adds the rows to the chat's saved file only where they join it: same cache epoch, generation and host version, starting at or before its end. Anything else is dropped, and the app fetches as before.
