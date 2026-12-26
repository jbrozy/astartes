package parser

import (
	"strings"

	sitter "github.com/smacker/go-tree-sitter"

	"github.com/astartes/astartes/internal/model"
)

func (w *walker) rust(container *sitter.Node, sc scope) {
	if container.Type() == "source_file" {
		w.file.Doc = w.fileHeaderComment(container)
	}
	for i := 0; i < int(container.NamedChildCount()); i++ {
		w.rsItem(container.NamedChild(i), sc)
	}
}

// rsAttrs collects #[...] attributes directly above n.
func (w *walker) rsAttrs(n *sitter.Node) []string {
	var attrs []string
	for p := n.PrevNamedSibling(); p != nil; p = p.PrevNamedSibling() {
		t := p.Type()
		if t == "attribute_item" {
			attrs = append([]string{collapse(w.text(p))}, attrs...)
			continue
		}
		if t == "line_comment" || t == "block_comment" {
			continue
		}
		break
	}
	return attrs
}

func (w *walker) rsDoc(n *sitter.Node) string {
	return w.leadingComments(n, "attribute_item")
}

func (w *walker) rsVisibility(n *sitter.Node) []string {
	var mods []string
	for i := 0; i < int(n.NamedChildCount()); i++ {
		c := n.NamedChild(i)
		switch c.Type() {
		case "visibility_modifier":
			mods = append(mods, collapse(w.text(c)))
		case "function_modifiers":
			for _, f := range strings.Fields(w.text(c)) {
				mods = append(mods, f)
			}
		}
	}
	return mods
}

func (w *walker) rsItem(n *sitter.Node, sc scope) {
	switch n.Type() {
	case "function_item", "function_signature_item":
		w.rsFunction(n, sc)
	case "struct_item", "enum_item", "union_item":
		kind := map[string]model.Kind{"struct_item": model.KindStruct, "enum_item": model.KindEnum, "union_item": model.KindUnion}[n.Type()]
		name := w.text(n.ChildByFieldName("name"))
		node := w.emit(sc, kind, name, n)
		body := n.ChildByFieldName("body")
		node.Signature = w.signature(n, body) + w.rsMembers(body)
		if len(node.Signature) > 500 {
			node.Signature = model.Truncate(node.Signature, 500)
		}
		node.Doc = w.rsDoc(n)
		node.Attrs = w.rsAttrs(n)
		node.Modifiers = w.rsVisibility(n)
		w.rsDerives(node)
	case "trait_item":
		name := w.text(n.ChildByFieldName("name"))
		node := w.emit(sc, model.KindTrait, name, n)
		body := n.ChildByFieldName("body")
		node.Signature = w.signature(n, body)
		node.Doc = w.rsDoc(n)
		node.Attrs = w.rsAttrs(n)
		node.Modifiers = w.rsVisibility(n)
		if b := n.ChildByFieldName("bounds"); b != nil {
			for i := 0; i < int(b.NamedChildCount()); i++ {
				node.Bases = append(node.Bases, stripGenerics(w.text(b.NamedChild(i))))
			}
		}
		if body != nil {
			inner := sc.child(node.ID, name, model.KindTrait)
			for i := 0; i < int(body.NamedChildCount()); i++ {
				w.rsItem(body.NamedChild(i), inner)
			}
		}
	case "impl_item":
		typ := w.text(n.ChildByFieldName("type"))
		trait := w.text(n.ChildByFieldName("trait"))
		typeName := stripGenerics(typ)
		name := "impl " + typeName
		if trait != "" {
			name = "impl " + stripGenerics(trait) + " for " + typeName
		}
		node := w.emit(sc, model.KindImpl, name, n)
		body := n.ChildByFieldName("body")
		node.Signature = w.signature(n, body)
		node.Doc = w.rsDoc(n)
		node.Attrs = w.rsAttrs(n)
		if trait != "" {
			node.Bases = []string{stripGenerics(trait)}
		}
		if strings.HasPrefix(strings.TrimSpace(w.text(n)), "unsafe") {
			node.Modifiers = append(node.Modifiers, "unsafe")
		}
		if body != nil {
			// methods are qualified by the implementing type: Type::method
			inner := sc.child(node.ID, typeName, model.KindImpl)
			for i := 0; i < int(body.NamedChildCount()); i++ {
				w.rsItem(body.NamedChild(i), inner)
			}
		}
	case "mod_item":
		name := w.text(n.ChildByFieldName("name"))
		node := w.emit(sc, model.KindNamespace, name, n)
		node.Signature = w.signature(n, n.ChildByFieldName("body"))
		node.Doc = w.rsDoc(n)
		node.Attrs = w.rsAttrs(n)
		node.Modifiers = w.rsVisibility(n)
		if body := n.ChildByFieldName("body"); body != nil {
			w.rust(body, sc.child(node.ID, name, model.KindNamespace))
		} else {
			w.file.Imports = append(w.file.Imports, "mod "+name)
		}
	case "type_item":
		name := w.text(n.ChildByFieldName("name"))
		node := w.emit(sc, model.KindTypedef, name, n)
		node.Signature = collapse(strings.TrimSuffix(w.text(n), ";"))
		node.Doc = w.rsDoc(n)
	case "macro_definition":
		name := w.text(n.ChildByFieldName("name"))
		node := w.emit(sc, model.KindMacro, name+"!", n)
		node.Signature = "macro_rules! " + name
		node.Doc = w.rsDoc(n)
		node.Attrs = w.rsAttrs(n)
	case "use_declaration":
		if a := n.ChildByFieldName("argument"); a != nil {
			w.file.Imports = append(w.file.Imports, collapse(w.text(a)))
		}
	case "extern_crate_declaration":
		w.file.Imports = append(w.file.Imports, "crate "+w.text(n.ChildByFieldName("name")))
	case "foreign_mod_item":
		if body := n.ChildByFieldName("body"); body != nil {
			for i := 0; i < int(body.NamedChildCount()); i++ {
				w.rsItem(body.NamedChild(i), sc)
			}
		}
	}
}

