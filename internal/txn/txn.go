// Package txn replaces the content of several files as one change: all of
// them or none, also if the process dies in between.
//
// A commit first puts the new content beside each file and the old content of
// all into a journal. Then it renames the new files over the old ones, and at
// last it turns the journal into the undo record. A journal that is still
// there later belongs to a commit that did not finish, and is rolled back.
package txn

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// File is a file to change. Old must be its current content.
type File struct {
	Path     string // relative to the root, with slashes
	Old, New []byte
}

var (
	// ErrNothing is returned by Undo if there is nothing to undo.
	ErrNothing = errors.New("nothing to undo")
	// ErrPartial means that some files could neither be changed nor restored.
	ErrPartial = errors.New("some files could not be restored")
)

// Suffix ends the names of the temporary files beside the changed ones.
const Suffix = ".astartes-tmp"

const (
	lockWait = 10 * time.Second
	busyWait = time.Second // for all files of a commit together
)

var replace = os.Rename // tests let it fail

// rename replaces a file, and tries again until end if somebody uses it.
func rename(from, to string, end time.Time) error {
	for {
		err := replace(from, to)
		if err == nil || !busy(err) || time.Now().After(end) {
			return err
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// Log commits changes below a root and remembers the last one.
type Log struct {
	root, base string
}

// New returns the log that is stored in the files base.journal, base.undo
// and base.lock.
func New(root, base string) *Log { return &Log{root: root, base: base} }

type record struct {
	Label string
	Files []File
}

func (l *Log) abs(p string) string { return filepath.Join(l.root, filepath.FromSlash(p)) }

// Commit changes all files or none.
func (l *Log) Commit(label string, files []File) error {
	unlock, err := l.lock()
	if err != nil {
		return err
	}
	defer unlock()
	if _, err := l.recover(); err != nil {
		return err
	}
	if err := l.write(record{label, files}); err != nil {
		return err
	}
	if err := os.Rename(l.base+".journal", l.base+".undo"); err != nil {
		_, back := l.recover()
		return errors.Join(err, back)
	}
	return nil
}

// Undo takes the last commit back, unless one of its files was changed since.
func (l *Log) Undo() (label string, paths []string, err error) {
	unlock, err := l.lock()
	if err != nil {
		return "", nil, err
	}
	defer unlock()
	if _, err := l.recover(); err != nil {
		return "", nil, err
	}
	r, err := load(l.base + ".undo")
	if errors.Is(err, fs.ErrNotExist) {
		return "", nil, ErrNothing
	} else if err != nil {
		return "", nil, err
	}
	for i, f := range r.Files {
		r.Files[i].Old, r.Files[i].New = f.New, f.Old
		paths = append(paths, f.Path)
	}
	if err := l.write(r); err != nil {
		return "", nil, err
	}
	// in this order: without the journal the files count as restored
	if err := os.Remove(l.base + ".journal"); err != nil {
		_, back := l.recover()
		return "", nil, errors.Join(err, back)
	}
	return r.Label, paths, os.Remove(l.base + ".undo")
}

// Recover rolls back a commit that did not finish and returns the files it
// restored.
func (l *Log) Recover() ([]string, error) {
	if _, err := os.Stat(l.base + ".journal"); errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	}
	unlock, err := l.lock()
	if err != nil {
		return nil, err
	}
	defer unlock()
	return l.recover()
}

// write replaces the files and leaves the journal. After an error the files
// are as before and the journal is gone, unless the error is ErrPartial.
func (l *Log) write(r record) (err error) {
	modes := make([]fs.FileMode, len(r.Files))
	for i, f := range r.Files {
		st, err := os.Stat(l.abs(f.Path))
		if err != nil {
			return err
		}
		if modes[i] = st.Mode().Perm(); modes[i]&0o200 == 0 {
			return fmt.Errorf("%s is read-only", f.Path)
		}
		if err := l.unmodified(f); err != nil {
			return err
		}
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	// the journal comes first, so that a crash leaves no unknown files behind
	tmp := l.base + ".journal" + Suffix
	if err := writeSynced(tmp, data, 0o600); err != nil {
		os.Remove(tmp)
		return err
	}
	if err := os.Rename(tmp, l.base+".journal"); err != nil {
		os.Remove(tmp)
		return err
	}
	syncDir(filepath.Dir(l.base))
	for i, f := range r.Files {
		if err := writeSynced(l.abs(f.Path)+Suffix, f.New, modes[i]); err != nil {
			_, back := l.recover()
			return errors.Join(err, back)
		}
	}
	dirs := map[string]bool{}
	end := time.Now().Add(busyWait)
	for _, f := range r.Files {
		// once more, as writing all the files took a while
		err := l.unmodified(f)
		if err == nil {
			err = rename(l.abs(f.Path)+Suffix, l.abs(f.Path), end)
		}
		if err != nil {
			_, back := l.recover()
			return errors.Join(err, back)
		}
		dirs[filepath.Dir(l.abs(f.Path))] = true
	}
	for d := range dirs {
		syncDir(d)
	}
	return nil
}

func (l *Log) unmodified(f File) error {
	cur, err := os.ReadFile(l.abs(f.Path))
	if err == nil && !bytes.Equal(cur, f.Old) {
		err = fmt.Errorf("%s was modified in the meantime", f.Path)
	}
	return err
}

// recover rolls back what the journal describes, if there is one. Files that
// have neither the old nor the new content were edited by somebody else
// and stay as they are.
func (l *Log) recover() (restored []string, err error) {
	r, err := load(l.base + ".journal")
	if errors.Is(err, fs.ErrNotExist) {
		return nil, nil
	} else if err != nil {
		return nil, err
	}
	var failed, edited []string
	end := time.Now().Add(busyWait)
	for _, f := range r.Files {
		p := l.abs(f.Path)
		os.Remove(p + Suffix)
		cur, err := os.ReadFile(p)
		switch {
		case err == nil && bytes.Equal(cur, f.Old):
			continue
		case errors.Is(err, fs.ErrNotExist) || err == nil && !bytes.Equal(cur, f.New):
			edited = append(edited, f.Path)
			continue
		case err == nil:
			mode := fs.FileMode(0o644)
			if st, err := os.Stat(p); err == nil {
				mode = st.Mode().Perm()
			}
			if err = writeSynced(p+Suffix, f.Old, mode); err == nil {
				err = rename(p+Suffix, p, end)
			}
			if err == nil {
				restored = append(restored, f.Path)
				continue
			}
			os.Remove(p + Suffix)
			failed = append(failed, f.Path+" ("+err.Error()+")")
		default:
			failed = append(failed, f.Path+" ("+err.Error()+")")
		}
	}
	if len(failed) > 0 {
		return restored, fmt.Errorf("%w, the next refactoring tries again: %s", ErrPartial, strings.Join(failed, ", "))
	}
	if err := os.Remove(l.base + ".journal"); err != nil {
		return restored, err
	}
	if len(edited) > 0 {
		return restored, fmt.Errorf("an unfinished refactoring was rolled back, except in files that were edited or deleted since: %s", strings.Join(edited, ", "))
	}
	return restored, nil
}

func load(p string) (r record, err error) {
	b, err := os.ReadFile(p)
	if err != nil {
		return r, err
	}
	if err := json.Unmarshal(b, &r); err != nil {
		return r, fmt.Errorf("%s: %w", p, err)
	}
	return r, nil
}

// lock keeps other processes from writing, or from taking the journal of a
// running commit for the remains of a crash.
func (l *Log) lock() (unlock func(), err error) {
	if err := os.MkdirAll(filepath.Dir(l.base), 0o755); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(l.base+".lock", os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	for end := time.Now().Add(lockWait); ; time.Sleep(20 * time.Millisecond) {
		ok, err := tryLock(f)
		if ok {
			return func() { f.Close() }, nil
		}
		if err == nil && time.Now().After(end) {
			err = errors.New("another refactoring is running")
		}
		if err != nil {
			f.Close()
			return nil, err
		}
	}
}

func writeSynced(p string, data []byte, mode fs.FileMode) error {
	f, err := os.OpenFile(p, os.O_CREATE|os.O_WRONLY|os.O_TRUNC, mode)
	if err != nil {
		return err
	}
	_, err = f.Write(data)
	if err == nil {
		err = f.Chmod(mode) // the umask may have taken bits away
	}
	if err == nil {
		err = f.Sync()
	}
	return errors.Join(err, f.Close())
}

// syncDir makes renames durable where directories can be synced.
func syncDir(p string) {
	if d, err := os.Open(p); err == nil {
		d.Sync()
		d.Close()
	}
}
