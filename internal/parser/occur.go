package parser

import (
	"bytes"
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	sitter "github.com/smacker/go-tree-sitter"

	"github.com/astartes/astartes/internal/model"
)

// Role is what an occurrence of a name is syntactically.
type Role int

const (
	RolePlain  Role = iota // unqualified use
	RoleDef                // name in a definition or declaration of a function, type or macro
	RoleMember             // obj.name, obj->name
	RoleScoped             // pkg.name, module.name, Scope::name
	RoleImport             // name listed in an import
	RoleLocal              // variable, parameter, field, label or key that happens to have the name
	RoleText               // comment or docstring
	RoleString             // string literal
)

// Occurrence is one place where a name occurs, with its byte range.
type Occurrence struct {
	Start, End, Line int
	Role             Role
	// Qual is the text before the name (RoleMember, RoleScoped) or the
	// module it is imported from (RoleImport).
	Qual string
	// Bound is the index of the occurrence that binds a plain use locally (a
	// variable, parameter or nested definition), or -1.
	Bound int
	// Rebound marks names that a definition and an assignment in the same
	// scope both bind; which one is meant depends on the order of execution.
	Rebound bool
	// Field marks a RoleLocal that declares a struct field.
	Field bool
	// Top marks a RoleLocal that binds the name at file level.
	Top bool
	// Args is the argument list if the name is called here.
	Args *List
	// Params is the parameter list of a RoleDef.
	Params *List
	// Type is the receiver's type expression of a RoleMember, "" if unknown.
	Type string
	// TypeIdent marks a name in a type position, Macro a Rust macro name.
	TypeIdent, Macro bool
	// Raw marks names in the arguments of a Rust macro, which are not parsed.
	Raw bool
	// Inactive marks a name in a branch of #if that was left out to parse the
	// rest of the file, where it is unclear what the name is.
	Inactive bool
	// Key marks the key of a composite literal or a keyword argument.
	Key bool
	// Assigned marks an attribute that is assigned to (obj.name = x).
	Assigned bool
}

// List is an argument or parameter list. Open and Close are the byte offsets
// of its parentheses.
type List struct {
	Open, Close int
	Items       []Item // without the receiver (self, cls, &self)
	Recv        int    // end offset of the receiver, 0 if there is none
	// Text marks lists split textually (macro bodies and macro arguments).
	Text bool
	// Opaque lists cannot be mapped to positions: splats, syntax errors.
	Opaque bool
	// Named is set when an argument is passed by keyword.
	Named bool
}

// Item is one argument or parameter. Text is set when its source range alone
// is not a complete parameter (the a in Go's "a, b int").
type Item struct {
	Start, End int
	Text       string
}

// Import is one name bound by an import.
type Import struct {
	Local  string // name in this file; "*" for wildcard imports
	Module string // imported package or module path
	Name   string // imported name, "" when Module itself is bound
}

// Scan holds all occurrences of one name in a file.
type Scan struct {
	Symbols     []*model.Node
	Occurrences []Occurrence
	Imports     []Import
	Package     string // Go package name
}

// Scan finds every occurrence of name in a file, comments and strings
// included.
func (p *Parser) Scan(ctx context.Context, lang Lang, relPath string, src []byte, name string) (*Scan, error) {
	tl := language(lang)
	if tl == nil {
		return nil, fmt.Errorf("unsupported language %q", lang)
	}
	p.p.SetLanguage(tl)
	tree, macros, hidden, err := p.parseTree(ctx, lang, src)
	if err != nil {
		return nil, err
	}
	defer tree.Close()
	w, _ := newWalk(lang, relPath, src, tree.RootNode(), name)
	s := &occScan{w: w, name: name, word: regexp.MustCompile(`\b` + regexp.QuoteMeta(name) + `\b`)}
	s.collectImports(tree.RootNode())
	s.visit(tree.RootNode())
	for _, m := range macros {
		for _, t := range s.word.FindAllIndex(src[m[0]:m[1]], -1) {
			s.occ = append(s.occ, Occurrence{Start: m[0] + t[0], End: m[0] + t[1], Line: 1 + bytes.Count(src[:m[0]+t[0]], []byte("\n")), Bound: -1})
		}
	}
	s.hidden(hidden)
	s.bind()
	return &Scan{Symbols: w.out, Occurrences: s.occ, Imports: s.imports, Package: s.pkg}, nil
}

// binding is the range in which occurrence occ hides outer meanings of the name.
type binding struct{ start, end, occ int }

type occScan struct {
	w        *walker
	name     string
	word     *regexp.Regexp
	occ      []Occurrence
	bindings []binding
	imports  []Import
	pkg      string
}

func (s *occScan) text(n *sitter.Node) string { return s.w.text(n) }

