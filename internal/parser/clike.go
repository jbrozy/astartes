package parser

import (
	"regexp"
	"slices"
	"strings"

	sitter "github.com/smacker/go-tree-sitter"

	"github.com/astartes/astartes/internal/model"
)

// clike walks C and C++ containers (translation units, namespaces, class
// bodies, preprocessor blocks, extern "C" blocks, templates).
func (w *walker) clike(container *sitter.Node, sc scope) {
	if container.Type() == "translation_unit" {
		w.file.Doc = w.fileHeaderComment(container)
	}
	access := ""
	if sc.kind == model.KindClass {
		access = "private"
	}
	for i := 0; i < int(container.NamedChildCount()); i++ {
		n := container.NamedChild(i)
		if n.Type() == "access_specifier" {
			access = strings.TrimSuffix(strings.TrimSpace(w.text(n)), ":")
			continue
		}
		w.cItem(n, sc, n, "", access)
	}
}

// cItem handles one top-level or member item. outer is the node used for
// location/doc (differs from n for templates). prefix is prepended to the
// signature (template parameter lists).
func (w *walker) cItem(n *sitter.Node, sc scope, outer *sitter.Node, prefix, access string) {
	if w.broken {
		// what looks like a declaration may be a statement of a function
		// whose start was not recognised
		switch t := n.Type(); {
		case strings.HasPrefix(t, "preproc_"), t == "ERROR":
		case t == "function_definition":
			fd := findFuncDeclarator(n.ChildByFieldName("declarator"))
			if fd == nil || slices.Contains(cKeywords, w.text(fd.ChildByFieldName("declarator"))) ||
				slices.Contains(cKeywords, w.text(n.ChildByFieldName("type"))) {
				return
			}
		default:
			return
		}
	}
	switch n.Type() {
	case "ERROR":
		if sc.kind != "" {
			return
		}
		if int(n.EndPoint().Row-n.StartPoint().Row) >= partlyLines && !slices.Contains(w.file.Modifiers, PartlyParsed) {
			w.file.Modifiers = append(w.file.Modifiers, PartlyParsed)
		}
		prev := w.broken
		w.broken = true
		defer func() { w.broken = prev }()
		w.clikeChildren(n, sc, access)
	case "preproc_ifdef", "preproc_if", "preproc_else", "preproc_elif", "preproc_elifdef":
		w.clikeChildren(n, sc, access)
	case "linkage_specification":
		prev := w.externC
		w.externC = true
		defer func() { w.externC = prev }()
		if b := n.ChildByFieldName("body"); b != nil {
			if b.Type() == "declaration_list" {
				w.clikeChildren(b, sc, access)
			} else {
				w.cItem(b, sc, b, "", access)
			}
		}
	case "namespace_definition":
		name := w.text(n.ChildByFieldName("name"))
		if name == "" {
			name = "(anonymous)"
		}
		node := w.emit(sc, model.KindNamespace, name, outer)
		node.Signature = "namespace " + name
		node.Doc = w.leadingComments(outer)
		if b := n.ChildByFieldName("body"); b != nil {
			w.clike(b, sc.child(node.ID, name, model.KindNamespace))
		}
	case "template_declaration":
		params := collapse(w.text(n.ChildByFieldName("parameters")))
		for i := 0; i < int(n.NamedChildCount()); i++ {
			c := n.NamedChild(i)
			if c.Type() == "template_parameter_list" {
				continue
			}
			w.cItem(c, sc, outer, strings.TrimSpace(prefix+" template"+params), access)
		}
	case "function_definition":
		w.cFunction(n, sc, outer, prefix, access, true)
	case "declaration", "field_declaration":
		if t := n.ChildByFieldName("type"); t != nil && isRecord(t.Type()) && t.ChildByFieldName("body") != nil {
			w.cRecord(t, sc, outer, prefix, "")
		}
		if fd := findFuncDeclarator(n.ChildByFieldName("declarator")); fd != nil {
			w.cFunction(n, sc, outer, prefix, access, false)
		}
	case "struct_specifier", "class_specifier", "union_specifier", "enum_specifier":
		if n.ChildByFieldName("body") != nil {
			w.cRecord(n, sc, outer, prefix, "")
		}
	case "type_definition":
		w.cTypedef(n, sc, outer)
	case "alias_declaration":
		name := w.text(n.ChildByFieldName("name"))
		node := w.emit(sc, model.KindTypedef, name, outer)
		node.Signature = strings.TrimSpace(prefix + " " + collapse(strings.TrimSuffix(w.text(n), ";")))
		node.Doc = w.leadingComments(outer)
	case "preproc_include":
		p := w.text(n.ChildByFieldName("path"))
		w.file.Imports = append(w.file.Imports, strings.Trim(p, `"<>`))
	case "preproc_def", "preproc_function_def":
		name := w.text(n.ChildByFieldName("name"))
		if isIncludeGuard(name) {
			return
		}
		node := w.emit(sc, model.KindMacro, name, outer)
		sig := "#define " + name + w.text(n.ChildByFieldName("parameters"))
		if v := collapse(cComments.ReplaceAllString(w.text(n.ChildByFieldName("value")), " ")); len(v) >= 120 {
			sig += " …"
		} else if v != "" {
			sig += " " + v
		}
		node.Signature = sig
		node.Doc = w.leadingComments(outer)
		if node.Doc == "" {
			node.Doc = w.trailingComment(n)
		}
	}
}

