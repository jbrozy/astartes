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

// indexed returns an engine over a temporary repository.
func indexed(t *testing.T, files repo) *Engine {
	t.Helper()
	root := t.TempDir()
	for p, src := range files {
		p = filepath.Join(root, p)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return open(t, root)
}

func open(t *testing.T, root string) *Engine {
	t.Helper()
	ix, err := indexer.New(indexer.Options{Root: root, DBPath: filepath.Join(t.TempDir(), "x.db"), Logger: log.New(io.Discard, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ix.Close() })
	if _, err := ix.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	e := New(ix)
	testLSP(t, e)
	return e
}

var goNews = repo{
	"go.mod": "module ex.org/m\n",
	"a/a.go": "package a\n\ntype A struct{}\n\nfunc New() *A { return nil }\n\nfunc (*A) Size() int { return 0 }\n\nfunc inA() { New() }\n",
	"b/b.go": "package b\n\nimport (\n\t\"errors\"\n\n\t\"ex.org/m/a\"\n)\n\ntype B struct{}\n\nfunc New() *B { a.New(); errors.New(\"\"); return nil }\n\nfunc (*B) Size() int { return 1 }\n\nfunc inB() { New() }\n\nfunc sum(as []*a.A, bs ...*B, v any) {\n\tfor _, x := range as {\n\t\tx.Size()\n\t}\n\tfor _, y := range bs {\n\t\ty.Size()\n\t}\n\tv.(interface{ Size() int }).Size()\n}\n",
}

func TestReferencesOfOneSymbol(t *testing.T) {
	e := indexed(t, goNews)
	ctx := context.Background()
	for _, target := range []string{"a.New", "a/a.go#New"} {
		out := e.References(ctx, target, "", 0)
		want(t, target, out, "a/a.go#New: 3 occurrences in 2 files", "  9 (def inA)", "  11 (def New)", `3 uses of "New" for something else left out`)
		deny(t, target, out, "inB", "uncertain")
	}
	want(t, "prefix", e.References(ctx, "a.New", "b/", 0), "1 occurrences in 1 files")
	out := e.References(ctx, "New", "", 0)
	want(t, "plain name", out, `"New": 6 occurrences in 2 files`, "2 unrelated symbols", "a/a.go#New, b/b.go#New")

	// element types of ranges, and an unknown receiver listed apart
	out = e.References(ctx, "A.Size", "", 0)
	want(t, "method", out, "a/a.go#A.Size: 2 occurrences", "): x.Size()", "uncertain:")
	deny(t, "method", out, "y.Size()")

	want(t, "unknown qualifier", e.References(ctx, "nope.New", "", 0), `no symbol matches "nope.New"`, `"New": 6 occurrences`)
	want(t, "file", e.References(ctx, "a/a.go", "", 0), "is a file")
	deny(t, "unique name", e.References(ctx, "inA", "", 0), "unrelated")
}

func TestReferencesInModules(t *testing.T) {
	e := indexed(t, repo{
		"app/util.py": "def load():\n    pass\n",
		"app/main.py": "from . import util\nfrom .util import load\n\nload()\nutil.load()\n",
		"other.py":    "def load():\n    pass\n\nload()\n",
	})
	out := e.References(context.Background(), "util.load", "", 0)
	want(t, "python module", out, "app/util.py#load: 4 occurrences in 2 files", "2 uses of")
	deny(t, "python module", out, "other.py")
}

func TestCallersStayInThePackage(t *testing.T) {
	e := indexed(t, goNews)
	out := e.CallGraph(context.Background(), "a/a.go#New", "callers", 1)
	want(t, "callers", out, "a/a.go#inA", "b/b.go#New")
	deny(t, "callers", out, "b/b.go#inB")
}

// Calls that only share a name with a repository symbol are not errors.
func TestArityReportsOnlyRealTargets(t *testing.T) {
	for name, c := range map[string]struct {
		files repo
		want  []string
	}{
		"go": {repo{
			"a.go": "package a\n\ntype P struct{}\n\nfunc (P) Scan(a, b int) {}\nfunc (P) text(a int) {}\n\ntype edit struct{ text func() string }\n\nfunc f(es []edit, sc interface{ Scan(...any) error }, p P) {\n\tfor _, e := range es {\n\t\te.text()\n\t}\n\tsc.Scan(1)\n\tp.Scan(1)\n}\n",
		}, []string{"a.go:15 Scan(1 args) expects 2"}},
		"rust": {repo{
			"src/lib.rs": "fn starts_with(a: &[u8], b: &[u8]) -> bool { true }\nfn repeat<F: FnMut() -> i32>(f: F) {}\nfn g(s: &str) {\n    s.starts_with(\"x\");\n    repeat(|| 1);\n    starts_with(b\"x\");\n    repeat();\n}\n",
		}, []string{"src/lib.rs:6 starts_with(1 args) expects 2", "src/lib.rs:7 repeat(0 args) expects 1"}},
		"cpp default in the header": {repo{
			"t.h":  "class T {\n public:\n  int Get(int a, int* b = nullptr);\n};\n",
			"t.cc": "#include \"t.h\"\nint T::Get(int a, int* b) { return a; }\nint f(T* t) { return t->Get(1) + t->Get(1, nullptr, 3); }\n",
		}, []string{"t.cc:3 Get(3 args)"}},
		"c static in another file": {repo{
			"a.c": "static int find_path(int a) { return a; }\nint x(void) { return find_path(1, 2); }\n",
			"b.c": "int y(void) { return find_path(1, 2, 3); }\n",
		}, []string{"a.c:2 find_path(2 args) expects 1"}},
		"python class call": {repo{
			"core.py": "class Group:\n    def get_command(self, ctx, name): pass\n",
			"m.py":    "import core\n\ndef f(ctx):\n    core.Group.get_command(None, ctx, 1)\n    core.Group.get_command(ctx, 1)\n",
		}, []string{"m.py:5 get_command(2 args) expects 3"}},
	} {
		got, _, _ := indexed(t, c.files).arity(context.Background(), "")
		if len(got) != len(c.want) {
			t.Errorf("%s: got %d reports, want %d:\n%s", name, len(got), len(c.want), strings.Join(got, "\n"))
		}
		want(t, name, strings.Join(got, "\n"), c.want...)
	}
}

// This repository compiles, so every report about it is a false alarm.
func TestArityOnThisRepository(t *testing.T) {
	root, _ := filepath.Abs(filepath.Join("..", ".."))
	e := open(t, root)
	for _, dir := range []string{"internal/", "cmd/"} {
		if got, _, _ := e.arity(context.Background(), dir); len(got) > 0 {
			t.Errorf("false alarms:\n%s", strings.Join(got, "\n"))
		}
	}
}

// An argument list that cannot be mapped stays an open decision, also where
// the receiver is unknown and only the distinctive name identifies the target.
func TestRefactorUnknownReceiverWithSplat(t *testing.T) {
	src := "class A:\n    def send_all_now(self, a, b): pass\n\ndef f(x, xs):\n    x.send_all_now(*xs)\n"
	out, read := refactor(t, repo{"m.py": src}, "A.send_all_now", RefactorOptions{Args: ptr("$2, $1"), Params: ptr("$2, $1")})
	want(t, "splat", out, "m.py:5")
	if read("m.py") != src {
		t.Errorf("changed on a guess:\n%s", read("m.py"))
	}
}

// An interface may be named like its only method, and like a result type.
func TestInterfaceNamedLikeItsMethod(t *testing.T) {
	src := "package a\n\ntype Render interface {\n\tRender(x int) error\n}\n\ntype S struct{}\n\nfunc (S) Render(x int) error { return nil }\n\ntype H struct{}\n\nfunc (H) Make() Render { return S{} }\n\nfunc f(r Render) { r.Render(1) }\n"
	files := repo{"a.go": src}
	out := indexed(t, files).References(context.Background(), "S.Render", "", 0)
	want(t, "references", out, "a.go#S.Render: 1 occurrences", "uncertain: 2", "a.go:4 ", "a.go:15 ", "interface Render requires this method")
	deny(t, "references", out, "a.go:13 ")

	msg, read := refactor(t, files, "S.Render", RefactorOptions{Rename: "Draw"})
	want(t, "refactor", msg, "interface Render requires this method")
	if read("a.go") != src {
		t.Errorf("changed although the interface requires the method:\n%s", read("a.go"))
	}
	msg, read = refactor(t, files, "a.go#Render", RefactorOptions{Rename: "Renderer"})
	if got := read("a.go"); !strings.Contains(got, "type Renderer interface {\n\tRender(x") || !strings.Contains(got, "Make() Renderer {") || !strings.Contains(got, "f(r Renderer) { r.Render(1)") {
		t.Errorf("%s\n%s", msg, got)
	}
}

// An id with the wrong path must not lead to a symbol of another file.
func TestPathOfAnIDCounts(t *testing.T) {
	e := indexed(t, repo{
		"go.mod": "module ex.org/m\n",
		"a.go":   "package m\n\ntype A struct{}\n\nfunc (A) Size() int { return 1 }\n",
		"b.go":   "package m\n\ntype B struct{}\n\nfunc (B) Len() int { return 1 }\n",
	})
	ctx := context.Background()
	want(t, "references", e.References(ctx, "b.go#A.Size", "", 0), "no symbol matches")
	out := e.Refactor(ctx, nil, "b.go#A.Size", RefactorOptions{Rename: "Count"})
	want(t, "refactor", out, "no node matches", "a.go#A.Size")
	if src, _ := os.ReadFile(filepath.Join(e.ix.Root(), "a.go")); !strings.Contains(string(src), "Size()") {
		t.Errorf("file changed:\n%s", src)
	}
	want(t, "other qualifier", e.References(ctx, "b.go#Len", "", 0), "b.go#B.Len: 1 occurrences")
}
