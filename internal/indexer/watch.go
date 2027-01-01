package indexer

import (
	"context"
	"io/fs"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/fsnotify/fsnotify"

	"github.com/astartes/astartes/internal/parser"
	"github.com/astartes/astartes/internal/txn"
)

// Watch keeps the index in sync with file system changes until ctx ends.
// Events are debounced so a burst of saves (formatters, git checkouts)
// results in one incremental update.
func (ix *Indexer) Watch(ctx context.Context, debounce time.Duration) error {
	w, err := fsnotify.NewWatcher()
	if err != nil {
		return err
	}
	defer w.Close()
	addTree := func(dir string) {
		filepath.WalkDir(dir, func(p string, d fs.DirEntry, err error) error {
			if err != nil || !d.IsDir() {
				return nil
			}
			rel, _ := filepath.Rel(ix.root, p)
			rel = filepath.ToSlash(rel)
			if rel != "." && (ix.ig.ignored(rel, true) || strings.HasPrefix(d.Name(), ".")) {
				return filepath.SkipDir
			}
			if err := w.Add(p); err != nil {
				ix.log.Printf("watch %s: %v", rel, err)
			}
			return nil
		})
	}
	addTree(ix.root)

	pending := map[string]bool{}
	fullRescan := false
	timer := time.NewTimer(time.Hour)
	timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case err := <-w.Errors:
			ix.log.Printf("watch error: %v", err)
			fullRescan = true // events may have been dropped
			timer.Reset(debounce)
		case ev := <-w.Events:
			rel, err := filepath.Rel(ix.root, ev.Name)
			if err != nil {
				continue
			}
			rel = filepath.ToSlash(rel)
			if strings.HasPrefix(rel, "..") || strings.HasPrefix(rel, ".astartes") || strings.HasSuffix(rel, txn.Suffix) {
				continue
			}
			if ev.Has(fsnotify.Create) {
				if info, err := os.Stat(ev.Name); err == nil && info.IsDir() {
					addTree(ev.Name)
					fullRescan = true // files may have appeared before the watch was added
					timer.Reset(debounce)
					continue
				}
			}
			if path.Base(rel) == ".gitignore" || rel == ".astartesignore" {
				fullRescan = true // ignore rules changed: files may appear or vanish
				timer.Reset(debounce)
				continue
			}
			if _, ok := parser.DetectLang(rel, false); ok {
				pending[rel] = true
				timer.Reset(debounce)
			} else if ev.Has(fsnotify.Remove) || ev.Has(fsnotify.Rename) {
				// could be a directory removal: let a rescan drop its files
				fullRescan = true
				timer.Reset(debounce)
			}
		case <-timer.C:
			var rep Report
			var err error
			if fullRescan {
				rep, err = ix.Sync(ctx)
			} else {
				paths := make([]string, 0, len(pending))
				for p := range pending {
					paths = append(paths, p)
				}
				rep, err = ix.SyncPaths(ctx, paths)
			}
			pending = map[string]bool{}
			fullRescan = false
			if err != nil {
				ix.log.Printf("update failed: %v", err)
			} else if rep.Parsed+rep.Deleted > 0 {
				ix.log.Printf("updated: %s", rep)
			}
		}
	}
}
