package query

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

var chain = repo{
	"go.mod": "module ex.org/m\n",
	"a/a.go": "package a\n\nfunc Load(x int) int { return x }\n\nfunc Store(x int) {}\n",
	"b/b.go": "package b\n\nimport \"ex.org/m/a\"\n\nfunc g() { a.Store(a.Load(1)) }\n",
}

func (e *Engine) has(t *testing.T, files repo) {
	t.Helper()
	for p, src := range files {
		b, err := os.ReadFile(filepath.Join(e.ix.Root(), p))
		if err != nil || string(b) != src {
			t.Errorf("%s: %v\n%s\nwant\n%s", p, err, b, src)
		}
	}
}

// Later steps see the result of the earlier ones, and only the end counts:
// between the second and the third step, the call does not fit.
func TestRefactorSteps(t *testing.T) {
	ctx := context.Background()
	steps := []Step{
		{"a.Load", RefactorOptions{Rename: "Fetch"}},
		{"a.Fetch", RefactorOptions{Params: ptr("$*, strict bool")}},
		{"a.Fetch", RefactorOptions{Args: ptr("$*, true")}},
		{"a.Store", RefactorOptions{Rename: "Load"}}, // a name that the first step has freed
	}
	done := repo{
		"a/a.go": "package a\n\nfunc Fetch(x int, strict bool) int { return x }\n\nfunc Load(x int) {}\n",
		"b/b.go": "package b\n\nimport \"ex.org/m/a\"\n\nfunc g() { a.Load(a.Fetch(1, true)) }\n",
	}
	e := indexed(t, chain)
	want(t, "preview", e.RefactorSteps(ctx, nil, steps, true, false), "preview, nothing changed", "step 4: a.Store", "verify: no broken")
	e.has(t, chain)
	want(t, "index after preview", e.References(ctx, "Load", "", 0), "a/a.go", "b/b.go")

	out := e.RefactorSteps(ctx, nil, steps, false, false)
	want(t, "steps", out, "changed 2 files in 4 steps", "step 1: a.Load", "verify: no broken")
	deny(t, "steps", out, "problems (")
	e.has(t, done)
	want(t, "index", e.References(ctx, "Fetch", "", 0), "a/a.go", "b/b.go")

	want(t, "undo", e.Undo(ctx), "undone", "4 steps", "a/a.go", "b/b.go")
	e.has(t, chain)
	want(t, "index after undo", e.References(ctx, "Fetch", "", 0), "no ")
	want(t, "second undo", e.Undo(ctx), "nothing to undo")
}

// If any step cannot be done, none is.
func TestRefactorStepsAllOrNothing(t *testing.T) {
	ctx := context.Background()
	first := Step{"a.Load", RefactorOptions{Rename: "Fetch"}}
	for name, c := range map[string]struct {
		second Step
		want   string
	}{
		"missing target": {Step{"a.Load", RefactorOptions{Rename: "Get"}}, "step 2"},
		"name taken":     {Step{"a.Store", RefactorOptions{Rename: "Fetch"}}, "already exists"},
		"no change":      {Step{"a.Store", RefactorOptions{}}, "nothing to do"},
		"broken result":  {Step{"a.Store", RefactorOptions{Params: ptr("$*, y int")}}, "Store(1 args) expects 2"},
	} {
		t.Run(name, func(t *testing.T) {
			e := indexed(t, chain)
			want(t, name, e.RefactorSteps(ctx, nil, []Step{first, c.second}, false, false), "nothing changed", c.want)
			e.has(t, chain)
			want(t, "undo", e.Undo(ctx), "nothing to undo")
		})
	}
	// unless the caller accepts the problems
	e := indexed(t, chain)
	out := e.RefactorSteps(ctx, nil, []Step{first, {"a.Store", RefactorOptions{Params: ptr("$*, y int")}}}, false, true)
	want(t, "force", out, "changed 2 files", "problems (1)", "Store(1 args) expects 2")
	e.has(t, repo{"a/a.go": "package a\n\nfunc Fetch(x int) int { return x }\n\nfunc Store(x int, y int) {}\n"})
}

