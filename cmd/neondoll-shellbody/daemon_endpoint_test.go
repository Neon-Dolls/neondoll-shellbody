package main

import (
	"strings"
	"testing"
)

func TestDaemonEndpointTransportPolicy(t *testing.T) {
	// Stop immediately after endpoint validation, before any state or network I/O.
	t.Setenv("NEONDOLL_SHELLBODY_SOCKET", "relative.sock")
	const admitted = "NEONDOLL_SHELLBODY_SOCKET must be an absolute path"
	const rejected = "remote daemon Core endpoints require wss://"
	for _, tc := range []struct{ name, url, want string }{
		{"IPv4 loopback", "ws://127.0.0.1:8080/ws", admitted},
		{"IPv4 loopback range", "ws://127.0.0.2/ws", admitted},
		{"IPv6 loopback", "ws://[::1]:8080/ws", admitted},
		{"localhost", "ws://localhost:8080/ws", admitted},
		{"remote plaintext hostname", "ws://core.example.com/ws", rejected},
		{"remote plaintext IPv4", "ws://192.0.2.3/ws", rejected},
		{"remote plaintext IPv6", "ws://[2001:db8::3]/ws", rejected},
		{"unspecified IPv4", "ws://0.0.0.0/ws", rejected},
		{"localhost suffix", "ws://localhost.example.com/ws", rejected},
		{"remote TLS", "wss://core.example.com/ws", admitted},
		{"wrong scheme", "https://core.example.com/ws", "requires --core-url"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := runDaemon([]string{"--core-url", tc.url}); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("runDaemon with %s: got %v, want %q", tc.url, err, tc.want)
			}
		})
	}
}