func is(a, b *sitter.Node) bool { return a != nil && b != nil && a.Equal(b) }

func field(p *sitter.Node, name string, n *sitter.Node) bool { return is(p.ChildByFieldName(name), n) }

// ancestor returns the nearest ancestor of one of the given types.
func ancestor(n *sitter.Node, types ...string) *sitter.Node {
	for p := n.Parent(); p != nil; p = p.Parent() {
		if slices.Contains(types, p.Type()) {
			return p
		}
	}
	return nil
}

func (s *occScan) visit(n *sitter.Node) {
	t := n.Type()
	switch {
	case identTypes[t] || t == "label_name":
		if s.text(n) == s.name {
			s.identifier(n)
		}
		return
	case t == "comment" || t == "line_comment" || t == "block_comment":
		s.words(n, RoleText)
		return
	case t == "preproc_arg":
		s.macroBody(n)
		return
	case t == "string_content" || t == "interpreted_string_literal" || t == "raw_string_literal" ||
		(t == "string_literal" || t == "string") && n.NamedChildCount() == 0:
		s.words(n, s.stringRole(n))
		return
	}
	for i := 0; i < int(n.ChildCount()); i++ {
		s.visit(n.Child(i))
	}
}

// stringRole tells docstrings and Python names in strings (__all__, quoted
// annotations) from ordinary strings.
func (s *occScan) stringRole(n *sitter.Node) Role {
	if s.w.lang != LangPython {
		return RoleString
	}
	str := n
	if n.Type() == "string_content" {
		str = n.Parent()
	}
	if p := str.Parent(); p != nil && p.Type() == "expression_statement" {
		return RoleText
	}
	if a := ancestor(str, "assignment", "augmented_assignment"); a != nil && s.text(a.ChildByFieldName("left")) == "__all__" {
		return RolePlain
	}
	if ancestor(str, "type") != nil {
		return RolePlain
	}
	return RoleString
}

func (s *occScan) words(n *sitter.Node, role Role) {
	txt, base := s.text(n), int(n.StartByte())
	for _, m := range s.word.FindAllStringIndex(txt, -1) {
		s.occ = append(s.occ, Occurrence{Start: base + m[0], End: base + m[1],
			Line: int(n.StartPoint().Row) + 1 + strings.Count(txt[:m[0]], "\n"), Role: role, Bound: -1})
	}
}

var (
	memberBefore = regexp.MustCompile(`([\w\])]*)\s*(?:\.|->)\s*$`)
	scopeBefore  = regexp.MustCompile(`((?:\w+\s*::\s*)*\w*)\s*::\s*$`)
)

// macroBody handles the unparsed replacement text of C macros.
func (s *occScan) macroBody(n *sitter.Node) {
	txt, base := s.text(n), int(n.StartByte())
	param := false
	if p := n.Parent(); p != nil {
		if ps := p.ChildByFieldName("parameters"); ps != nil {
			param = s.word.MatchString(s.text(ps))
		}
	}
	for _, m := range s.word.FindAllStringIndex(txt, -1) {
		if inQuotes(txt[:m[0]]) {
			continue
		}
		o := Occurrence{Start: base + m[0], End: base + m[1], Line: int(n.StartPoint().Row) + 1 + strings.Count(txt[:m[0]], "\n"), Bound: -1}
		if param {
			o.Role = RoleLocal
		} else if q := memberBefore.FindStringSubmatch(txt[:m[0]]); q != nil {
			o.Role, o.Qual = RoleMember, q[1]
		} else if q := scopeBefore.FindStringSubmatch(txt[:m[0]]); q != nil {
			o.Role, o.Qual = RoleScoped, q[1]
		}
		o.Args = s.textList(o.End, base+len(txt))
		s.occ = append(s.occ, o)
	}
}

func inQuotes(before string) bool {
	q := false
	for i := 0; i < len(before); i++ {
		switch before[i] {
		case '\\':
			i++
		case '"':
			q = !q
		}
	}
	return q
}

// textList parses a parenthesised list that starts at or after pos in text
// tree-sitter does not parse (macro bodies and macro arguments).
func (s *occScan) textList(pos, limit int) *List {
	src := s.w.src
	for pos < limit && (src[pos] == ' ' || src[pos] == '\t') {
		pos++
	}
	if pos >= limit || src[pos] != '(' {
		return nil
	}
	l := &List{Open: pos, Close: -1, Text: true}
	depth, start := 0, pos+1
	add := func(end int) {
		a, b := start, end
		for a < b && strings.IndexByte(" \t\r\n\\", src[a]) >= 0 {
			a++
		}
		for b > a && strings.IndexByte(" \t\r\n\\", src[b-1]) >= 0 {
			b--
		}
		if a < b {
			l.Items = append(l.Items, Item{Start: a, End: b})
		}
	}
	for i := pos; i < limit; i++ {
		switch src[i] {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			if depth--; depth == 0 {
				add(i)
				l.Close = i
				return l
			}
		case ',':
			if depth == 1 {
				add(i)
				start = i + 1
			}
		case '"':
			for i++; i < limit && src[i] != '"'; i++ {
				if src[i] == '\\' {
					i++
				}
			}
		case '\'':
			// a character literal; Rust lifetimes have no closing quote
			if i+2 < limit && src[i+1] == '\\' {
				for i += 2; i < limit && src[i] != '\''; i++ {
				}
			} else if i+2 < limit && src[i+2] == '\'' {
				i += 2
			}
		}
	}
	return nil
}