// PartlyParsed marks files with a long stretch of code at file level that
// could not be parsed: symbols and calls may be missing.
const PartlyParsed = "partly-parsed"

const partlyLines = 20

var cKeywords = []string{"if", "else", "for", "while", "switch", "do", "return", "case", "goto", "sizeof"}

func (w *walker) clikeChildren(n *sitter.Node, sc scope, access string) {
	for i := 0; i < int(n.NamedChildCount()); i++ {
		c := n.NamedChild(i)
		if c.Type() == "access_specifier" {
			access = strings.TrimSuffix(strings.TrimSpace(w.text(c)), ":")
			continue
		}
		w.cItem(c, sc, c, "", access)
	}
}

func isRecord(t string) bool {
	return t == "struct_specifier" || t == "class_specifier" || t == "union_specifier" || t == "enum_specifier"
}

var cComments = regexp.MustCompile(`(?s)/\*.*?\*/`)

func isIncludeGuard(name string) bool {
	u := strings.ToUpper(name)
	return name == u && (strings.HasSuffix(u, "_H") || strings.HasSuffix(u, "_H_") || strings.HasSuffix(u, "_HPP") ||
		strings.HasSuffix(u, "_HPP_") || strings.HasSuffix(u, "_H__") || strings.HasSuffix(u, "_INCLUDED"))
}

// findFuncDeclarator descends a declarator chain to the function_declarator.
func findFuncDeclarator(d *sitter.Node) *sitter.Node {
	for d != nil {
		switch d.Type() {
		case "function_declarator":
			// a function pointer variable looks like (*name)(args)
			if inner := d.ChildByFieldName("declarator"); inner != nil && inner.Type() == "parenthesized_declarator" {
				return nil
			}
			return d
		case "pointer_declarator", "reference_declarator", "attributed_declarator":
			next := d.ChildByFieldName("declarator")
			if next == nil && d.NamedChildCount() > 0 {
				next = d.NamedChild(int(d.NamedChildCount()) - 1)
			}
			d = next
		default:
			return nil
		}
	}
	return nil
}

// innermostName returns the identifier at the bottom of a declarator chain.
func (w *walker) innermostName(d *sitter.Node) string {
	for d != nil {
		switch d.Type() {
		case "identifier", "type_identifier", "field_identifier", "primitive_type":
			return w.text(d)
		}
		next := d.ChildByFieldName("declarator")
		if next == nil {
			if d.NamedChildCount() == 0 {
				return ""
			}
			next = d.NamedChild(0)
		}
		d = next
	}
	return ""
}

// cName resolves a function name node into its last component and any
// qualifiers (Foo::Bar::baz -> baz, [Foo, Bar]).
func (w *walker) cName(n *sitter.Node) (string, []string) {
	var quals []string
	for n != nil && n.Type() == "qualified_identifier" {
		if s := n.ChildByFieldName("scope"); s != nil {
			quals = append(quals, stripTemplate(w.text(s)))
		}
		n = n.ChildByFieldName("name")
	}
	if n == nil {
		return "", quals
	}
	if n.Type() == "template_function" {
		return w.text(n.ChildByFieldName("name")), quals
	}
	return collapse(w.text(n)), quals
}

func stripTemplate(s string) string {
	if i := strings.Index(s, "<"); i >= 0 {
		return s[:i]
	}
	return s
}

var cModifierWords = []string{"static", "inline", "virtual", "constexpr", "explicit", "extern", "override", "final", "noexcept", "friend", "consteval"}

