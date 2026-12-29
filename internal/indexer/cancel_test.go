package indexer

import (
	"context"
	"errors"
	"io"
	"log"
	"os"
	"path/filepath"
	"testing"

	"github.com/astartes/astartes/internal/embed"
	"github.com/astartes/astartes/internal/model"
)

// cancelEmbedder cancels the sync while a file is being indexed.
type cancelEmbedder struct {
	*embed.Hashing
	cancel func()
}

func (c *cancelEmbedder) TryEmbedBatch(texts []string) ([][]float32, error) {
	if c.cancel != nil {
		c.cancel()
	}
	out := make([][]float32, len(texts))
	for i, t := range texts {
		out[i] = c.Embed(t)
	}
	return out, nil
}

// A request that is cancelled during its sync must not leave the directory
// tree without the files that were written.
func TestTreeFollowsCancelledSync(t *testing.T) {
	root := t.TempDir()
	write := func(p, src string) {
		t.Helper()
		p = filepath.Join(root, p)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	emb := &cancelEmbedder{Hashing: embed.NewHashing(16)}
	ix, err := New(Options{Root: root, DBPath: filepath.Join(t.TempDir(), "i.db"), Embedder: emb, Logger: log.New(io.Discard, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	write("a/a.py", "def f(): pass\n")
	if _, err := ix.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}

	write("new/b.py", "def g(): pass\n")
	ctx, cancel := context.WithCancel(context.Background())
	emb.cancel = cancel
	if _, err := ix.Sync(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("got %v, want it cancelled", err)
	}
	emb.cancel = nil
	rep, err := ix.Sync(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if rep.Parsed != 0 {
		t.Fatalf("%+v: the cancelled sync wrote nothing, the test shows nothing", rep)
	}
	dirs, err := ix.st.AllOfKinds(model.KindDir)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range dirs {
		if d.Path == "new" {
			return
		}
	}
	t.Errorf("no node for the new directory in %d", len(dirs))
}