func (s *occScan) identifier(n *sitter.Node) {
	o := Occurrence{Start: int(n.StartByte()), End: int(n.EndByte()), Line: int(n.StartPoint().Row) + 1, Bound: -1,
		Type: s.w.members[int(n.StartByte())], TypeIdent: n.Type() == "type_identifier"}
	idx := len(s.occ)
	hide := func(scope *sitter.Node, from int) {
		if scope == nil {
			return
		}
		s.bindings = append(s.bindings, binding{max(from, int(scope.StartByte())), int(scope.EndByte()), idx})
	}
	switch s.w.lang {
	case LangGo:
		s.goRole(n, &o, hide)
	case LangC, LangCPP:
		s.cRole(n, &o, hide)
	case LangPython:
		s.pyRole(n, &o, hide)
	case LangRust:
		s.rsRole(n, &o, hide)
	}
	if o.Role != RoleDef && o.Role != RoleLocal && o.Role != RoleImport {
		s.call(n, &o)
	}
	s.occ = append(s.occ, o)
}

// bind links plain uses to the innermost local binding around them.
func (s *occScan) bind() {
	defs, locals := map[[2]int]int{}, map[[2]int]bool{}
	for _, b := range s.bindings {
		if s.occ[b.occ].Role == RoleDef {
			defs[[2]int{b.start, b.end}] = b.occ
		} else {
			locals[[2]int{b.start, b.end}] = true
		}
	}
	for _, b := range s.bindings {
		if _, ok := defs[[2]int{b.start, b.end}]; ok && s.occ[b.occ].Role == RoleLocal {
			s.occ[b.occ].Rebound = true
		}
	}
	for i := range s.occ {
		o := &s.occ[i]
		if o.Role != RolePlain {
			continue
		}
		best := -1
		for j, b := range s.bindings {
			if b.occ == i || o.Start < b.start || o.Start >= b.end {
				continue
			}
			if d := s.occ[b.occ]; s.w.lang == LangRust && d.Role == RoleDef && d.Macro != o.Macro {
				continue // macros have a namespace of their own
			}
			if best < 0 || b.end-b.start <= s.bindings[best].end-s.bindings[best].start {
				best = j
			}
		}
		if best >= 0 {
			b := s.bindings[best]
			o.Bound = b.occ
			if d, ok := defs[[2]int{b.start, b.end}]; ok {
				o.Bound, o.Rebound = d, locals[[2]int{b.start, b.end}]
			}
		}
	}
}

// call sets the argument list of a called name.
func (s *occScan) call(n *sitter.Node, o *Occurrence) {
	cur := n
	for p := cur.Parent(); p != nil; p = cur.Parent() {
		switch p.Type() {
		case "selector_expression", "field_expression":
			if !field(p, "field", cur) {
				return
			}
		case "attribute":
			if !field(p, "attribute", cur) {
				return
			}
		case "scoped_identifier", "qualified_identifier", "template_function", "template_method":
			if !field(p, "name", cur) {
				return
			}
		case "generic_function":
			if !field(p, "function", cur) {
				return
			}
		case "call_expression", "call":
			if !field(p, "function", cur) {
				return
			}
			o.Args = s.list(p.ChildByFieldName("arguments"))
			return
		case "token_tree":
			next := cur.NextSibling()
			if next != nil && s.text(next) == "!" {
				o.Macro = true
				next = next.NextSibling()
			}
			if next != nil && next.Type() == "token_tree" {
				o.Args = s.textList(int(next.StartByte()), int(next.EndByte()))
			}
			return
		case "macro_invocation":
			o.Macro = field(p, "macro", cur)
			for i := 0; o.Macro && i < int(p.NamedChildCount()); i++ {
				if c := p.NamedChild(i); c.Type() == "token_tree" {
					o.Args = s.textList(int(c.StartByte()), int(c.EndByte()))
				}
			}
			return
		default:
			return
		}
		cur = p
	}
}

