package txn

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

// setup writes a=1, b=1, c=1 and returns the log and a change of all to 2.
func setup(t *testing.T) (*Log, string, []File) {
	t.Helper()
	root := t.TempDir()
	var files []File
	for _, p := range []string{"a.go", "d/b.go", "d/c.go"} {
		put(t, root, p, "1")
		files = append(files, File{Path: p, Old: []byte("1"), New: []byte("2")})
	}
	return New(root, filepath.Join(t.TempDir(), "x", "index")), root, files
}

func put(t *testing.T, root, p, s string) {
	t.Helper()
	p = filepath.Join(root, p)
	os.MkdirAll(filepath.Dir(p), 0o755)
	if err := os.WriteFile(p, []byte(s), 0o644); err != nil {
		t.Fatal(err)
	}
}

// state is the content of the three files, and fails on leftover files.
func state(t *testing.T, root string) string {
	t.Helper()
	var out []string
	err := filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		if filepath.Ext(p) != ".go" {
			t.Errorf("left behind: %s", p)
			return nil
		}
		b, err := os.ReadFile(p)
		out = append(out, string(b))
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return strings.Join(out, " ")
}

func check(t *testing.T, root, want string) {
	t.Helper()
	if got := state(t, root); got != want {
		t.Errorf("files: %s, want %s", got, want)
	}
}

func replaceWith(t *testing.T, f func(from, to string) error) {
	replace = f
	t.Cleanup(func() { replace = os.Rename })
}

func TestCommitAndUndo(t *testing.T) {
	l, root, files := setup(t)
	if _, _, err := l.Undo(); !errors.Is(err, ErrNothing) {
		t.Errorf("undo of nothing: %v", err)
	}
	if err := l.Commit("first", files); err != nil {
		t.Fatal(err)
	}
	check(t, root, "2 2 2")
	label, paths, err := l.Undo()
	if err != nil || label != "first" || !slices.Equal(paths, []string{"a.go", "d/b.go", "d/c.go"}) {
		t.Errorf("undo: %q %v %v", label, paths, err)
	}
	check(t, root, "1 1 1")
	if _, _, err := l.Undo(); !errors.Is(err, ErrNothing) {
		t.Errorf("second undo: %v", err)
	}
}

func TestCommitRefusesModifiedFile(t *testing.T) {
	l, root, files := setup(t)
	put(t, root, "d/c.go", "mine")
	if err := l.Commit("x", files); err == nil || !strings.Contains(err.Error(), "d/c.go was modified") {
		t.Errorf("error: %v", err)
	}
	check(t, root, "1 1 mine")
}

func TestUndoRefusesModifiedFile(t *testing.T) {
	l, root, files := setup(t)
	if err := l.Commit("x", files); err != nil {
		t.Fatal(err)
	}
	put(t, root, "d/b.go", "mine")
	if _, _, err := l.Undo(); err == nil || !strings.Contains(err.Error(), "d/b.go was modified") {
		t.Errorf("error: %v", err)
	}
	check(t, root, "2 mine 2")
	// possible again once the edit is gone
	put(t, root, "d/b.go", "2")
	if _, _, err := l.Undo(); err != nil {
		t.Error(err)
	}
	check(t, root, "1 1 1")
}

// A failed commit leaves the files and the previous undo as they were.
func TestFailedCommitRollsBack(t *testing.T) {
	l, root, files := setup(t)
	if err := l.Commit("first", files); err != nil {
		t.Fatal(err)
	}
	for i := range files {
		files[i].Old, files[i].New = []byte("2"), []byte("3")
	}
	replaceWith(t, func(from, to string) error {
		if b, _ := os.ReadFile(from); filepath.Base(to) == "c.go" && string(b) == "3" {
			return errors.New("disk on fire")
		}
		return os.Rename(from, to)
	})
	if err := l.Commit("second", files); err == nil || !strings.Contains(err.Error(), "disk on fire") {
		t.Errorf("error: %v", err)
	}
	check(t, root, "2 2 2")
	if label, _, err := l.Undo(); err != nil || label != "first" {
		t.Errorf("undo: %q %v", label, err)
	}
	check(t, root, "1 1 1")
}

