# RepoGo host

Run coding agents on your computer from your phone.

The RepoGo host runs in the background on your computer. Pair it with the
RepoGo iPhone app and you can chat with Claude Code and Codex, follow their
work, and pick up your existing sessions, all from your phone.

## Get started

```sh
npx @repogo/host
```

This installs the host as a background service and shows a pairing code.
Scan it with your iPhone camera. If you don't have RepoGo installed, an App
Clip opens so you can pair and start chatting right away.

To pair another device later:

```sh
npx @repogo/host pair
```

## Requirements

- macOS 13 or newer, or Linux, on Apple silicon/arm64 or x64
- Node.js 22 or later (only to install and run the `npx` command)
- Claude Code or Codex on the same computer; RepoGo can install either and sign you in from your phone

## Privacy

- Your chats and code stay on your computer.
- Your phone and your computer talk end-to-end encrypted. RepoGo's relay only
  forwards encrypted bytes and never stores chat or code content.
- RepoGo needs no account to get started.

## Commands

| Command | What it does |
| --- | --- |
| `npx @repogo/host` | Install and start the host, then show a pairing code (or, once a device is paired, the status) |
| `npx @repogo/host pair` | Show a pairing code for another device |
| `npx @repogo/host pair tailscale` / `pair lan` | Show a code that pairs straight with this computer, on its tailnet or its local network |
| `npx @repogo/host network` / `network <option> on` / `off` | Show or change how phones reach this computer (`relay`, `tailscale`, `lan`) and what it sends out by itself (`notifications`, `updates`) |
| `npx @repogo/host status` | Show whether the host is running |
| `npx @repogo/host devices` / `devices revoke <id>` | List the paired devices, or remove one: its connections close and it can no longer reach the host |
| `npx @repogo/host start` / `stop` / `restart` | Start, stop or restart the background host |
| `npx @repogo/host logs` | Show the host's logs |
| `npx @repogo/host update` | Update to the latest version; refuses while chats, terminals or actions are running (`--now` stops them) |
| `npx @repogo/host keep-awake enable` | Keep a Mac awake with its lid closed while a device is paired (one `sudo` prompt) |
| `npx @repogo/host tunnels` / `tunnels close <slug>` | List the public URLs open to your local servers, or close one |
| `npx @repogo/host uninstall` | Remove the background service; keeps your pairings and data in `~/.repogo` |

## Uninstall

```sh
npx @repogo/host uninstall
rm -rf ~/.repogo
```

`uninstall` keeps your pairings and data in `~/.repogo`. Delete that folder to
remove everything.

## Support

- Website: [repogo.app](https://repogo.app)
- Source: [github.com/repogoapp/host](https://github.com/repogoapp/host)
- Report a problem: [github.com/repogoapp/host/issues](https://github.com/repogoapp/host/issues)

## License

The RepoGo Host and its plugin SDK are open source under the
[Apache License 2.0](https://github.com/repogoapp/host/blob/main/LICENSE). Third-party notices are in
[THIRD_PARTY_NOTICES.md](https://github.com/repogoapp/host/blob/main/THIRD_PARTY_NOTICES.md). The RepoGo name and logo are
trademarks and aren't covered by the license.
