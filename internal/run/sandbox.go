package run

import (
	"context"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"
)

// Mutants change behaviour, and some of that behaviour writes files: a path
// mutated to "" turns `path + ".tmp"` into ".tmp" in the working directory.
// Run in the real source tree, every such run leaves files behind. So each
// worker gets its own copy of the module, and test processes run in the
// package directory of that copy. Whatever a run creates, changes or deletes
// there is undone afterwards: a fixture deleted by one mutant would otherwise
// fail the tests of all later ones, which would count as killed.

// symlinkFrom is the size above which files are linked rather than copied;
// large files are typically binaries or data that tests only read.
const symlinkFrom = 1 << 20

// linkedDirs are linked as a whole instead of being copied.
var linkedDirs = map[string]bool{"node_modules": true}

type sandboxes struct {
	module   string
	pristine string  // copy that no test runs in, to restore files from
	entries  []entry // what every copy holds, parents before children
	known    map[string]bool
	free     chan string

	mu      sync.Mutex
	effects map[string]bool // relative paths test runs created, changed or deleted
}

// entry is a file, directory or symbolic link of the copies.
type entry struct {
	rel  string
	mode fs.FileMode
	size int64
	mod  time.Time
	link string // target of a symbolic link
}

func newSandboxes(ctx context.Context, module, work string, n int) (*sandboxes, error) {
	s := &sandboxes{
		module:   module,
		pristine: filepath.Join(work, "sandbox", "pristine"),
		known:    map[string]bool{},
		free:     make(chan string, n),
		effects:  map[string]bool{},
	}
	if err := copyTree(module, s.pristine); err != nil {
		return nil, err
	}
	err := filepath.WalkDir(s.pristine, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(s.pristine, p)
		e := entry{rel: rel, mode: info.Mode(), size: info.Size(), mod: info.ModTime()}
		if e.mode&fs.ModeSymlink != 0 {
			if e.link, err = os.Readlink(p); err != nil {
				return err
			}
		}
		s.entries = append(s.entries, e)
		s.known[rel] = true
		return nil
	})
	if err != nil {
		return nil, err
	}
	for i := range n {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		dst := filepath.Join(work, "sandbox", "w"+strconv.Itoa(i))
		if err := s.newBox(dst); err != nil {
			return nil, err
		}
		s.free <- dst
	}
	return s, nil
}

// newBox makes a copy for one worker. Restoring an empty directory creates
// everything.
func (s *sandboxes) newBox(dst string) error {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return err
	}
	_, err := s.restore(dst)
	return err
}

// copyTree mirrors src into dst: directories and small files are copied with
// their modification times, large files, node_modules and symlinks are
// linked, .git is left out. Where symlinks are not permitted, large files are
// copied as well.
func copyTree(src, dst string) error {
	// WalkDir does not follow a symbolic link as its root.
	src, err := filepath.EvalSymlinks(src)
	if err != nil {
		return err
	}
	return filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		target := filepath.Join(dst, rel)
		switch {
		case d.IsDir() && d.Name() == ".git" && p != src:
			return filepath.SkipDir
		case d.IsDir() && linkedDirs[d.Name()]:
			// Without symlinks (Windows without developer mode) such a
			// directory is left out rather than copied; Go tests rarely need it.
			_ = os.Symlink(p, target)
			return filepath.SkipDir
		case d.IsDir():
			info, err := d.Info()
			if err != nil {
				return err
			}
			return os.MkdirAll(target, info.Mode().Perm()|0o700)
		case d.Type()&fs.ModeSymlink != 0:
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			// A relative link out of the module would dangle in the copy.
			if !filepath.IsAbs(link) {
				abs := filepath.Join(filepath.Dir(p), link)
				if rel, err := filepath.Rel(src, abs); err != nil || !filepath.IsLocal(rel) {
					link = abs
				}
			}
			_ = os.Symlink(link, target) // see above
			return nil
		case !d.Type().IsRegular():
			return nil
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Size() > symlinkFrom && os.Symlink(p, target) == nil {
			return nil
		}
		return copyFile(p, target, info.Mode().Perm(), info.ModTime())
	})
}