// list reads an argument or parameter list node.
func (s *occScan) list(n *sitter.Node) *List {
	if n == nil || n.EndByte()-n.StartByte() < 2 {
		return nil
	}
	l := &List{Open: int(n.StartByte()), Close: int(n.EndByte()) - 1, Opaque: n.HasError()}
	if n.Type() == "generator_expression" {
		l.Opaque = true
	}
	for i := 0; i < int(n.NamedChildCount()); i++ {
		c := n.NamedChild(i)
		it := Item{Start: int(c.StartByte()), End: int(c.EndByte())}
		switch c.Type() {
		case "self_parameter":
			l.Recv = it.End
			continue
		case "comment", "line_comment", "block_comment", "attribute_item":
			continue
		case "list_splat", "dictionary_splat", "variadic_argument", "parameter_pack_expansion":
			l.Opaque = true
		case "keyword_argument":
			l.Named = true
		case "list_splat_pattern", "dictionary_splat_pattern", "keyword_separator", "positional_separator", "variadic_parameter":
			l.Named = true
		case "parameter_declaration":
			if s.w.lang != LangGo && c.ChildByFieldName("declarator") == nil && s.text(c) == "void" {
				continue // f(void) takes nothing
			}
			if s.w.lang == LangGo && s.goGroup(l, c) {
				continue
			}
		}
		l.Items = append(l.Items, it)
	}
	return l
}

// goGroup adds the parameters of a group ("a, b int") one by one.
func (s *occScan) goGroup(l *List, c *sitter.Node) bool {
	typ := c.ChildByFieldName("type")
	var names []*sitter.Node
	for i := 0; i < int(c.NamedChildCount()); i++ {
		if x := c.NamedChild(i); !is(x, typ) && x.Type() == "identifier" {
			names = append(names, x)
		}
	}
	if typ == nil || len(names) < 2 {
		return false
	}
	for i, x := range names {
		it := Item{Start: int(x.StartByte()), End: int(x.EndByte()), Text: s.text(x) + " " + s.text(typ)}
		if i == len(names)-1 {
			it.End = int(c.EndByte())
		}
		l.Items = append(l.Items, it)
	}
	return true
}

// nested hides outer meanings when a definition sits inside a function or an
// inline module.
func (s *occScan) nested(def *sitter.Node, hide func(*sitter.Node, int)) {
	for p := def.Parent(); p != nil; p = p.Parent() {
		switch p.Type() {
		case "class_definition", "impl_item", "trait_item", "class_specifier", "struct_specifier":
			return // members are not visible as plain names
		case "function_definition", "function_item", "mod_item":
			hide(p.ChildByFieldName("body"), 0)
			return
		}
	}
}

// ---------------- Go ----------------

func (s *occScan) goRole(n *sitter.Node, o *Occurrence, hide func(*sitter.Node, int)) {
	p := n.Parent()
	funcBody := func() *sitter.Node {
		if f := ancestor(n, "function_declaration", "method_declaration", "func_literal", "function_type", "method_elem", "method_spec"); f != nil {
			return f.ChildByFieldName("body")
		}
		return nil
	}
	local := func(decl *sitter.Node, from uint32) {
		o.Role = RoleLocal
		scope := ancestor(decl, "block", "if_statement", "for_statement", "expression_switch_statement",
			"type_switch_statement", "expression_case", "default_case", "type_case", "communication_case")
		o.Top = scope == nil
		hide(scope, int(from))
	}
	switch p.Type() {
	case "function_declaration", "method_declaration", "method_elem", "method_spec":
		if field(p, "result", n) {
			return // func f() T
		}
		o.Role = RoleDef
		o.Params = s.list(p.ChildByFieldName("parameters"))
	case "type_spec", "type_alias":
		if field(p, "name", n) {
			o.Role = RoleDef
		}
	case "parameter_declaration", "variadic_parameter_declaration", "type_parameter_declaration":
		if !field(p, "type", n) {
			o.Role = RoleLocal
			hide(funcBody(), 0)
		}
	case "var_spec", "const_spec":
		if !field(p, "type", n) {
			local(p, p.EndByte())
		}
	case "field_declaration":
		if !field(p, "type", n) {
			o.Role, o.Field = RoleLocal, true
		}
	case "package_clause", "import_spec", "labeled_statement", "goto_statement", "break_statement", "continue_statement":
		o.Role = RoleLocal
	case "selector_expression":
		if field(p, "field", n) {
			o.Role, o.Qual = RoleMember, s.text(p.ChildByFieldName("operand"))
			if s.imported(o.Qual) {
				o.Role = RoleScoped
			}
		}
	case "qualified_type":
		if field(p, "name", n) {
			o.Role, o.Qual = RoleScoped, s.text(p.ChildByFieldName("package"))
		}
	case "literal_element":
		if k := p.Parent(); k != nil && k.Type() == "keyed_element" && is(k.NamedChild(0), p) {
			o.Role, o.Key = RoleLocal, true
		}
	case "expression_list":
		g := p.Parent()
		switch {
		case g == nil:
		case g.Type() == "short_var_declaration" && field(g, "left", p):
			local(g, g.EndByte())
		case g.Type() == "range_clause" && field(g, "left", p) && strings.Contains(s.text(g), ":="):
			local(g, g.EndByte())
		case g.Type() == "type_switch_statement" && field(g, "alias", p):
			o.Role = RoleLocal
			hide(g, int(p.EndByte()))
		}
	}
	if n.Type() == "label_name" {
		o.Role = RoleLocal
	}
}

