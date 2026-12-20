package main

import (
	"context"
	"errors"
	"runtime"
	"strings"
	"testing"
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

func TestGPUCapReadIsBoundedInTime(t *testing.T) {
	// A reader that only returns when its context ends stands in for a
	// sysctl that never answers.
	hang := func(ctx context.Context) (string, error) {
		<-ctx.Done()
		return "", errors.New("sysctl gave no answer within 3s")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // stands in for the timeout having passed
	got := gpuCapNotice(ctx, "darwin", minimum(42000), hang)
	if !strings.Contains(got, "not checked") || !strings.Contains(got, "no answer") {
		t.Errorf("notice %q does not say the cap was not checked for want of an answer", got)
	}
}

func TestReadWiredLimitGivesUpWhenTheContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := readWiredLimit(ctx); err == nil || !strings.Contains(err.Error(), "no answer") {
		t.Errorf("readWiredLimit on an ended context = %v, want a no-answer error", err)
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
