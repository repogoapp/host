# RepoGo Host

The RepoGo host is the `repogo` binary that runs on your computer, so you can
drive your coding agents from the [RepoGo iPhone app](https://apps.apple.com/us/app/repogo/id6754802814).
It runs on macOS and Linux.

Your chats and code stay on your computer. Your phone connects straight to the
host over Tailscale or your local network when it can, and through RepoGo's
relay when it can't. Either way the connection is end-to-end encrypted: the
relay forwards bytes it cannot read and never stores chat or code content.

This repository holds the host, the relay behind `h.repogo.app`, and the
[`@repogo/plugins`](plugins-sdk/README.md) SDK. The iPhone app isn't part of it.

## Get started

```sh
curl -fsSL https://repogo.app/install.sh | sh
```

This installs the host as a background service and shows a pairing code. Scan
it with your iPhone camera. With Node.js 22 or later, `npx @repogo/host` does
the same. Either way `repogo` is linked into `~/.local/bin`, so later commands
are `repogo <command>`; `repogo help` lists them. If RepoGo isn't installed, an
App Clip opens so you can pair and start chatting right away.

### Requirements

- macOS 13 or newer, or Linux (Ubuntu 22.04 or newer), on Apple silicon/arm64 or x64
- Node.js 22 or later only for the `npx` install
- Claude Code or Codex on the same computer; RepoGo can install either and sign you in from your phone

### Commands

| Command | What it does |
| --- | --- |
| `repogo` | Install and start the host, then show a pairing code (or, once a device is paired, the status) |
| `repogo pair` | Show a pairing code for another device, which pairs from anywhere through repogo.app and the relay |
| `repogo pair tailscale` / `pair lan` | Show a code that pairs straight with this machine, on its tailnet or its local network; nothing goes through RepoGo's servers. Asks to turn that connection on if it's off |
| `repogo network` | Show how phones reach this host and what it sends out by itself |
| `repogo network <option> on` / `off` | Turn one on or off: `relay`, `tailscale`, `lan`, `notifications` or `updates` ([what each does](#network-options)) |
| `repogo status` | Show whether the host is running |
| `repogo devices` / `devices revoke <id>` | List the paired devices, or remove one: its connections close and it can no longer reach the host |
| `repogo devices revoke --all` | Remove every paired device and end any reusable invite (asks first; `--yes` skips) |
| `repogo start` / `stop` / `restart` | Start, stop or restart the background host |
| `repogo start --lan` / `--tailscale=false` | Start with the local network on, or Tailscale off: the same switches as `repogo network` |
| `repogo logs` | Show the host's logs |
| `repogo update` | Update to the latest version; refuses while chats, terminals or actions are running (`--now` stops them) |
| `repogo keep-awake enable` | Keep a Mac awake with its lid closed while a device is paired (one `sudo` prompt) |
| `repogo voice on` | Let a phone's mic in Remote Desktop be the Mac's default input, for voice apps (one `sudo` prompt; `off` removes it) |
| `repogo tls` | Show the TLS key phones pin, and its counter |
| `repogo tls rotate` | Replace the host's TLS key, for one that may have leaked; every paired device pairs again |
| `repogo tunnels` / `tunnels close <slug>` | List the public URLs open to your local servers, or close one |
| `repogo screens <command>` | Drive this machine's iOS simulators and Android emulators: `elements` reads what's on screen by label, then `tap`, `swipe`, `type`, `key`, `button`, `rotate`, `fold`, `open-url`, `launch`, `screenshot` and `recording start` / `stop`. Agents get the same as `screens_*` tools; `repogo help screens` lists them all |
| `repogo urls [<plugin>]` | List the plugin methods that answer plain HTTP: each URL, this machine's or the public one, and whether it needs a key |
| `repogo keys <plugin>` | Print a plugin's key for its HTTP methods that take one, making it the first time; `--new` replaces it, `--delete` removes it, and `repogo keys` lists every plugin's |
| `repogo uninstall` | Remove the background service; keeps your pairings and data in `~/.repogo` |

## How it works

The host has four parts.

### Connections

The host dials out, and on its own listens only on `127.0.0.1` (and, for
plugin methods that opt in, its Apple container networks; see below). Phones reach
it through RepoGo's relay, `h.repogo.app`, over TLS 1.3 that runs
straight from the phone to the host: the relay only pipes the bytes.

Pairing gives the phone the host's identity (an Ed25519 key) and its signed
TLS pin. A phone's own key is Ed25519, or P-256 when it lives in the iPhone's
Secure Enclave.

```
phone ──TLS 1.3──▶ relay ──same bytes──▶ host
        <host-id>.h.repogo.app      dialed back over the host's link
        reads the name, holds no key
```

1. The host holds a link to `h.repogo.app:443`, the relay in
   [`hrelay/`](hrelay/). That TLS ends at the relay with a Let's Encrypt
   certificate, and the host proves its identity by signing a challenge.
2. A phone opens TLS to `<host-id>.h.repogo.app`. The relay reads the server
   name from the ClientHello, sends the host a dial notice with a one-time
   token, and the host dials back with it. The relay then copies bytes both
   ways; it never holds a key for the phone's TLS.
3. The host serves its own certificate. Its P-256 key is made on first run in
   `~/.repogo/tls-key.json` (0600) and a fresh self-signed certificate wraps it
   at each start. The phone pins the key's SPKI SHA-256, signed by the host's
   identity over `repogo-tls-pin-v1`, the host ID, the SPKI and a counter, and
   ignores CAs. `repogo tls rotate` makes a new key under the next counter; no
   phone trusts it, so every device pairs again.
4. Both ends require TLS 1.3. The key exchange depends on what they
   negotiate, for example X25519MLKEM768 or X25519.
5. The phone's hello signs the host's challenge plus 32 bytes exported from
   this TLS session (`EXPORTER-repogo-hello`), so a signature can't be replayed
   on another connection. The host checks it against its paired devices.
   For a paired device over TLS the hello reply includes `security` with
   this connection's `tls`, `cipher`, `key_exchange`, `tls_certificate`,
   `host_identity` and `device_identity`. The last three name key algorithms.
   `supported_auth` lists the device signatures the host accepts. A resumed
   session can omit details that TLS did not negotiate again.
6. A hello may ask for compression (`"deflate": true`), and the host's reply
   confirms it. From then on every message, both ways, is a binary frame: one
   codec byte (`0x00` raw, `0x01` deflate), then the message. Each message is
   compressed alone, and only when it is 1 KB or more and shrinks to 90% or
   less; it may not inflate past the 8 MB message limit. Without the flag,
   messages stay plain text frames.

A phone that isn't paired is let in only while a pairing code is live, and only
for one `pair.complete` of its own key. `devices.rotate` moves a paired phone to
a new key, such as one in the Secure Enclave: both keys sign
`repogo-rotate-v1`, the host ID, the old device ID and the new key, so it needs
no pairing again.

The relay caps each address at 32 connections and each host at 16 phones
waiting to be dialed back, pings links every 25 s, and drops a control line
over 64 KB. `REPOGO_HRELAY` sets the relay's address (`host:port`) or turns it
`off`, and `REPOGO_HRELAY_CA` names a PEM file of extra roots for a relay with
a private certificate. It also meters each host's phone traffic, all its phones
together: a 32 MB burst, then 4 MB/s; a log line past 2 GB in a UTC day and a
refusal past 10 GB until midnight; and it closes a stream idle for 2 minutes.

#### Direct on your network

From 0.1.44 (with RepoGo 1.0.4), the host also serves phones without the relay:

- **Tailscale, on by default.** When Tailscale is up, the host listens on this
  machine's tailnet address, port 47443, and follows the address as Tailscale
  comes, goes or changes it. Turn it off on a shared or work tailnet, where
  every member can reach the port.
- **Local network, off by default.** The host also listens on the machine's LAN
  address, on whatever network it joins, a café's included: anyone there can
  reach the port, but can't connect without pairing.

`host.status` reports each address, and the phone tries them before the relay.
Each listener serves the same pinned TLS and session-bound hello as the relay
route, and caps how many connections may wait before their hello.

`repogo pair tailscale` and `repogo pair lan` pair this way too. The code names
the machine's address, and the phone fetches the invite from the host itself,
sealed under the code.

#### Network options

`repogo network` lists these and turns each on or off. They take effect at once,
with no restart, and are saved in `state.db`.

| Option | Default | Off means |
| --- | --- | --- |
| `relay` | on | The host keeps no link to the relay. Phones reach it only on your tailnet or local network, and public links (tunnels, public plugin URLs, connected apps) stop, since they go through RepoGo's servers |
| `tailscale` | on | The host doesn't listen on the tailnet address |
| `lan` | off | The host doesn't listen on the LAN address |
| `notifications` | on | The host sends no pushes or Live Activities |
| `updates` | on | The host doesn't look for new versions or model prices by itself; `repogo update` still works |

One of the first three stays on, so phones can always get in. A paired
phone can change them too, except to turn off the one it's connected through.

These cover what RepoGo sends. The agents, plugins and MCP servers you run make
connections of their own.

#### Tunnels

A tunnel gives a local server a public URL, `<slug>.repogo.dev`, for six hours.
repogo.app picks the slug and records which host and port it reaches; the
host keeps one WebSocket open to RepoGo's tunnel gateway
([`tunnelgateway/`](tunnelgateway/)), proves its key, and answers each visitor's
request over it.

Tunnels are not end-to-end encrypted. The visitor's TLS ends at the gateway's
proxy, so the gateway reads every request and response in the clear. It caches
answers to requests that carry no cookie and no header named like a key or
token (`Authorization`, `X-API-Key`), unless your server marks them `private`
or `no-store` or sets a cookie: a page or JSON for up to a minute when your
server sends `s-maxage`, and static files such as scripts, styles, images and
fonts for their `max-age`, or up to five minutes when your server sends no
cache headers. Anyone with the URL can open it until
it closes or expires; a WebSocket already open stays open until either side
closes it.

#### Plugin methods over HTTP

From 0.1.44, a plugin method may opt into plain HTTP, at two addresses, which
answer 404 to everything until one does:

- **This machine and its containers**, port 47444: `127.0.0.1`, and the gateway
  of each Apple container network while a container runs on it. Each listener
  takes calls only from its own network, and never listens on the LAN.
- **The public address**, `h-<host id>.repogo.dev`, through RepoGo's tunnel
  gateway, over the link the host keeps to it while a tunnel or such a method
  is open. The gateway ends TLS, so it sees these requests, as it does a tunnel's.
  It's off until Public Plugins (`public_plugins`) is turned on from a paired
  device; until then it answers 404 and this machine's address still works.

`repogo urls` lists each method's URLs. Each plugin has one key for its methods
that take one, kept in `state.db` and shown by `repogo keys <plugin>`. The plugins SDK's README covers who may call
each method and what it answers.

#### Push notifications

The push service, [`push/`](push/) at `push.repogo.app`, holds the keys for
Apple and Google. The host sends it each push as one HTTPS request signed with
the host's identity key, with nothing held open between them, so pushes work
with the relay off. What a push says is sealed for the phone
([`docs/push-seal.md`](docs/push-seal.md)); the service sees the host's
address, the phone's push token, and the time and size. `REPOGO_PUSH` names
another service or turns pushes `off`. Hosts up to 0.1.60 push on their link
to the relay, which still takes them.

Push notifications require a grant signed by the paired phone and an Apple App
Attest assertion covering the host, token, APNs environment, and grant time. The
service checks the grant against the host that signed the request. The app only grants
tokens received through its notification APIs. The service pins Apple's App
Attest root and the app's identifier; a self-created identity and a leaked token
are insufficient. Grants are reusable for up to 7 days, with Apple's
certificates checked as of the grant's signed time, so their assertion counters
are not treated as one-shot login counters. The attestation binds the app key to
the phone identity.

The service can't revoke a grant, so an unpaired host can push until its last
grant expires. On connect, phones sign a new grant when the host has none,
the token or environment changed, or the grant is over three days old.
Each host may send 240 pushes a minute and each token may receive 120.
The iOS app needs the App Attest capability in its provisioning profile.
The App Clip receives no pushes.
Push registration fails closed when App Attest is unavailable.

### RPC calls

The phone talks to the host in JSON-RPC 2.0 over that connection: list
chats, send a prompt, read a file, check git status, open a terminal. The host
pushes live updates (a reply streaming in, a file changing) the same way. Every
method's params and result are listed in [`docs/host-methods.md`](docs/host-methods.md),
and every event in [`docs/host-events.md`](docs/host-events.md).

A few methods, such as starting a pairing, only answer on this computer: they
need the token in `~/.repogo/runtime.json` (readable only by you) and are
refused from a phone.

### Agent runs

The host runs the agent CLIs you already have, signed in as you: Claude Code
through its stream-json mode and Codex through `codex app-server`. Each chat
runs in its project's folder. Turns in one chat run in order; different chats
run at the same time.

The host also reads the Claude Code and Codex sessions you started yourself,
in a terminal or your editor, so their history shows up on your phone.

### Plugins

RepoGo supports plugins: small apps in `~/.repogo/plugins`, written with
[`@repogo/plugins`](plugins-sdk/README.md), that run on this machine. They're
meant for custom developer tooling that helps your own workflow (a deploy
button, a status page, a webhook that starts an agent), not for production
applications.

The host provides the building blocks: collections, key-value storage, streams
and files, methods that cards, agents, crons and HTTP can call, and access to
the host's own methods and your agents. You build the plugins, alone or with an
agent, and they run with your account's access, so it's your responsibility to
make sure they're secure: check what an agent wrote, require a key on methods
served over HTTP, and choose the permission mode of any agent a plugin starts.

## What it changes on your computer

- `~/.repogo/` holds the binary, your pairings, the host's identity and TLS
  keys, a cache of your chat list, and logs. Delete it to remove everything.
- A launchd agent (macOS) or a systemd user service (Linux) starts the host.
  On Linux, `install` also turns on lingering (`loginctl enable-linger`) so the
  host starts at boot, not at your first login; where that needs root it
  prints the `sudo` command. On macOS the host starts at login, so a Mac that
  restarts unattended needs automatic login, which FileVault doesn't allow.
- Hooks in `~/.claude/settings.json` and `~/.codex/hooks.json` tell the host
  when you run an agent outside RepoGo. Your own hooks are left untouched, and
  `uninstall` removes only RepoGo's. Codex asks you to trust them once
  (`codex`, then `/hooks`).
- `keep-awake enable` adds `/etc/sudoers.d/repogo`, which lets the host run
  `pmset -a disablesleep` and nothing else. The desktop app's **Keep awake with
  the lid closed** switch adds and removes the same file.
- `voice on` adds the RepoGo Mic audio driver to
  `/Library/Audio/Plug-Ins/HAL` and restarts Core Audio. While a phone's mic
  is on in Remote Desktop, RepoGo Mic is the default input; turning it off
  puts the input you had back. `voice off` removes the driver.

## Uninstall

```sh
repogo uninstall
rm -rf ~/.repogo
```

## Build from source

Requires Go (see `go.mod` for the version).

```sh
scripts/build-host.sh ~/.repogo/bin/repogo
~/.repogo/bin/repogo serve    # run in the foreground
```

### Testing

```sh
go test ./...
```

`internal/rpc/conformance` runs every method through the in-process router, a
local WebSocket, and the host's pinned TLS, on temporary data.

### Layout

```
repogo/        the host binary: commands, config, start, update
hrelay/        the relay behind h.repogo.app: pipes phones' TLS, sends older hosts' pushes
push/          the push service behind push.repogo.app
tunnelgateway/ the tunnel gateway behind <slug>.repogo.dev
npm/           the `npx @repogo/host` installer
plugins-sdk/   `@repogo/plugins`, the package plugins are written with
tunnelwire/    wire types between the host and the tunnel gateway
internal/      the host's packages: transport and encryption, RPC methods,
               agent runners, transcript reading, git, files, terminals
docs/          how chats are saved and switched, and generated method and event
               references
```

## Contributing

Pull requests are welcome. Run `go test ./...` before you send one, and open an
issue first for a larger change, so we can agree on the approach before you
build it.

## Security

Please don't report a security problem in a public issue. Report it privately
through [GitHub's private vulnerability reporting](https://github.com/repogoapp/host/security/advisories/new),
and we'll reply there.

## Support

- Website: [repogo.app](https://repogo.app)
- Report a problem: [github.com/repogoapp/host/issues](https://github.com/repogoapp/host/issues)

## License

The RepoGo Host and its plugin SDK are open source under the
[Apache License 2.0](LICENSE). Third-party notices are in
[THIRD_PARTY_NOTICES.md](THIRD_PARTY_NOTICES.md). The RepoGo name and logo are
trademarks and aren't covered by the license.