func (s *occScan) imported(local string) bool {
	for _, i := range s.imports {
		if i.Local == local {
			return true
		}
	}
	return false
}

// ---------------- C / C++ ----------------

func (s *occScan) cRole(n *sitter.Node, o *Occurrence, hide func(*sitter.Node, int)) {
	p := n.Parent()
	switch p.Type() {
	case "field_expression":
		if field(p, "field", n) {
			o.Role, o.Qual = RoleMember, s.text(p.ChildByFieldName("argument"))
			return
		}
	case "template_method":
		if g := p.Parent(); g != nil && g.Type() == "field_expression" {
			o.Role, o.Qual = RoleMember, s.text(g.ChildByFieldName("argument"))
			return
		}
	case "field_designator", "labeled_statement", "goto_statement", "enumerator", "namespace_definition":
		if !field(p, "value", n) {
			o.Role = RoleLocal
			return
		}
	case "preproc_params":
		o.Role = RoleLocal
		return
	case "preproc_def", "preproc_function_def":
		o.Role = RoleDef
		o.Params = s.list(p.ChildByFieldName("parameters"))
		return
	case "struct_specifier", "class_specifier", "union_specifier", "enum_specifier":
		if field(p, "name", n) && p.ChildByFieldName("body") != nil {
			o.Role = RoleDef
		}
		return
	case "alias_declaration":
		if field(p, "name", n) {
			o.Role = RoleDef
			return
		}
	case "type_parameter_declaration", "optional_type_parameter_declaration":
		o.Role = RoleLocal
		if t := ancestor(n, "template_declaration"); t != nil {
			hide(t, int(n.EndByte()))
		}
		return
	}
	// climb the declarator chain: is this the name being declared?
	cur, fn, fnNode, qual := n, false, (*sitter.Node)(nil), []string{}
	indirect := false
	for q := cur.Parent(); q != nil; q = cur.Parent() {
		switch q.Type() {
		case "qualified_identifier":
			if !field(q, "name", cur) {
				return
			}
			if sc := q.ChildByFieldName("scope"); sc != nil {
				qual = append([]string{stripTemplate(s.text(sc))}, qual...)
			}
		case "destructor_name", "template_function", "template_type":
			if q.Type() != "destructor_name" && !field(q, "name", cur) {
				return
			}
		case "function_declarator":
			if !field(q, "declarator", cur) {
				return
			}
			if fnNode == nil {
				fn, fnNode = !indirect, q
			}
		case "parenthesized_declarator":
			if fnNode == nil {
				indirect = true
			}
		case "pointer_declarator", "reference_declarator", "array_declarator", "attributed_declarator", "init_declarator":
			if d := q.ChildByFieldName("declarator"); d != nil && !is(d, cur) {
				goto use
			}
		case "function_definition":
			if isDeclarator(q, cur) && fn {
				o.Role = RoleDef
				o.Params = s.list(fnNode.ChildByFieldName("parameters"))
				return
			}
			goto use
		case "declaration", "field_declaration":
			if !isDeclarator(q, cur) {
				goto use
			}
			if fn {
				o.Role = RoleDef
				o.Params = s.list(fnNode.ChildByFieldName("parameters"))
				return
			}
			o.Role, o.Field = RoleLocal, q.Type() == "field_declaration"
			if !o.Field {
				scope := ancestor(q, "compound_statement", "for_statement", "if_statement", "while_statement", "case_statement")
				o.Top = scope == nil
				hide(scope, int(cur.EndByte()))
			}
			return
		case "parameter_declaration", "optional_parameter_declaration", "variadic_parameter_declaration":
			if !isDeclarator(q, cur) {
				goto use
			}
			o.Role = RoleLocal
			if f := ancestor(q, "function_definition", "lambda_expression"); f != nil && ancestor(q, "compound_statement") == nil || f != nil && f.Type() == "lambda_expression" {
				hide(f.ChildByFieldName("body"), 0)
			}
			return
		case "for_range_loop":
			if isDeclarator(q, cur) {
				o.Role = RoleLocal
				hide(q.ChildByFieldName("body"), 0)
				return
			}
			goto use
		case "type_definition":
			if !field(q, "type", cur) {
				o.Role = RoleDef
				return
			}
			goto use
		default:
			goto use
		}
		cur = q
	}
use:
	if len(qual) > 0 {
		o.Role, o.Qual = RoleScoped, strings.Join(qual, "::")
	}
}

