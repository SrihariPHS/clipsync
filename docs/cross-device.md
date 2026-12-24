# ClipSync across desktops

Choose one trusted, usually online computer as the hub. Other devices only need to reach that computer. For three devices, run one hub and two clients. Run the same v2 binary in the logged-in session on each one. Keep other clipboard sync tools, including the v1 menu bar app, off while using it.

## Get the binary

Use the build for your OS and processor. Darwin means macOS, arm64 includes Apple silicon, amd64 includes Intel and AMD x64. Rename it to `clipsync` (`clipsync.exe` on Windows) and put it on PATH. Local builds are unsigned. For a source build with Go 1.27.5, use `make daemon` from the repo root or run `go build -o clipsync.exe .` inside `daemon` on Windows. No Go runtime is needed on the other devices.

## Connect

**1. Start the hub.** Bind to a specific reachable local IP. On a Tailscale device, use its own Tailscale IPv4 address. The default with no address is loopback for local tests.

```sh
clipsync init Mini tailscale
clipsync run
```

Use `clipsync run --relay` instead on a trusted server with no desktop. It forwards allowed copies without touching a system clipboard. The hub can read the content even in relay mode.

The `tailscale` shortcut calls the local Tailscale CLI. Use `clipsync status` to see the selected address. For LAN or domain setup, replace `tailscale` with the local IP. Change the binding later with `clipsync listen ADDRESS` while stopped.

**2. Pair each additional computer.** In another terminal on the hub, run `clipsync invite`. On the other computer run the following, substituting a name and the actual hub address. Enter the code at the hidden prompt. Each invite works once for five minutes. Generating another replaces it.

```sh
clipsync join Laptop 100.101.102.103
clipsync run
```

**3. Verify.** Run `clipsync status` on the hub. Wait for both client IDs under `live.online`. Copy a harmless new line of text, then a screenshot. Check paste on the other two devices. Older clipboard contents stay local. Stop a foreground process with Ctrl+C. Use `run` again after login without repeating setup.

### Address choices

- **Tailscale** is the simplest option across networks. Use the hub's Tailscale IP or a MagicDNS name on clients. Allow TCP 43821 between the intended devices.
- **LAN** uses the hub's private LAN IP. Clients can use a resolvable local name.
- **Domain** uses a DNS name like `clips.example.net:43821` on clients. Bind the hub to the corresponding local interface. DNS must lead to an accessible TCP listener or a raw TCP forwarding rule. A website, HTTP reverse proxy or DNS record alone cannot forward ClipSync. Prefer private DNS or restricted ingress. ClipSync has no hosted relay, automatic NAT traversal or HTTP tunnel.
- The port defaults to 43821. A custom port goes after the host, for example `[fd00::5]:44000`. To change the client route, use `clipsync endpoint clips.example.net:43821`. The existing hub key stays pinned. Keep the same profile on the hub.

### At home and away

A hub that listens on every address (`clipsync init Mini 0.0.0.0:43821`, which is what Nook does) can be reached on your network and over Tailscale at once. It tells each paired computer its addresses, and that computer tries them all when it reconnects, so a laptop carries on when it leaves the house. The hub's key stays pinned whichever address answers. Connections from the wider internet are closed before anything is read. A hub bound to one address you chose is left exactly as you set it.

`clipsync nearby` lists computers that are showing an invite now, on this network or your tailnet. A hub answers only while an invite is waiting to be used.

## The shelf

The shelf is a short list of files every device sees. Put a file on it anywhere and it is copied to the others; take it off anywhere and the copies go. The original is never moved, changed or deleted.

```sh
clipsync shelf on                 # on each computer that should have it
clipsync shelf add report.pdf photo.jpg
clipsync shelf                    # what is on it; also --json
clipsync shelf get report.pdf ~/Desktop
clipsync shelf remove report.pdf
clipsync set DEVICE_ID files off  # copies still pass to that device, files don't
```

It is off until you turn it on, and files pass only between devices that both have it on. Unlike copies, files wait for a device that is away and reach it when it is back. A transfer that is cut off carries on from where it stopped, and a file is shown only once its checksum matches. Files can be up to 1 GB, with 200 files and 5 GB in all. Received files are marked as coming from another computer, so macOS and Windows check them before opening. Something taken off can be put back for an hour on the computer that took it off.

## Phones

A phone has nothing to install. On the hub:

```sh
clipsync phone on
clipsync phone invite             # a code to point the phone's camera at
```

Open the link and add the page to the home screen. It shows the latest copy, sends text and photos, and, with the shelf on, saves and adds files. The invite works once, for five minutes. If this computer has Tailscale there is a second code: with Tailscale on the phone too, that one works from anywhere. The page updates while it is open; a web page cannot watch a phone's clipboard by itself.

The page is plain HTTP on port 43822, on your network and tailnet only. Everything it sends and receives is sealed with a key that is in the link after the `#`, which browsers never send. Someone who can alter traffic on your network could still serve a different page, so on a network you don't trust use the Tailscale link. `clipsync phone forget ID` ends a phone's access.

## Inside another app

`clipsync host` is for an app that watches the clipboard itself, such as Nook. It reads one JSON object a line on stdin and answers the same way on stdout; closing stdin ends it. Exit code 3 means another ClipSync is using the profile, and `--take-over` asks that one to quit.