// An uncertain site in a later step stops all, and is decided per step.
func TestRefactorStepsUncertain(t *testing.T) {
	ctx := context.Background()
	files := repo{"a.go": "package a\n\ntype A struct{}\ntype B struct{}\n\nfunc (A) size() int { return 1 }\nfunc (B) size() int { return 1 }\nfunc f()             {}\n\nfunc g(x any) {\n\ty := pick()\n\ty.size()\n\tf()\n}\n"}
	steps := []Step{{"f", RefactorOptions{Rename: "h"}}, {"A.size", RefactorOptions{Rename: "length"}}}
	e := indexed(t, files)
	want(t, "refusal", e.RefactorSteps(ctx, nil, steps, false, false), "nothing changed", "step 2", "a.go:12: y.size()")
	e.has(t, files)
	steps[1].Uncertain = "skip"
	want(t, "decided", e.RefactorSteps(ctx, nil, steps, false, false), "changed 1 files in 2 steps")
}

func TestUndoSingleRefactoring(t *testing.T) {
	ctx := context.Background()
	e := indexed(t, chain)
	want(t, "refactor", e.Refactor(ctx, nil, "a.Load", RefactorOptions{Rename: "Fetch"}), "changed 2 sites")
	p := filepath.Join(e.ix.Root(), "b", "b.go")
	now, _ := os.ReadFile(p)
	os.WriteFile(p, append(now, "// mine\n"...), 0o644)
	want(t, "edited since", e.Undo(ctx), "nothing undone", "b/b.go was modified")
	os.WriteFile(p, now, 0o644)
	want(t, "undo", e.Undo(ctx), "undone: a/a.go#Load rename Fetch", "b/b.go")
	e.has(t, chain)
}

// The language server must judge the later steps by the changed files, and
// everything else by those on disk.
func TestRefactorStepsByLanguageServer(t *testing.T) {
	ctx := context.Background()
	files := repo{
		"go.mod": "module ex.org/m\n\ngo 1.21\n",
		"a/a.go": "package a\n\ntype A struct{}\ntype B struct{}\n\nfunc (A) Size() int { return 1 }\nfunc (B) Size() int { return 2 }\n\nfunc Same[T any](x T) T { return x }\n",
		"b/b.go": "package b\n\nimport \"ex.org/m/a\"\n\nfunc g() int {\n\tx := a.Same(a.A{})\n\ty := a.Same(a.B{})\n\treturn x.Size() + y.Size()\n}\n",
	}
	e := served(t, "go", files)
	e.Refactor(ctx, nil, "A.Size", RefactorOptions{Rename: "Size2", DryRun: true}) // the server has seen the old files
	steps := []Step{
		{"a.Same", RefactorOptions{Rename: "Id"}},
		{"a.A", RefactorOptions{Rename: "First"}},
		{"First.Size", RefactorOptions{Rename: "Len"}},
	}
	want(t, "preview", e.RefactorSteps(ctx, nil, steps, true, false), "preview, nothing changed", "verify: no broken")
	want(t, "disk again", e.References(ctx, "A.Size", "", 0), "checked by gopls", "2 occurrences")
	want(t, "steps", e.RefactorSteps(ctx, nil, steps, false, false), "changed 2 files in 3 steps")
	e.has(t, repo{"b/b.go": "package b\n\nimport \"ex.org/m/a\"\n\nfunc g() int {\n\tx := a.Id(a.First{})\n\ty := a.Id(a.B{})\n\treturn x.Len() + y.Size()\n}\n"})
}

// Renaming does not break what was broken before.
func TestRefactorStepsIgnoreOldProblems(t *testing.T) {
	ctx := context.Background()
	rename := []Step{{"fill", RefactorOptions{Rename: "pour"}}}
	files := repo{
		"a.h": "int fill(int a[], int n);\n",
		"a.c": "#include \"a.h\"\nint fill(int *a, int n) { return n; }\nint g(void) { return fill(0); }\n",
	}
	e := indexed(t, files)
	want(t, "rename", e.RefactorSteps(ctx, nil, rename, false, false), "changed 2 files")
	// but it is checked where the parameters change, also if renamed later
	e = indexed(t, files)
	steps := append([]Step{{"fill", RefactorOptions{Params: ptr("$*, int z")}}}, rename...)
	want(t, "params", e.RefactorSteps(ctx, nil, steps, false, false), "nothing changed", "pour(1 args) expects 3")
	e.has(t, files)
}
