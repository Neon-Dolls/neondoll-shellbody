# Isolated Podman install-to-chat smoke

This opt-in test builds normal Core and Shell Body binaries from the exact
clean checkouts below, then exercises them in two disposable containers:

- Core: `e804117af9546d0c1bf1e8594517365c0959d0c1`
- Shell Body: `fb1ff409396776b38776e98d396c61d9bbd58a4c`

## Run

On Linux, install Podman with working Podman bridge isolation, Bash, Git,
and Python 3. Allow network access for source and build dependencies, and
several GB of free container storage. Use a disposable Podman store or VM
if you also want to discard the shared build image and all build caches.
From the root of the Shell Body checkout containing this harness:

```sh
podman pull docker.io/library/golang:1.25.0-bookworm
bash test/deploy/container-smoke/run.sh
```

The base image is a prerequisite, not run-owned; the script neither pulls
nor removes it. `PODMAN=/absolute/path/to/wrapper` selects a different
Podman executable or a wrapper for a dedicated store. If Podman's default
build network cannot reach dependencies, try
`SMOKE_BUILD_NETWORK=slirp4netns bash test/deploy/container-smoke/run.sh`
with `slirp4netns` installed. Host networking is not a fallback.

The runner provisions a uniquely named internal bridge and two fresh named
volumes. It publishes no host ports and mounts no host directories into
runtime containers. Git checkout and PTY orchestration are host-side;
Core, Body, model, Pulse seed, and the authorized command execute inside
containers. The EXIT trap removes and checks only this run's containers,
volumes, network, and image tags on success, failure, or a handled signal.
No global prune is used. A hard kill or machine failure can defeat the trap.

## What a pass means

1. Setup verifies both binaries' clean Git build revisions. Core creates
   Doll `default`; Body is initialized and enrolled once. Setup reloads
   Core **before** measurement to authorize `process.run` for that Body ID.
   The test TLS endpoint uses an ephemeral certificate matching its bridge
   IP; Body explicitly trusts that certificate.
2. A real PTY runs plain `podman exec -it <body> neondoll-shellbody`, gets
   `smoke-reply-before-restart`, detaches with Ctrl-D (exit 0), and confirms
   the daemon is the only Body process, running as PID 1.
3. The deterministic model and one-time, test-only Pulse idle checkpoint
   let real Core Pulse select the authorized command without chat attached.
   The command must write `SMOKE_BODY_RESULT_61A7` inside the Body volume,
   and Core must pass that same result back to the model. The marker must
   not exist in the Core volume.
4. Only Body restarts. It authenticates again and the next plain attach
   must show the same enrolled Body ID and durable chat Session ID, return
   `smoke-reply-after-restart`, and detach cleanly. Core's start time must
   not change. The harness makes no enrollment call after setup.

Success ends with `PASS: same Body ID ...` and a cleanup verification line.
This is a Core/Shell Body integration test, not a live model-provider test.
For a real deployment, see the [user quickstart](../../../docs/container-quickstart.md).