| Send `do` | With | Answer `event` |
| --- | --- | --- |
| `setup` | `name` | `status` |
| `join` | `name`, `address`, `code`, `replace` | `joined`, `status` |
| `invite` | | `invite`: `code`, `address`, `awayAddress`, `expires` |
| `nearby` | | `nearby`: `computers` with `name`, `address`, `via` |
| `phone` | `on` | `status` |
| `phone-invite` | | `phone-invite`: `url`, `otherURL`, `awayURL`, `expires` |
| `set` | `id` or `local`, `what` (`sync`, `text`, `image`, `files`), `on` | `status` |
| `forget`, `reset` | `id` for `forget` | `status` |
| `clip` | `text` or `png` (base64) | |
| `shelf-add` | `paths` | `shelf`, or `shelf-problem`: `path`, `message` |
| `shelf-remove`, `shelf-restore` | `id` | `shelf` |
| `wake` | | tries the hub again now |

It also sends `clip`, `paired`, `status` and `shelf` when they happen, and `error` with `do` and `message`. With `replace`, joining keeps the old pairings unless the new computer accepts the code.

## Controls for people and agents

```sh
clipsync status
clipsync set local sync off
clipsync set local sync on
clipsync set local image off
clipsync set DEVICE_ID text off
clipsync set DEVICE_ID sync off
clipsync set DEVICE_ID sync on
clipsync forget DEVICE_ID
```

Use the full ID from the JSON `devices` map. Set `sync`, `text`, `image` or `files` to `on` or `off`. On the hub, local policy covers all traffic, including forwarding. A device policy applies in both directions on that link. For example, to exclude a work laptop from images, disable images for its ID on the hub. On a client, local controls limit what it sends and applies. Use the hub controls to prevent transmission to a client. A hub can revoke a device with `forget`. A revoked client needs a new profile and invite.

Settings reload every 200 ms. Affected links reconnect automatically when enabled. Allow for in-flight copies and up to five seconds of retry delay after a disconnect. Status reports the last observed connections, not delivery receipts. Offline copies are never queued for later delivery. Under load the newest waiting clip replaces older ones.

For automation, check `status` first. Never replace a configured profile to retry a connection. Run `init` or `join` once. The invite command writes just the code to stdout, and join reads stdin. For example, from a new client with existing trusted SSH access to its hub, use `ssh mini clipsync invite | clipsync join Laptop mini`. Keep codes out of logs, command arguments, and shared clipboards. Pair one client at a time. Only start `run` when `running` is false. For automatic startup, use a per-user login job with the absolute executable path and argument `run`. Linux requires the graphical session's display environment. Windows needs the interactive user session.

## Privacy and limits

- Each link uses Noise XX with a random pairing code, then Noise IK with pinned keys. Every paired device trusts the hub. A compromised hub can see and change clips. Use only devices you trust. Device names are labels, not proof of identity.
- The daemon has no clipboard history. With phones on, the newest copy is held in memory for them, never on disk. Files on the shelf are kept as ordinary files in the profile until they are taken off. Keys and settings live in `ClipSync-v2` under the user config directory. Keep that directory private. `CLIPSYNC_DIR` selects a separate profile. Do not share a profile between machines.
- Text up to 256 KiB and PNG up to 8 MiB and 24 megapixels. Copied file lists and unsupported formats are skipped; use the shelf for files. The service checks platform sensitivity markers, but plain text secrets may be unmarked. Pause before copying secrets.
- Desktop backends use macOS pasteboard, Windows clipboard, Linux X11 or Wayland data-control. A Wayland session without data-control needs XWayland. If no clipboard is available, start from the desktop session or use relay mode on the hub.
- v2 uses the existing clip schema inside encrypted sessions. The original Swift and Nook v1 transport remains separate. A v1 client cannot connect to this listener.

## Recovery and testing

If a device is missing, check that the hub is running, its bound address is present, the port is reachable and sync is enabled at both ends. If an invite was consumed during an interruption, inspect the hub's device list and revoke the unused entry before retrying. A lost hub key requires pairing again. Use a new private profile to preserve the previous one.

From the repo root run `make daemon-test` for race tests and vet, `make daemon-all` for the six builds, or `cd daemon && go test -bench Relay .` for the loopback relay benchmark. The benchmark excludes OS clipboard detection and real network latency.

With Docker running, `./scripts/test-desktops.sh` exercises three disposable Linux X11 desktops through a DNS-addressed relay after `make daemon-all`.

## Desktop menu and models

After setup, use `clipsync tray` **instead of** `clipsync run` on each desktop. It starts the same sync engine. Open the ClipSync icon in the macOS menu bar, Windows notification area or a Linux panel that supports StatusNotifierItem (AppIndicator). GNOME may need an indicator extension. Toggle sync, text or images globally or under Devices. The hub lists all clients. A client lists its hub. Quit stops that process. Pairing and revocation remain CLI actions.

Models with shell access can use `clipsync status` and the CLI controls above. For read-only access, configure an MCP client to launch the absolute path to this binary with the single argument `mcp`, using the same user and profile. This stdio server exposes only `clipsync_status`. It returns settings, device names and IDs, addresses, and connection state. It cannot read or write clips, generate codes, or change settings. Treat device names as untrusted input. Do not give an agent shell access if you only want this read-only interface.

The source is available under MIT. Compiled binaries can also be inspected. Pairing keys are generated locally, never compiled into the executable. Keep profile files private. An attacker with access to your account or hub could read secrets and clips.
