package query

import (
	"context"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"

	"github.com/astartes/astartes/internal/indexer"
	"github.com/astartes/astartes/internal/model"
	"github.com/astartes/astartes/internal/parser"
	"github.com/astartes/astartes/internal/store"
)

// Benchmark with ground truth on testdata/sample. It measures
//   - call resolution precision/recall vs. plain name matching (what grep
//     plus reading would give an agent)
//   - search quality (MRR) for natural-language questions
//   - tokens: ASTartes answers vs. reading the relevant files
// and fails when quality regresses below the recorded thresholds.
// Run with -v to see the report.

// callee ground truth: function -> internal callees (ids)
var truthCallees = map[string][]string{
	"csrc/buffer.c#main":                    {"csrc/buffer.c#buffer_create", "csrc/buffer.c#buffer_append", "csrc/buffer.c#buffer_free"},
	"csrc/buffer.c#buffer_append":           {"csrc/buffer.c#grow"},
	"csrc/buffer.c#buffer_create":           {"csrc/buffer.h#BUF_MAX"},
	"rustsrc/lib.rs#Store::set":             {"rustsrc/lib.rs#MemBackend::put"},
	"rustsrc/lib.rs#MemBackend::get":        {},
	"rustsrc/lib.rs#tests::put_get":         {"rustsrc/lib.rs#StoreBuilder::new", "rustsrc/lib.rs#StoreBuilder::limit", "rustsrc/lib.rs#StoreBuilder::build", "rustsrc/lib.rs#Store::set"},
	"pysrc/events.py#main":                  {"pysrc/events.py#EventBus", "pysrc/events.py#EventBus.publish", "pysrc/events.py#Event"},
	"pysrc/events.py#EventBus.publish":      {"pysrc/events.py#Handler.handle"},
	"pysrc/geometry.py#total":               {"pysrc/geometry.py#Report", "pysrc/geometry.py#Square", "pysrc/geometry.py#Report.add", "pysrc/geometry.py#Square.area", "pysrc/geometry.py#Report.area"},
	"pysrc/geometry.py#Shape.describe":      {"pysrc/geometry.py#Shape.area"},
	"cppsrc/shapes.cpp#geo::Circle::accept": {},
}

// search ground truth: question -> expected id in the top results
var truthSearch = map[string]string{
	"grow the buffer capacity":     "csrc/buffer.c#grow",
	"thread safe store":            "rustsrc/lib.rs#Store",
	"dispatch events to handlers":  "pysrc/events.py#EventBus",
	"abstract shape interface":     "cppsrc/shapes.hpp#geo::Shape",
	"create shape by name":         "cppsrc/shapes.cpp#geo::make_shape",
	"persist bytes backend":        "rustsrc/lib.rs#Backend",
	"errors returned by the store": "rustsrc/lib.rs#StoreError",
	"free buffer memory":           "csrc/buffer.c#buffer_free",
}

func prf(pred, truth map[string]bool) (p, r float64) {
	tp := 0
	for k := range pred {
		if truth[k] {
			tp++
		}
	}
	if len(pred) == 0 {
		p = 1
	} else {
		p = float64(tp) / float64(len(pred))
	}
	if len(truth) == 0 {
		r = 1
	} else {
		r = float64(tp) / float64(len(truth))
	}
	return
}

