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
)

type flakyEmbedder struct {
	*embed.Hashing
	down bool
}

func (f *flakyEmbedder) TryEmbedBatch(texts []string) ([][]float32, error) {
	if f.down {
		return nil, errors.New("server down")
	}
	out := make([][]float32, len(texts))
	for i, t := range texts {
		out[i] = f.Embed(t)
	}
	return out, nil
}

// An embedder outage must not lose files or leave them without vectors.
func TestSyncRecoversFromEmbedderOutage(t *testing.T) {
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.py"), []byte("def foo():\n    pass\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	emb := &flakyEmbedder{Hashing: embed.NewHashing(16), down: true}
	ix, err := New(Options{Root: root, Embedder: emb, Logger: log.New(io.Discard, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	check := func(step string, unembedded, parsed int, vectors bool) {
		t.Helper()
		rep, err := ix.Sync(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		st, err := ix.Store().Stats()
		if err != nil {
			t.Fatal(err)
		}
		if rep.Unembedded != unembedded || rep.Parsed != parsed || st.Files != 1 || (st.Vectors == st.Nodes) != vectors {
			t.Errorf("%s: %+v, files %d, nodes %d, vectors %d", step, rep, st.Files, st.Nodes, st.Vectors)
		}
	}
	check("down", 1, 1, false)
	emb.down = false
	check("recovered", 0, 1, true)
	check("settled", 0, 0, true)
}
