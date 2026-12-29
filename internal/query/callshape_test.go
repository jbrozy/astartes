package query

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestCallersFindEveryCallShape(t *testing.T) {
	const loops = `package a

type Cand struct{}

func (Cand) Name() string { return "" }

type Call struct{}

func (Call) Name() string { return "" }

func reused(cands []Cand, calls []Call) {
	for _, c := range cands {
		_ = c
	}
	for _, c := range calls {
		c.Name()
	}
}

func shadowed(c Cand, calls []Call) {
	for _, c := range calls {
		_ = c
	}
	c.Name()
}

func redeclared(cands []Cand, m map[string]Call) {
	for k, c := range cands {
		c := m[k]
		c.Name()
	}
}
`
	mod := func(files repo) repo { files["go.mod"] = "module ex.org/m\n"; return files }
	for name, c := range map[string]struct {
		files      repo
		target     string
		want, deny []string
	}{
		"second loop":      {mod(repo{"a.go": loops}), "Call.Name", []string{"a.go#reused"}, []string{"a.go#shadowed"}},
		"variable shadows": {mod(repo{"a.go": loops}), "Cand.Name", []string{"a.go#shadowed"}, []string{"a.go#reused"}},
		"package not named like its directory": {mod(repo{
			"my-lib/h.go": "package mylib\n\nfunc Helper() {}\n",
			"app/a.go":    "package app\n\nimport \"ex.org/m/my-lib\"\n\nfunc Use() { mylib.Helper() }\n",
			"app/b.go":    "package app\n\nfunc Other(x interface{ Helper() }) { x.Helper() }\n",
		}), "my-lib/h.go#Helper", []string{"app/a.go#Use"}, []string{"#Other"}},
		"receiver is no package": {mod(repo{
			"lib/h.go": "package lib\n\nfunc Helper() {}\n",
			"app/a.go": "package app\n\nimport \"ex.org/m/lib\"\n\nfunc Use() { lib.Helper() }\n\nfunc Other(x interface{ Helper() }) { x.Helper() }\n",
		}), "lib/h.go#Helper", []string{"app/a.go#Use"}, []string{"#Other"}},
		"dot import": {mod(repo{
			"util/h.go": "package util\n\nfunc Helper() {}\n",
			"app/a.go":  "package app\n\nimport . \"ex.org/m/util\"\n\nfunc Use() { Helper() }\n",
			"b/b.go":    "package b\n\nimport \"ex.org/m/util\"\n\nfunc Helper() { util.Helper() }\n\nfunc Own() { Helper() }\n",
		}), "util/h.go#Helper", []string{"app/a.go#Use", "b/b.go#Helper"}, []string{"#Own"}},
		"class not in the index": {repo{
			"x.cc": "#include \"gen.h\"\nint Foo::bar(int a) { return a; }\nint use(Foo* f) { return f->bar(1); }\nint use2(Foo* f) { return f->bar(1, 2); }\n",
		}, "Foo::bar", []string{"x.cc#use ", "x.cc#use2 "}, nil},
		"namespace function is no member": {repo{
			"x.h":  "namespace ns { int bar(int a); }\n",
			"x.cc": "#include \"x.h\"\nint ns::bar(int a) { return a; }\nint use() { return ns::bar(1); }\nint other() { return x.bar(1); }\n",
		}, "x.cc#ns::bar", []string{"x.cc#use "}, []string{"#other"}},
		"file with very many calls": {repo{
			"a.c": "int target(int a) { return a; }\nint noise(int a) { return a; }\nvoid filler(void) {\n" + strings.Repeat("  noise(1);\n", 50001) + "}\nint late(void) { return target(1); }\n",
		}, "target", []string{"a.c#late"}, nil},
	} {
		out := indexed(t, c.files).CallGraph(context.Background(), c.target, "callers", 1)
		want(t, name, out, c.want...)
		deny(t, name, out, c.deny...)
	}
}

// Two calls of the same name in one line are judged separately.
func TestArityJudgesEachCallInALine(t *testing.T) {
	const classes = "class Box:\n    def fetch(self, a, b): pass\n\nclass Other:\n    def fetch(self, a): pass\n\n"
	for src, n := range map[string]int{
		"def f(o: Other, b: Box):\n    return o.fetch(1), b.fetch(1)\n":    1,
		"def f(o: Other, b: Box):\n    return b.fetch(1), o.fetch(1)\n":    1,
		"def f(o: Other, b: Box):\n    return o.fetch(1), b.fetch(1, 2)\n": 0,
	} {
		got, open, err := indexed(t, repo{"a.py": classes + src}).arity(context.Background(), "")
		if len(got) != n || open != 0 || err != nil {
			t.Errorf("%s: %d reports, %d open, err %v; want %d reports:\n%s", src, len(got), open, err, n, strings.Join(got, "\n"))
		}
	}
}

func TestArityWithUnreadableFile(t *testing.T) {
	e := indexed(t, repo{
		"a.py": "class A:\n    def fetch_item(self, a, b): pass\n\ndef f(a: A):\n    a.fetch_item(1)\n",
		"z.py": "def g(a):\n    a.fetch_item(1)\n",
	})
	if err := os.Remove(filepath.Join(e.ix.Root(), "z.py")); err != nil {
		t.Fatal(err)
	}
	got, open, err := e.arity(context.Background(), "")
	if len(got) != 0 || open != 2 || err != nil {
		t.Errorf("%d reports, %d open, err %v; want both calls open:\n%s", len(got), open, err, strings.Join(got, "\n"))
	}
}

func TestCancelledChecks(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	e := indexed(t, repo{"a.py": "def f(a, b): pass\n\nf(1)\n"})
	for _, check := range []string{"arity", "summary"} {
		want(t, check, e.Analyze(ctx, check, "", 0), "error: context canceled")
	}
}

func TestArityOfClassNotInTheIndex(t *testing.T) {
	e := indexed(t, repo{"x.cc": "#include \"gen.h\"\nint Foo::bar(int a) { return a; }\nint use(Foo* f) { return f->bar(1) + f->bar(1, 2); }\n"})
	got, _, err := e.arity(context.Background(), "")
	if err != nil || len(got) != 1 {
		t.Fatalf("err %v, reports %q", err, got)
	}
	want(t, "arity", got[0], "bar(2 args) expects 1")
}

// Which class comes first in the file must not matter.
func TestVerifyEveryCandidate(t *testing.T) {
	const a, b = "class A:\n    def send(self, msg): pass\n\n", "class B:\n    def send(self, x, y, z): pass\n\n"
	for name, src := range map[string]string{"changed first": a + b, "changed last": b + a} {
		e := indexed(t, repo{"a.py": src + "def run(client, m):\n    client.send(m)\n"})
		ctx, sess := context.Background(), NewSession()
		e.Verify(ctx, sess, "")
		replaceIn(t, e, "a.py", "self, msg", "self, msg, timeout")
		out := e.Verify(ctx, sess, "")
		want(t, name, out, "possible problems (1)", "send(1 args)")
		deny(t, name, out, "problems: none")
	}
}