// isDeclarator reports whether c is one of the declarators of decl.
func isDeclarator(decl, c *sitter.Node) bool {
	return !field(decl, "type", c) && !field(decl, "value", c) && !field(decl, "default_value", c) &&
		!field(decl, "right", c) && !field(decl, "body", c)
}

// ---------------- Python ----------------

func (s *occScan) pyRole(n *sitter.Node, o *Occurrence, hide func(*sitter.Node, int)) {
	p := n.Parent()
	local := func() {
		o.Role = RoleLocal
		if f := ancestor(n, "function_definition", "class_definition", "lambda"); f == nil {
			o.Top = true
		} else if f.Type() != "class_definition" {
			hide(f.ChildByFieldName("body"), 0)
		}
	}
	switch p.Type() {
	case "function_definition", "class_definition":
		if field(p, "name", n) {
			o.Role = RoleDef
			o.Params = s.list(p.ChildByFieldName("parameters"))
			if o.Params != nil {
				s.dropSelf(p, o.Params)
			}
			s.nested(p, hide)
			return
		}
	case "parameters", "lambda_parameters":
		local()
		return
	case "default_parameter", "typed_default_parameter":
		if field(p, "name", n) {
			local()
		}
		return
	case "typed_parameter":
		if !field(p, "type", n) {
			local()
		}
		return
	case "keyword_argument":
		if field(p, "name", n) {
			o.Role, o.Key = RoleLocal, true
		}
		return
	case "attribute":
		if field(p, "attribute", n) {
			o.Role, o.Qual = RoleMember, s.text(p.ChildByFieldName("object"))
			if s.imported(o.Qual) {
				o.Role = RoleScoped
			}
			if a := p.Parent(); a != nil && (a.Type() == "assignment" || a.Type() == "augmented_assignment") {
				o.Assigned = field(a, "left", p)
			}
		}
		return
	case "dotted_name":
		imp := ancestor(p, "import_from_statement", "import_statement")
		if imp == nil {
			return
		}
		if imp.Type() == "import_from_statement" && ancestor(p, "relative_import") == nil && !field(imp, "module_name", p) {
			o.Role, o.Qual = RoleImport, s.text(imp.ChildByFieldName("module_name"))
			return
		}
		o.Role = RoleLocal
		o.Top = imp.Type() == "import_statement" && is(imp, p.Parent()) && is(p.NamedChild(0), n)
		return
	case "aliased_import":
		o.Role, o.Top = RoleLocal, true
		// "from m import x as x" re-exports x: both names change together
		if imp := p.Parent(); imp != nil && imp.Type() == "import_from_statement" && s.text(p.ChildByFieldName("name")) == s.name {
			o.Role, o.Qual = RoleImport, s.text(imp.ChildByFieldName("module_name"))
		}
		return
	case "global_statement", "nonlocal_statement":
		return
	case "as_pattern_target":
		local()
		return
	case "named_expression":
		if field(p, "name", n) {
			local()
		}
		return
	}
	// assignment and loop targets, possibly nested in patterns
	cur := n
	for q := p; q != nil; q = cur.Parent() {
		switch q.Type() {
		case "pattern_list", "tuple_pattern", "list_pattern", "list_splat_pattern", "dictionary_splat_pattern":
			if g := q.Parent(); g != nil && (g.Type() == "parameters" || g.Type() == "lambda_parameters" || g.Type() == "typed_parameter") {
				local()
				return
			}
			cur = q
			continue
		case "assignment", "augmented_assignment", "for_statement":
			if field(q, "left", cur) {
				local()
			}
		case "for_in_clause":
			if field(q, "left", cur) {
				o.Role = RoleLocal
				hide(q.Parent(), 0)
			}
		}
		return
	}
}

// dropSelf removes the receiver from a method's parameters.
func (s *occScan) dropSelf(fn *sitter.Node, l *List) {
	cls := fn.Parent()
	if cls != nil && cls.Type() == "decorated_definition" {
		for i := 0; i < int(cls.NamedChildCount()); i++ {
			if d := cls.NamedChild(i); d.Type() == "decorator" && strings.Contains(s.text(d), "staticmethod") {
				return
			}
		}
		cls = cls.Parent()
	}
	if cls == nil || cls.Type() != "block" || cls.Parent() == nil || cls.Parent().Type() != "class_definition" {
		return
	}
	if len(l.Items) > 0 {
		l.Recv = l.Items[0].End
		l.Items = l.Items[1:]
	}
}

