// Package indexer keeps the store in sync with the source tree: it walks the
// repository, re-parses only files whose content changed, derives patterns,
// summaries and embeddings, and maintains the directory/repo tree. Watch
// keeps the index current in real time.
package indexer

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/astartes/astartes/internal/embed"
	"github.com/astartes/astartes/internal/model"
	"github.com/astartes/astartes/internal/parser"
	"github.com/astartes/astartes/internal/patterns"
	"github.com/astartes/astartes/internal/store"
)

// Options configure an Indexer.
type Options struct {
	Root        string
	DBPath      string // default <root>/.astartes/index.db
	Embedder    embed.Embedder
	Logger      *log.Logger
	MaxFileSize int64 // default 1 MiB; larger files are usually generated
	// Ignore adds .gitignore-style patterns (from astartes.json).
	Ignore []string
	// Languages restricts indexing to these languages (empty = all).
	Languages []string
}

// Indexer maintains the index for one repository.
type Indexer struct {
	root  string
	db    string // path of the database
	st    *store.Store
	emb   embed.Embedder
	log   *log.Logger
	max   int64
	mu    sync.Mutex // serialises sync runs
	ig    *ignorer
	ready chan struct{}
	start atomic.Uint64 // position in the change log after the first sync
	once  sync.Once
	gen   atomic.Uint64 // bumped on every index write

	changes changeLog
	langs   map[string]bool // enabled languages (empty = all)

	over *overlay // nil except in a fork
}

func (ix *Indexer) langEnabled(l parser.Lang) bool {
	return len(ix.langs) == 0 || ix.langs[string(l)]
}

// Generation changes whenever the index content changes; caches derived
// from the index compare it to know when to invalidate.
func (ix *Indexer) Generation() uint64 { return ix.gen.Load() }

// Report describes one sync run.
type Report struct {
	Scanned, Parsed, Unchanged, Deleted, Failed int
	Unembedded                                  int // parsed, but the embedder failed; retried by the next Sync
	Duration                                    time.Duration
}

// String renders the report as one log line.
func (r Report) String() string {
	s := fmt.Sprintf("scanned %d files: %d parsed, %d unchanged, %d deleted, %d failed in %s",
		r.Scanned, r.Parsed, r.Unchanged, r.Deleted, r.Failed, r.Duration.Round(time.Millisecond))
	if r.Unembedded > 0 {
		s += fmt.Sprintf(" (%d without embeddings, retried on the next sync)", r.Unembedded)
	}
	return s
}

// New opens the index for root.
func New(opts Options) (*Indexer, error) {
	root, err := filepath.Abs(opts.Root)
	if err != nil {
		return nil, err
	}
	if opts.DBPath == "" {
		opts.DBPath = filepath.Join(root, ".astartes", "index.db")
	}
	if opts.Embedder == nil {
		opts.Embedder = embed.NewHashing(384)
	}
	if opts.Logger == nil {
		opts.Logger = log.New(os.Stderr, "astartes: ", log.LstdFlags)
	}
	if opts.MaxFileSize == 0 {
		opts.MaxFileSize = 1 << 20
	}
	st, err := store.Open(opts.DBPath)
	if err != nil {
		return nil, err
	}
	ix := &Indexer{root: root, db: opts.DBPath, st: st, emb: opts.Embedder, log: opts.Logger, max: opts.MaxFileSize,
		ig: newIgnorer(root, opts.Ignore), ready: make(chan struct{}), langs: map[string]bool{}}
	for _, l := range opts.Languages {
		ix.langs[strings.ToLower(l)] = true
	}
	ix.gen.Store(1) // 0 means "nothing seen yet" to those who compare it
	schemaVersion := "7/" + parser.Version
	if st.Meta("embedder") != ix.emb.Name() || st.Meta("schema") != schemaVersion {
		if err := st.Reset(); err != nil {
			return nil, err
		}
		st.SetMeta("embedder", ix.emb.Name())
		st.SetMeta("schema", schemaVersion)
	}
	return ix, nil
}

// Store returns the underlying store.
func (ix *Indexer) Store() *store.Store { return ix.st }

// Embedder returns the embedder.
func (ix *Indexer) Embedder() embed.Embedder { return ix.emb }

// Root returns the absolute repository root.
func (ix *Indexer) Root() string { return ix.root }

// DBPath returns the path of the index database.
func (ix *Indexer) DBPath() string { return ix.db }

// Close closes the store.
func (ix *Indexer) Close() error {
	err := ix.st.Close()
	if ix.over != nil {
		err = errors.Join(err, os.RemoveAll(ix.over.tmp))
	}
	return err
}

// MarkReady signals that the initial sync finished.
func (ix *Indexer) markReady() {
	ix.once.Do(func() {
		_, seq := ix.Changes(^uint64(0))
		ix.start.Store(seq)
		close(ix.ready)
	})
}

