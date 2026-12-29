# Run Shell Body in Podman

You need Linux with Podman, the Shell Body source checkout, and an existing
NeonDoll Core configured with the Doll you want to chat with. The daemon's
`--doll <id>` flag selects that Doll and defaults to **`default`**. Use the
Doll ID, not its display name. Ask the Core owner for a fresh Body enrollment
invitation. Chat does not require a `process.run` grant.

If Core is in another container, put the Body on a network from which it can
reach Core (for example, the same user-defined Podman bridge). `localhost`
inside the Body container is not the Core. Use an `https://` URL for
enrollment and a reachable `wss://` URL for the daemon. The certificate
must match the hostname or IP in those URLs and chain to a CA trusted
**inside the Body container**. If Core listens on plaintext internally,
terminate TLS at a reachable proxy that forwards WebSocket upgrades. Do
not disable certificate verification or use remote `ws://`.

## 1. Build the image and initialize a named volume

Run from a clean Shell Body checkout. Set `net` to an existing Podman network
and replace both example Core URLs with the actual endpoints. Use a new
volume name for a new Body, and keep that volume for later restarts.

```sh
image=localhost/neondoll-shellbody:local
body=neondoll-body
volume=neondoll-body-state
net=neondoll-net
core_https=https://core.example.com:8443
core_wss=wss://core.example.com:8443/ws

podman build -f test/deploy/container-smoke/body.Containerfile -t "$image" .
podman volume create "$volume"
podman run --rm -v "$volume:/state" "$image" --init --state-dir /state/body
```

For a private CA, copy only the public CA PEM into the volume, then add
`-e SSL_CERT_FILE=/state/core-ca.pem` to **both** `podman run` commands in
steps 2 and 3 (before the image name). Skip this for normal public CA trust.

```sh
podman run --rm -i -v "$volume:/state" --entrypoint /bin/sh "$image" \
  -ec 'umask 077; cat > /state/core-ca.pem' < /path/to/core-ca.pem
```

## 2. Enroll once

Keep the invitation outside the build context and don't commit or share it.
This streams the invitation into a temporary enrollment container; the
identity and enrollment persist in the volume, not in the image.

```sh
podman run --rm -i --network "$net" -v "$volume:/state" \
  --entrypoint /bin/sh "$image" -ec '
    umask 077
    invite=$(mktemp)
    trap "rm -f -- \"\$invite\"" EXIT
    cat > "$invite"
    neondoll-shellbody --enroll "$invite" --core-url "$1" --state-dir /state/body
  ' _ "$core_https" < /path/to/invitation.json
```

Wait for `enrolled body_id=...` before starting the daemon. Do not run
`--init` or enroll again against this volume after successful enrollment.

## 3. Start the daemon and open chat

```sh
podman run -d --name "$body" --network "$net" -v "$volume:/state" \
  "$image" daemon --state-dir /state/body --core-url "$core_wss"
```

To select a different Doll, add `--doll <id>` to the `daemon` command above.
Before attaching, check for a `connected to Core … (auth session=…)` log
line. This is the smoke test's readiness signal: the daemon has authenticated
to Core, not just opened its local socket.

```sh
body_ready() {
  started_at=$(podman container inspect --format \
    '{{.State.StartedAt.Format "2006-01-02T15:04:05.999999999Z07:00"}}' "$body") || return 1
  podman logs --since "$started_at" "$body" 2>&1 | grep -E 'auth session=[^[:space:]]+'
}

body_ready && podman exec -it "$body" neondoll-shellbody
```

If no matching line appears yet, the command skips attach. Wait a moment and
retry the last line. If authentication never succeeds, inspect
`podman logs "$body"`.

The daemon is the container's foreground process even though `podman run -d`
returns to your shell. Running `neondoll-shellbody` with no arguments attaches
to that local daemon through a Unix socket and opens chat with the Doll it
selects. No published port is needed. Type a line and press Enter.
**Ctrl-D detaches** the client without closing the chat or stopping the
daemon; Core-authorized work can continue. `/close` explicitly closes the
conversation instead.

## 4. Restart and reattach

```sh
podman restart "$body" && body_ready && podman exec -it "$body" neondoll-shellbody
```

`body_ready` reads the container's new `StartedAt` on every call and passes it
to `podman logs --since`, so authentication logs from before the restart
cannot satisfy the check. If the restarted daemon is still connecting, retry
`body_ready && podman exec -it "$body" neondoll-shellbody` without restarting
again.

With the same volume and Core, the daemon reuses its enrolled Body ID and
resumes its last confirmed chat Session ID if Core still has that session.
If Core refuses the saved session, the client reports it; use `/new` only
if you intend to start a new one. Keep the volume when replacing the
container, and run only one daemon per enrolled volume.

For a disposable end-to-end example including Core, see the
[container smoke test](../test/deploy/container-smoke/README.md).
