package main

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// gpuCapTimeout bounds reading the GPU memory cap, so the check can never
// hang start.
const gpuCapTimeout = 3 * time.Second

// gpuCapNotice says what start should print about the macOS GPU wired memory
// cap, given the minimum the settings ask for: a warning with the command
// that raises the cap when it is lower, a note that it was not checked and
// why when it could not be read, or "" when there is nothing to say. With no
// minimum the cap is not read at all. read is only called on macOS.
func gpuCapNotice(ctx context.Context, goos string, minimum *int64, read func(context.Context) (string, error)) string {
	if minimum == nil {
		return ""
	}
	if goos != "darwin" {
		return fmt.Sprintf("[GPU memory cap not checked: this is %s, and the cap is a macOS setting]", goos)
	}
	ctx, cancel := context.WithTimeout(ctx, gpuCapTimeout)
	defer cancel()
	out, err := read(ctx)
	if err != nil {
		return fmt.Sprintf("[GPU memory cap not checked: %s]", visible(err.Error()))
	}
	text := strings.TrimSpace(out)
	current, err := strconv.ParseInt(text, 10, 64)
	if err != nil || current < 0 {
		return fmt.Sprintf("[GPU memory cap not checked: sysctl printed %q, not a number of megabytes]", visible(text))
	}
	if current >= *minimum {
		return ""
	}
	now := fmt.Sprintf("%d MB", current)
	if current == 0 {
		now = "0 (the system default)"
	}
	return fmt.Sprintf("[warning: the GPU memory cap is %s, below the %d MB set in backend.min_gpu_wired_limit_mb;\n"+
		" the model server may fail with a Metal out-of-memory error. Raise the cap until the next reboot with:\n"+
		"   sudo sysctl iogpu.wired_limit_mb=%d]",
		now, *minimum, *minimum)
}

// readWiredLimit reads the GPU wired memory cap from sysctl, run by its path
// with a fixed argument list and no shell.
func readWiredLimit(ctx context.Context) (string, error) {
	return runBounded(ctx, "/usr/sbin/sysctl", "-n", "iogpu.wired_limit_mb")
}

// runBounded runs a program and returns what it printed. The context bounds
// it, and WaitDelay keeps a child that leaves its output open from holding the
// caller after it exits or is stopped. A failure carries what the program
// wrote to stderr, which says why.
func runBounded(ctx context.Context, name string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, name, args...) //nolint:gosec // name and args are fixed by the callers (readWiredLimit, tests), never model input
	cmd.WaitDelay = waitDelay
	out, err := cmd.Output()
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		return "", fmt.Errorf("%s gave no answer in time", filepath.Base(name))
	case ctx.Err() != nil:
		return "", fmt.Errorf("reading it was cancelled: %w", ctx.Err())
	case err != nil:
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			if msg := strings.TrimSpace(string(exit.Stderr)); msg != "" {
				return "", fmt.Errorf("%s failed: %s (%w)", filepath.Base(name), msg, err)
			}
		}
		return "", fmt.Errorf("%s failed: %w", filepath.Base(name), err)
	}
	return string(out), nil
}

// waitDelay is how long runBounded waits for a program's output to close
// once the program has exited or been stopped.
const waitDelay = time.Second
