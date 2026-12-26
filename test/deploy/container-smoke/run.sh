#!/usr/bin/env bash
set -euo pipefail
cd -- "$(dirname -- "$0")"
source ./pins.env
export CORE_REV BODY_REV PODMAN=${PODMAN:-podman}
p() { "$PODMAN" "$@"; }

base=docker.io/library/golang:1.25.0-bookworm
p image exists "$base" || { printf 'Preload the build image: %s pull %s\n' "$PODMAN" "$base" >&2; exit 1; }
work=$(mktemp -d)
suffix=${work##*.}
export SMOKE_PREFIX="nd-smoke-${suffix,,}"
export SMOKE_OWNER="${work##*/}-$$-$RANDOM-$RANDOM"
export SMOKE_CORE="$SMOKE_PREFIX-core" SMOKE_BODY="$SMOKE_PREFIX-body" SMOKE_NET="$SMOKE_PREFIX-net"

# Record resources before creation so partial Podman failures are cleaned up too.
# Only register a name after checking it does not already exist in this store.
resources=()
register() {
    local rc=0
    p "$1" exists "$2" || rc=$?
    if [[ $rc != 1 ]]; then
        printf 'Cannot claim %s %s (exists status %s)\n' "$1" "$2" "$rc" >&2
        return 1
    fi
    resources+=("$1 $2")
}
owned() {
    p "$1" inspect "$2" | python3 -c '
import json, sys
item, = json.load(sys.stdin)
labels = item.get("Labels") or item.get("labels") or (item.get("Config") or {}).get("Labels") or {}
sys.exit(labels.get("io.neondoll.container-smoke.run") != sys.argv[1])
' "$SMOKE_OWNER"
}
cleanup() {
    local rc=$? i kind name status failed=0
    trap - EXIT
    trap '' INT TERM HUP
    if (( rc != 0 )); then
        for i in "$SMOKE_CORE" "$SMOKE_BODY"; do
            # Do not read logs from an existing container we did not claim.
            if [[ " ${resources[*]} " == *" container $i "* ]] && owned container "$i" 2>/dev/null; then
                p logs --tail 80 "$i" >&2 || true
            fi
        done
    fi
    for ((i=${#resources[@]}-1; i>=0; i--)); do
        read -r kind name <<< "${resources[i]}"
        status=0
        p "$kind" exists "$name" || status=$?
        if (( status == 0 )); then
            if ! owned "$kind" "$name"; then
                printf 'Not removing %s %s: ownership not verified\n' "$kind" "$name" >&2
                failed=1
                continue
            fi
            if [[ $kind == container ]]; then
                p container rm -f "$name" || failed=1
            elif [[ $kind == image ]]; then
                p image rm "$name:latest" || failed=1
            else
                p "$kind" rm "$name" || failed=1
            fi
            status=0
            p "$kind" exists "$name" || status=$?
        fi
        if (( status != 1 )); then
            printf 'Cleanup could not verify removal of %s %s (status %s)\n' "$kind" "$name" "$status" >&2
            failed=1
        fi
    done
    rm -rf -- "$work" || failed=1
    if (( failed )); then exit 1; fi
    printf 'Cleanup verified: no run-owned containers, volumes, network or image tags remain.\n'
    exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP

checkout() {
    local repo=$1 revision=$2 directory=$3
    git init -q "$directory"
    git -C "$directory" fetch -q --depth 1 "https://github.com/Neon-Dolls/$repo.git" "$revision"
    git -C "$directory" -c advice.detachedHead=false checkout -q --detach FETCH_HEAD
    test "$(git -C "$directory" rev-parse HEAD)" = "$revision"
    test -z "$(git -C "$directory" status --porcelain --untracked-files=all)"
}
checkout neondoll "$CORE_REV" "$work/core/src"
checkout neondoll-shellbody "$BODY_REV" "$work/body"
cp -R fixtures "$work/core/fixtures"

label="io.neondoll.container-smoke.run=$SMOKE_OWNER"
build=(--pull=never --layers=false --force-rm --label "$label")
if [[ -n ${SMOKE_BUILD_NETWORK:-} ]]; then
    case "$SMOKE_BUILD_NETWORK" in
        slirp4netns|pasta) build+=(--network="$SMOKE_BUILD_NETWORK") ;;
        *) printf 'Unsupported isolated build network: %s\n' "$SMOKE_BUILD_NETWORK" >&2; exit 1 ;;
    esac
fi
for component in core body; do
    tag="localhost/$SMOKE_PREFIX-$component"
    register image "$tag"
    p build "${build[@]}" -f "$component.Containerfile" -t "$tag" "$work/$component"
done
register network "$SMOKE_NET"
p network create --internal --disable-dns --label "$label" "$SMOKE_NET"
for name in "$SMOKE_CORE" "$SMOKE_BODY"; do
    register volume "$name-state"
    p volume create --label "$label" "$name-state"
done
register container "$SMOKE_CORE"
register container "$SMOKE_BODY"
bash ./setup.sh
python3 ./smoke.py
