package indexer

import (
	"io"
	"log"
	"os"
	"path/filepath"
	"testing"
	"time"
)

// A killed process leaves its fork behind. The next one removes it, but not
// the fork of a process that still runs.
func TestForkRemovesOldForks(t *testing.T) {
	tmp := t.TempDir()
	for _, v := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(v, tmp)
	}
	ix, err := New(Options{Root: t.TempDir(), DBPath: filepath.Join(t.TempDir(), "i.db"), Logger: log.New(io.Discard, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	left, err := ix.Fork()
	if err != nil {
		t.Fatal(err)
	}
	left.st.Close() // as if killed
	running, err := ix.Fork()
	if err != nil {
		t.Fatal(err)
	}
	defer running.Close()
	old := time.Now().Add(-25 * time.Hour)
	if err := os.Chtimes(left.over.tmp, old, old); err != nil {
		t.Fatal(err)
	}
	f, err := ix.Fork()
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if _, err := os.Stat(left.over.tmp); !os.IsNotExist(err) {
		t.Errorf("old fork is still there: %v", err)
	}
	if _, err := os.Stat(running.over.tmp); err != nil {
		t.Errorf("running fork: %v", err)
	}
}