func TestBenchmark(t *testing.T) {
	e := engine(t)
	var b strings.Builder

	// 1. call resolution
	var astP, astR, nameP, nameR float64
	for fn, want := range truthCallees {
		n, _ := e.st.Get(fn)
		if n == nil {
			t.Fatalf("missing %s", fn)
		}
		truth := map[string]bool{}
		for _, w := range want {
			truth[w] = true
		}
		pred := map[string]bool{}
		for _, r := range e.resolveCalls(n, n.Calls) {
			pred[r[0].ID] = true
		}
		// name-based baseline: every same-language symbol with that name
		base := map[string]bool{}
		var names []string
		for _, c := range n.Calls {
			_, nm := parser.SplitCall(c)
			names = append(names, nm)
		}
		for _, s := range e.symbolsNamed(names) {
			if s.Lang == n.Lang && (s.Kind.IsCallable() || s.Kind == model.KindMacro || s.Kind == model.KindClass) {
				base[s.ID] = true
			}
		}
		p, r := prf(pred, truth)
		bp, br := prf(base, truth)
		astP, astR, nameP, nameR = astP+p, astR+r, nameP+bp, nameR+br
		if p < 1 || r < 1 {
			var got []string
			for k := range pred {
				got = append(got, k)
			}
			sort.Strings(got)
			t.Logf("  %s: precision %.2f recall %.2f got %v", fn, p, r, got)
		}
	}
	k := float64(len(truthCallees))
	astP, astR, nameP, nameR = astP/k, astR/k, nameP/k, nameR/k
	fmt.Fprintf(&b, "call resolution (%d functions)   precision  recall\n", len(truthCallees))
	fmt.Fprintf(&b, "  astartes (qualifiers + types)    %.2f     %.2f\n", astP, astR)
	fmt.Fprintf(&b, "  name matching (grep-like)        %.2f     %.2f\n", nameP, nameR)

	// 2. search
	var mrr float64
	top1 := 0
	for q, want := range truthSearch {
		hits := e.search(q, store.Filter{}, 10)
		for i, h := range hits {
			if h.ID == want {
				mrr += 1 / float64(i+1)
				if i == 0 {
					top1++
				}
				break
			}
		}
	}
	mrr /= float64(len(truthSearch))
	fmt.Fprintf(&b, "search (%d questions, %s): MRR %.2f, top-1 %d/%d\n", len(truthSearch), e.emb.Name(), mrr, top1, len(truthSearch))

	// 3. tokens: context(fn) vs. reading the files of fn and its callers/callees
	root := e.ix.Root()
	toolTok, readTok := 0, 0
	for fn := range truthCallees {
		n, _ := e.st.Get(fn)
		toolTok += EstimateTokens(e.Context(context.Background(), nil, fn, 1500))
		files := map[string]bool{n.Path: true}
		for _, c := range e.callers(e.lookup(context.Background()), []*model.Node{n}, 50) {
			files[c.Path] = true
		}
		for _, r := range e.resolveCalls(n, n.Calls) {
			files[r[0].Path] = true
		}
		for f := range files {
			data, _ := os.ReadFile(filepath.Join(root, f))
			readTok += EstimateTokens(string(data))
		}
	}
	fmt.Fprintf(&b, "tokens to understand %d functions: astartes context %d vs reading files %d (%.1fx less)\n",
		len(truthCallees), toolTok, readTok, float64(readTok)/float64(toolTok))
	t.Log("\n" + b.String())

	// regression thresholds
	if astP < 0.95 || astR < 0.95 {
		t.Errorf("call resolution regressed: precision %.2f recall %.2f", astP, astR)
	}
	if mrr < 0.9 {
		t.Errorf("search MRR regressed: %.2f", mrr)
	}
}

// TestTokenSavingsSelf measures, on this repository itself, how many
// tokens an agent needs to understand a function: one context call versus
// reading the files that contain the function, its callers and callees.
func TestTokenSavingsSelf(t *testing.T) {
	root, _ := filepath.Abs(filepath.Join("..", ".."))
	ix, err := indexer.New(indexer.Options{Root: root, DBPath: filepath.Join(t.TempDir(), "self.db"), Logger: log.New(io.Discard, "", 0)})
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	if _, err := ix.Sync(context.Background()); err != nil {
		t.Fatal(err)
	}
	e := New(ix)
	fns, _ := e.st.AllOfKinds(model.KindFunction, model.KindMethod)
	var picked []*model.Node
	for _, f := range fns {
		if strings.HasPrefix(f.Path, "internal/") && !strings.HasSuffix(f.Path, "_test.go") && f.Lines() >= 15 {
			picked = append(picked, f)
		}
	}
	sort.Slice(picked, func(i, j int) bool { return picked[i].ID < picked[j].ID })
	step := max(1, len(picked)/25)
	toolTok, readTok, n := 0, 0, 0
	for i := 0; i < len(picked); i += step {
		f := picked[i]
		n++
		toolTok += EstimateTokens(e.Context(context.Background(), nil, f.ID, 1500))
		files := map[string]bool{f.Path: true}
		for _, c := range e.callers(e.lookup(context.Background()), []*model.Node{f}, 50) {
			files[c.Path] = true
		}
		for _, r := range e.resolveCalls(f, f.Calls) {
			files[r[0].Path] = true
		}
		for p := range files {
			data, _ := os.ReadFile(filepath.Join(root, p))
			readTok += EstimateTokens(string(data))
		}
	}
	ratio := float64(readTok) / float64(max(1, toolTok))
	t.Logf("self: %d functions: astartes context %d tokens vs reading files %d tokens (%.1fx less)", n, toolTok, readTok, ratio)
	if ratio < 5 {
		t.Errorf("token savings regressed: %.1fx", ratio)
	}
}