func (w *walker) cFunction(n *sitter.Node, sc scope, outer *sitter.Node, prefix, access string, hasBody bool) {
	fd := findFuncDeclarator(n.ChildByFieldName("declarator"))
	if fd == nil {
		return
	}
	name, quals := w.cName(fd.ChildByFieldName("declarator"))
	if name == "" {
		return
	}
	fsc := sc
	if w.lang == LangC && sc.kind != "" {
		// C has no member functions: unknown macros in a struct made the
		// parser lose track of its end
		fsc = scope{parentID: w.file.ID}
	}
	for _, q := range quals {
		fsc = fsc.child(sc.parentID, q, model.KindClass)
	}
	kind := model.KindFunction
	if fsc.inType() {
		kind = model.KindMethod
	}
	body := n.ChildByFieldName("body")
	flat := strings.ReplaceAll(collapse(w.text(n)), " ", "")
	if body == nil && !strings.HasSuffix(flat, "=default;") && !strings.HasSuffix(flat, "=default") {
		hasBody = false
	}
	if !hasBody {
		kind = model.KindDeclaration
	}
	node := w.emit(fsc, kind, name, outer)
	sig := w.signature(n, body)
	if prefix != "" {
		sig = prefix + " " + sig
	}
	node.Signature = sig
	node.Doc = w.leadingComments(outer)
	if node.Doc == "" && !hasBody {
		node.Doc = w.trailingComment(n)
	}
	words := strings.FieldsFunc(sig, func(r rune) bool { return r == ' ' || r == '(' || r == ')' || r == '*' || r == '&' })
	for _, m := range cModifierWords {
		if slices.Contains(words, m) {
			node.Modifiers = append(node.Modifiers, m)
		}
	}
	if strings.Contains(prefix, "template") {
		node.Modifiers = append(node.Modifiers, "template")
	}
	if w.externC && !slices.Contains(node.Modifiers, "extern") {
		node.Modifiers = append(node.Modifiers, "extern")
	}
	if strings.HasSuffix(flat, "=0;") || strings.HasSuffix(flat, "=0") {
		node.Modifiers = append(node.Modifiers, "pure-virtual")
	}
	if strings.HasSuffix(flat, "=delete;") {
		node.Modifiers = append(node.Modifiers, "deleted")
	}
	if access != "" && access != "public" {
		node.Modifiers = append(node.Modifiers, access)
	}
	if tn := fsc.typeName; tn != "" {
		switch {
		case name == tn:
			node.Modifiers = append(node.Modifiers, "constructor")
		case name == "~"+tn:
			node.Modifiers = append(node.Modifiers, "destructor")
		}
	}
	if strings.HasPrefix(name, "operator") {
		node.Modifiers = append(node.Modifiers, "operator")
	}
	if hasBody {
		prevSelf := w.selfType
		w.selfType = fsc.typeName
		w.collectCalls(node, body, w.cEnv(n, fd), w.cCallee)
		w.selfType = prevSelf
		node.Hash = w.bodyHash(body)
		node.Complex = w.complexity(body)
		if name == "main" && len(fsc.qual) == 0 {
			w.file.Patterns = append(w.file.Patterns, "entry-point")
		}
	}
}

// cRecord emits struct/class/union/enum. alias names an unnamed record
// (typedef struct { ... } alias;).
func (w *walker) cRecord(n *sitter.Node, sc scope, outer *sitter.Node, prefix, alias string) *model.Node {
	last, quals := w.cName(n.ChildByFieldName("name")) // struct Outer::Inner {...}
	name := stripTemplate(last)
	for _, q := range quals {
		sc = sc.child(sc.parentID, q, model.KindClass)
	}
	if name == "" {
		name = alias
	}
	if name == "" {
		name = "(anonymous)"
	}
	var kind model.Kind
	switch n.Type() {
	case "struct_specifier":
		kind = model.KindStruct
	case "class_specifier":
		kind = model.KindClass
	case "union_specifier":
		kind = model.KindUnion
	default:
		kind = model.KindEnum
	}
	node := w.emit(sc, kind, name, outer)
	node.Doc = w.leadingComments(outer)
	body := n.ChildByFieldName("body")
	head := w.signature(n, body)
	if prefix != "" {
		head = prefix + " " + head
		node.Modifiers = append(node.Modifiers, "template")
	}
	// base classes
	for i := 0; i < int(n.NamedChildCount()); i++ {
		c := n.NamedChild(i)
		if c.Type() != "base_class_clause" {
			continue
		}
		for j := 0; j < int(c.NamedChildCount()); j++ {
			b := c.NamedChild(j)
			switch b.Type() {
			case "access_specifier", "virtual":
				continue
			}
			node.Bases = append(node.Bases, stripGenerics(w.text(b)))
		}
	}
	node.Signature = head
	if m := w.cMembers(body); m != "" {
		node.Signature += " { " + m + " }"
	}
	if len(node.Signature) > 500 {
		node.Signature = model.Truncate(node.Signature, 500)
	}
	if body != nil && kind != model.KindEnum {
		// C structs are plain data; treat them as types that hold methods
		// only in C++ (where struct == class).
		inner := sc.child(node.ID, name, model.KindClass)
		w.clikeRecordBody(body, inner, kind)
	}
	return node
}

