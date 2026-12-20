package main

import (
	"context"
	"fmt"
	"os/exec"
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
// with a fixed argument list and no shell. The context bounds it, and
// WaitDelay keeps a child that leaves its output open from holding start.
func readWiredLimit(ctx context.Context) (string, error) {
	cmd := exec.CommandContext(ctx, "/usr/sbin/sysctl", "-n", "iogpu.wired_limit_mb")
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return "", fmt.Errorf("sysctl gave no answer within %s", gpuCapTimeout)
	}
	if err != nil {
		return "", fmt.Errorf("sysctl failed: %w", err)
	}
	return string(out), nil
}
