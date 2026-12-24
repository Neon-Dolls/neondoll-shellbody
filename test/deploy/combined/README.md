# Combined terminal and remote execution acceptance

From the Shell Body checkout on Linux, set `CORE` to the absolute path of a
NeonDoll Core checkout at `5825d34a33c7756e7a8c8361effc6977d9469419` (includes
Core #148), then run:

```sh
set -eu
test "$(git -C "$CORE" rev-parse HEAD)" = 5825d34a33c7756e7a8c8361effc6977d9469419
bin=$(mktemp -d)
trap 'rm -rf "$bin"' EXIT
(cd "$CORE" && go build -tags=acceptance -o "$bin/neondolld" ./cmd/neondolld &&
  go build -o "$bin/neondollctl" ./cmd/neondollctl)
go build -o "$bin/neondoll-shellbody" ./cmd/neondoll-shellbody
NEONDOLLD="$bin/neondolld" NEONDOLLCTL="$bin/neondollctl" \
  NEONDOLL_SHELLBODY="$bin/neondoll-shellbody" \
  go test -v -tags=integration -count=10 ./test/deploy/combined
```

Use a shorter `TMPDIR` if Core's Unix socket path exceeds the Linux limit.
Run against an isolated host or network namespace, or ensure no other Core
process is running: the pinned daemon also binds the fixed WireGuard UDP port
51820. The acceptance build is for tests only, not production. The WebSocket,
HTTP and model endpoints use loopback; the owner-local Unix control socket
submits fixed `process.run` fixtures to the real Core Registry and Guard. The
model endpoint is deterministic; Core still owns the interaction protocol and
SQLite state.

The harness enrolls once and opens one Shell Body terminal and authenticated
WebSocket. While a terminal turn is gated at the model, Core dispatches a
fixed `sleep` child and completes a separate fixed `printf` on that same
socket. The gated terminal turn then completes while the `sleep` child is
still running. A transparent WebSocket relay cuts only that connection. The
test checks the Guard's correlated disconnect result and verifies the child is
reaped (not a zombie). With stdin idle, the original Body process reconnects
using the same Body ID. On that new authenticated transport it selects
the original durable conversation SID and completes a fresh chat turn and
correlated remote execution. The harness checks for replay in the wire trace
and the append-only child start marker for 500 ms after fresh success, and
checks the durable session closes on terminal EOF.

The daemon scenario starts a foreground daemon using the same enrollment and
Core interfaces as the flagged scenario. Separate no-argument clients attach
over the local socket; EOF detaches instead of closing the session. It verifies
Core-authorized execution while detached, the original Body and SID on
reattach, and a fresh authenticated connection after a detached WebSocket
drop. The original SID can still chat, and Core can still dispatch execution.
The test then closes the saved conversation in the isolated fixture database
and cuts the link again, requiring a real `session_unavailable` refusal from
pinned Core. The no-argument client stays attached and offers `/new`. The test
checks that nothing is created implicitly, that `/new` creates exactly one
different durable SID on the current authenticated socket, and that authorized
execution succeeds while chat is blocked and again after a fresh chat reply.

The process-restart scenarios stop and restart only the daemon with the same
enrolled state. One verifies the new PID and authenticated socket, same Body
and SID selected before attach, exactly one total create, and a fresh reply.
The other has pinned Core refuse the saved SID after restart. A plain client
stays attached and offers `/new`. A gated, owner-authorized process starts
while chat is blocked and remains in flight through `/new` and a fresh reply;
it completes once on that same socket, with no cancellation or replay. A third
daemon process selects the replacement SID without another create.

To run the suite with a race-instrumented Shell Body and harness, use the
same Core binaries and replace the final build and test commands with:

```sh
go build -race -o "$bin/neondoll-shellbody-race" ./cmd/neondoll-shellbody
NEONDOLLD="$bin/neondolld" NEONDOLLCTL="$bin/neondollctl" \
  NEONDOLL_SHELLBODY="$bin/neondoll-shellbody-race" \
  go test -race -v -tags=integration -count=3 ./test/deploy/combined
```