func (w *walker) rsFunction(n *sitter.Node, sc scope) {
	name := w.text(n.ChildByFieldName("name"))
	kind := model.KindFunction
	if sc.kind == model.KindImpl || sc.kind == model.KindTrait {
		kind = model.KindMethod
	}
	body := n.ChildByFieldName("body")
	if n.Type() == "function_signature_item" {
		kind = model.KindDeclaration
	}
	node := w.emit(sc, kind, name, n)
	node.Signature = w.signature(n, body)
	node.Doc = w.rsDoc(n)
	node.Attrs = w.rsAttrs(n)
	node.Modifiers = w.rsVisibility(n)
	if params := n.ChildByFieldName("parameters"); params != nil && kind == model.KindMethod {
		if !strings.Contains(w.text(params), "self") {
			node.Modifiers = append(node.Modifiers, "static")
		}
	}
	if body != nil {
		w.selfType = sc.typeName
		w.collectCalls(node, body, w.rsEnv(n), w.rsCallee)
		w.selfType = ""
		node.Hash = w.bodyHash(body)
		node.Complex = w.complexity(body)
		if strings.Contains(w.text(body), "unsafe") {
			node.Modifiers = append(node.Modifiers, "uses-unsafe")
		}
	}
	if name == "main" && len(sc.qual) == 0 {
		w.file.Patterns = append(w.file.Patterns, "entry-point")
	}
}

// rsMembers renders struct fields / enum variants compactly.
func (w *walker) rsMembers(body *sitter.Node) string {
	if body == nil {
		return ""
	}
	var parts []string
	for i := 0; i < int(body.NamedChildCount()); i++ {
		c := body.NamedChild(i)
		switch c.Type() {
		case "field_declaration", "enum_variant":
			parts = append(parts, collapse(w.text(c)))
		}
	}
	if len(parts) == 0 {
		return collapse(w.text(body))
	}
	return " { " + strings.Join(parts, ", ") + " }"
}

// rsDerives records derived traits as bases (Debug, Clone, ...).
func (w *walker) rsDerives(n *model.Node) {
	for _, a := range n.Attrs {
		if !strings.HasPrefix(a, "#[derive(") {
			continue
		}
		inner := strings.TrimSuffix(strings.TrimPrefix(a, "#[derive("), ")]")
		for _, d := range strings.Split(inner, ",") {
			if d = stripGenerics(strings.TrimSpace(d)); d != "" {
				n.Bases = append(n.Bases, d)
			}
		}
	}
}