// StartSeq is the position in the change log after the first sync. Changes up
// to it were made before this process started.
func (ix *Indexer) StartSeq() uint64 { return ix.start.Load() }

// WaitReady blocks until the first sync completed or ctx ends.
func (ix *Indexer) WaitReady(ctx context.Context) error {
	select {
	case <-ix.ready:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

type candidate struct {
	rel   string
	abs   string
	lang  parser.Lang
	mtime int64
	size  int64
}

// scan walks the tree and returns supported source files.
func (ix *Indexer) scan() ([]candidate, bool, error) {
	type raw struct {
		rel, abs    string
		mtime, size int64
	}
	var files []raw
	preferCPP := false
	err := filepath.WalkDir(ix.root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return nil // unreadable entries are skipped
		}
		rel, _ := filepath.Rel(ix.root, p)
		rel = filepath.ToSlash(rel)
		if rel == "." {
			return nil
		}
		if d.IsDir() {
			if ix.ig.ignored(rel, true) || strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || ix.ig.ignored(rel, false) {
			return nil
		}
		if l, ok := parser.DetectLang(rel, false); !ok || !ix.langEnabled(l) && !(l == parser.LangC && ix.langEnabled(parser.LangCPP)) {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.Size() > ix.max {
			return nil
		}
		if parser.IsCPPSource(rel) {
			preferCPP = true
		}
		files = append(files, raw{rel, p, info.ModTime().UnixNano(), info.Size()})
		return nil
	})
	// .h files: C++ if their directory has C++ sources, C if it has only C
	// sources, otherwise follow the repo-wide majority.
	dirC, dirCPP := map[string]bool{}, map[string]bool{}
	for _, f := range files {
		d := path.Dir(f.rel)
		switch l, _ := parser.DetectLang(f.rel, false); {
		case parser.IsCPPSource(f.rel):
			dirCPP[d] = true
		case l == parser.LangC && strings.HasSuffix(f.rel, ".c"):
			dirC[d] = true
		}
	}
	out := make([]candidate, 0, len(files))
	for _, f := range files {
		d := path.Dir(f.rel)
		pref := preferCPP
		if dirCPP[d] {
			pref = true
		} else if dirC[d] {
			pref = false
		}
		lang, _ := parser.DetectLang(f.rel, pref)
		if !ix.langEnabled(lang) {
			continue
		}
		out = append(out, candidate{f.rel, f.abs, lang, f.mtime, f.size})
	}
	return out, preferCPP, err
}

// Sync brings the whole index up to date.
func (ix *Indexer) Sync(ctx context.Context) (Report, error) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	defer ix.markReady()
	start := time.Now()
	ix.ig.invalidate()
	cands, preferCPP, err := ix.scan()
	if err != nil {
		return Report{}, err
	}
	force := false
	pc := fmt.Sprint(preferCPP)
	if ix.st.Meta("prefer_cpp_headers") != pc {
		force = true // header language changed: re-parse .h files
	}
	stored, err := ix.st.Files()
	if err != nil {
		return Report{}, err
	}
	seen := map[string]bool{}
	for _, c := range cands {
		seen[c.rel] = true
	}
	var gone []string
	for p := range stored {
		if !seen[p] {
			gone = append(gone, p)
		}
	}
	rep, err := ix.process(ctx, cands, stored, force)
	if err != nil {
		return rep, err
	}
	if force {
		ix.st.SetMeta("prefer_cpp_headers", pc) // not before: process may have been cancelled
	}
	if len(gone) > 0 {
		ix.logRemoval(gone)
		if err := ix.st.SetMeta(treeStale, "1"); err != nil {
			return rep, err
		}
		if err := ix.st.DeleteFiles(gone); err != nil {
			return rep, err
		}
		ix.gen.Add(1)
	}
	rep.Deleted = len(gone)
	if ix.st.Meta(treeStale) != "" || ix.st.Meta("tree") == "" {
		if err := ix.rebuildTree(); err != nil {
			return rep, err
		}
	}
	rep.Duration = time.Since(start)
	return rep, nil
}

// SyncPaths re-indexes specific repo-relative paths (used by the watcher).
func (ix *Indexer) SyncPaths(ctx context.Context, rels []string) (Report, error) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	start := time.Now()
	preferCPP := ix.st.Meta("prefer_cpp_headers") == "true"
	stored, err := ix.st.Files()
	if err != nil {
		return Report{}, err
	}
	var cands []candidate
	var gone []string
	for _, rel := range rels {
		abs := filepath.Join(ix.root, filepath.FromSlash(rel))
		info, err := ix.stat(rel)
		if err != nil || info.dir {
			if _, ok := stored[rel]; ok && err != nil {
				gone = append(gone, rel)
			}
			continue
		}
		lang, ok := parser.DetectLang(rel, preferCPP)
		if !ok || !ix.langEnabled(lang) || ix.ig.ignoredPath(rel, false) || info.size > ix.max {
			continue
		}
		if strings.HasSuffix(rel, ".h") {
			if l, known := ix.headerLang(rel); known {
				lang = l
			}
		}
		cands = append(cands, candidate{rel, abs, lang, info.mtime, info.size})
	}
	rep, err := ix.process(ctx, cands, stored, false)
	if err != nil {
		return rep, err
	}
	if len(gone) > 0 {
		ix.logRemoval(gone)
		if err := ix.st.SetMeta(treeStale, "1"); err != nil {
			return rep, err
		}
		if err := ix.st.DeleteFiles(gone); err != nil {
			return rep, err
		}
		ix.gen.Add(1)
		rep.Deleted = len(gone)
	}
	if ix.st.Meta(treeStale) != "" {
		if err := ix.rebuildTree(); err != nil {
			return rep, err
		}
	}
	rep.Duration = time.Since(start)
	return rep, nil
}

