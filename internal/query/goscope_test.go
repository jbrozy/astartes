package query

import (
	"strings"
	"testing"
)

// A variable that shadows another must not inherit its type: renaming A.Size
// would change a call of B.Size.
func TestRenameSeesShadowedVariables(t *testing.T) {
	const types = "package m\n\ntype A struct{}\ntype B struct{}\n\nfunc (A) Size() int { return 1 }\nfunc (B) Size() int { return 2 }\n\n" +
		"func pick(b []B) []B { return b }\nfunc two(b []B) (int, []B) { return 0, b }\n\n"
	for name, body := range map[string]string{
		"declared":             "if true {\n\t\txs := pick(bs)\n\t\tfor _, x := range xs {\n\t\t\tx.Size()\n\t\t}\n\t}",
		"second of two":        "if true {\n\t\t_, xs := two(bs)\n\t\tfor _, x := range xs {\n\t\t\tx.Size()\n\t\t}\n\t}",
		"var without type":     "if true {\n\t\tvar xs = pick(bs)\n\t\tfor _, x := range xs {\n\t\t\tx.Size()\n\t\t}\n\t}",
		"var, second of two":   "if true {\n\t\tvar _, xs = two(bs)\n\t\tfor _, x := range xs {\n\t\t\tx.Size()\n\t\t}\n\t}",
		"function literal":     "func() {\n\t\txs := pick(bs)\n\t\tfor _, x := range xs {\n\t\t\tx.Size()\n\t\t}\n\t}()",
		"type switch":          "var v any = bs[0]\n\tfor _, x := range xs {\n\t\tswitch x := v.(type) {\n\t\tcase B:\n\t\t\tx.Size()\n\t\t}\n\t\t_ = x\n\t}",
		"received in a select": "ch := make(chan B)\n\tfor _, x := range xs {\n\t\tselect {\n\t\tcase x := <-ch:\n\t\t\tx.Size()\n\t\t}\n\t\t_ = x\n\t}",
	} {
		src := types + "func f(xs []A, bs []B) {\n\t" + body + "\n}\n"
		out, read := refactor(t, repo{"go.mod": "module ex.org/m\n\ngo 1.21\n", "a.go": src}, "A.Size", RefactorOptions{Rename: "Count"})
		if strings.Contains(read("a.go"), "x.Count()") {
			t.Errorf("%s: renamed a call of B.Size:\n%s", name, out)
		}
	}
	// and the element type is still known where it can be
	for name, body := range map[string]string{
		"parameter":           "for _, x := range xs {\n\t\tx.Size()\n\t}",
		"appended":            "ys := append(xs, A{})\n\tfor _, x := range ys {\n\t\tx.Size()\n\t}",
		"made":                "ys := make([]A, 3)\n\tfor _, x := range ys[1:] {\n\t\tx.Size()\n\t}",
		"literal":             "for _, x := range []A{{}} {\n\t\tx.Size()\n\t}",
		"after a type switch": "x := A{}\n\tvar v any = bs\n\tswitch x := v.(type) {\n\tcase B:\n\t\t_ = x\n\t}\n\tx.Size()",
	} {
		src := types + "func f(xs []A, bs []B) {\n\t" + body + "\n}\n"
		out, read := refactor(t, repo{"go.mod": "module ex.org/m\n\ngo 1.21\n", "a.go": src}, "A.Size", RefactorOptions{Rename: "Count"})
		if !strings.Contains(read("a.go"), "x.Count()") {
			t.Errorf("%s: not renamed:\n%s", name, out)
		}
	}
}
