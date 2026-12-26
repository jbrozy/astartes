package parser

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func dump(t *testing.T, rel string) *Result {
	t.Helper()
	src, err := os.ReadFile(filepath.Join("..", "..", "testdata", "sample", rel))
	if err != nil {
		t.Fatal(err)
	}
	lang, _ := DetectLang(rel, true)
	p := New()
	defer p.Close()
	r, err := p.Parse(context.Background(), lang, rel, src)
	if err != nil {
		t.Fatal(err)
	}
	if os.Getenv("DUMP") != "" {
		fmt.Printf("== %s doc=%q imports=%v patterns=%v\n", rel, r.File.Doc, r.File.Imports, r.File.Patterns)
		for _, n := range r.Symbols {
			fmt.Printf("  %-11s %-32s L%d-%d parent=%s\n     sig=%s\n     doc=%q mods=%v attrs=%v bases=%v calls=%v cx=%d\n",
				n.Kind, n.QualName, n.StartLine, n.EndLine, n.ParentID, n.Signature, n.Doc, n.Modifiers, n.Attrs, n.Bases, n.Calls, n.Complex)
		}
	}
	return r
}

func names(r *Result) string {
	var s []string
	for _, n := range r.Symbols {
		s = append(s, string(n.Kind)+":"+n.QualName)
	}
	return strings.Join(s, " ")
}

func expect(t *testing.T, r *Result, want ...string) {
	t.Helper()
	got := " " + names(r) + " "
	for _, w := range want {
		if !strings.Contains(got, " "+w+" ") {
			t.Errorf("missing %s in %s", w, got)
		}
	}
}

func TestC(t *testing.T) {
	expect(t, dump(t, "csrc/buffer.h"), "struct:buffer_t", "typedef:flush_fn", "macro:BUF_MAX", "declaration:buffer_create")
	expect(t, dump(t, "csrc/buffer.c"), "function:buffer_create", "function:grow", "function:main")
}

func TestCPP(t *testing.T) {
	expect(t, dump(t, "cppsrc/shapes.hpp"), "namespace:geo", "class:geo::Shape", "declaration:geo::Shape::area", "method:geo::Circle::area", "class:geo::Registry", "method:geo::Registry::instance")
	expect(t, dump(t, "cppsrc/shapes.cpp"), "method:geo::Circle::accept", "function:geo::make_shape")
}

func TestRust(t *testing.T) {
	expect(t, dump(t, "rustsrc/lib.rs"), "enum:StoreError", "trait:Backend", "impl:impl Backend for MemBackend", "method:MemBackend::put", "method:StoreBuilder::new", "function:tests::put_get")
}

func TestPython(t *testing.T) {
	expect(t, dump(t, "pysrc/events.py"), "class:Event", "class:Handler", "method:Handler.handle", "method:EventBus.publish", "function:main")
}

func TestGo(t *testing.T) {
	src := []byte("// Package x does things.\npackage x\n\nimport \"fmt\"\n\n// T is a type.\ntype T struct{ fmt.Stringer; n int }\n\n// Run runs.\nfunc (t *T) Run() error { if t.n > 0 { fmt.Println(t.n) }; return nil }\n")
	p := New()
	defer p.Close()
	r, err := p.Parse(context.Background(), LangGo, "x/x.go", src)
	if err != nil {
		t.Fatal(err)
	}
	expect(t, r, "struct:T", "method:T.Run")
	if r.File.Doc != "Package x does things." {
		t.Errorf("doc %q", r.File.Doc)
	}
}

func TestCallInference(t *testing.T) {
	r := dump(t, "rustsrc/lib.rs")
	calls := map[string][]string{}
	for _, n := range r.Symbols {
		calls[n.QualName] = n.Calls
	}
	if os.Getenv("DUMP") != "" {
		for _, s := range r.Sites {
			fmt.Printf("site %s L%d %s args=%d recv=%v\n", s.Src, s.Line, s.Call, s.NArgs, s.Recv)
		}
	}
	want := func(fn, call string) {
		t.Helper()
		for _, c := range calls[fn] {
			if c == call {
				return
			}
		}
		t.Errorf("%s: missing call %q in %v", fn, call, calls[fn])
	}
	want("Store::set", "@field(Store,inner)::put")
	want("StoreBuilder::build", "Arc::new")
	want("tests::put_get", "@ret(@ret(StoreBuilder::new)::limit)::build")
	p := dump(t, "pysrc/events.py")
	pc := map[string][]string{}
	for _, n := range p.Symbols {
		pc[n.QualName] = n.Calls
	}
	if got := strings.Join(pc["main"], " "); !strings.Contains(got, "EventBus.publish") {
		t.Errorf("python main calls: %s", got)
	}
}

func TestGoClosureInference(t *testing.T) {
	src := `package p

import "io/fs"

type T struct{}

func (T) Name() string { return "" }

func f(d T) {
	walk(func(d fs.DirEntry) { d.Name() })
	func() { d.Name() }()
	func() {
		x := T{}
		func(y T) { x.Name(); y.Name() }(x)
	}()
}
`
	p := New()
	defer p.Close()
	r, err := p.Parse(context.Background(), LangGo, "p/p.go", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, s := range r.Sites {
		if strings.HasSuffix(s.Call, "Name") {
			got = append(got, s.Call)
		}
	}
	if g := strings.Join(got, " "); g != "fs.DirEntry.Name T.Name T.Name T.Name" {
		t.Errorf("closure calls: %s", g)
	}
}