// ---------------- Rust ----------------

func (s *occScan) rsRole(n *sitter.Node, o *Occurrence, hide func(*sitter.Node, int)) {
	p := n.Parent()
	switch p.Type() {
	case "function_item", "function_signature_item":
		if field(p, "name", n) {
			o.Role = RoleDef
			o.Params = s.list(p.ChildByFieldName("parameters"))
			s.nested(p, hide)
			return
		}
	case "struct_item", "enum_item", "union_item", "trait_item", "type_item", "macro_definition":
		if field(p, "name", n) {
			o.Macro = p.Type() == "macro_definition"
			o.Role = RoleDef
			s.nested(p, hide)
			return
		}
	case "const_item", "static_item":
		if field(p, "name", n) {
			o.Role = RoleLocal
			scope := ancestor(p, "block", "mod_item")
			o.Top = scope == nil
			hide(scope, 0)
			return
		}
	case "mod_item", "enum_variant", "lifetime", "label", "field_initializer":
		if !field(p, "value", n) {
			o.Role = RoleLocal
			return
		}
	case "shorthand_field_initializer":
		o.Role = RoleLocal
		return
	case "field_declaration":
		if field(p, "name", n) {
			o.Role, o.Field = RoleLocal, true
			return
		}
	case "field_expression":
		if field(p, "field", n) {
			o.Role, o.Qual = RoleMember, s.text(p.ChildByFieldName("value"))
		}
		return
	case "scoped_identifier", "scoped_type_identifier":
		if field(p, "name", n) {
			o.Role, o.Qual = RoleScoped, stripTemplate(s.text(p.ChildByFieldName("path")))
			if use := ancestor(n, "use_declaration"); use != nil {
				o.Qual = s.usePath(n)
				if s.useLeaf(p) || isTypeName(s.name) {
					o.Role = RoleImport
				} else {
					o.Role = RoleLocal // a module on the way
				}
			}
			return
		}
		if ancestor(n, "use_declaration") != nil {
			o.Role = RoleLocal
		}
		return
	case "use_list", "use_declaration":
		o.Role, o.Qual = RoleImport, s.usePath(n)
		return
	case "use_as_clause":
		if field(p, "alias", n) {
			o.Role, o.Top = RoleLocal, true
		} else {
			o.Role, o.Qual = RoleImport, s.usePath(n)
		}
		return
	case "scoped_use_list", "use_wildcard":
		o.Role = RoleLocal
		return
	case "token_tree":
		o.Raw = true
		var before []string
		for q := n.PrevSibling(); q != nil && len(before) < 8; q = q.PrevSibling() {
			t := s.text(q)
			if len(before)%2 == 0 && t != "." && t != "::" {
				break
			}
			if len(before)%2 == 1 && q.Type() == "token_tree" {
				t = ""
			}
			before = append([]string{t}, before...)
		}
		if k := len(before); k > 0 {
			q := ""
			if k > 1 {
				q = before[k-2]
			}
			if before[k-1] == "." {
				o.Role, o.Qual = RoleMember, q
			} else {
				o.Role, o.Qual = RoleScoped, strings.TrimSuffix(strings.Join(before, ""), "::")
			}
		}
		return
	case "closure_parameters":
		o.Role = RoleLocal
		if c := ancestor(n, "closure_expression"); c != nil {
			hide(c.ChildByFieldName("body"), 0)
		}
		return
	}
	// patterns: a lower-case name in one binds a variable
	if n.Type() != "shorthand_field_identifier" && (n.Type() != "identifier" || strings.ToLower(s.name[:1]) != s.name[:1]) {
		return
	}
	cur := n
	for q := p; q != nil; q = cur.Parent() {
		switch q.Type() {
		case "tuple_struct_pattern":
			if field(q, "type", cur) {
				return
			}
		case "tuple_pattern", "struct_pattern", "field_pattern", "ref_pattern", "mut_pattern", "reference_pattern",
			"captured_pattern", "or_pattern", "slice_pattern":
		case "match_pattern":
			if field(q, "condition", cur) {
				return
			}
			o.Role = RoleLocal
			hide(ancestor(q, "match_arm"), int(n.EndByte()))
			return
		case "parameter":
			if field(q, "pattern", cur) {
				o.Role = RoleLocal
				if f := ancestor(q, "function_item", "closure_expression"); f != nil {
					hide(f.ChildByFieldName("body"), 0)
				}
			}
			return
		case "let_declaration":
			if field(q, "pattern", cur) {
				o.Role = RoleLocal
				hide(ancestor(q, "block"), int(q.EndByte()))
			}
			return
		case "let_condition":
			if field(q, "pattern", cur) {
				o.Role = RoleLocal
				hide(ancestor(q, "if_expression", "while_expression", "match_arm"), int(q.EndByte()))
			}
			return
		case "for_expression":
			if field(q, "pattern", cur) {
				o.Role = RoleLocal
				hide(q.ChildByFieldName("body"), 0)
			}
			return
		default:
			return
		}
		cur = q
	}
}

