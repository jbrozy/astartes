package parser

import (
	"strings"

	sitter "github.com/smacker/go-tree-sitter"

	"github.com/astartes/astartes/internal/model"
)

func (w *walker) python(container *sitter.Node, sc scope) {
	if container.Type() == "module" {
		w.file.Doc = w.pyDocstring(container)
	}
	for i := 0; i < int(container.NamedChildCount()); i++ {
		w.pyStatement(container.NamedChild(i), sc, nil, nil)
	}
}

func (w *walker) pyStatement(n *sitter.Node, sc scope, attrs []string, outer *sitter.Node) {
	if outer == nil {
		outer = n
	}
	switch n.Type() {
	case "decorated_definition":
		var decos []string
		for i := 0; i < int(n.NamedChildCount()); i++ {
			if c := n.NamedChild(i); c.Type() == "decorator" {
				decos = append(decos, collapse(w.text(c)))
			}
		}
		if def := n.ChildByFieldName("definition"); def != nil {
			w.pyStatement(def, sc, decos, n)
		}
	case "function_definition":
		w.pyFunction(n, sc, attrs, outer)
	case "class_definition":
		w.pyClass(n, sc, attrs, outer)
	case "import_statement":
		for i := 0; i < int(n.NamedChildCount()); i++ {
			c := n.NamedChild(i)
			bound := ""
			if c.Type() == "aliased_import" {
				bound = w.text(c.ChildByFieldName("alias"))
				c = c.ChildByFieldName("name")
			}
			mod := w.text(c)
			w.file.Imports = append(w.file.Imports, mod)
			if bound == "" {
				bound = strings.Split(mod, ".")[0]
			}
			w.pkgs[bound] = true
		}
	case "import_from_statement":
		if m := n.ChildByFieldName("module_name"); m != nil {
			w.file.Imports = append(w.file.Imports, w.text(m))
		}
		for i := 0; i < int(n.NamedChildCount()); i++ {
			c := n.NamedChild(i)
			if c == n.ChildByFieldName("module_name") {
				continue
			}
			switch c.Type() {
			case "dotted_name":
				w.pkgs[w.text(c)] = true
			case "aliased_import":
				w.pkgs[w.text(c.ChildByFieldName("alias"))] = true
			}
		}
	case "if_statement":
		cond := w.text(n.ChildByFieldName("condition"))
		if strings.Contains(cond, "__name__") && strings.Contains(cond, "__main__") {
			w.file.Patterns = append(w.file.Patterns, "entry-point")
		}
		// definitions guarded by if (e.g. TYPE_CHECKING, platform checks)
		if sc.kind == "" || sc.inType() {
			if body := n.ChildByFieldName("consequence"); body != nil {
				for i := 0; i < int(body.NamedChildCount()); i++ {
					if t := body.NamedChild(i).Type(); t == "function_definition" || t == "class_definition" || t == "decorated_definition" || strings.HasPrefix(t, "import") {
						w.pyStatement(body.NamedChild(i), sc, nil, nil)
					}
				}
			}
		}
	case "try_statement":
		// try: import x  except ImportError: ...
		if sc.kind == "" {
			if body := n.ChildByFieldName("body"); body != nil {
				for i := 0; i < int(body.NamedChildCount()); i++ {
					w.pyStatement(body.NamedChild(i), sc, nil, nil)
				}
			}
		}
	}
}

func (w *walker) pyFunction(n *sitter.Node, sc scope, attrs []string, outer *sitter.Node) {
	name := w.text(n.ChildByFieldName("name"))
	kind := model.KindFunction
	if sc.kind == model.KindClass {
		kind = model.KindMethod
	}
	node := w.emit(sc, kind, name, outer)
	body := n.ChildByFieldName("body")
	node.Signature = w.signature(n, body)
	node.Attrs = attrs
	node.Doc = w.pyDocstring(body)
	if node.Doc == "" {
		node.Doc = w.leadingComments(outer)
	}
	if n.ChildCount() > 0 && n.Child(0).Type() == "async" {
		node.Modifiers = append(node.Modifiers, "async")
	}
	for _, a := range attrs {
		switch {
		case strings.HasPrefix(a, "@staticmethod"):
			node.Modifiers = append(node.Modifiers, "static")
		case strings.HasPrefix(a, "@classmethod"):
			node.Modifiers = append(node.Modifiers, "classmethod")
		case strings.Contains(a, "abstractmethod"):
			node.Modifiers = append(node.Modifiers, "abstract")
		case strings.HasPrefix(a, "@property"):
			node.Modifiers = append(node.Modifiers, "property")
		}
	}
	if strings.HasPrefix(name, "_") && !strings.HasPrefix(name, "__") {
		node.Modifiers = append(node.Modifiers, "private")
	}
	prevSelf := w.selfType
	if sc.kind == model.KindClass {
		w.selfType = sc.typeName
	} else {
		w.selfType = ""
	}
	w.collectCalls(node, body, w.pyEnv(n), w.pyCallee)
	w.selfType = prevSelf
	node.Hash = w.bodyHash(body)
	node.Complex = w.complexity(body)
	// nested definitions
	if body != nil {
		inner := sc.child(node.ID, name, kind)
		for i := 0; i < int(body.NamedChildCount()); i++ {
			c := body.NamedChild(i)
			if t := c.Type(); t == "function_definition" || t == "class_definition" || t == "decorated_definition" {
				w.pyStatement(c, inner, nil, nil)
			}
		}
	}
}

