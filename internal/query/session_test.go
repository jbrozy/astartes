package query

import (
	"context"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/astartes/astartes/internal/indexer"
)

// The client may have dropped an answer from its context, so asking again
// after an elided answer must return the content.
func TestElisionHappensOnce(t *testing.T) {
	s, out := NewSession(), strings.Repeat("x", 300)
	if got := s.Dedupe("k", out); got != out {
		t.Fatal("first answer elided")
	}
	if got := s.Dedupe("k", out); got == out {
		t.Error("repeat not elided")
	}
	if got := s.Dedupe("k", out); got != out {
		t.Error("content unreachable after an elided answer")
	}
	s.markBody("b")
	if !s.shownBody("b") || s.shownBody("b") {
		t.Error("a body must be skipped once, then sent again")
	}
}

// A short body sent by view=source is not repeated as a helper.
func TestSourceCountsAsSeen(t *testing.T) {
	root := t.TempDir()
	src := "package a\n\nfunc help() int { return 42 }\n\nfunc use() int { return help() }\n"
	if err := os.WriteFile(filepath.Join(root, "a.go"), []byte(src), 0o644); err != nil {
		t.Fatal(err)
	}
	ix, err := indexer.New(indexer.Options{Root: root, DBPath: filepath.Join(t.TempDir(), "s.db"), Logger: log.New(io.Discard, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	ctx := context.Background()
	if _, err := ix.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	e, sess := New(ix), NewSession()
	e.Show(ctx, sess, "help", ShowOptions{View: "source"})
	if out := e.Show(ctx, sess, "use", ShowOptions{}); strings.Contains(out, "return 42") || !strings.Contains(out, "shown earlier") {
		t.Errorf("body sent twice:\n%s", out)
	}
	if out := e.Show(ctx, sess, "use", ShowOptions{}); !strings.Contains(out, "return 42") {
		t.Errorf("body not sent again:\n%s", out)
	}
}
