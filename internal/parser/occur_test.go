package parser

import (
	"context"
	"fmt"
	"strings"
	"testing"
)

// Scan tells real uses of a name from variables, fields and keys that share it.
func TestScanRoles(t *testing.T) {
	names := map[Role]string{RolePlain: "use", RoleDef: "def", RoleMember: "member", RoleScoped: "scoped", RoleImport: "import",
		RoleLocal: "local", RoleText: "text", RoleString: "string"}
	for _, c := range []struct {
		lang      Lang
		src, want string
	}{
		{LangGo, "package a\nimport u \"x/u\"\nfunc foo(a, b int) {}\nfunc g(x T) {\n\tfoo := foo(1, 2)\n\tx.foo(foo)\n\tu.foo()\n\t_ = S{foo: 1}\n}\n",
			"3 def, 5 local, 5 use(2), 6 member(1), 6 hidden, 7 scoped(0), 8 local"},
		{LangC, "#define M(x) foo(x, 1)\nint foo(int a);\nint g(void) { p->foo(1); return foo(2); }\nint h(int foo) { return foo; }\n",
			"1 use(2), 2 def, 3 member(1), 3 use(1), 4 local, 4 hidden"},
		{LangPython, "from .m import foo\nx = foo(1, k=2)\ndef g(foo):\n    return foo\ny.foo(foo=1)\n# foo\n__all__ = ['foo']\n",
			"1 import, 2 use(2), 3 local, 4 hidden, 5 member(1), 5 local, 6 text, 7 use"},
		{LangRust, "use crate::m::{foo, bar};\nfn g(s: S) { assert_eq!(foo(1, 2), s.foo(3)); let foo = foo(4); foo; m::foo(5); }\n",
			"1 import, 2 use(2), 2 member(1), 2 local, 2 use(1), 2 hidden, 2 scoped(1)"},
	} {
		p := New()
		s, err := p.Scan(context.Background(), c.lang, "a", []byte(c.src), "foo")
		p.Close()
		if err != nil {
			t.Fatal(err)
		}
		var got []string
		for _, o := range s.Occurrences {
			if c.src[o.Start:o.End] != "foo" {
				t.Errorf("%s: wrong range %d-%d", c.lang, o.Start, o.End)
			}
			r := names[o.Role]
			if o.Bound >= 0 {
				r = "hidden"
			} else if o.Args != nil {
				r += fmt.Sprintf("(%d)", len(o.Args.Items))
			}
			got = append(got, fmt.Sprintf("%d %s", o.Line, r))
		}
		if g := strings.Join(got, ", "); g != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.lang, g, c.want)
		}
	}
}
