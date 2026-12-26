# Run Shell Body in Podman

You need Linux with Podman, the Shell Body source checkout, and an existing
NeonDoll Core configured with a Doll whose ID is **`default`**. The plain
Shell Body client always chats with that Doll; a friendly display name is
not its ID. Ask the Core owner for a fresh Body enrollment invitation.
Chat does not require a `process.run` grant.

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
podman logs "$body"
podman exec -it "$body" neondoll-shellbody
```

The daemon is the container's foreground process even though `podman run -d`
returns to your shell. It needs no published port: the chat client attaches
through a Unix socket inside the container. Type a line and press Enter.
**Ctrl-D detaches** the client without closing the chat or stopping the
daemon; Core-authorized work can continue. `/close` explicitly closes the
conversation instead.

```sh
podman restart "$body"
podman exec -it "$body" neondoll-shellbody
```

With the same volume and Core, the daemon reuses its enrolled Body ID and
resumes its last confirmed chat Session ID if Core still has that session.
If Core refuses the saved session, the client reports it; use `/new` only
if you intend to start a new one. Keep the volume when replacing the
container, and run only one daemon per enrolled volume.

For a disposable end-to-end example including Core, see the
[container smoke test](../test/deploy/container-smoke/README.md).
