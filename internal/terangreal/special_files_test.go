//go:build unix

package terangreal

import (
	"encoding/json"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

func TestEmptyDirectoryListsAsEmpty(t *testing.T) {
	root, _ := sandbox(t) // sub/ is empty
	tool := &ListDir{Roots: openRoots(t, root)}
	got, err := tool.Run(t.Context(), json.RawMessage(`{"path":"sub"}`))
	if err != nil || got != "(empty directory)" {
		t.Fatalf("listing an empty directory = %q, %v", got, err)
	}
}

// A named pipe nobody writes to blocks open(2). Neither tool may hang on one.
func TestNamedPipeIsRefusedWithoutBlocking(t *testing.T) {
	root, _ := sandbox(t)
	if err := syscall.Mkfifo(filepath.Join(root, "pipe"), 0o600); err != nil {
		t.Skipf("cannot create a named pipe here: %v", err)
	}
	roots := openRoots(t, root)
	for _, tool := range []Tool{&ReadFile{Roots: roots, MaxBytes: 100}, &ListDir{Roots: roots}} {
		name := tool.Spec().Name
		done := make(chan error, 1)
		go func() {
			_, err := tool.Run(t.Context(), json.RawMessage(`{"path":"pipe"}`))
			done <- err
		}()
		select {
		case err := <-done:
			if err == nil {
				t.Errorf("%s on a named pipe: want an error", name)
			}
		case <-time.After(3 * time.Second):
			t.Fatalf("%s blocked on a named pipe", name)
		}
	}
}
