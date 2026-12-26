package terangreal

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
)

type target struct {
	name string
	root *os.Root
	rel  string
}

// unprintableInPath reports a character the terminal would escape or that
// could start a line or reorder text where the path is printed.
func unprintableInPath(r rune) bool {
	return r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f) ||
		r == 0x2028 || r == 0x2029 || (r >= 0x202a && r <= 0x202e) || (r >= 0x2066 && r <= 0x2069)
}

func openTarget(roots *Roots, name string) (target, error) {
	// The path is printed in the prompt's header lines, so a character that
	// could start a line or reorder text there is refused outright rather than
	// left to the escaping: no path a model sends may stand in for a diff line.
	if strings.IndexFunc(name, unprintableInPath) >= 0 {
		return target{}, refuse(fmt.Errorf("the path %q contains a control or formatting character", name))
	}
	if strings.HasSuffix(name, "/") || strings.HasSuffix(name, string(filepath.Separator)) {
		return target{}, refuse(fmt.Errorf("%s names a directory, not a file", name))
	}
	root, rel, err := roots.resolve(name)
	if err != nil {
		return target{}, refuse(err)
	}
	if rel == "." {
		return target{}, refuse(fmt.Errorf("%s names a directory, not a file", name))
	}
	return target{name: name, root: root, rel: rel}, nil
}

func (t target) read(maxBytes int64, limitMeans string) ([]byte, fs.FileMode, error) {
	info, err := t.root.Lstat(t.rel)
	switch {
	case err != nil:
		return nil, 0, refuse(err)
	case info.Mode()&fs.ModeSymlink != 0:
		return nil, 0, refuse(fmt.Errorf("%s is a symlink, and links are not written through", t.name))
	case info.IsDir():
		return nil, 0, refuse(fmt.Errorf("%s is a directory, not a file", t.name))
	case !info.Mode().IsRegular():
		return nil, 0, refuse(fmt.Errorf("%s is not a regular file", t.name))
	case info.Mode().Perm()&0o200 == 0:
		// Renaming over it would succeed where writing to it would not, and
		// the copy would come back read-only, hiding that it changed.
		return nil, 0, refuse(fmt.Errorf("%s is read-only", t.name))
	case info.Size() > maxBytes:
		return nil, 0, refuse(fmt.Errorf("%s is %d bytes, more than the %d %s", t.name, info.Size(), maxBytes, limitMeans))
	}
	f, err := t.root.Open(t.rel)
	if err != nil {
		return nil, 0, refuse(err)
	}
	defer func() { _ = f.Close() }()
	limit := maxBytes
	if limit < math.MaxInt64 {
		limit++ // one byte past the cap shows the file grew past it since the stat
	}
	data, err := io.ReadAll(io.LimitReader(f, limit))
	if err != nil {
		return nil, 0, refuse(err)
	}
	if int64(len(data)) > maxBytes {
		return nil, 0, refuse(fmt.Errorf("%s is larger than the %d bytes %s", t.name, maxBytes, limitMeans))
	}
	return data, info.Mode().Perm(), nil
}

// writeContent writes the new content to the temporary file. It is a variable
// so a test can make a write fail partway.
var writeContent = func(w io.Writer, s string) error {
	_, err := io.WriteString(w, s)
	return err
}

func (t target) replace(content string, mode fs.FileMode, keepMode bool) error {
	var suffix [8]byte
	_, _ = rand.Read(suffix[:]) // crypto/rand.Read never fails
	// A fixed-length name, so a target whose own name is near the length limit
	// can still be written.
	tmp := filepath.Join(filepath.Dir(t.rel), ".angreal-"+hex.EncodeToString(suffix[:]))
	f, err := t.root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, mode)
	if err != nil {
		return err
	}
	// From here on, a failure removes the temporary file this call created,
	// and only that: the target is untouched until the rename.
	err = writeContent(f, content)
	if err == nil && keepMode {
		err = f.Chmod(mode) // keep the replaced file's mode whatever the umask
	}
	if err == nil {
		err = f.Sync()
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = t.root.Rename(tmp, t.rel)
	}
	if err != nil {
		_ = t.root.Remove(tmp)
	}
	return err
}
