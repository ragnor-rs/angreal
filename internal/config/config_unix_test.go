//go:build unix

package config

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"
)

func TestNamedPipePromptFileDoesNotHangStart(t *testing.T) {
	env, path := promptEnv(t)
	fifo := filepath.Join(env.Dir, "pipe")
	if err := syscall.Mkfifo(fifo, 0o600); err != nil {
		t.Fatalf("cannot make a named pipe: %v", err)
	}
	writeSettings(t, path, "system_prompt_file = \"pipe\"\n")
	done := make(chan error, 1)
	go func() {
		_, _, err := Load(env)
		done <- err
	}()
	select {
	case err := <-done:
		if err == nil || !strings.Contains(err.Error(), fifo) || !strings.Contains(err.Error(), "not a regular file") {
			t.Errorf("err = %v, want a refusal naming the pipe as not a regular file", err)
		}
	case <-time.After(3 * time.Second):
		// Open the other end so the stuck open returns and the test can end.
		if w, err := os.OpenFile(fifo, os.O_WRONLY, 0); err == nil {
			_ = w.Close()
		}
		t.Fatal("start hung opening a named pipe as the prompt file")
	}
}
