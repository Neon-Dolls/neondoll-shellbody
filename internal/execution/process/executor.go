package process

import (
	"bytes"
	"context"
	"errors"
	"os/exec"
	"time"
)

// Executor provides wire-independent host process execution machinery.
type Executor struct{}

// NewExecutor creates a new process executor.
func NewExecutor() *Executor {
	return &Executor{}
}

// Execute runs a command with the given context and returns the result.
func (e *Executor) Execute(ctx context.Context, command string, args []string, env []string, dir string, stdin string, timeout time.Duration) (int, string, string, error) {
	// Create a context that respects both the parent ctx and the timeout.
	var cancel context.CancelFunc
	var execCtx context.Context
	if timeout > 0 {
		execCtx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	} else {
		execCtx = ctx
	}

	// Create the command with context
	cmd := exec.CommandContext(execCtx, command, args...)
	if dir != "" {
		cmd.Dir = dir
	}
	if len(env) > 0 {
		cmd.Env = append(cmd.Environ(), env...)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	if stdin != "" {
		cmd.Stdin = bytes.NewBufferString(stdin)
	}
	err := runCommand(execCtx, cmd)
	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) {
		return exitErr.ExitCode(), stdout.String(), stderr.String(), nil
	}
	if err != nil {
		return -1, stdout.String(), stderr.String(), err
	}
	return 0, stdout.String(), stderr.String(), nil
}