// useLeaf reports whether a scoped path is what a use declaration imports.
func (s *occScan) useLeaf(p *sitter.Node) bool {
	g := p.Parent()
	switch g.Type() {
	case "use_declaration", "use_list":
		return true
	case "use_as_clause":
		return field(g, "path", p)
	}
	return false
}

// usePath returns the module path in front of a name in a use declaration,
// including the prefixes of enclosing use lists.
func (s *occScan) usePath(n *sitter.Node) string {
	var parts []string
	for cur, p := n, n.Parent(); p != nil && p.Type() != "use_declaration"; cur, p = p, p.Parent() {
		if p.Type() == "scoped_identifier" && field(p, "name", cur) || p.Type() == "scoped_use_list" && field(p, "list", cur) {
			if q := p.ChildByFieldName("path"); q != nil {
				parts = append([]string{s.text(q)}, parts...)
			}
		}
	}
	return strings.Join(parts, "::")
}

// ---------------- imports ----------------

func (s *occScan) collectImports(root *sitter.Node) {
	add := func(local, module, name string) {
		s.imports = append(s.imports, Import{Local: local, Module: module, Name: name})
	}
	var visit func(n *sitter.Node)
	visit = func(n *sitter.Node) {
		switch n.Type() {
		case "package_clause":
			s.pkg = strings.TrimSpace(strings.TrimPrefix(s.text(n), "package"))
			return
		case "import_spec":
			mod := strings.Trim(s.text(n.ChildByFieldName("path")), "\"`")
			local := s.text(n.ChildByFieldName("name"))
			if local == "" {
				local = GoPackageName(mod)
			}
			add(local, mod, "")
			return
		case "import_statement":
			for i := 0; i < int(n.NamedChildCount()); i++ {
				c := n.NamedChild(i)
				if c.Type() == "aliased_import" {
					add(s.text(c.ChildByFieldName("alias")), s.text(c.ChildByFieldName("name")), "")
				} else {
					add(s.text(c), s.text(c), "")
				}
			}
			return
		case "import_from_statement":
			m := n.ChildByFieldName("module_name")
			for i := 0; i < int(n.NamedChildCount()); i++ {
				c := n.NamedChild(i)
				switch {
				case is(c, m):
				case c.Type() == "aliased_import":
					add(s.text(c.ChildByFieldName("alias")), s.text(m), s.text(c.ChildByFieldName("name")))
				case c.Type() == "wildcard_import":
					add("*", s.text(m), "*")
				case c.Type() == "dotted_name":
					add(s.text(c), s.text(m), s.text(c))
				}
			}
			return
		case "use_wildcard":
			prefix := s.usePath(n)
			if n.NamedChildCount() > 0 {
				prefix = strings.TrimPrefix(prefix+"::"+s.text(n.NamedChild(0)), "::")
			}
			add("*", prefix, "*")
			return
		case "extern_crate_declaration":
			nm := s.text(n.ChildByFieldName("name"))
			local := nm
			if a := n.ChildByFieldName("alias"); a != nil {
				local = s.text(a)
			}
			add(local, nm, "")
			return
		case "use_declaration":
			for i := 0; i < int(n.NamedChildCount()); i++ {
				s.rsUse(n.NamedChild(i), add, visit)
			}
			return
		}
		for i := 0; i < int(n.NamedChildCount()); i++ {
			visit(n.NamedChild(i))
		}
	}
	visit(root)
}

func (s *occScan) rsUse(n *sitter.Node, add func(local, module, name string), visit func(*sitter.Node)) {
	switch n.Type() {
	case "identifier":
		add(s.text(n), s.usePath(n), s.text(n))
	case "scoped_identifier":
		nm := n.ChildByFieldName("name")
		add(s.text(nm), s.usePath(nm), s.text(nm))
	case "use_as_clause":
		nm := n.ChildByFieldName("path")
		if nm != nil && nm.Type() == "scoped_identifier" {
			nm = nm.ChildByFieldName("name")
		}
		if nm != nil {
			add(s.text(n.ChildByFieldName("alias")), s.usePath(nm), s.text(nm))
		}
	case "use_wildcard":
		visit(n)
	case "scoped_use_list":
		s.rsUse(n.ChildByFieldName("list"), add, visit)
	case "use_list":
		for i := 0; i < int(n.NamedChildCount()); i++ {
			s.rsUse(n.NamedChild(i), add, visit)
		}
	}
}
