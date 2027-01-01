package query

import (
	"context"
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
