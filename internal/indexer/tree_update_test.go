package indexer

import (
	"context"
	"io"
	"log"
	"os"
	"path/filepath"
	"testing"

	"github.com/astartes/astartes/internal/embed"
	"github.com/astartes/astartes/internal/model"
	"github.com/astartes/astartes/internal/store"
)

// An edit must not rewrite the whole directory tree, and the text index must
// follow the nodes: on large repositories both made every edit take seconds.
func TestEditUpdatesOnlyWhatChanged(t *testing.T) {
	root := t.TempDir()
	write := func(p, src string) {
		t.Helper()
		p = filepath.Join(root, p)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("a/a.py", "def apple():\n    pass\n")
	write("b/b.py", "def banana():\n    pass\n")
	ix, err := New(Options{Root: root, DBPath: filepath.Join(t.TempDir(), "i.db"), Logger: log.New(io.Discard, "", 0), Embedder: embed.NewHashing(64)})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	sync := func() {
		t.Helper()
		if _, err := ix.Sync(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	found := func(term string) int {
		t.Helper()
		hits, err := ix.st.TextSearch([]string{term}, store.Filter{Kinds: []model.Kind{model.KindFunction}}, 10)
		if err != nil {
			t.Fatal(err)
		}
		return len(hits)
	}
	changed := func() map[string]bool {
		t.Helper()
		files, err := ix.st.AllOfKinds(model.KindFile)
		if err != nil {
			t.Fatal(err)
		}
		m, err := ix.changedDirs(buildTree(ix.root, files))
		if err != nil {
			t.Fatal(err)
		}
		return m
	}
	sync()

	write("a/a.py", "def cherry():\n    return 1\n")
	sync()
	if found("apple") != 0 || found("cherry") != 1 || found("banana") != 1 {
		t.Errorf("text index: apple %d, cherry %d, banana %d; want 0, 1, 1", found("apple"), found("cherry"), found("banana"))
	}

	files, _ := ix.st.AllOfKinds(model.KindFile)
	files[0].Doc = "Now documented."
	m, err := ix.changedDirs(buildTree(ix.root, files))
	if err != nil {
		t.Fatal(err)
	}
	if len(m) != 1 || !m["dir:"+filepath.ToSlash(filepath.Dir(files[0].Path))] {
		t.Errorf("changed dirs %v, want only that of %s", m, files[0].Path)
	}

	write("c/c.py", "def date():\n    pass\n")
	sync()
	if err := os.RemoveAll(filepath.Join(root, "b")); err != nil {
		t.Fatal(err)
	}
	sync()
	if found("date") != 1 || found("banana") != 0 {
		t.Errorf("after adding c and removing b: date %d, banana %d; want 1, 0", found("date"), found("banana"))
	}
	if m := changed(); m == nil || len(m) != 0 {
		t.Errorf("tree out of date after sync: %v", m)
	}
}
