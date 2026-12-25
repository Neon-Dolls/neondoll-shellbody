//go:build !(darwin || dragonfly || freebsd || linux || netbsd || openbsd || solaris)

package localchat

import (
	"context"
	"fmt"
	"io"
	"net"
	"runtime"
)

// Listen reports that a permission-restricted local listener is unavailable.
func Listen(path string) (*net.UnixListener, func(), error) {
	return nil, nil, fmt.Errorf("local chat daemon sockets are unsupported on %s", runtime.GOOS)
}

func OpenSessionStore(dir string, binding SessionBinding) (*SessionStore, string, error) {
	return nil, "", fmt.Errorf("local chat daemon state is unsupported on %s", runtime.GOOS)
}

// Attach reports that the local chat transport is unavailable.
func Attach(ctx context.Context, path string, in io.Reader, out io.Writer) error {
	if ctx.Err() != nil {
		return nil
	}
	return fmt.Errorf("local chat daemon sockets are unsupported on %s", runtime.GOOS)
}
