package query

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/astartes/astartes/internal/config"
	"github.com/astartes/astartes/internal/indexer"
	"github.com/astartes/astartes/internal/lsp"
	"github.com/astartes/astartes/internal/model"
)

// testLSP runs the tests of this package with the installed language servers
// if $ASTARTES_TEST_LSP is set. Without it, they cover the fallback.
func testLSP(t *testing.T, e *Engine) {
	if os.Getenv("ASTARTES_TEST_LSP") != "" {
		useLSP(t, e)
	}
}

func useLSP(t *testing.T, e *Engine) {
	c := config.Default().LSP
	t.Cleanup(e.UseLSP(c, log.New(io.Discard, "", 0)))
}

// served returns an engine with a language server, or skips the test.
func served(t *testing.T, lang string, files repo) *Engine {
	t.Helper()
	e := indexed(t, files)
	if e.servers == nil {
		useLSP(t, e)
	}
	if _, err := e.servers.Name(lang); err != nil {
		t.Skip("no language server for " + lang)
	}
	return e
}

// The receivers here have types that only a type checker finds out.
func TestReferencesByLanguageServer(t *testing.T) {
	for _, c := range []struct {
		lang, target string
		files        repo
		want, deny   []string
	}{
		{"go", "A.Size", repo{
			"go.mod": "module ex.org/m\n\ngo 1.21\n",
			"a.go":   "package m\n\ntype A struct{}\ntype B struct{}\n\nfunc (A) Size() int { return 1 }\nfunc (B) Size() int { return 2 }\n\nfunc first[T any](l []T) T { return l[0] }\n\nfunc g(as []A, bs []B) int {\n\tx := first(as).Size()\n\ty := first(bs).Size()\n\treturn x + y\n}\n",
		}, []string{"checked by gopls", "2 occurrences", "  12 (in g)", "2 uses"}, []string{"uncertain", "  13 "}},
		{"python", "A.size", repo{
			"m.py": "class A:\n    def size(self): return 1\n\nclass B:\n    def size(self): return 2\n\ndef pick(flag):\n    if flag:\n        return [A()]\n    return [A(), A()]\n\ndef g():\n    s = 'ä𝄞'; x = {1: pick(True)}[1][0].size()\n    y = max([B()], key=id).size()\n    return x + y\n",
		}, []string{"checked by", "2 occurrences", "  13 (in g)"}, []string{"uncertain", "  14 "}},
		{"rust", "A::size", repo{
			"Cargo.toml": "[package]\nname = \"m\"\nversion = \"0.1.0\"\nedition = \"2021\"\n",
			"src/lib.rs": "pub struct A;\npub struct B;\nimpl A { pub fn size(&self) -> u32 { 1 } }\nimpl B { pub fn size(&self) -> u32 { 2 } }\nfn same<T>(x: T) -> T { x }\npub fn g(a: A, b: B) -> u32 {\n    let x = same(a).size();\n    let y = same(b).size();\n    x + y\n}\n",
		}, []string{"checked by rust-analyzer", "2 occurrences", "  7 (in g)", "2 uses"}, []string{"uncertain", "  8 "}},
		{"c", "A::size", repo{
			"a.hpp": "struct A { int size() const; };\nstruct B { int size() const; };\ntemplate <class T> T same(T x) { return x; }\n",
			"a.cpp": "#include \"a.hpp\"\nint A::size() const { return 1; }\nint B::size() const { return 2; }\nint g(A a, B b) {\n  auto x = same(a);\n  auto y = same(b);\n  return x.size() +\n         y.size();\n}\n",
		}, []string{"checked by clangd", "3 occurrences in 2 files", "  7 (in g)", "3 uses"}, []string{"uncertain", "  8 "}},
	} {
		t.Run(c.lang, func(t *testing.T) {
			t.Parallel()
			e := served(t, c.lang, c.files)
			out := e.References(context.Background(), c.target, "", 0)
			want(t, c.target, out, c.want...)
			deny(t, c.target, out, c.deny...)
		})
	}
}

func TestCallGraphByLanguageServer(t *testing.T) {
	e := served(t, "go", repo{
		"go.mod": "module ex.org/m\n\ngo 1.21\n",
		"a.go":   "package m\n\ntype A struct{}\ntype B struct{}\n\nfunc (A) Run() {}\nfunc (B) Run() {}\n\nfunc first[T any](l []T) T { return l[0] }\n\nfunc onA(as []A) { first(as).Run() }\nfunc onB(bs []B) { first(bs).Run() }\nfunc onAny(r interface{ Run() }) { r.Run() }\n",
	})
	if !e.warm("go") {
		t.Skip("server does not start")
	}
	want(t, "callers", e.Describe(context.Background(), "A.Run", false), "called by: ", "a.go#onA", "a.go#onAny")
	deny(t, "callers", e.Describe(context.Background(), "A.Run", false), "a.go#onB")
	want(t, "callees", e.Describe(context.Background(), "onB", false), "a.go#B.Run")
	deny(t, "callees", e.Describe(context.Background(), "onB", false), "a.go#A.Run", "candidates")
}

