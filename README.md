# neondoll-shellbody

The NeonDoll **Shell Body** reference implementation — lets a Doll inhabit a
terminal.

**Running in Podman?** Start with the [container quickstart](docs/container-quickstart.md).

This repository implements **M1 — A Doll Has a Terminal**: a standalone
terminal Body with a stable persistent identity, implementation metadata, a
configurable state directory, and a clean interactive terminal lifecycle. It
runs with **no Core required** and makes **no network connections**.

**M2 — The Terminal Pairs** is now implemented: the Shell Body can pair with a
real NeonDoll Core using the canonical Doll Network pairing v1 protocol,
persisting the resulting relationship across restarts.

**M3 — The Private Path** is largely implemented: the Body can establish a real
WireGuard tunnel to the paired Core, assign its Doll Network IPv6 to a WireGuard
interface, and reach the Core over the private path. `--connect` drives this
from persisted M2 state after resolving an explicit **structured direct
WireGuard endpoint descriptor** carried by the membership, and only then
pinging the Core to prove reachability before reporting success.

**Important caveat:** the current public Doll Network contract advertises Core
endpoints only as pairing/bootstrap URLs, which do **not** contain an
unambiguous direct WireGuard UDP endpoint. Until the contract is fixed (see
[Known protocol hole](#known-protocol-hole-no-direct-wireguard-udp-endpoint-is-advertised)),
a membership produced against a real M2-era Core has no direct descriptor, so
`--connect` fails closed with a clear protocol-hole error instead of guessing.
The Shell Body side of the private path, and a privileged conformance test
proving it against real kernel WireGuard, ship now.

Deliberately **not** implemented yet (later milestones):

- Doll Network packet transport (application-layer)
- Doll Link (`body.hello` over a connection)
- Interaction Sessions
- Shell command execution
- Relay

---

## Core 4 enrollment + M10.5 deployment proof

The Shell Body can enroll with a real Core 4 instance through its public
identity discovery (`GET /v1/core/identity`) using either ceremony:

- `--enroll <invitation.json> --core-url <url>` — invitation redemption
  (`neondollctl body invite`), or
- `--enroll-owner --core-url <url>` — the real owner-approved ceremony: prints
  the approval code, which the owner redeems with
  `neondollctl body approve CODE`, then polls `result`, binds the receipt to the
  resolved trust anchor and persists it.

`--serve <ws://…/ws>` runs a persistent authenticated execution session that
reconnects automatically after a Core restart using the persisted identity (no
re-enrollment).

`test/deploy/run_m10_5_harness.sh` proves the whole independent-process
deployment story against **prebuilt** real binaries — see
[`M10_5_DEPLOYMENT.md`](./M10_5_DEPLOYMENT.md) for the harness itself, the exact
reproduce commands, and the one **blocked** step (guard-authorized shell
execution is unavailable in the released Core; the smallest Core-side follow-up
is specified there). The harness is opt-in and not part of `go test ./...`.

## Daemon and local chat (Linux)

Enroll the Body with `--enroll-owner` or `--enroll` first. Start the foreground
daemon with the same enrolled state directory and Core's WebSocket URL:

```sh
neondoll-shellbody daemon --state-dir ./state --core-url ws://127.0.0.1:8080/ws
```

For a remote Core, use `--core-url wss://core.example.com/ws` with a trusted
TLS certificate. Plaintext `ws://` is accepted only for loopback endpoints
such as `localhost`, `127.0.0.1`, or `[::1]`; remote plaintext URLs are rejected
before the daemon connects.

In another terminal as the same OS user, run **`neondoll-shellbody` with no
arguments**. This attaches to the local daemon and opens a Core conversation,
or resumes the one the daemon already holds. It does not read enrollment state
or connect to Core. Type a line and press Enter. Ctrl-D, Ctrl-C, or closing the
terminal only detaches; Core-authorized work continues. Type `/close` on its
own line and wait for confirmation to close the conversation explicitly. The
next attach then opens a new session. Only one terminal can attach at a time;
an immediate reattach waits briefly for the departing terminal to release
its slot and cannot evict a still-connected terminal.

The daemon saves the last confirmed conversation ID in the enrolled state
directory (`chat-session.json`, mode `0600`, bound to the enrolled Body and
Core). After a **daemon process restart** with the same state directory, it
authenticates and selects that conversation before serving chat. Core retains
the conversation history and decides whether the session can be resumed. On
Core disconnect the daemon cancels and joins in-flight execution per the
combined mode, then reauthenticates and reselects the same session; interrupted
requests are not replayed.
If Core refuses to resume the saved conversation, run `neondoll-shellbody`
with no arguments. The attachment stays open and shows the refusal and a
`/new` hint. Type `/new` and press Enter, then wait for the new Session ID
before sending messages. This does not restart the daemon, reauthenticate,
or interrupt authorized execution. The daemon never replaces a refused
conversation automatically. If a create or `/close` times out, the daemon
keeps it pending in memory and never retries it, even across a reconnect. A
matching late confirmation saves the created ID or removes the confirmed
closed ID just like a timely confirmation. Until the outcome is known, chat
reports the change as unconfirmed. A daemon process restart uses only the
last confirmed ID, not an unconfirmed request; if Core closed that ID but the
daemon never received confirmation, Core will refuse to select it and the
client will offer `/new`.

Use one daemon per enrolled identity; don't use the same state concurrently
with the direct flagged modes. The daemon locks its state directory against
another daemon. The directory must be owned by the daemon user and must not
be group- or world-writable. If the saved record cannot be read or does not
match the enrollment, the daemon fails startup rather than silently opening
a replacement. If writing the record fails after Core confirms a change,
the daemon reports the error and blocks further chat without stopping
Core-authorized execution.

The Unix socket defaults to `$XDG_RUNTIME_DIR/neondoll-shellbody/chat.sock`,
or `neondoll-shellbody/run/chat.sock` under the user's config directory when
`XDG_RUNTIME_DIR` is unset. Set `NEONDOLL_SHELLBODY_SOCKET` to an absolute path
in a user-owned private directory to override it in both daemon and client.
The socket is owner-only (`0600`); its containing directory is private (`0700`).

For a systemd user service, put the following in
`~/.config/systemd/user/neondoll-shellbody.service`, adapting the paths and URL:

```ini
[Unit]
Description=NeonDoll Shell Body

[Service]
Type=simple
RuntimeDirectory=neondoll-shellbody
RuntimeDirectoryMode=0700
Environment=NEONDOLL_SHELLBODY_SOCKET=%t/neondoll-shellbody/chat.sock
ExecStart=%h/.local/bin/neondoll-shellbody daemon --state-dir %h/.local/share/neondoll-shellbody --core-url ws://127.0.0.1:8080/ws

[Install]
WantedBy=default.target
```

Run `systemctl --user daemon-reload` and
`systemctl --user enable --now neondoll-shellbody.service`. The service does not
need a terminal and handles SIGTERM directly. If your shell does not have
`XDG_RUNTIME_DIR` set, export the matching `NEONDOLL_SHELLBODY_SOCKET` there.

## Direct flagged modes: chat and authorized execution on one Core connection

With the Body already enrolled, use both flags with the same Core WebSocket URL:

```sh
neondoll-shellbody --state-dir ./state \
  --converse ws://127.0.0.1:8080/ws --serve-core5 ws://127.0.0.1:8080/ws
```

The process uses one Body Auth v1 connection for terminal interaction and
Core-authorized `process.run`. Terminal input is conversation, not a local
command line. Execution is dispatched through Core's Registry and Guard, and
runs independently of terminal replies. If the transport drops, the Body
cancels and reaps in-flight children without replaying requests, reconnects
with the same enrolled identity, and re-selects the same durable conversation
session before sending more terminal input. EOF ends the combined mode; use
`--serve-core5` alone for a headless worker or `--converse` alone for chat.
See the [real-Core acceptance harness](test/deploy/combined/README.md) for the
pinned Core revision and the reproducible one-connection interruption test.

---
## Build

Requires Go 1.25+.

```sh
go build ./cmd/neondoll-shellbody
```

## Run

```sh
# Attach to the local daemon
neondoll-shellbody

# Legacy standalone terminal (no Core); state and local echo are unchanged
neondoll-shellbody --state-dir /var/lib/dolls/athena

# Initialize a fresh state directory with a new Body identity, then exit
neondoll-shellbody --init --state-dir ./state-a

# Print the persisted identity without starting the terminal
neondoll-shellbody --status --state-dir ./state-a

# Pair with a real NeonDoll Core using a canonical invitation
neondoll-shellbody --pair ./invitation.json --state-dir ./state-paired
```

Flags:

|| Flag | Default | Meaning |
|| --- | --- | --- |
|| `--state-dir` | `.neondoll-shellbody` | directory for durable Body state |
|| `--init` | off | initialize a fresh state directory and exit |
|| `--status` | off | print the persisted Body identity and exit |
||| `--pair` | *empty* | path to a canonical Doll Network invitation JSON (pair and exit) |
|||| `--connect` | off | bring up a real WireGuard tunnel to the paired Core from persisted membership and exit (fails closed if no direct WG endpoint descriptor is advertised) |
|| `--name` | `` | display name on the identity |
|| `--implementation` | `neondoll-shellbody` | implementation identifier |
|| `--platform` | runtime `GOOS` | platform identifier |
|| `--arch` | runtime `GOARCH` | architecture identifier |
|| `--build` | `dev` | build/version stamp |

`--build` is typically stamped at link time:

```sh
go build -ldflags "-X main.version=$(git describe --tags)" ./cmd/neondoll-shellbody
```

## Pairing workflow

To pair with a real NeonDoll Core:

1. **Obtain a canonical invitation** from the Core (via its admin CLI or API).
   The invitation is a JSON file containing:
   ```json
   {
     "Version": 1,
     "InvitationID": "...",
     "InvitationSecret": "...",
     "BootstrapEndpoints": [
       {"URL": "https://core.example.com"},
       {"URL": "relay://relay.example.com"}
     ],
     "ExpiresAt": "2026-10-01T12:00:00Z"
   }
   ```

2. **Run the pairing command** (one-time):
   ```sh
   neondoll-shellbody --pair ./invitation.json --state-dir ./state-paired
   ```
   - The Shell Body validates the invitation, selects the first `http(s)` bootstrap
     endpoint, and POSTs to `<endpoint>/v1/pair`.
   - On success, it validates the full Core response (protocol version, IDs,
     IPv6 addresses, WireGuard public key, endpoints) and **atomically**
     persists a membership record.
   - If the response is malformed, denied, expired, or the invitation is
     replayed, the command exits with an error and **no membership is written**.
   - If a valid membership already exists, pairing is refused to prevent
     silent replacement.

3. **Verify the relationship** (optional):
   ```sh
   neondoll-shellbody --status --state-dir ./state-paired
   ```
   Output includes:
   ```
   paired: true
   network id: alice-net-...
   body id: 7f8c... (stable across restarts)
   body ipv6: fd00:abcd::1
   core id: a1b2... (from Core)
   core wg public key: BASE64...
   ```

4. **Restart the Shell Body** (interactive or headless) against the same
   `--state-dir`. It will load the persisted identity and membership,
   proving the relationship survived the restart.

   > The private WireGuard key **never leaves** the state directory, is never
   > transmitted, and never appears in logs or status output.

## Durable state

State lives under `--state-dir` (default `.neondoll-shellbody`). On first run
(either `--init` or starting interactively) a Body identity is created once in
`body.json` inside the directory. The directory (mode `0700`) and identity
file (mode `0600`) are created atomically, world-unreadable.

**The identity is the Body.** It is produced once and re-derived from disk on
every restart. A run never rewrites durable state, so clean EOF / Ctrl-C
shutdown cannot corrupt it. A separate state directory yields a distinct Body.

When paired, the Shell Body additionally stores:
- `wg_private.key` (X25519 private key, mode `0600`) — never exported
- `membership.json` — the validated Core relationship (network ID, peer IDs,
  IPv6 addresses, core WG public key, core endpoints)

The membership file is written atomically via temp-write → fsync → rename and
loaded with fail-closed semantics: any corruption or missing field causes the
load to return an error, leaving the Body effectively unpaired until a
successful re-pair.

## M1 acceptance proof

Run the tests (includes the acceptance proof end-to-end):

```sh
go test -race ./...
```

The proof covers:

1. initialize a fresh state directory and record the Body ID
2. exit
3. restart against the same state directory → the **same** Body ID is loaded
4. a separate state directory → a **distinct** Body
5. the interactive terminal exits cleanly on EOF (and on SIGINT) without
   corrupting state

## M2 acceptance proof

In addition to M1, the test suite includes a **real rendezvous integration
test** against a live NeonDoll Core. It proves:

- The Shell Body and Core agree on network ID, body peer ID, body IPv6,
  core peer ID, and core WG public key after pairing.
- Core membership becomes active.
- Shell Body identity and WG key remain unchanged across pairing.
- Durable Shell Body membership matches the relationship after restart.
- Replaying a consumed invitation is rejected by the Core
  (`invitation_already_consumed`).

## M3 acceptance proof

In addition to M1/M2, `internal/tunnel` ships:

1. **Unit tests** (`go test ./internal/tunnel`) that genuinely exercise the
   tunnel constructor's validation (key length, host, port range, interface
   defaulting and key cloning), the base64 key encoding `wg(8)` expects, and
   the private-key wipe on `Close` — none of these are skip stubs.

2. **A privileged real-WireGuard conformance test** that proves, against real
   kernel WireGuard, the entire private path:

   ```
   Shell Body ─▶ real WireGuard ─▶ Doll Network IPv6 ─▶ Core
   ```

   `TestBodyPrivatePathToCore` builds two real WireGuard peers in isolated
   network namespaces joined by an Ethernet veth pair (the canonical single-host
   WireGuard CI topology), drives the Shell Body side entirely through the
   production tunnel code (`NewWireGuardTunnel → Configure → Start →
   Ping6Core`), and asserts ICMPv6 reaches the Core's Doll Network ULA through
   the live tunnel. It only skips when the host cannot perform the proof:
   not root (`CAP_NET_ADMIN`/`CAP_SYS_ADMIN`), missing WireGuard/tools, or
   namespace creation unavailable. An IPv6-disabled host will therefore see
   this test skip (documented); it is the canonical Doll Network path proof.

   Run it on a capable host (root, WireGuard installed):

   ```sh
   sudo go test -run 'TestBodyPrivatePathToCore' ./internal/tunnel/ -count=1
   ```

   Ordinary CI (`go test -race ./...` as a non-root user) skips these
   privileged tests; the non-privileged unit tests always run.

## Known protocol hole: no direct WireGuard UDP endpoint is advertised

`--connect` requires an **unambiguous direct WireGuard UDP endpoint** for the
paired Core. The Shell Body accepts one — and only one — form for that: an
explicit structured direct descriptor carried by the membership document:

```json
{ "type": "direct", "host": "203.0.113.20", "port": 51820, "transport": "udp" }
```

It deliberately does **not** derive a WireGuard endpoint from an HTTP(S)
bootstrap URL. An HTTP(S) bootstrap URL identifies the **pairing/bootstrap
service**; its port is a web/TLS listener port and does **not** imply a
WireGuard UDP listener on the same port. Reinterpreting
`https://core.example.com:51820` as "direct UDP `core.example.com:51820`" would
guess transport topology and is exactly the bug this milestone removes. Relay
URLs (`relay://…`) and relay descriptors stay unsupported and fail closed.

**Consequence:** the current public Doll Network contract (M2 pairing) advertises
Core endpoints only as pairing/bootstrap URLs, so a membership produced by a
real M2-era Core carries **no** unambiguous direct WireGuard UDP endpoint. In
that situation `--connect` does not guess — it terminates with a clear
"protocol hole" error explaining that no direct WireGuard UDP endpoint was
advertised.

This is a **contract defect to fix on the Core/Doll Network side, separately**
(not in this PR, which does not modify the protocol or the Core):

- the canonical pair response should advertise, alongside its bootstrap URLs, an
  explicit structured direct endpoint descriptor (`type`/`host`/`port`/
  `transport`) for any WireGuard UDP listener the Core actually exposes; and
- the canonical contract should define how `relay://` bootstrap endpoints and
  direct WireGuard endpoints coexist, so a Body can select a direct path when
  one exists and fall back to relay otherwise.

Until that descriptor is advertised, `--connect` fails closed rather than
inventing a WireGuard endpoint.

## Layout

```
cmd/neondoll-shellbody   CLI (flag parsing, modes, signal wiring)
internal/identity        Body identity, metadata, durable store
internal/terminal        line-oriented terminal embodiment + lifecycle
internal/dollnetwork     Independent canonical Doll Network v1 wire types
internal/body            X25519/WG keypair, membership, store, pairing client
internal/tunnel          Reusable WireGuard tunnel manager + private path
```

## License

See [LICENSE](LICENSE).
## Supported Protocol Versions

The Shell Body implements the following public protocol versions to the extent tested and verified against public specifications:

- **Doll Network Protocol: v1**
  - Identity stability (M1): implemented + tested
  - Pairing (M2): implemented + tested
  - Direct Doll Network (M3): implemented but not externally conformance-tested (blocked in practice by missing direct WG endpoint advertisement)
  - Doll Link framing/hello/capabilities/ready groundwork (M4): implemented + tested
  - Terminal interaction/session behavior (M4): blocked by public protocol contract
  - Local host process executor (M5): implemented + tested
  - Canonical wire mapping for process execution (M5): blocked by public protocol contract
  - Relay UDP/WSS transport primitives (M6): implemented + tested
  - Relay discovery/route/path selection (M6): blocked by public protocol contract
  - Mobility/reconnect (M7): implemented but not externally conformance-tested
  - Durable restart/migration groundwork (M8): implemented + tested (internal integration coverage)
  - Conformance baseline/inventory (M9): established by this document

- **Doll Link Protocol: v1**
  - Not implemented for wire negotiation (requires M6: Relay connectivity and M7: Mobility/reconnect for actual network negotiation)
  - Groundwork implemented: Doll Link framing, hello, capability exchange, ready state machinery present and tested (M4)

These versions are defined in the public specifications. Conformance claims are limited to what is implemented and tested without relying on private Core internals or invented contracts. See M9_CONFORMANCE_INVENTORY.md for details.