// A rollback that fails is reported and tried again later.
func TestFailedRollbackIsReported(t *testing.T) {
	l, root, files := setup(t)
	replaceWith(t, func(from, to string) error {
		if b, _ := os.ReadFile(from); filepath.Base(to) == "c.go" || filepath.Base(to) == "a.go" && string(b) == "1" {
			return errors.New("locked")
		}
		return os.Rename(from, to)
	})
	err := l.Commit("x", files)
	if !errors.Is(err, ErrPartial) || !strings.Contains(err.Error(), "a.go") || strings.Contains(err.Error(), "b.go") {
		t.Errorf("error: %v", err)
	}
	check(t, root, "2 1 1")
	if err := l.Commit("y", files[1:2]); !errors.Is(err, ErrPartial) {
		t.Errorf("commit on top of a half-done one: %v", err)
	}
	replace = os.Rename
	if paths, err := l.Recover(); err != nil || !slices.Equal(paths, []string{"a.go"}) {
		t.Errorf("recover: %v %v", paths, err)
	}
	check(t, root, "1 1 1")
}

// crash runs f and dies at the nth replacement.
func crash(t *testing.T, n int, f func()) {
	t.Helper()
	replaceWith(t, func(from, to string) error {
		if n--; n < 0 {
			panic("crash")
		}
		return os.Rename(from, to)
	})
	defer func() {
		if recover() == nil {
			t.Fatal("no crash")
		}
		replace = os.Rename
	}()
	f()
}

func TestRecoverAfterCrash(t *testing.T) {
	l, root, files := setup(t)
	crash(t, 2, func() { l.Commit("x", files) })
	l = New(root, l.base)
	paths, err := l.Recover()
	if err != nil || !slices.Equal(paths, []string{"a.go", "d/b.go"}) {
		t.Errorf("recover: %v %v", paths, err)
	}
	check(t, root, "1 1 1")
	if paths, err := l.Recover(); len(paths) > 0 || err != nil {
		t.Errorf("second recover: %v %v", paths, err)
	}
}

// What somebody edited after the crash is kept.
func TestRecoverKeepsEditsAfterCrash(t *testing.T) {
	l, root, files := setup(t)
	crash(t, 2, func() { l.Commit("x", files) })
	put(t, root, "a.go", "mine")
	_, err := l.Recover()
	if err == nil || !strings.Contains(err.Error(), "a.go") {
		t.Errorf("error: %v", err)
	}
	check(t, root, "mine 1 1")
	if err := l.Commit("y", files[1:]); err != nil {
		t.Errorf("the log is blocked: %v", err)
	}
}

// After a crash while undoing, the undo can be repeated.
func TestCrashWhileUndoing(t *testing.T) {
	l, root, files := setup(t)
	if err := l.Commit("x", files); err != nil {
		t.Fatal(err)
	}
	crash(t, 1, func() { l.Undo() })
	if _, err := l.Recover(); err != nil {
		t.Fatal(err)
	}
	check(t, root, "2 2 2")
	if _, _, err := l.Undo(); err != nil {
		t.Error(err)
	}
	check(t, root, "1 1 1")
}

func TestReadOnlyFileIsNotReplaced(t *testing.T) {
	l, root, files := setup(t)
	p := filepath.Join(root, "d", "b.go")
	os.Chmod(p, 0o444)
	defer os.Chmod(p, 0o644)
	if err := l.Commit("x", files); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Errorf("error: %v", err)
	}
	check(t, root, "1 1 1")
}

// While one process writes, another one must not take its journal for the
// remains of a crash.
func TestLock(t *testing.T) {
	l, root, files := setup(t)
	done := make(chan error)
	first := true
	replaceWith(t, func(from, to string) error {
		if first {
			first = false
			go func() {
				_, err := New(root, l.base).Recover()
				done <- err
			}()
		}
		return os.Rename(from, to)
	})
	if err := l.Commit("x", files); err != nil {
		t.Fatal(err)
	}
	if err := <-done; err != nil {
		t.Error(err)
	}
	check(t, root, "2 2 2")
}

// Writing many files takes a while. What is saved to one of them meanwhile
// must survive.
func TestEditWhileCommitting(t *testing.T) {
	l, root, files := setup(t)
	replaceWith(t, func(from, to string) error {
		if filepath.Base(to) == "a.go" {
			put(t, root, "d/c.go", "mine")
		}
		return os.Rename(from, to)
	})
	if err := l.Commit("x", files); err == nil || !strings.Contains(err.Error(), "d/c.go was modified") {
		t.Errorf("error: %v", err)
	}
	check(t, root, "1 1 mine")
}

// Virus scanners and language servers keep files open for a moment, which
// makes a rename fail on Windows.
func TestBusyFileIsTriedAgain(t *testing.T) {
	l, root, files := setup(t)
	n := 0
	replaceWith(t, func(from, to string) error {
		if n++; n == 2 || n == 3 {
			return errBusy
		}
		return os.Rename(from, to)
	})
	if err := l.Commit("x", files); err != nil {
		t.Error(err)
	}
	check(t, root, "2 2 2")
}
