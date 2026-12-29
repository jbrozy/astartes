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

func ptr(s string) *string { return &s }

type repo map[string]string

// refactor runs one refactoring on a temporary repository.
func refactor(t *testing.T, files repo, target string, o RefactorOptions) (string, func(string) string) {
	t.Helper()
	root := t.TempDir()
	for p, src := range files {
		p = filepath.Join(root, p)
		os.MkdirAll(filepath.Dir(p), 0o755)
		if err := os.WriteFile(p, []byte(src), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ix, err := indexer.New(indexer.Options{Root: root, DBPath: filepath.Join(t.TempDir(), "r.db"), Logger: log.New(io.Discard, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ix.Close() })
	if _, err := ix.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	e := New(ix)
	testLSP(t, e)
	out := e.Refactor(context.Background(), nil, target, o)
	return out, func(p string) string {
		b, err := os.ReadFile(filepath.Join(root, p))
		if err != nil {
			t.Fatal(err)
		}
		return string(b)
	}
}

// Every case marks what must change as «old|new»; everything else must stay.
func TestRefactorChangesExactlyTheTarget(t *testing.T) {
	for _, c := range []struct {
		name, target string
		o            RefactorOptions
		files        repo
	}{
		{"go function", "a/a.go#load", RefactorOptions{Rename: "fetch"}, repo{
			"go.mod": "module ex.org/m\n",
			"a/a.go": "package a\n\n// «load|fetch» reads x.\nfunc «load|fetch»(x int) int { return x }\n\ntype s struct{ load int }\n\nfunc (s) use(load int) int { return load }\n",
			"a/b.go": "package a\n\nfunc g(v s) int {\n\tf := «load|fetch»\n\tload := «load|fetch»(1)\n\treturn load + v.load + f(2)\n}\n",
			"b/b.go": "package b\n\nfunc load() {}\n\nfunc h() { load() }\n",
		}},
		{"go exported across packages", "a.Open", RefactorOptions{Rename: "Start"}, repo{
			"go.mod":      "module ex.org/m\n",
			"a/a.go":      "package a\n\nfunc «Open|Start»() {}\n",
			"b/b.go":      "package b\n\nimport (\n\t\"os\"\n\n\tx \"ex.org/m/a\"\n)\n\nfunc g() { x.«Open|Start»(); os.Open(\"\") }\n",
			"a/a_test.go": "package a_test\n\nimport \"ex.org/m/a\"\n\nfunc g() { a.«Open|Start»() }\n",
		}},
		{"go method by type", "T.size", RefactorOptions{Rename: "length"}, repo{
			"a.go": "package a\n\ntype T struct{ u U }\n\ntype U struct{}\n\nfunc (t T) «size|length»() int { return t.u.size() }\nfunc (U) size() int       { return 1 }\n\ntype W struct{ T }\n\nfunc g(t *T, u U, w W) int { return t.«size|length»() + u.size() + w.«size|length»() }\n",
		}},
		{"go swap arguments, nested calls", "mix", RefactorOptions{Args: ptr("$3, $1, $2"), Params: ptr("$3, $1, $2")}, repo{
			"a.go": "package a\n\nfunc mix(«a, b int, c string|c string, a int, b int») int { return a }\n\nfunc g() { mix(«mix(1, 2, \"a,b\"), 3, `)`|`)`, mix(\"a,b\", 1, 2), 3») }\n",
		}},
		{"python function", "app/util.py#find_it", RefactorOptions{Rename: "locate_it"}, repo{
			"app/__init__.py": "from .util import «find_it|locate_it» as «find_it|locate_it»\n__all__ = [\"«find_it|locate_it»\"]\n",
			"app/util.py":     "def «find_it|locate_it»(a, b=1):\n    return a\n\ndef other(find_it):\n    return find_it\n",
			"app/main.py":     "from . import util\nfrom .util import «find_it|locate_it»\nimport app\n\ndef run(x):\n    «find_it|locate_it»(1, b=2)\n    util.«find_it|locate_it»(2)\n    app.«find_it|locate_it»(3)\n    x.other(find_it=3)\n",
			"lib/z.py":        "from other import find_it\n\ndef g():\n    find_it()\n",
		}},
		{"python method with override", "Base.run", RefactorOptions{Rename: "start"}, repo{
			"m.py": "class Base:\n    def «run|start»(self): pass\n    alias = «run|start»\n\nclass Sub(Base):\n    def «run|start»(self):\n        super().«run|start»()\n        self.«run|start»()\n\nclass Else:\n    def run(self): pass\n\ndef g(b: Base, e: Else):\n    b.«run|start»()\n    e.run()\n    Base.«run|start»(b)\n",
		}},
		{"rust free function, not the method", "src/util.rs#trim", RefactorOptions{Rename: "strip"}, repo{
			"Cargo.toml":  "[package]\nname = \"my-lib\"\n",
			"src/lib.rs":  "mod util;\nmod b;\npub use crate::util::«trim|strip»;\n",
			"src/util.rs": "pub fn «trim|strip»(s: &str) -> &str { s }\npub struct P;\nimpl P { pub fn trim(&self) { «trim|strip»(\"\"); } }\n#[cfg(test)]\nmod tests {\n    use super::*;\n    fn t() { assert_eq!(«trim|strip»(\"a\"), \"a\"); }\n}\n",
			"src/b.rs":    "use crate::util::{«trim|strip», P};\nfn g(p: P, trim_: u8) { «trim|strip»(\"x\"); p.trim(); crate::«trim|strip»(\"\"); \" x\".trim(); let v = [\"\"].map(«trim|strip»); }\n",
			"tests/t.rs":  "use my_lib::«trim|strip»;\nfn t() { «trim|strip»(\"\"); my_lib::«trim|strip»(\"\"); }\n",
		}},
		{"rust trait method", "Shape::area", RefactorOptions{Rename: "surface"}, repo{
			"src/lib.rs": "trait Shape { fn «area|surface»(&self) -> f64; }\nstruct A; struct B; struct C;\nimpl Shape for A { fn «area|surface»(&self) -> f64 { 1.0 } }\nimpl Shape for B { fn «area|surface»(&self) -> f64 { A.«area|surface»() } }\nimpl C { fn area(&self) {} }\nfn g(a: A, c: C) { a.«area|surface»(); c.area(); }\n",
		}},
		{"c function in macros and dead code", "a.c#pad", RefactorOptions{Rename: "fill"}, repo{
			"a.h": "#define PAD(x) «pad|fill»((x), 1)\nint «pad|fill»(int a, int b);\nstruct s { int pad; };\n",
			"a.c": "#include \"a.h\"\nint «pad|fill»(int a, int b) { return a; }\nint g(struct s *p) {\n  int (*f)(int, int) = «pad|fill»;\n  p->pad = 1;\n  struct s q = { .pad = 2 };\n  return «pad|fill»(PAD(1), p->pad);\n}\n#if 0\nint z(void) { return «pad|fill»(3, 4); }\n#endif\n",
			"b.c": "static int pad(int a) { return a; }\nint h(void) { return pad(1); }\n",
		}},
		{"c swap parameters", "pad", RefactorOptions{Params: ptr("$2, $1"), Args: ptr("$2, $1")}, repo{
			"a.h": "#define PAD(x) pad(«(x), 1|1, (x)»)\nint pad(«int a, char *b|char *b, int a»);\n",
			"a.c": "int pad(«int a, char *b|char *b, int a») { return a; }\nint g(void) { return pad(«pad(1, 2),\n    f(3, 4)|f(3, 4),\n    pad(2, 1)»); }\n",
		}},
		{"cpp method, implicit this, declaration defaults", "n::A::put", RefactorOptions{Rename: "store", Params: ptr("$*, bool sync = false"), Args: ptr("$*, true")}, repo{
			"a.h":   "namespace n {\nstruct A {\n  virtual void «put(int k)|store(int k, bool sync = false)»;\n  void all() { «put(1)|store(1, true)»; this->«put(2)|store(2, true)»; }\n};\nstruct B : public A { void «put(int k)|store(int k, bool sync = false)» override; };\nstruct C { void put(int k); };\n}\n",
			"a.cpp": "#include \"a.h\"\nnamespace n {\nvoid A::«put(int k)|store(int k, bool sync)» {}\nvoid B::«put(int k)|store(int k, bool sync)» { A::«put(k)|store(k, true)»; }\nvoid C::put(int k) {}\nvoid g(A* a, C& c, B b) { a->«put(1)|store(1, true)»; c.put(2); b.«put(3)|store(3, true)»; }\n}\n",
		}},
		{"cpp type", "Slot", RefactorOptions{Rename: "Cell"}, repo{
			"a.h":   "class «Slot|Cell» {\n public:\n  «Slot|Cell»();\n  ~«Slot|Cell»();\n  static int n();\n};\n",
			"a.cpp": "#include \"a.h\"\n«Slot|Cell»::«Slot|Cell»() {}\n«Slot|Cell»::~«Slot|Cell»() {}\nint g() { «Slot|Cell» s; «Slot|Cell»* p = new «Slot|Cell»(); return «Slot|Cell»::n(); }\n",
		}},
		{"cpp test fixture", "DBTest::FilesPerLevel", RefactorOptions{Rename: "Spread"}, repo{
			"t.cc": "namespace n {\n\nclass DBTest {\n public:\n  int «FilesPerLevel|Spread»() { return 1; }\n};\n\nTEST_F(DBTest, Levels) {\n  ASSERT_EQ(1, «FilesPerLevel|Spread»());\n}\n\nTEST_F(Other, Levels) { FilesPerLevel(); }\n\n}\n",
		}},
		{"cpp nested struct of two classes", "Builder::Rep", RefactorOptions{Rename: "State"}, repo{
			"b.h":  "namespace n {\nclass Builder {\n  struct «Rep|State»;\n  «Rep|State»* rep_;\n};\nclass Table {\n  struct Rep;\n  Rep* rep_;\n  Table(Rep* r);\n};\n}\n",
			"b.cc": "#include \"b.h\"\nnamespace n {\nstruct Builder::«Rep|State» {\n  «Rep|State»(int a) : x(a) {}\n  ~«Rep|State»() {}\n  int x;\n};\nvoid Builder::run() { «Rep|State»* r = new Builder::«Rep|State»(1); }\n}\n",
			"t.cc": "#include \"b.h\"\nnamespace n {\nstruct Table::Rep {\n  Rep() {}\n  ~Rep() {}\n};\nTable::Table(Rep* r) : rep_(new Table::Rep) {}\n}\n",
		}},
		{"rust module passed on by a facade crate", "Reader", RefactorOptions{Rename: "Source"}, repo{
			"crates/cli/Cargo.toml":    "[package]\nname = \"my-cli\"\n",
			"crates/cli/src/lib.rs":    "pub struct «Reader|Source»;\n",
			"crates/facade/Cargo.toml": "[package]\nname = \"facade\"\n",
			"crates/facade/src/lib.rs": "pub extern crate my_cli as cli;\npub use my_cli as other;\n",
			"crates/app/Cargo.toml":    "[package]\nname = \"app\"\n",
			"crates/app/src/main.rs":   "use facade::other::«Reader|Source»;\nfn f() { facade::cli::«Reader|Source»::new(); serde::Reader::new(); }\n",
		}},
		{"go field of a foreign type", "Ctx.MultipartForm", RefactorOptions{Rename: "Form"}, repo{
			"a.go": "package a\n\nimport \"net/http\"\n\ntype Ctx struct{}\n\nfunc (c *Ctx) «MultipartForm|Form»() int { return 1 }\n\ntype req http.Request\n\nfunc (r *req) use(c *Ctx) int {\n\t_ = r.MultipartForm\n\treturn c.«MultipartForm|Form»()\n}\n",
		}},
		{"cpp export and thread annotations", "Status::text", RefactorOptions{Rename: "message"}, repo{
			"a.h":   "class DB_EXPORT Status {\n public:\n  std::string «text|message»() const LOCKS_EXCLUDED(mu_);\n private:\n  int n GUARDED_BY(mu_);\n};\nclass DB_EXPORT Slice { public: std::string text() const; };\nDB_EXPORT Status Open(const Slice& s);\n",
			"a.cpp": "#include \"a.h\"\nstd::string Status::«text|message»() const { return \"\"; }\nstd::string g(Slice s, Status* t) { s.text(); return Open(s).«text|message»() + t->«text|message»(); }\n",
		}},
		{"go append to calls on several lines", "add", RefactorOptions{Params: ptr("$*, strict bool"), Args: ptr("$*, false")}, repo{
			"a.go": "package a\n\nfunc add(xs []int, n int«|, strict bool») {}\n\nfunc g() {\n\tadd(nil, 1«|, false»)\n\tadd(\n\t\t[]int{1, 2},\n\t\t2,«|\n\t\tfalse,»\n\t)\n}\n",
		}},
		{"go interface with all implementations", "A.size", RefactorOptions{Rename: "length", Uncertain: "change"}, repo{
			"a.go": "package a\n\ntype S interface {\n\t«size|length»() int\n\tid() int\n}\n\ntype A struct{}\n\nfunc (A) «size|length»() int { return 1 }\nfunc (A) id() «int  |int    » { return 1 }\n\ntype B struct{}\n\nfunc (B) «size|length»() int { return 1 }\nfunc (B) id() «int  |int    » { return 1 }\n\ntype C struct{}\n\nfunc (C) size() int { return 1 }\n\nfunc g(s S, b B, c C) int { return s.«size|length»() + b.«size|length»() + c.size() }\n",
		}},
		{"rust modules without src, macros", "core/flags/cfg.rs#args", RefactorOptions{Rename: "argv"}, repo{
			"core/main.rs":      "mod flags;\nfn main() { let args = flags::cfg::«args|argv»(); let b = args; }\n",
			"core/flags/mod.rs": "pub mod cfg;\nuse cfg::«args|argv» as list;\nfn f() { list(); println!(\"{}\", crate::flags::cfg::«args|argv»()); }\n",
			"core/flags/cfg.rs": "pub fn «args|argv»() {}\n#[test]\nfn t() { super::cfg::«args|argv»(); vec![«args|argv»()]; std::env::args(); }\n",
		}},
		{"python add keyword", "f", RefactorOptions{Params: ptr("$*, deep=False"), Args: ptr("$*, deep=True")}, repo{
			"m.py": "class Kit:\n    def f(self«|, deep=False»): pass\n    def g(self):\n        self.f(«|deep=True»)\n        Kit.f(self«|, deep=True»)\n",
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			before, after := repo{}, repo{}
			for p, src := range c.files {
				before[p], after[p] = split(src)
			}
			out, read := refactor(t, before, c.target, c.o)
			for p := range c.files {
				if got := read(p); got != after[p] {
					t.Errorf("%s:\n--- got\n%s--- want\n%s--- answer\n%s", p, got, after[p], out)
				}
			}
			if !strings.Contains(out, "changed ") || strings.Contains(out, "problems (") {
				t.Errorf("answer:\n%s", out)
			}
		})
	}
}

// split resolves «old|new» marks to the text before and after.
func split(s string) (before, after string) {
	for {
		i := strings.Index(s, "«")
		if i < 0 {
			return before + s, after + s
		}
		j := strings.Index(s, "»")
		old, neu, _ := strings.Cut(s[i+len("«"):j], "|")
		before, after = before+s[:i]+old, after+s[:i]+neu
		s = s[j+len("»"):]
	}
}

// Nothing may be written while a site is uncertain or the change is refused.
func TestRefactorRefuses(t *testing.T) {
	const twoTypes = "package a\n\ntype A struct{}\ntype B struct{}\n\nfunc (A) size() int { return 1 }\nfunc (B) size() int { return 1 }\n\nfunc g(x any) {\n\ty := pick()\n\ty.size()\n\tA{}.size()\n}\n"
	for _, c := range []struct {
		name, target string
		o            RefactorOptions
		files        repo
		want         []string
	}{
		{"unknown receiver", "A.size", RefactorOptions{Rename: "length"}, repo{"a.go": twoTypes}, []string{"nothing changed: 1 uncertain", "a.go:11: y.size() — type of y unknown; could be B.size"}},
		{"ambiguous target", "size", RefactorOptions{Rename: "length"}, repo{"a.go": twoTypes}, []string{"several unrelated symbols", "a.go#A.size", "a.go#B.size"}},
		{"name taken", "f", RefactorOptions{Rename: "g"}, repo{"a.go": "package a\n\nfunc f() {}\nfunc g() {}\n"}, []string{"g already exists in the same scope: a.go#g"}},
		{"builtin would be captured", "f", RefactorOptions{Rename: "min"}, repo{"a.go": "package a\n\nfunc f() {}\nfunc g() int { return min(1, 2) }\n"}, []string{"min already exists in the same scope: a.go:4"}},
		{"new name is a local variable", "f", RefactorOptions{Rename: "x"}, repo{"a.go": "package a\n\nfunc f() {}\nfunc g(x int) { f() }\n"}, []string{"a.go:4", "x is a local name here"}},
		{"keyword", "f", RefactorOptions{Rename: "func"}, repo{"a.go": "package a\n\nfunc f() {}\n"}, []string{"not a valid name"}},
		{"interface", "A.size", RefactorOptions{Rename: "length"}, repo{"a.go": "package a\n\ntype S interface{ size() int }\n\ntype A struct{}\n\nfunc (A) size() int { return 1 }\nfunc g(s S) int    { return s.size() }\n"}, []string{"interface S requires this method", "(2 sites)", "a.go:8: func g(s S) int"}},
		{"foreign trait", "A::fmt", RefactorOptions{Rename: "show"}, repo{"src/lib.rs": "struct A;\nimpl std::fmt::Display for A { fn fmt(&self) {} }\n"}, []string{"outside this repository"}},
		{"splat", "f", RefactorOptions{Args: ptr("$2, $1")}, repo{"m.py": "def f(a, b): pass\ndef g(*x):\n    f(*x)\n    f(1, 2)\n"}, []string{"m.py:3", "unpacked"}},
		{"too few arguments", "f", RefactorOptions{Args: ptr("$2, $1")}, repo{"m.py": "def f(a, b=1): pass\ndef g():\n    f(1)\n"}, []string{"passes only 1"}},
		{"rust test", "tests::t", RefactorOptions{Params: ptr("x: i32")}, repo{"src/lib.rs": "mod tests {\n    #[test]\n    fn t() {}\n}\n"}, []string{"the test runner calls it"}},
		{"go test", "TestX", RefactorOptions{Params: ptr("$*, x int")}, repo{"a_test.go": "package a\n\nfunc TestX(t *testing.T) {}\n"}, []string{"the test runner calls it"}},
		{"entry point", "main", RefactorOptions{Rename: "run"}, repo{"a.go": "package main\n\nfunc main() {}\n"}, []string{"entry point"}},
		{"after variadic", "f", RefactorOptions{Params: ptr("$*, b int")}, repo{"a.go": "package a\n\nfunc f(a ...int) {}\n"}, []string{"must stay last"}},
		{"default before required", "f", RefactorOptions{Params: ptr("$2, $1")}, repo{"m.py": "def f(a, b=1): pass\n"}, []string{`"a" would follow "b=1"`}},
		{"local class", "A::put", RefactorOptions{Rename: "store"}, repo{"a.cpp": "struct A { virtual void put(); };\nvoid g() {\n  struct B : A {\n    void put() override {}\n  };\n}\n"}, []string{"a.cpp:4", "local class"}},
		{"argument of a pasting macro", "read_eof", RefactorOptions{Rename: "read_end"}, repo{"t.c": "#define TEST_IMPL(name) int run_test_##name(void)\nstatic void read_eof(int a) {}\nTEST_IMPL(read_eof) {\n  read_eof(0);\n  return 0;\n}\n"}, []string{"t.c:3", "TEST_IMPL builds another name"}},
		{"method named like a macro", "G::prefix", RefactorOptions{Rename: "head"}, repo{"src/lib.rs": "struct G;\nimpl G { fn prefix(&self) {} }\nmacro_rules! call { ($f:ident) => { G.$f() } }\nmacro_rules! prefix {\n    () => { call!(prefix) }\n}\n"}, []string{"src/lib.rs:5", "passed to a macro"}},
		{"token pasting", "ERR_IO", RefactorOptions{Rename: "ERR_DISK"}, repo{"a.h": "#define ERR_IO 1\n#define E(x) ERR_ ## x\n", "a.c": "#include \"a.h\"\nint g(void) { return E(IO); }\n"}, []string{"## may build this name"}},
		{"rebound name", "m.py#g.C", RefactorOptions{Rename: "D"}, repo{"m.py": "def g():\n    class C: pass\n    C()\n    C = 3\n"}, []string{"m.py:4: C = 3", "m.py:3"}},
		{"preview", "f", RefactorOptions{Rename: "h", DryRun: true}, repo{"a.go": "package a\n\nfunc f() {}\nfunc g() { f() }\n"}, []string{"preview, nothing changed. certain: 2 sites in 1 files", "a.go: 3, 4"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			out, read := refactor(t, c.files, c.target, c.o)
			for _, w := range c.want {
				if !strings.Contains(out, w) {
					t.Errorf("missing %q in:\n%s", w, out)
				}
			}
			for p, src := range c.files {
				if read(p) != src {
					t.Errorf("%s was changed:\n%s", p, read(p))
				}
			}
		})
	}
	// the caller's decision is followed
	for choice, want := range map[string]string{"skip": "y.size()", "change": "y.length()", "a.go:11": "y.length()", "a.go:99": "y.size()"} {
		_, read := refactor(t, repo{"a.go": twoTypes}, "A.size", RefactorOptions{Rename: "length", Uncertain: choice})
		if got := read("a.go"); !strings.Contains(got, want) || !strings.Contains(got, "A{}.length()") || !strings.Contains(got, "(B) size()") {
			t.Errorf("uncertain=%s:\n%s", choice, got)
		}
	}
}
