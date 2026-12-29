#!/bin/sh
set -eu
umask 077
core_ip=$(cat /state/core-ip)
mkdir -p /state/data /state/secrets /state/core
cat > /state/config.json <<EOF
{
 "core":{"profile":"default","environment":"development","pulse":{"enabled":true,"neglect_horizon":3,"idle_horizon":3,"wake_cooldown":2,"min_wake_spacing_seconds":2},"body_authorization":[{"body":"not-enrolled","capability":"process","operation":"run","decision":"allow"}]},
 "console":{"enabled":false},
 "inference":{"default_model":"default","models":{"default":{"provider":"openai","model":"smoke-model","endpoint":"http://127.0.0.1:8081","budget":{"context_tokens":4096,"output_tokens":1024,"required_overhead_tokens":256}}},"tasks":{"interaction":"default","orient":"default","plan":"default","direct_cognition":"default"}},
 "paths":{"state_dir":"/state/core","secrets_dir":"/state/secrets","data_dir":"/state/data"},
 "link":{"websocket":{"enabled":true,"listen":"127.0.0.1:8080"}},
 "http":{"enabled":true,"listen":"127.0.0.1:8080"},"relay":{"enabled":false}
}
EOF
cd /state
if [ ! -s tls.crt ]; then
  openssl req -x509 -newkey rsa:2048 -sha256 -nodes -days 1 -subj /CN=smoke-core -addext subjectAltName=IP:$core_ip -keyout tls.key -out tls.crt >/dev/null 2>&1
fi
if [ -f /state/body-id ]; then
  sed -i "s/not-enrolled/$(cat /state/body-id)/" /state/config.json
fi
if [ -e /state/body-id ] && [ ! -e /state/pulse-seeded ]; then
  seed-pulse
  touch /state/pulse-seeded
fi
/usr/local/bin/smoke-support &
exec neondolld
