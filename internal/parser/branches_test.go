package parser

import (
	"context"
	"slices"
	"strings"
	"testing"

	"github.com/astartes/astartes/internal/model"
)

func parseC(t *testing.T, src string) (funcs []string, r *Result) {
	t.Helper()
	p := New()
	defer p.Close()
	r, err := p.Parse(context.Background(), LangC, "a.c", []byte(src))
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range r.Symbols {
		if s.Kind == "function" {
			funcs = append(funcs, s.Name)
		}
	}
	return funcs, r
}

// A conditional that cuts through a statement must not cost the other
// functions of the file.
func TestConditionalsWithinStatements(t *testing.T) {
	for name, body := range map[string]string{
		"brace in both branches": "#ifdef A\n  if(x) {\n#else\n  if(y) {\n#endif\n    g(x);\n  }\n",
		"brace in two places":    "#ifdef A\n  if(x) {\n#endif\n    g(x);\n#ifdef A\n  }\n#endif\n",
		"nested":                 "#ifdef A\n#if B\n  if(x) {\n#else\n  if(y) {\n#endif\n#else\n  {\n#endif\n    g(x);\n  }\n",
		"else if":                "  if(x)\n    g(x);\n#ifndef B\n  else if(y)\n    g(y);\n#endif\n#ifndef C\n  else if(x > y)\n    g(1);\n#endif\n  else\n    g(2);\n",
		"expression":             "  int f =\n#ifdef A\n    1 |\n#endif\n#ifdef B\n    2 |\n#else\n    4 |\n#endif\n    0;\n  g(f);\n",
		"label":                  "#ifdef A\n  g(x);\nagain:\n#endif\n  for(;;) { g(y); }\n",
		"quotes and comments":    "#ifdef A /* it's { */\n  if(x) { // don't }\n#else\n  if(y) { /* } */\n#endif\n    g('{');\n  }\n",
		"continued condition":    "#if defined(A) && \\\n  (B > 1)\n  if(x) {\n#else\n  if(y) {\n#endif\n    g(x);\n  }\n",
	} {
		// repeated, as tree-sitter recovers from a single one
		fn := "static void f1(int x, int y)\n{\n" + body + "}\n\n"
		src := "#ifndef NO_HTTP\n\nstatic void g(int a)\n{\n  (void)a;\n}\n\n" + fn + strings.Replace(fn, "f1", "f2", 1) + "int last(void)\n{\n  return 0;\n}\n\n#endif\n"
		got, r := parseC(t, src)
		if !slices.Equal(got, []string{"g", "f1", "f2", "last"}) {
			t.Errorf("%s: functions %v", name, got)
		}
		if i := slices.IndexFunc(r.Symbols, func(s *model.Node) bool { return s.Name == "last" }); i >= 0 {
			if want := 1 + strings.Count(src[:strings.Index(src, "int last")], "\n"); r.Symbols[i].StartLine != want {
				t.Errorf("%s: last starts at line %d, want %d", name, r.Symbols[i].StartLine, want)
			}
		}
		if !slices.ContainsFunc(r.Sites, func(s CallSite) bool { return s.Call == "g" }) {
			t.Errorf("%s: no calls of g", name)
		}
	}
}

// Names in the branch that was left out still count as used.
func TestHiddenBranchKeepsReferences(t *testing.T) {
	_, r := parseC(t, "void f(int x)\n{\n#ifdef FAST\n  if(x) {\n#else\n  if(only_here(x)) { /* in_comment */\n#endif\n    x++;\n  }\n}\n")
	for name, want := range map[string]int{"only_here": 1, "FAST": 1, "in_comment": 0} {
		got := 0
		if ref := r.Refs[name]; ref != nil {
			got = ref.Count
		}
		if got != want {
			t.Errorf("%s: %d references, want %d", name, got, want)
		}
	}
	if ref := r.Refs["only_here"]; ref != nil && !slices.Equal(ref.Lines, []int{6}) {
		t.Errorf("lines %v", ref.Lines)
	}
}

// Conditionals that the grammar understands keep all their branches.
func TestWholeBranchesStay(t *testing.T) {
	got, _ := parseC(t, "#ifdef __cplusplus\nextern \"C\" {\n#endif\n#ifdef A\nint a(void) { return 1; }\n#else\nint b(void) { return 2; }\n#endif\n#ifdef __cplusplus\n}\n#endif\n")
	if !slices.Equal(got, []string{"a", "b"}) {
		t.Errorf("functions %v", got)
	}
}

func TestSplitArgs(t *testing.T) {
	for src, want := range map[string][]string{
		`(a, f(b, c), "x,)", ',') + 1`: {"a", "f(b, c)", `"x,)"`, "','"},
		`(a /* b, c */, d)`:            {"a", "d"},
		`x, (sizeof(x) - 1)`:           {"x", "(sizeof(x) - 1)"},
	} {
		if got, ok := SplitArgs([]byte(src)); !ok || !slices.Equal(got, want) {
			t.Errorf("%s: %q %v", src, got, ok)
		}
	}
	if _, ok := SplitArgs([]byte("(a, b")); ok {
		t.Error("an open list was accepted")
	}
}
