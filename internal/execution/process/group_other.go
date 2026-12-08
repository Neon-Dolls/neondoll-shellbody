//go:build !linux

package process

import (
	"context"
	"os/exec"
	"time"
)

func runCommand(ctx context.Context, cmd *exec.Cmd) error {
	// Bound inherited I/O handles on platforms without Linux group cleanup.
	cmd.WaitDelay = time.Second
	err := cmd.Run()
	if err != nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}