func copyFile(src, dst string, perm fs.FileMode, mod time.Time) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_CREATE|os.O_EXCL|os.O_WRONLY, perm)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Chtimes(dst, mod, mod)
}

// run executes f with the working directory of pkgDir inside a free copy
// and then undoes what f did to that copy.
func (s *sandboxes) run(pkgDir string, f func(dir string) testRun) testRun {
	box := <-s.free
	defer func() { s.free <- box }()
	rel, err := filepath.Rel(s.module, pkgDir)
	if err != nil {
		return testRun{err: err}
	}
	run := f(filepath.Join(box, rel))
	effects, err := s.restore(box)
	s.mu.Lock()
	for _, p := range effects {
		s.effects[p] = true
	}
	s.mu.Unlock()
	if err != nil {
		// Later verdicts from this copy would be worthless, so start over.
		fresh := box + "x"
		if err2 := s.newBox(fresh); err2 != nil {
			return testRun{err: fmt.Errorf("restoring the sandbox: %w", err)}
		}
		_ = os.RemoveAll(box)
		box = fresh
	}
	return run
}

// restore brings a copy back to the state of the pristine one and returns
// what differed. It costs one lstat per entry: a directory is only listed if
// its modification time shows that entries were added or removed.
func (s *sandboxes) restore(box string) ([]string, error) {
	var changed []string
	touched := map[string]bool{} // directories whose time is to be reset
	for _, e := range s.entries {
		p := filepath.Join(box, e.rel)
		info, err := os.Lstat(p)
		if err == nil && e.same(p, info) {
			continue
		}
		if err == nil && info.IsDir() && e.mode.IsDir() {
			touched[e.rel] = true
			if info.Mode() != e.mode {
				changed = append(changed, e.rel)
				if err := os.Chmod(p, e.mode.Perm()); err != nil {
					return changed, err
				}
			}
			added, err := s.removeAdded(box, e.rel)
			changed = append(changed, added...)
			if err != nil {
				return changed, err
			}
			continue
		}
		changed = append(changed, e.rel)
		touched[filepath.Dir(e.rel)] = true
		if err := os.RemoveAll(p); err != nil {
			return changed, err
		}
		switch {
		case e.mode.IsDir():
			touched[e.rel] = true
			err = os.Mkdir(p, e.mode.Perm())
		case e.link != "":
			err = os.Symlink(e.link, p)
		default:
			err = copyFile(filepath.Join(s.pristine, e.rel), p, e.mode.Perm(), e.mod)
		}
		if err != nil {
			return changed, err
		}
	}
	if len(touched) == 0 {
		return nil, nil
	}
	for _, e := range s.entries {
		if e.mode.IsDir() && touched[e.rel] {
			if err := os.Chtimes(filepath.Join(box, e.rel), e.mod, e.mod); err != nil {
				return changed, err
			}
		}
	}
	return changed, nil
}

// same reports whether the entry at p is still as it was copied.
func (e entry) same(p string, info fs.FileInfo) bool {
	switch {
	case info.Mode() != e.mode:
		return false
	case e.link != "":
		link, err := os.Readlink(p)
		return err == nil && link == e.link
	case e.mode.IsDir():
		return info.ModTime().Equal(e.mod)
	}
	return info.Size() == e.size && info.ModTime().Equal(e.mod)
}

// removeAdded removes what a run added to the directory rel of a copy.
func (s *sandboxes) removeAdded(box, rel string) ([]string, error) {
	list, err := os.ReadDir(filepath.Join(box, rel))
	if err != nil {
		return nil, err
	}
	var added []string
	for _, d := range list {
		if name := filepath.Join(rel, d.Name()); !s.known[name] {
			added = append(added, name)
			if err := os.RemoveAll(filepath.Join(box, name)); err != nil {
				return added, err
			}
		}
	}
	return added, nil
}

// sideEffects lists what test runs created, changed or deleted, relative to
// the module.
func (s *sandboxes) sideEffects() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Sorted(maps.Keys(s.effects))
}
