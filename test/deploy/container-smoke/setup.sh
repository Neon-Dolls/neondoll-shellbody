#!/usr/bin/env bash
set -euo pipefail
# Called by run.sh after it has registered the resources for cleanup.
: "${SMOKE_PREFIX:?}" "${SMOKE_CORE:?}" "${SMOKE_BODY:?}" "${SMOKE_NET:?}"
label="io.neondoll.container-smoke.run=${SMOKE_OWNER:?}"
p() { "$PODMAN" "$@"; }
core=$SMOKE_CORE body=$SMOKE_BODY
# Reserve a stable IPv4 address from the fresh bridge's allocated subnet so
# the TLS certificate and invitation survive the setup-only Core restart.
core_ip=$(p network inspect "$SMOKE_NET" | python3 -c '
import ipaddress, json, sys
network, = json.load(sys.stdin)
subnet, = (ipaddress.IPv4Network(item["subnet"]) for item in network["subnets"] if ":" not in item["subnet"])
print(subnet[-10])
')
p run -d --label "$label" --name "$core" --network "$SMOKE_NET" --ip "$core_ip" -v "$core-state:/state" \
    "localhost/$SMOKE_PREFIX-core" sh -ec 'while [ ! -s /state/core-ip ]; do sleep .2; done; exec sh /smoke/core-start.sh'
get_core_ip() {
    p container inspect --format '{{range .NetworkSettings.Networks}}{{.IPAddress}}{{end}}' "$core"
}
test "$(get_core_ip)" = "$core_ip"
printf '%s\n' "$core_ip" | p exec -i "$core" sh -ec 'cat > /state/core-ip.tmp; mv /state/core-ip.tmp /state/core-ip'
base="https://$core_ip:8443"
p run -d --label "$label" --name "$body" --network "$SMOKE_NET" -v "$body-state:/state" \
    -e NEONDOLL_SHELLBODY_SOCKET=/state/run/chat.sock -e SSL_CERT_FILE=/state/core-ca.crt \
    --entrypoint /bin/sh "localhost/$SMOKE_PREFIX-body" -ec \
    'while [ ! -e /state/start-daemon ]; do sleep .2; done
     exec neondoll-shellbody daemon --state-dir /state/body --core-url "$1"' _ "wss://$core_ip:8443/ws"
p cp fixtures/smoke-fixture.sh "$body:/usr/local/bin/smoke-fixture"
p exec "$body" chmod 755 /usr/local/bin/smoke-fixture

ready() {
    for ((i=0; i<120; i++)); do
        if p exec "$core" sh -ec 'test -S /state/data/neondoll-admin.sock &&
            curl -fsS --cacert /state/tls.crt "$1/v1/core/identity" >/dev/null' _ "$base" 2>/dev/null; then
            return 0
        fi
        sleep .25
    done
    printf 'Core did not become ready\n' >&2
    return 1
}
check_revision() {
    local metadata
    metadata=$(p exec "$1" go version -m "/usr/local/bin/$2")
    grep -Fx $'\tbuild\tvcs.revision='"$3" <<< "$metadata"
    grep -Fx $'\tbuild\tvcs.modified=false' <<< "$metadata"
}
check_revision "$core" neondolld "$CORE_REV"
check_revision "$body" neondoll-shellbody "$BODY_REV"
ready
p exec "$core" cat /state/tls.crt | p exec -i "$body" sh -ec 'umask 077; cat > /state/core-ca.crt'
p exec "$body" mkdir -m 700 /state/body /state/run
p exec "$body" neondoll-shellbody --init --state-dir /state/body
p exec "$core" neondollctl -socket /state/data/neondoll-admin.sock body invite \
    -expires 5m -permissions process.run -endpoint "$base" | \
    p exec -i "$body" sh -ec 'umask 077; cat > /state/invite.json'
enrollment=$(p exec "$body" neondoll-shellbody --enroll /state/invite.json --core-url "$base" --state-dir /state/body)
mapfile -t ids < <(sed -nE 's/^enrolled body_id=(body_[a-zA-Z0-9_-]+)$/\1/p' <<< "$enrollment")
printf '%s\n' "$enrollment"
if (( ${#ids[@]} != 1 )); then
    printf 'Expected exactly one enrolled Body ID\n' >&2
    exit 1
fi
printf '%s\n' "${ids[0]}" | p exec -i "$core" sh -ec 'cat > /state/body-id'
p exec "$body" rm /state/invite.json
# Scope authorization and seed the idle baseline before the measured sequence.
p restart "$core"
if [[ $(get_core_ip) != "$core_ip" ]]; then
    printf 'Core bridge IP changed after setup restart; TLS endpoint is no longer valid\n' >&2
    exit 1
fi
ready
p exec "$body" touch /state/start-daemon
