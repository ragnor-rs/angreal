package main

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"
	"time"
)

func minimum(mb int64) *int64 { return &mb }

// reads returns a stand-in for sysctl that answers out, err, and counts calls.
func reads(out string, err error, calls *int) func(context.Context) (string, error) {
	return func(context.Context) (string, error) {
		*calls++
		return out, err
	}
}

func TestGPUCapBelowMinimumWarnsWithTheCommand(t *testing.T) {
	for name, c := range map[string]struct {
		out, shows string
	}{
		"raised but too low": {"16000\n", "16000 MB"},
		"system default":     {"0\n", "0 (the system default)"},
	} {
		t.Run(name, func(t *testing.T) {
			var calls int
			got := gpuCapNotice(context.Background(), "darwin", minimum(42000), reads(c.out, nil, &calls))
			for _, want := range []string{c.shows, "42000 MB", "backend.min_gpu_wired_limit_mb", "sudo sysctl iogpu.wired_limit_mb=42000"} {
				if !strings.Contains(got, want) {
					t.Errorf("notice %q does not say %q", got, want)
				}
			}
		})
	}
}

func TestGPUCapAtOrAboveMinimumSaysNothing(t *testing.T) {
	for _, out := range []string{"42000\n", "45000"} {
		var calls int
		if got := gpuCapNotice(context.Background(), "darwin", minimum(42000), reads(out, nil, &calls)); got != "" {
			t.Errorf("cap %q: notice %q, want none", out, got)
		}
		if calls != 1 {
			t.Errorf("cap %q: read %d times, want once", out, calls)
		}
	}
}

func TestGPUCapIsNotReadWithoutAMinimum(t *testing.T) {
	for _, goos := range []string{"darwin", "linux"} {
		var calls int
		if got := gpuCapNotice(context.Background(), goos, nil, reads("0", nil, &calls)); got != "" {
			t.Errorf("%s with no minimum: notice %q, want none", goos, got)
		}
		if calls != 0 {
			t.Errorf("%s with no minimum: cap read %d times, want never", goos, calls)
		}
	}
}

func TestGPUCapNotCheckedSaysWhy(t *testing.T) {
	for name, c := range map[string]struct {
		goos, out string
		err       error
		why       string
	}{
		"not macOS":      {goos: "linux", why: "linux"},
		"sysctl fails":   {goos: "darwin", err: errors.New("sysctl failed: exit status 1"), why: "exit status 1"},
		"not a number":   {goos: "darwin", out: "unknown oid\n", why: `"unknown oid"`},
		"empty output":   {goos: "darwin", out: "", why: "not a number"},
		"negative value": {goos: "darwin", out: "-5", why: `"-5"`},
	} {
		t.Run(name, func(t *testing.T) {
			var calls int
			got := gpuCapNotice(context.Background(), c.goos, minimum(42000), reads(c.out, c.err, &calls))
			if !strings.Contains(got, "not checked") || !strings.Contains(got, c.why) {
				t.Errorf("notice %q does not say the cap was not checked because of %q", got, c.why)
			}
			if strings.Contains(got, "sudo") {
				t.Errorf("notice %q offers the raise command for a cap it did not read", got)
			}
			if c.goos != "darwin" && calls != 0 {
				t.Errorf("cap read %d times off macOS, want never", calls)
			}
		})
	}
}

func TestGPUCapReadIsGivenADeadline(t *testing.T) {
	var deadline time.Time
	var bounded bool
	read := func(ctx context.Context) (string, error) {
		deadline, bounded = ctx.Deadline()
		return "42000", nil
	}
	gpuCapNotice(context.Background(), "darwin", minimum(42000), read)
	end := time.Now()
	if !bounded {
		t.Fatal("the cap was read with no deadline, so a sysctl that never answers would hang start")
	}
	if limit := end.Add(gpuCapTimeout); deadline.After(limit) {
		t.Errorf("deadline %s from now, want at most %s", time.Until(deadline), gpuCapTimeout)
	}
}

func TestGPUCapReadThatTimesOutSaysSo(t *testing.T) {
	hang := func(ctx context.Context) (string, error) { return runBounded(ctx, "sleep", "30") }
	ctx, cancel := context.WithTimeout(context.Background(), 100*time.Millisecond)
	defer cancel()
	start := time.Now()
	got := gpuCapNotice(ctx, "darwin", minimum(42000), hang)
	if elapsed := time.Since(start); elapsed > 5*time.Second {
		t.Errorf("check took %s against a program that never answers", elapsed)
	}
	if !strings.Contains(got, "not checked") || !strings.Contains(got, "no answer in time") {
		t.Errorf("notice %q does not say the cap was not checked for want of an answer", got)
	}
}

func TestRunBoundedDoesNotWaitOnOutputLeftOpen(t *testing.T) {
	// The program exits at once, but a child it leaves behind keeps its
	// output open for 30 seconds.
	start := time.Now()
	_, err := runBounded(context.Background(), "sh", "-c", "sleep 30 & echo 1")
	if elapsed := time.Since(start); elapsed > 10*time.Second {
		t.Errorf("runBounded waited %s on output a leftover child held open", elapsed)
	}
	if err == nil {
		t.Error("output cut off by the wait delay was taken as a reading")
	}
}

func TestRunBoundedSaysWhyAProgramFailed(t *testing.T) {
	_, err := runBounded(context.Background(), "sh", "-c", "echo 'unknown oid' >&2; exit 1")
	if err == nil || !strings.Contains(err.Error(), "unknown oid") || !strings.Contains(err.Error(), "exit status 1") {
		t.Errorf("error %v does not carry the program's stderr and exit status", err)
	}
}

func TestRunBoundedSaysWhenItWasCancelled(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, err := runBounded(ctx, "sleep", "30")
	if err == nil || !strings.Contains(err.Error(), "cancelled") || strings.Contains(err.Error(), "in time") {
		t.Errorf("error %v does not say the read was cancelled", err)
	}
}

func TestReadWiredLimitOnThisMachine(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("iogpu.wired_limit_mb is a macOS setting")
	}
	out, err := readWiredLimit(context.Background())
	if err != nil {
		t.Skipf("this Mac does not report the cap: %v", err)
	}
	if got := gpuCapNotice(context.Background(), "darwin", minimum(1), func(context.Context) (string, error) { return out, nil }); strings.Contains(got, "not checked") {
		t.Errorf("sysctl printed %q, which the check could not read: %s", out, got)
	}
}