// process parses changed candidates in parallel and writes them in batches.
func (ix *Indexer) process(ctx context.Context, cands []candidate, stored map[string]store.FileState, force bool) (Report, error) {
	rep := Report{Scanned: len(cands)}
	type job struct {
		c   candidate
		src []byte
		st  store.FileState
	}
	var jobs []job
	for _, c := range cands {
		old, known := stored[c.rel]
		if known && !force && old.Mtime == c.mtime && old.Size == c.size {
			rep.Unchanged++
			continue
		}
		src, err := ix.ReadFile(c.rel)
		if err != nil {
			rep.Failed++
			continue
		}
		sum := sha256.Sum256(src)
		h := hex.EncodeToString(sum[:])
		st := store.FileState{Hash: h, Mtime: c.mtime, Size: c.size}
		if known && !force && old.Hash == h {
			ix.st.TouchFile(c.rel, st)
			rep.Unchanged++
			continue
		}
		jobs = append(jobs, job{c, src, st})
	}
	if len(jobs) == 0 {
		return rep, nil
	}
	in := make(chan job)
	out := make(chan *store.FileUpdate)
	var wg sync.WaitGroup
	workers := max(1, runtime.GOMAXPROCS(0))
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			p := parser.New()
			defer p.Close()
			for j := range in {
				up, err := ix.build(ctx, p, j.c, j.src, j.st)
				if err != nil {
					ix.log.Printf("parse %s: %v", j.c.rel, err)
					out <- nil
					continue
				}
				out <- up
			}
		}()
	}
	go func() {
		defer close(in)
		for _, j := range jobs {
			select {
			case in <- j:
			case <-ctx.Done():
				return
			}
		}
	}()
	go func() { wg.Wait(); close(out) }()

	var batch []store.FileUpdate
	logChanges := len(stored) > 0 // the very first build is not a "change"
	flush := func() error {
		if len(batch) == 0 {
			return nil
		}
		if logChanges {
			var cs []Change
			for _, u := range batch {
				old, _ := ix.st.FileNodes(u.File.Path)
				cs = append(cs, DiffSymbols(u.File.Path, old, u.Symbols)...)
			}
			ix.changes.add(cs)
		}
		if err := ix.st.SetMeta(treeStale, "1"); err != nil {
			return err
		}
		err := ix.st.ReplaceFiles(batch)
		batch = batch[:0]
		ix.gen.Add(1)
		return err
	}
	var firstErr error
	for up := range out {
		if up == nil {
			rep.Failed++
			continue
		}
		rep.Parsed++
		if up.State.Hash == "" {
			rep.Unembedded++
		}
		batch = append(batch, *up)
		if len(batch) >= 100 {
			if err := flush(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	if err := flush(); err != nil && firstErr == nil {
		firstErr = err
	}
	if firstErr == nil {
		firstErr = ctx.Err()
	}
	return rep, firstErr
}

// build parses one file and derives everything stored for it.
func (ix *Indexer) build(ctx context.Context, p *parser.Parser, c candidate, src []byte, st store.FileState) (*store.FileUpdate, error) {
	res, err := p.Parse(ctx, c.lang, c.rel, src)
	if err != nil {
		return nil, err
	}
	patterns.DetectFile(res.File, res.Symbols)
	for _, s := range res.Symbols {
		summarizeSymbol(s)
		s.Body = "" // not persisted
	}
	summarizeFile(res.File, res.Symbols)
	up := &store.FileUpdate{State: st, File: res.File, Symbols: res.Symbols, Vectors: map[string][]float32{}, Terms: map[string]string{},
		Refs: make(map[string]store.RefInfo, len(res.Refs))}
	for name, r := range res.Refs {
		up.Refs[name] = store.RefInfo{Count: r.Count, Lines: r.Lines}
	}
	for _, c := range res.Sites {
		up.Sites = append(up.Sites, store.SiteInfo{Src: c.Src, Call: c.Call, Line: c.Line, Pos: c.Pos, NArgs: c.NArgs, Recv: c.Recv})
	}
	for _, t := range res.Todos {
		up.Todos = append(up.Todos, store.TodoInfo{Line: t.Line, Text: t.Text})
	}
	nodes := append([]*model.Node{res.File}, res.Symbols...)
	texts := make([]string, len(nodes))
	for i, n := range nodes {
		texts[i] = n.EmbeddingText() + " " + n.Name + " " + n.Name // name boost
		up.Terms[n.ID] = strings.Join(embed.Tokenize(texts[i]), " ")
	}
	vecs, err := embed.EmbedAll(ix.emb, texts)
	if err != nil {
		// keep structure and text search current, and store a state that
		// never matches the file so the next sync embeds it again
		ix.log.Printf("embed %s: %v", c.rel, err)
		up.State = store.FileState{}
	}
	for i, v := range vecs {
		up.Vectors[nodes[i].ID] = v
	}
	return up, nil
}

// treeStale is the meta key that is set while files have changed, but the
// directory tree has not. A sync can be cancelled or killed in between, and
// the next one sees no changed files.
const treeStale = "tree_stale"

// rebuildTree regenerates directory and repo nodes from file nodes.
func (ix *Indexer) rebuildTree() error {
	files, err := ix.st.AllOfKinds(model.KindFile)
	if err != nil {
		return err
	}
	nodes := buildTree(ix.root, files)
	// repo-level summary: add entry points
	var entries []string
	for _, f := range files {
		for _, p := range f.Patterns {
			if p == "entry-point" {
				entries = append(entries, f.Path)
			}
		}
	}
	sort.Strings(entries)
	for _, n := range nodes {
		if n.Kind == model.KindRepo && len(entries) > 0 {
			n.Summary += "; entry points: " + capList(entries, 8)
		}
	}
	only, err := ix.changedDirs(nodes)
	if err != nil {
		return err
	}
	vecs := map[string][]float32{}
	terms := map[string]string{}
	var ids, texts []string
	for _, n := range nodes {
		if only != nil && !only[n.ID] {
			continue
		}
		t := n.EmbeddingText()
		ids, texts = append(ids, n.ID), append(texts, t)
		terms[n.ID] = strings.Join(embed.Tokenize(t), " ")
	}
	embedded, embErr := embed.EmbedAll(ix.emb, texts)
	for i, v := range embedded {
		vecs[ids[i]] = v
	}
	if err := ix.st.ReplaceTree(nodes, vecs, terms, only); err != nil {
		return err
	}
	if err := ix.st.SetMeta(treeStale, ""); err != nil {
		return err
	}
	if embErr != nil {
		ix.log.Printf("embed directory tree: %v", embErr)
		return ix.st.SetMeta("tree", "") // rebuilt by the next sync
	}
	return ix.st.SetMeta("tree", time.Now().Format(time.RFC3339))
}

// changedDirs returns the repo and dir nodes that differ from the stored ones,
// nil if all must be written: their order is stored too, so a new or removed
// directory changes the others.
func (ix *Indexer) changedDirs(nodes []*model.Node) (map[string]bool, error) {
	if ix.st.Meta("tree") == "" {
		return nil, nil
	}
	old, err := ix.st.AllOfKinds(model.KindRepo, model.KindDir)
	if err != nil || len(old) != len(nodes) {
		return nil, err
	}
	stored := make(map[string]string, len(old))
	for _, n := range old {
		stored[n.ID] = n.Summary
	}
	changed := map[string]bool{}
	for _, n := range nodes {
		sum, ok := stored[n.ID]
		if !ok {
			return nil, nil
		}
		if sum != n.Summary {
			changed[n.ID] = true
		}
	}
	return changed, nil
}

// headerLang decides a header's language from sibling files in the same
// directory (the same rule scan applies).
func (ix *Indexer) headerLang(rel string) (parser.Lang, bool) {
	entries, err := os.ReadDir(filepath.Join(ix.root, filepath.FromSlash(path.Dir(rel))))
	if err != nil {
		return "", false
	}
	hasC := false
	for _, e := range entries {
		if parser.IsCPPSource(e.Name()) {
			return parser.LangCPP, true
		}
		if strings.HasSuffix(e.Name(), ".c") {
			hasC = true
		}
	}
	if hasC {
		return parser.LangC, true
	}
	return "", false
}

// logRemoval records the symbols of deleted files as removed.
func (ix *Indexer) logRemoval(paths []string) {
	var cs []Change
	for _, p := range paths {
		old, _ := ix.st.FileNodes(p)
		cs = append(cs, DiffSymbols(p, old, nil)...)
	}
	ix.changes.add(cs)
}
