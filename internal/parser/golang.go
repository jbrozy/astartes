package parser

import (
	"regexp"
	"strings"

	sitter "github.com/smacker/go-tree-sitter"

	"github.com/astartes/astartes/internal/model"
)

func init() {
	for _, t := range []string{"expression_case", "type_case", "communication_case"} {
		branchTypes[t] = true
	}
}

func (w *walker) golang(root *sitter.Node, sc scope) {
	w.file.Doc = w.goPackageDoc(root)
	for i := 0; i < int(root.NamedChildCount()); i++ {
		n := root.NamedChild(i)
		switch n.Type() {
		case "import_declaration":
			w.goImports(n)
		case "function_declaration":
			w.goFunc(n, sc, "")
		case "method_declaration":
			recv := w.goReceiverType(n.ChildByFieldName("receiver"))
			w.goFunc(n, sc.child(sc.parentID, recv, model.KindImpl), recv)
		case "type_declaration":
			for j := 0; j < int(n.NamedChildCount()); j++ {
				if c := n.NamedChild(j); c.Type() == "type_spec" || c.Type() == "type_alias" {
					outer := c
					if n.NamedChildCount() == 1 {
						outer = n
					}
					w.goType(c, outer, sc)
				}
			}
		}
	}
}

func (w *walker) goPackageDoc(root *sitter.Node) string {
	for i := 0; i < int(root.NamedChildCount()); i++ {
		if c := root.NamedChild(i); c.Type() == "package_clause" {
			return w.leadingComments(c)
		}
	}
	return ""
}

func (w *walker) goImports(n *sitter.Node) {
	var visit func(*sitter.Node)
	visit = func(x *sitter.Node) {
		if x.Type() == "import_spec" {
			imp := strings.Trim(w.text(x.ChildByFieldName("path")), "\"`")
			w.file.Imports = append(w.file.Imports, imp)
			name := w.text(x.ChildByFieldName("name"))
			if name == "" || name == "_" || name == "." {
				name = GoPackageName(imp)
			}
			w.pkgs[name] = true
			return
		}
		for i := 0; i < int(x.NamedChildCount()); i++ {
			visit(x.NamedChild(i))
		}
	}
	visit(n)
}

var majorVersion = regexp.MustCompile(`^v\d+$`)

// GoPackageName guesses the package name of an import path:
// gopkg.in/yaml.v3 -> yaml, go-sdk/mcp -> mcp.
func GoPackageName(imp string) string {
	name := imp[strings.LastIndex(imp, "/")+1:]
	if dir := strings.TrimSuffix(imp, "/"+name); dir != imp && majorVersion.MatchString(name) {
		name = dir[strings.LastIndex(dir, "/")+1:] // example.org/yaml/v3 -> yaml
	}
	if i := strings.Index(name, "."); i > 0 {
		name = name[:i]
	}
	return strings.TrimPrefix(name, "go-")
}

func (w *walker) goReceiverType(recv *sitter.Node) string {
	if recv == nil {
		return ""
	}
	for i := 0; i < int(recv.NamedChildCount()); i++ {
		if p := recv.NamedChild(i); p.Type() == "parameter_declaration" {
			return stripGenerics(strings.TrimLeft(w.text(p.ChildByFieldName("type")), "*"))
		}
	}
	return ""
}

func (w *walker) goFunc(n *sitter.Node, sc scope, recv string) {
	name := w.text(n.ChildByFieldName("name"))
	kind := model.KindFunction
	if recv != "" {
		kind = model.KindMethod
	}
	node := w.emit(sc, kind, name, n)
	body := n.ChildByFieldName("body")
	node.Signature = w.signature(n, body)
	node.Doc = w.leadingComments(n)
	if name != "" && strings.ToUpper(name[:1]) == name[:1] {
		node.Modifiers = append(node.Modifiers, "exported")
	}
	w.selfType = recv
	w.collectCalls(node, body, w.goEnv(n, nil), w.goCallee)
	w.selfType = ""
	node.Hash = w.bodyHash(body)
	node.Complex = w.complexity(body)
	if name == "main" && recv == "" {
		w.file.Patterns = append(w.file.Patterns, "entry-point")
	}
}

func (w *walker) goType(spec, outer *sitter.Node, sc scope) {
	name := w.text(spec.ChildByFieldName("name"))
	t := spec.ChildByFieldName("type")
	kind := model.KindTypedef
	if t != nil {
		switch t.Type() {
		case "struct_type":
			kind = model.KindStruct
		case "interface_type":
			kind = model.KindTrait
		}
	}
	node := w.emit(sc, kind, name, outer)
	node.Doc = w.leadingComments(outer)
	sig := "type " + collapse(w.text(spec))
	if kind == model.KindStruct {
		sig = "type " + name + " struct { " + w.goFields(t) + " }"
	}
	if len(sig) > 500 {
		sig = model.Truncate(sig, 500)
	}
	node.Signature = sig
	if name != "" && strings.ToUpper(name[:1]) == name[:1] {
		node.Modifiers = append(node.Modifiers, "exported")
	}
	if kind == model.KindStruct {
		// embedded fields act like bases (composition by embedding)
		var visit func(*sitter.Node)
		visit = func(x *sitter.Node) {
			if x.Type() == "field_declaration" && x.ChildByFieldName("name") == nil {
				node.Bases = append(node.Bases, stripGenerics(strings.TrimLeft(w.text(x.ChildByFieldName("type")), "*")))
				return
			}
			for i := 0; i < int(x.NamedChildCount()); i++ {
				visit(x.NamedChild(i))
			}
		}
		visit(t)
	}
}

// goFields renders struct fields separated by "; " so they can be parsed
// back for field-type lookups.
func (w *walker) goFields(st *sitter.Node) string {
	var parts []string
	var visit func(*sitter.Node)
	visit = func(x *sitter.Node) {
		if x.Type() == "field_declaration" {
			f := collapse(w.text(x))
			if tag := x.ChildByFieldName("tag"); tag != nil {
				f = strings.TrimSpace(strings.TrimSuffix(f, collapse(w.text(tag))))
			}
			parts = append(parts, f)
			return
		}
		for i := 0; i < int(x.NamedChildCount()); i++ {
			visit(x.NamedChild(i))
		}
	}
	visit(st)
	return strings.Join(parts, "; ")
}
