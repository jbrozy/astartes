package indexer

import (
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/astartes/astartes/internal/embed"
	"github.com/astartes/astartes/internal/store"
)

// overlay holds the files of a fork that differ from the disk.
type overlay struct {
	tmp   string // directory of the copied database
	mu    sync.RWMutex
	files map[string]overlaid
}

type overlaid struct {
	src   []byte
	mtime int64
}

// forkName starts the names of the directories of forks. They are deleted
// after forkAge if the process was killed before it could do so.
const (
	forkName = "astartes-fork-"
	forkAge  = 24 * time.Hour
)

func removeOldForks() {
	dirs, _ := filepath.Glob(filepath.Join(os.TempDir(), forkName+"*"))
	for _, d := range dirs {
		if st, err := os.Stat(d); err == nil && time.Since(st.ModTime()) > forkAge {
			os.RemoveAll(d)
		}
	}
}

// Fork returns a copy of the index in which files can be changed without
// touching the disk. Close deletes it. It has no useful embeddings.
func (ix *Indexer) Fork() (*Indexer, error) {
	removeOldForks()
	tmp, err := os.MkdirTemp("", forkName)
	if err != nil {
		return nil, err
	}
	db := filepath.Join(tmp, "index.db")
	ix.mu.Lock()
	err = ix.st.CopyTo(db)
	ix.mu.Unlock()
	var st *store.Store
	if err == nil {
		st, err = store.Open(db)
	}
	if err != nil {
		os.RemoveAll(tmp)
		return nil, err
	}
	f := &Indexer{root: ix.root, db: db, st: st, emb: embed.NewHashing(8), log: ix.log, max: ix.max, ig: ix.ig,
		ready: make(chan struct{}), langs: ix.langs, over: &overlay{tmp: tmp, files: map[string]overlaid{}}}
	f.gen.Store(1)
	f.markReady()
	return f, nil
}

// Forked reports whether changes stay in memory.
func (ix *Indexer) Forked() bool { return ix.over != nil }

// WriteFile changes a file of a fork. SyncPaths indexes it.
func (ix *Indexer) WriteFile(rel string, src []byte) {
	ix.over.mu.Lock()
	defer ix.over.mu.Unlock()
	ix.over.files[rel] = overlaid{src, time.Now().UnixNano()}
}

// Overlay returns the files that were written to a fork.
func (ix *Indexer) Overlay() map[string][]byte {
	if ix.over == nil {
		return nil
	}
	ix.over.mu.RLock()
	defer ix.over.mu.RUnlock()
	out := make(map[string][]byte, len(ix.over.files))
	for p, f := range ix.over.files {
		out[p] = f.src
	}
	return out
}

func (ix *Indexer) overlaid(rel string) (overlaid, bool) {
	if ix.over == nil {
		return overlaid{}, false
	}
	ix.over.mu.RLock()
	defer ix.over.mu.RUnlock()
	f, ok := ix.over.files[rel]
	return f, ok
}

// ReadFile returns the content of a file as the index sees it.
func (ix *Indexer) ReadFile(rel string) ([]byte, error) {
	if f, ok := ix.overlaid(rel); ok {
		return f.src, nil
	}
	return os.ReadFile(filepath.Join(ix.root, filepath.FromSlash(rel)))
}

type fileInfo struct {
	mtime, size int64
	dir         bool
}

func (ix *Indexer) stat(rel string) (fileInfo, error) {
	if f, ok := ix.overlaid(rel); ok {
		return fileInfo{mtime: f.mtime, size: int64(len(f.src))}, nil
	}
	st, err := os.Stat(filepath.Join(ix.root, filepath.FromSlash(rel)))
	if err != nil {
		return fileInfo{}, err
	}
	return fileInfo{st.ModTime().UnixNano(), st.Size(), st.IsDir()}, nil
}