func (w *walker) pyClass(n *sitter.Node, sc scope, attrs []string, outer *sitter.Node) {
	name := w.text(n.ChildByFieldName("name"))
	node := w.emit(sc, model.KindClass, name, outer)
	body := n.ChildByFieldName("body")
	node.Signature = w.signature(n, body)
	node.Attrs = attrs
	node.Doc = w.pyDocstring(body)
	if node.Doc == "" {
		node.Doc = w.leadingComments(outer)
	}
	if sup := n.ChildByFieldName("superclasses"); sup != nil {
		for i := 0; i < int(sup.NamedChildCount()); i++ {
			c := sup.NamedChild(i)
			if c.Type() == "keyword_argument" {
				// metaclass=ABCMeta
				if v := c.ChildByFieldName("value"); v != nil {
					node.Bases = append(node.Bases, stripGenerics(w.text(v)))
				}
				continue
			}
			node.Bases = append(node.Bases, stripGenerics(w.text(c)))
		}
	}
	fields := w.pyFields(body)
	if init := w.pyInitFields(body, name); init != "" {
		if fields != "" {
			fields += "; "
		}
		fields += init
	}
	if f := fields; f != "" {
		node.Signature += " { " + f + " }"
		if len(node.Signature) > 500 {
			node.Signature = model.Truncate(node.Signature, 500)
		}
	}
	if body != nil {
		inner := sc.child(node.ID, name, model.KindClass)
		for i := 0; i < int(body.NamedChildCount()); i++ {
			w.pyStatement(body.NamedChild(i), inner, nil, nil)
		}
	}
}

func (w *walker) pyDocstring(body *sitter.Node) string {
	if body == nil || body.NamedChildCount() == 0 {
		return ""
	}
	first := body.NamedChild(0)
	if first.Type() == "expression_statement" && first.NamedChildCount() > 0 && first.NamedChild(0).Type() == "string" {
		s := w.text(first.NamedChild(0))
		s = strings.TrimLeft(s, "rRbBuUfF")
		for _, q := range []string{`"""`, `'''`, `"`, `'`} {
			if strings.HasPrefix(s, q) && strings.HasSuffix(s, q) && len(s) >= 2*len(q) {
				s = s[len(q) : len(s)-len(q)]
				break
			}
		}
		return cleanDocstring(s)
	}
	return ""
}

func cleanDocstring(s string) string {
	var lines []string
	for _, l := range strings.Split(s, "\n") {
		if l = strings.TrimSpace(l); l != "" {
			lines = append(lines, l)
		}
	}
	out := strings.Join(lines, "\n")
	if len(out) > 1200 {
		out = model.Truncate(out, 1200)
	}
	return out
}

// pyFields renders annotated class attributes (dataclass / pydantic /
// TypedDict style fields): "name: str; payload: dict = {}".
func (w *walker) pyFields(body *sitter.Node) string {
	if body == nil {
		return ""
	}
	var parts []string
	for i := 0; i < int(body.NamedChildCount()); i++ {
		c := body.NamedChild(i)
		if c.Type() != "expression_statement" || c.NamedChildCount() == 0 {
			continue
		}
		a := c.NamedChild(0)
		if a.Type() != "assignment" || a.ChildByFieldName("type") == nil {
			continue
		}
		parts = append(parts, collapse(w.text(a)))
	}
	return strings.Join(parts, "; ")
}

// pyInitFields infers instance attribute types from __init__:
// self.x = Foo(...), self.x: Foo = ..., self.x = param (typed param).
func (w *walker) pyInitFields(body *sitter.Node, className string) string {
	if body == nil {
		return ""
	}
	var init *sitter.Node
	for i := 0; i < int(body.NamedChildCount()); i++ {
		c := body.NamedChild(i)
		if c.Type() == "decorated_definition" {
			c = c.ChildByFieldName("definition")
		}
		if c != nil && c.Type() == "function_definition" && w.text(c.ChildByFieldName("name")) == "__init__" {
			init = c
		}
	}
	if init == nil {
		return ""
	}
	prev := w.selfType
	w.selfType = className
	env := w.pyEnv(init)
	w.selfType = prev
	var parts []string
	seen := map[string]bool{}
	var visit func(*sitter.Node)
	visit = func(x *sitter.Node) {
		if x == nil || x.Type() == "function_definition" && x != init {
			return
		}
		if x.Type() == "assignment" {
			left := x.ChildByFieldName("left")
			if left != nil && left.Type() == "attribute" && w.text(left.ChildByFieldName("object")) == "self" {
				attr := w.text(left.ChildByFieldName("attribute"))
				t := ""
				if ty := x.ChildByFieldName("type"); ty != nil {
					t = NormType(strings.Trim(w.text(ty), `"'`))
				} else if r := x.ChildByFieldName("right"); r != nil {
					t = w.pyExprType(r, env)
				}
				if t != "" && !strings.HasPrefix(t, "@") && !seen[attr] {
					seen[attr] = true
					parts = append(parts, attr+": "+t)
				}
			}
		}
		for i := 0; i < int(x.NamedChildCount()); i++ {
			visit(x.NamedChild(i))
		}
	}
	visit(init.ChildByFieldName("body"))
	return strings.Join(parts, "; ")
}