func (w *walker) clikeRecordBody(body *sitter.Node, sc scope, kind model.Kind) {
	access := "public"
	if kind == model.KindClass {
		access = "private"
	}
	for i := 0; i < int(body.NamedChildCount()); i++ {
		c := body.NamedChild(i)
		if c.Type() == "access_specifier" {
			access = strings.TrimSuffix(strings.TrimSpace(w.text(c)), ":")
			continue
		}
		w.cItem(c, sc, c, "", access)
	}
}

// cMembers renders data members / enumerators compactly.
func (w *walker) cMembers(body *sitter.Node) string {
	if body == nil {
		return ""
	}
	var parts []string
	for i := 0; i < int(body.NamedChildCount()); i++ {
		c := body.NamedChild(i)
		switch c.Type() {
		case "field_declaration":
			if findFuncDeclarator(c.ChildByFieldName("declarator")) != nil {
				continue
			}
			if t := c.ChildByFieldName("type"); t != nil && isRecord(t.Type()) && t.ChildByFieldName("body") != nil {
				parts = append(parts, t.Type()[:strings.Index(t.Type(), "_")]+" "+w.text(t.ChildByFieldName("name"))+"{…}")
				continue
			}
			parts = append(parts, collapse(strings.TrimSuffix(w.text(c), ";")))
		case "enumerator":
			parts = append(parts, w.text(c.ChildByFieldName("name")))
		}
	}
	return strings.Join(parts, "; ")
}

func (w *walker) cTypedef(n *sitter.Node, sc scope, outer *sitter.Node) {
	t := n.ChildByFieldName("type")
	var names []string
	for i := 0; i < int(n.NamedChildCount()); i++ {
		c := n.NamedChild(i)
		if c == t || c.Type() == "type_qualifier" {
			continue
		}
		if nm := w.innermostName(c); nm != "" {
			names = append(names, nm)
		}
	}
	if len(names) == 0 {
		return
	}
	if t != nil && isRecord(t.Type()) && t.ChildByFieldName("body") != nil {
		recName := w.text(t.ChildByFieldName("name"))
		w.cRecord(t, sc, outer, "", names[0])
		if recName == "" || recName == names[0] {
			return
		}
	}
	node := w.emit(sc, model.KindTypedef, names[0], outer)
	sig := collapse(strings.TrimSuffix(w.text(n), ";"))
	if len(sig) > 300 {
		sig = model.Truncate(sig, 300)
	}
	node.Signature = sig
	node.Doc = w.leadingComments(outer)
	if node.Doc == "" {
		node.Doc = w.trailingComment(n)
	}
}

// fileHeaderComment returns the first comment block of a file when it
// starts at the top (license headers are kept short).
func (w *walker) fileHeaderComment(root *sitter.Node) string {
	if root.NamedChildCount() == 0 {
		return ""
	}
	var parts []string
	for i := 0; i < int(root.NamedChildCount()); i++ {
		c := root.NamedChild(i)
		if c.Type() != "comment" && c.Type() != "line_comment" && c.Type() != "block_comment" {
			break
		}
		txt := w.text(c)
		if w.lang == LangRust && !strings.HasPrefix(txt, "//!") && !strings.HasPrefix(txt, "/*!") {
			break
		}
		parts = append(parts, txt)
	}
	doc := cleanComment(strings.Join(parts, "\n"))
	low := strings.ToLower(doc)
	if strings.Contains(low, "copyright") || strings.Contains(low, "license") || strings.Contains(low, "spdx") {
		return "" // license boilerplate carries no meaning for understanding
	}
	return doc
}
