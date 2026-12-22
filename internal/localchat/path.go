// Package localchat provides the Shell Body's owner-local terminal transport.
package localchat

import (
	"fmt"
	"os"
	"path/filepath"
)

// SocketPath resolves the absolute path shared by the daemon and the client.
func SocketPath() (string, error) {
	if path := os.Getenv("NEONDOLL_SHELLBODY_SOCKET"); path != "" {
		if !filepath.IsAbs(path) {
			return "", fmt.Errorf("NEONDOLL_SHELLBODY_SOCKET must be an absolute path: %q", path)
		}
		return path, nil
	}
	if dir := os.Getenv("XDG_RUNTIME_DIR"); dir != "" {
		if !filepath.IsAbs(dir) {
			return "", fmt.Errorf("XDG_RUNTIME_DIR must be an absolute path: %q", dir)
		}
		return filepath.Join(dir, "neondoll-shellbody", "chat.sock"), nil
	}
	dir, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("resolve local chat socket: %w", err)
	}
	return filepath.Join(dir, "neondoll-shellbody", "run", "chat.sock"), nil
}