// warm waits for a server.
func (e *Engine) warm(lang string) bool {
	e.definitions(context.Background(), lang, []lsp.File{{Path: "none"}}, e.lspWait)
	return e.servers.Running(lang)
}

func TestServerSeesEdits(t *testing.T) {
	e := served(t, "go", repo{
		"go.mod": "module ex.org/m\n\ngo 1.21\n",
		"a.go":   "package m\n\ntype A struct{}\ntype B struct{}\n\nfunc (A) Size() int { return 1 }\nfunc (B) Size() int { return 2 }\n",
		"b.go":   "package m\n\nfunc make2() A { return A{} }\n",
		"c.go":   "package m\n\nfunc g() int { x := make2(); return x.Size() }\n",
	})
	ctx := context.Background()
	want(t, "before", e.References(ctx, "A.Size", "", 0), "c.go")
	b := filepath.Join(e.ix.Root(), "b.go")
	if err := os.WriteFile(b, []byte("package m\n\n// now another type\nfunc make2() B { return B{} }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ix.Sync(ctx); err != nil {
		t.Fatal(err)
	}
	want(t, "after", e.References(ctx, "B.Size", "", 0), "c.go")
	deny(t, "after", e.References(ctx, "A.Size", "", 0), "c.go")
}

// Code outside the index decides as well what a name means.
func TestServerSeesIgnoredFiles(t *testing.T) {
	e := served(t, "go", repo{
		".gitignore": "gen.go\n",
		"go.mod":     "module ex.org/m\n\ngo 1.21\n",
		"a.go":       "package m\n\ntype A struct{}\ntype B struct{}\n\nfunc (A) Size() int { return 1 }\nfunc (B) Size() int { return 2 }\n",
		"gen.go":     "package m\n\nfunc make2() A { return A{} }\n",
		"c.go":       "package m\n\nfunc g() int { x := make2(); return x.Size() }\n",
	})
	ctx := context.Background()
	want(t, "before", e.References(ctx, "A.Size", "", 0), "c.go", "checked by gopls")
	time.Sleep(1100 * time.Millisecond) // they are checked once a second
	if err := os.WriteFile(filepath.Join(e.ix.Root(), "gen.go"), []byte("package m\n\n// now another type\nfunc make2() B { return B{} }\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	want(t, "after", e.References(ctx, "B.Size", "", 0), "c.go")
	deny(t, "after", e.References(ctx, "A.Size", "", 0), "c.go")
}

// A server that fails must not cost more than its answers.
func TestBrokenServer(t *testing.T) {
	t.Setenv("ASTARTES_LSP_GO", "false")
	e := indexed(t, goNews)
	if e.servers == nil {
		useLSP(t, e)
	}
	out := e.References(context.Background(), "a.New", "", 0)
	want(t, "fallback", out, "3 occurrences in 2 files", "note: ", "judged by syntax only")
	if strings.Contains(out, "checked by") {
		t.Error(out)
	}
}

// replaceIn changes a file of the repository and syncs the index.
func replaceIn(t *testing.T, e *Engine, p, old, new string) {
	t.Helper()
	p = filepath.Join(e.ix.Root(), filepath.FromSlash(p))
	b, err := os.ReadFile(p)
	if err != nil || !strings.Contains(string(b), old) {
		t.Fatalf("%s: err %v, or it lacks %q", p, err, old)
	}
	if err := os.WriteFile(p, []byte(strings.Replace(string(b), old, new, 1)), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ix.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
}

// What a call means can change with a file that is not the one it is in, nor
// one that the index holds.
func TestServerSeesHeadersAndProjectFiles(t *testing.T) {
	const goType = "package %s\n\ntype %s struct{}\n\nfunc (%[2]s) Size() int { return 1 }\n\nfunc Make() %[2]s { return %[2]s{} }\n"
	const rustType = "pub struct %s;\nimpl %[1]s { pub fn size(&self) -> u32 { 1 } }\npub fn make() -> %[1]s { %[1]s }\n"
	const crate = "[package]\nname = \"dep\"\nversion = \"0.1.0\"\nedition = \"2021\"\n"
	for _, c := range []struct {
		lang, file, old, new string
		before, after, user  string
		files                repo
	}{
		{"c", "m.hpp", "A make2", "B make2", "A::size", "B::size", "a.cpp", repo{
			"m.hpp": "struct A { int size() const; };\nstruct B { int size() const; };\nA make2();\n",
			"a.cpp": "#include \"m.hpp\"\nint g() {\n  auto x = make2();\n  return x.size();\n}\n",
		}},
		{"go", "app/go.mod", "../dep1", "../dep2", "dep1/d.go#A.Size", "dep2/d.go#B.Size", "app/a.go", repo{
			"app/go.mod":  "module ex.org/app\n\ngo 1.21\n\nrequire ex.org/dep v0.0.0\n\nreplace ex.org/dep => ../dep1\n",
			"app/a.go":    "package app\n\nimport \"ex.org/dep\"\n\nfunc g() int { return dep.Make().Size() }\n",
			"dep1/go.mod": "module ex.org/dep\n\ngo 1.21\n",
			"dep1/d.go":   fmt.Sprintf(goType, "dep", "A"),
			"dep2/go.mod": "module ex.org/dep\n\ngo 1.21\n",
			"dep2/d.go":   fmt.Sprintf(goType, "dep", "B"),
		}},
		{"rust", "app/Cargo.toml", "../dep1", "../dep2", "A::size", "B::size", "app/src/lib.rs", repo{
			"app/Cargo.toml":  "[package]\nname = \"app\"\nversion = \"0.1.0\"\nedition = \"2021\"\n\n[dependencies]\ndep = { path = \"../dep1\" }\n",
			"app/src/lib.rs":  "pub fn g() -> u32 {\n    dep::make().size()\n}\n",
			"dep1/Cargo.toml": crate,
			"dep1/src/lib.rs": fmt.Sprintf(rustType, "A"),
			"dep2/Cargo.toml": crate,
			"dep2/src/lib.rs": fmt.Sprintf(rustType, "B"),
		}},
	} {
		t.Run(c.lang, func(t *testing.T) {
			t.Parallel()
			e := served(t, c.lang, c.files)
			refs := func(target string) string { return e.References(context.Background(), target, c.user, 0) }
			out := refs(c.before)
			if !strings.Contains(out, "checked by") {
				t.Skip("the server does not work here:\n" + out)
			}
			want(t, "before", out, ": 1 occurrences")
			time.Sleep(1100 * time.Millisecond) // files outside the index are checked once a second
			replaceIn(t, e, c.file, c.old, c.new)
			want(t, "after", refs(c.after), ": 1 occurrences")
			want(t, "after", refs(c.before), ": 0 occurrences")
		})
	}
}

// There is a limit on the calls that are checked. What is beyond must not be
// lost, and the answer must say so.
func TestCallersBeyondTheLimit(t *testing.T) {
	const types = "package m\n\ntype A struct{}\ntype B struct{}\n\nfunc (A) Size() int { return 1 }\nfunc (B) Size() int { return 2 }\n\nfunc id[T any](x T) T { return x }\n\n"
	for name, c := range map[string]struct{ each, last string }{
		"only the server knows them": {"func f%d(a A) { id(a).Size() }\n", "func last(a A) { id(a).Size(); id(a).Size() }\n"},
		"cut within a function":      {"func f%d(a A) { a.Size() }\n", "func last(a A, b B) { b.Size(); a.Size() }\n"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var b strings.Builder
			b.WriteString(types)
			for i := range 399 {
				fmt.Fprintf(&b, c.each, i)
			}
			e := served(t, "go", repo{"go.mod": "module ex.org/m\n\ngo 1.21\n", "a.go": b.String() + c.last})
			if !e.warm("go") {
				t.Skip("server does not start")
			}
			q := e.lookup(context.Background())
			n, msg := e.one("A.Size")
			if n == nil {
				t.Fatal(msg)
			}
			if got := e.callers(q, []*model.Node{n}, 1000); len(got) != 400 {
				t.Errorf("%d callers, want 400", len(got))
			}
			if by := e.callersBy(q, "go"); by != " (partly name-based)" {
				t.Errorf("found%s", by)
			}
		})
	}
}

// The waits for a server that is loading must not add up.
func TestCallGraphWaitsOnce(t *testing.T) {
	if _, err := exec.LookPath("sleep"); err != nil {
		t.Skip(err)
	}
	t.Setenv("ASTARTES_LSP_GO", "sleep 100") // never answers
	e := indexed(t, repo{
		"go.mod": "module ex.org/m\n\ngo 1.21\n",
		"a.go":   "package m\n\nfunc a() { b() }\nfunc b() { c() }\nfunc c() { d() }\nfunc d() { e() }\nfunc e() {}\n",
	})
	if e.servers == nil {
		useLSP(t, e)
	}
	began := time.Now()
	want(t, "graph", e.CallGraph(context.Background(), "c", "both", 3), "a.go#e", "a.go#a", "callers (name-based)")
	if d := time.Since(began); d > exploreWait+2*time.Second {
		t.Errorf("took %s", d)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	began = time.Now()
	e.CallGraph(ctx, "c", "both", 3)
	if d := time.Since(began); d > time.Second {
		t.Errorf("cancelled, but took %s", d)
	}
}

// A new process on an index that is up to date writes nothing to it. The
// file list must not be loaded for every question then.
func TestIndexedFilesAreLoadedOnce(t *testing.T) {
	root, db := t.TempDir(), filepath.Join(t.TempDir(), "x.db")
	if err := os.WriteFile(filepath.Join(root, "a.py"), []byte("def f(): pass\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, step := range []string{"new index", "existing index"} {
		ix, err := indexer.New(indexer.Options{Root: root, DBPath: db, Logger: log.New(io.Discard, "", 0)})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := ix.Sync(context.Background()); err != nil {
			t.Fatal(err)
		}
		e := New(ix)
		gen, files := e.indexedFiles(0)
		if len(files) != 1 {
			t.Errorf("%s: first %v, want one file", step, files)
		}
		if _, files = e.indexedFiles(gen); files != nil {
			t.Errorf("%s: loaded again: %v", step, files)
		}
		ix.Close()
	}
}
