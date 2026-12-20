package terangreal

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// ErrOutsideRoots is returned for a path that is not inside any granted root.
var ErrOutsideRoots = errors.New("path is outside the allowed roots")

// Roots is a set of directories a tool may touch. Every access goes through
// os.Root, which resolves each path component relative to an open directory
// handle, so neither ".." nor a symlink can leave the root — including a
// symlink swapped in between a check and the open.
type Roots struct {
	dirs []rootDir
}

type rootDir struct {
	given string // the path as configured, made absolute
	real  string // the same path with symlinks resolved
	root  *os.Root
}

// OpenRoots opens each directory as a root. Paths must be absolute.
func OpenRoots(paths []string) (*Roots, error) {
	rs := &Roots{}
	for _, p := range paths {
		if !filepath.IsAbs(p) {
			_ = rs.Close()
			return nil, fmt.Errorf("root %q is not absolute", p)
		}
		real, err := filepath.EvalSymlinks(p)
		if err != nil {
			_ = rs.Close()
			return nil, fmt.Errorf("root %q: %w", p, err)
		}
		r, err := os.OpenRoot(real)
		if err != nil {
			_ = rs.Close()
			return nil, fmt.Errorf("root %q: %w", p, err)
		}
		rs.dirs = append(rs.dirs, rootDir{given: filepath.Clean(p), real: real, root: r})
	}
	return rs, nil
}

// Close releases the directory handles.
func (rs *Roots) Close() error {
	var errs []error
	for _, d := range rs.dirs {
		errs = append(errs, d.root.Close())
	}
	rs.dirs = nil
	return errors.Join(errs...)
}

// resolve maps a model-supplied path to the root that holds it and the path
// relative to that root. A relative path is taken relative to the first
// root. This only chooses a root; os.Root enforces containment on open.
func (rs *Roots) resolve(name string) (*os.Root, string, error) {
	if rs == nil || len(rs.dirs) == 0 {
		return nil, "", errors.New("no roots are granted for this tool")
	}
	if name == "" {
		name = "."
	}
	if !filepath.IsAbs(name) {
		return rs.dirs[0].root, filepath.Clean(name), nil
	}
	clean := filepath.Clean(name)
	for _, d := range rs.dirs {
		for _, base := range []string{d.real, d.given} {
			rel, err := filepath.Rel(base, clean)
			if err == nil && filepath.IsLocal(rel) {
				return d.root, rel, nil
			}
		}
	}
	return nil, "", fmt.Errorf("%s: %w", name, ErrOutsideRoots)
}

// openRegular opens a model-supplied path inside the roots as a regular file.
// The type is checked before opening, because opening a named pipe or a
// device can block and nothing a model asks for should hang the session, and
// again on the open file, which is what is read.
func (rs *Roots) openRegular(name string) (*os.File, os.FileInfo, error) {
	root, rel, err := rs.resolve(name)
	if err != nil {
		return nil, nil, err
	}
	if info, err := root.Stat(rel); err != nil {
		return nil, nil, err
	} else if !info.Mode().IsRegular() {
		return nil, nil, fmt.Errorf("%s is not a regular file", name)
	}
	f, err := root.Open(rel)
	if err != nil {
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		_ = f.Close()
		return nil, nil, fmt.Errorf("%s is not a regular file", name)
	}
	return f, info, nil
}

// ErrSymlinkInPath is returned by locate for a path that goes through a
// symbolic link.
var ErrSymlinkInPath = errors.New("path goes through a symbolic link, which is not followed")

// located is a path inside a root, checked for handing to an external program
// that opens it by name rather than through os.Root.
type located struct {
	root  *os.Root
	rel   string // clean and local to the root: "." or a path with no ".."
	dir   string // the root's directory with symlinks resolved
	first bool   // whether the root is the first one, which relative paths use
}

// locate maps a model-supplied path to a root, like resolve, and also refuses
// a path that leaves the root lexically or passes through a symlink at any
// component, itself included. An external program opening the path by name
// would follow such a symlink; os.Root is not there to stop it. Each
// component is checked through os.Root, so the check itself cannot escape.
func (rs *Roots) locate(name string) (located, error) {
	root, rel, err := rs.resolve(name)
	if err != nil {
		return located{}, err
	}
	if rel != "." && !filepath.IsLocal(rel) {
		return located{}, fmt.Errorf("%s: %w", name, ErrOutsideRoots)
	}
	if rel != "." {
		prefix := ""
		for _, part := range strings.Split(rel, string(filepath.Separator)) {
			prefix = filepath.Join(prefix, part)
			info, err := root.Lstat(prefix)
			if err != nil {
				return located{}, err
			}
			if info.Mode()&fs.ModeSymlink != 0 {
				return located{}, fmt.Errorf("%s: %w", name, ErrSymlinkInPath)
			}
		}
	}
	for i, d := range rs.dirs {
		if d.root == root {
			return located{root: root, rel: rel, dir: d.real, first: i == 0}, nil
		}
	}
	return located{}, fmt.Errorf("%s: %w", name, ErrOutsideRoots)
}
