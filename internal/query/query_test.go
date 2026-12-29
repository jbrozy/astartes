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

func engine(t *testing.T) *Engine {
	t.Helper()
	root, _ := filepath.Abs(filepath.Join("..", "..", "testdata", "sample"))
	ix, err := indexer.New(indexer.Options{Root: root, DBPath: filepath.Join(t.TempDir(), "i.db"), Logger: log.New(io.Discard, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ix.Close() })
	if _, err := ix.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	return New(ix)
}

func want(t *testing.T, name, out string, subs ...string) {
	t.Helper()
	for _, s := range subs {
		if !strings.Contains(out, s) {
			t.Errorf("%s: missing %q in:\n%s", name, s, out)
		}
	}
	if os.Getenv("DUMP") != "" {
		t.Logf("%s:\n%s", name, out)
	}
}

func deny(t *testing.T, name, out string, subs ...string) {
	t.Helper()
	for _, s := range subs {
		if strings.Contains(out, s) {
			t.Errorf("%s: unexpected %q in:\n%s", name, s, out)
		}
	}
}

func TestNavigation(t *testing.T) {
	e := engine(t)
	want(t, "overview", e.Overview(), "repo sample", "entry points: csrc/buffer.c pysrc/events.py", "dir:rustsrc")
	want(t, "explore file", e.Explore("pysrc/events.py", 0), "class EventBus", "method EventBus.publish", "imports: abc")
	want(t, "search", e.Search("thread safe store", SearchOptions{Limit: 3}), "rustsrc/lib.rs#Store")
	want(t, "describe", e.Describe(context.Background(), "buffer_create", false), "Create a buffer", "called by (name-based): csrc/buffer.c#main", "also declared/defined: csrc/buffer.h#buffer_create")
	want(t, "describe type", e.Describe(context.Background(), "geo::Shape", false), "derived/implementors: cppsrc/shapes.hpp#geo::Circle", "area() const = 0")
	want(t, "hierarchy", e.TypeHierarchy("Backend", 0), "MemBackend rustsrc/lib.rs#impl Backend for MemBackend")
	want(t, "deps", e.Dependencies("csrc/buffer.h"), "imported by: csrc/buffer.c")
	want(t, "source", e.Source("grow", 0, 0, 0), "csrc/buffer.c:16-24", "realloc")
	want(t, "path:line", e.Describe(context.Background(), "csrc/buffer.c:20", false), "function grow")
}

func TestCallResolution(t *testing.T) {
	e := engine(t)
	// Rust: StoreBuilder::new() must resolve to the StoreBuilder impl, not HashMap::new
	out := e.Describe(context.Background(), "StoreBuilder::build", false)
	deny(t, "qualified", out, "new→rustsrc/lib.rs#StoreBuilder::new")
	want(t, "python callers", e.Describe(context.Background(), "EventBus.publish", false), "pysrc/events.py#main")
	want(t, "callgraph", e.CallGraph(context.Background(), "csrc/buffer.c#main", "callees", 2), "csrc/buffer.c#buffer_create", "external: malloc")
}

func TestAnalysis(t *testing.T) {
	e := engine(t)
	un := e.Analyze(context.Background(), "unused", "", 0)
	want(t, "unused", un, "geo::Registry::add", "EventBus.subscribe", "flush_fn")
	deny(t, "unused", un, "buffer_create", "geo::Circle::accept", "geo::Circle::area", "MemBackend::put", "#main", "__new__")
	want(t, "decl", e.Analyze(context.Background(), "decl-mismatch", "", 0), "declaration issues: none found")
	want(t, "impact", e.Impact(context.Background(), "buffer_create", 0), "callers depth 1 (1): csrc/buffer.c#main")
	want(t, "refs", e.References(context.Background(), "buffer_append", "", 0), "csrc/buffer.c\n  26 (def buffer_append): ", "  37 (in main): ")
	want(t, "patterns", e.Patterns("", "", 0), "singleton", "interfaces → implementations: Shape ← Circle")
	want(t, "untested", e.Analyze(context.Background(), "untested", "", 0), "untested public functions")
	want(t, "hotspots", e.Analyze(context.Background(), "hotspots", "", 0), "highest complexity")
}
