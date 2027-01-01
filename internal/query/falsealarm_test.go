package query

import (
	"context"
	"strings"
	"testing"
)

// In C a tag and its typedef are the same type, but the parameters still
// have to agree otherwise.
func TestDeclMismatchIgnoresStructTag(t *testing.T) {
	e := indexed(t, repo{
		"sim.h": "typedef struct Sim { int n; } Sim;\ntypedef enum Mode { A, B } Mode;\n",
		"use.h": "struct Sim;\n" +
			"void same(const struct Sim *sim, enum Mode mode);\n" +
			"void renamed(struct Sim *sim);\n" +
			"void unnamed(struct Sim *, struct Sim);\n" +
			"void differs(struct Sim *sim);\n" +
			"void lost_const(const struct Sim *sim);\n",
		"use.c": "#include \"sim.h\"\n#include \"use.h\"\n" +
			"void same(const Sim *sim, Mode mode) { (void)sim; (void)mode; }\n" +
			"void renamed(Sim *s) { (void)s; }\n" +
			"void unnamed(Sim *a, Sim b) { (void)a; (void)b; }\n" +
			"void differs(Mode *mode) { (void)mode; }\n" +
			"void lost_const(Sim *sim) { (void)sim; }\n",
	})
	out := e.Analyze(context.Background(), "decl-mismatch", "", 0)
	want(t, "real mismatches", out, "declaration issues: 2", "#differs", "#lost_const")
	deny(t, "same types", out, "#same", "#renamed", "#unnamed")
}

// A constructor call is checked against the class it means, not against a
// class of the same name in another file.
func TestArityUsesInitOfResolvedClass(t *testing.T) {
	e := indexed(t, repo{
		"a.py": "class Mesh:\n    def __init__(self, seed):\n        self.seed = seed\n\n\ndef make():\n    return Mesh()\n",
		"b.py": "class Mesh:\n    def __init__(self):\n        self.v = []\n\n\ndef build():\n    return Mesh()\n",
	})
	out := e.Analyze(context.Background(), "arity", "", 0)
	want(t, "wrong call", out, "argument count mismatches: 1", "a.py:7 Mesh(0 args) expects 1")
	deny(t, "right call", out, "b.py:")
}

// A macro argument can stand for several arguments of the call.
func TestArityExpandsMacroArguments(t *testing.T) {
	e := indexed(t, repo{"a.c": `#define LIT(x) x, (sizeof(x) - 1)
#define NAMED(x) LIT(#x)
#define ANY(...) __VA_ARGS__
#define ONE(x) ((x) + 1)
static int put(const char *s, unsigned long n) { return s[0] + (int)n; }
static int put3(int a, const char *s, unsigned long n) { return a + put(s, n); }
int ok(void) { return put(LIT("a,b")) + put3(1, NAMED(x)) + put(ANY("x", 1)); }
int few(void) { return put3(LIT("abc")); }
int plain(void) { return put(ONE(2)); }
`})
	out := e.Analyze(context.Background(), "arity", "", 0)
	want(t, "wrong calls", out, "mismatches: 2", "a.c:8 put3(2 args)", "a.c:9 put(1 args)")
	deny(t, "right calls", out, "a.c:7")
}

// Comments between parameters are no parameters and no types.
func TestCommentsInParameterLists(t *testing.T) {
	e := indexed(t, repo{
		"a.c": "int conv(int a, int b);\nint conv(int a, /* first */\n         int b /* if true, convert */)\n{\n  return a + b;\n}\n" +
			"int line(int a, // one, two\n         int b)\n{\n  return conv(a, b);\n}\nint use(void) { return line(1, 2) + line(3); }\n",
		"b.py": "def scale(a,  # first, in mm\n          b):\n    return a * b\n\n\ndef use():\n    return scale(1, 2)\n",
	})
	out := e.Analyze(context.Background(), "arity", "", 0)
	want(t, "arity", out, "mismatches: 1", "line(1 args) expects 2")
	deny(t, "decl-mismatch", e.Analyze(context.Background(), "decl-mismatch", "", 0), "params differ")
}

// One C++ file makes headers in directories without sources C++. C code that
// uses them still counts.
func TestUnusedCountsCUsesOfCPPHeaders(t *testing.T) {
	e := indexed(t, repo{
		"include/api.h": "#define API_FLAG (1 << 0)\n#define API_OTHER (1 << 1)\n",
		"src/main.c":    "#include \"../include/api.h\"\nint main(void) { return API_FLAG; }\n",
		"extra.cpp":     "int main() { return 0; }\n",
	})
	out := e.Analyze(context.Background(), "unused", "", 0)
	want(t, "unused", out, "API_OTHER")
	deny(t, "used from C", out, "API_FLAG")
}

// A name in a branch that was left out is changed only where its meaning is
// clear.
func TestRefactorInHiddenBranch(t *testing.T) {
	src := "static int load(int a) { return a; }\nint f(int x)\n{\n#ifdef A\n  if(x) {\n#else\n  if(load(x)) { /* load */\n#endif\n    return load(1);\n  }\n  return 0;\n}\n"
	e := indexed(t, repo{"a.c": src})
	out := e.Refactor(context.Background(), nil, "load", RefactorOptions{Rename: "fetch"})
	want(t, "call", out, "changed 3 sites")
	e = indexed(t, repo{"a.c": strings.Replace(src, "load(x)", "x == load", 1)})
	out = e.Refactor(context.Background(), nil, "load", RefactorOptions{Rename: "fetch"})
	want(t, "bare name", out, "nothing changed", "a.c:7")
}
