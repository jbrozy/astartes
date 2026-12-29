package parser

import (
	"maps"
	"regexp"
	"strings"
	"unicode"

	sitter "github.com/smacker/go-tree-sitter"

	"github.com/astartes/astartes/internal/model"
)

// Call extraction with lightweight type inference.
//
// Every call is recorded as "name" or "qual<sep>name". The qualifier is a
// package/module/namespace/type name when it is known at parse time, or a
// deferred type expression that the query layer evaluates against the whole
// index:
//
//	@ret(<call>)        the return type of <call>, e.g. @ret(NewServer)
//	@field(<type>,<f>)  the type of field f of <type>, e.g. @field(Store,inner)
//
// So `self.inner.lock().unwrap().put(k)` in Rust becomes
// "@field(Store,inner)::put", which resolves (after stripping Arc/Mutex) to
// MemBackend::put instead of every method called put.

// CallSite is one call expression.
type CallSite struct {
	Src   string // id of the calling symbol
	Call  string // recorded call (qualified as above)
	Line  int
	Pos   int  // byte offset of the argument list, -1 if there is none
	NArgs int  // -1 when unknown (splats, variadic spreads)
	Recv  bool // called through a receiver (obj.m()), not as a plain/qualified function
}

// calleeFn maps a call node to (recorded call, argument list node, receiver call).
type calleeFn func(n *sitter.Node, env typeEnv) (string, *sitter.Node, bool)

// typeEnv maps local variable names to type expressions.
type typeEnv map[string]string

// strictEnv marks an environment in which a variable that is given two
// different types counts as untyped. Refactoring needs this: the index only
// ranks candidates by the type, an edit relies on it.
const strictEnv = "\x00strict"

func (e typeEnv) set(name, typ string) {
	if old, ok := e[name]; ok && old != typ && e[strictEnv] != "" {
		typ = ""
	}
	e[name] = typ
}

func (w *walker) newEnv() typeEnv {
	env := typeEnv{}
	if w.scan != "" {
		env[strictEnv] = "1"
	}
	return env
}

// memberType records the type of x in "x.name" for the scanned name.
func (w *walker) memberType(n *sitter.Node, env typeEnv) {
	var obj, name *sitter.Node
	typ := ""
	switch n.Type() {
	case "selector_expression":
		obj, name = n.ChildByFieldName("operand"), n.ChildByFieldName("field")
	case "field_expression":
		obj, name = n.ChildByFieldName("value"), n.ChildByFieldName("field")
		if obj == nil {
			obj = n.ChildByFieldName("argument")
		}
	case "attribute":
		obj, name = n.ChildByFieldName("object"), n.ChildByFieldName("attribute")
	default:
		return
	}
	if obj == nil || name == nil {
		return
	}
	if t := name.Type(); (t == "template_method" || t == "template_function") && name.NamedChildCount() > 0 {
		name = name.NamedChild(0)
	}
	if w.text(name) != w.scan {
		return
	}
	switch w.lang {
	case LangGo:
		typ = w.goOperandType(obj, env)
	case LangC, LangCPP:
		typ = w.cOperandType(obj, env)
	case LangRust:
		typ = w.rsOperandType(obj, env)
	case LangPython:
		if f := obj.ChildByFieldName("function"); obj.Type() == "call" && f != nil && w.text(f) == "super" {
			typ = "@super(" + w.selfType + ")"
		} else {
			typ = w.pyOperandType(obj, env)
		}
	}
	w.members[int(name.StartByte())] = typ
}

// collectCalls walks body, sets owner.Calls (deduplicated) and records call
// sites.
func (w *walker) collectCalls(owner *model.Node, body *sitter.Node, env typeEnv, fn calleeFn) {
	if body == nil {
		return
	}
	seen := map[string]bool{}
	var visit func(*sitter.Node, typeEnv)
	visit = func(x *sitter.Node, env typeEnv) {
		if x == nil {
			return
		}
		if x.Type() == "func_literal" && w.lang == LangGo {
			env = w.goEnv(x, env)
		}
		if x.Type() == "token_tree" && w.lang == LangRust {
			// macro arguments are not parsed into expressions: scan the text
			w.tokenTreeCalls(owner, x, env, seen)
			return
		}
		if w.scan != "" {
			w.memberType(x, env)
		}
		if call, args, recv := fn(x, env); call != "" {
			pos := -1
			if args != nil {
				pos = int(args.StartByte())
			}
			w.addCall(owner, seen, CallSite{Src: owner.ID, Call: call, Line: int(x.StartPoint().Row) + 1, Pos: pos, NArgs: countArgs(args), Recv: recv})
		}
		inner := env
		if vars := w.scopes[x.StartByte()]; vars != nil && goScopes[x.Type()] {
			inner = maps.Clone(env)
			maps.Copy(inner, vars)
		}
		for i := 0; i < int(x.NamedChildCount()); i++ {
			if c := x.NamedChild(i); goSeesOuter(x, c) {
				visit(c, env)
			} else {
				visit(c, inner)
			}
		}
	}
	visit(body, env)
}

// maxSites is the number of call sites per file that are recorded one by one.
// Beyond it only the first call of each function to each callee is, which
// keeps the callers of a symbol complete in huge generated files.
const maxSites = 50000

func (w *walker) addCall(owner *model.Node, seen map[string]bool, s CallSite) {
	first := !seen[s.Call]
	seen[s.Call] = true
	if first && len(owner.Calls) < 120 {
		owner.Calls = append(owner.Calls, s.Call)
	}
	if first || len(w.sites) < maxSites {
		w.sites = append(w.sites, s)
	}
}

func countArgs(args *sitter.Node) int {
	if args == nil || args.HasError() {
		return -1
	}
	n := 0
	for i := 0; i < int(args.NamedChildCount()); i++ {
		switch args.NamedChild(i).Type() {
		case "comment", "line_comment", "block_comment":
		case "list_splat", "dictionary_splat", "variadic_argument", "spread_element", "parenthesized_list_splat":
			return -1
		default:
			n++
		}
	}
	return n
}

// NormType reduces a type expression to the name of the type a value
// behaves as: pointers/references/const/mut are dropped and ownership or
// wrapper generics (Box, Arc, Rc, Mutex, RefCell, Option, Result,
// unique_ptr, shared_ptr, Optional, ...) are unwrapped to their first
// argument. Primitive types yield "".
func NormType(s string) string {
	s = strings.TrimSpace(s)
	for i := 0; i < 8; i++ {
		before := s
		for _, p := range []string{"const ", "volatile ", "struct ", "class ", "enum ", "union ", "typename ", "mut ", "dyn ", "impl ", "&mut ", "&", "*", "'static ", "[]"} {
			s = strings.TrimSpace(strings.TrimPrefix(s, p))
		}
		s = strings.TrimSpace(strings.TrimSuffix(strings.TrimSuffix(strings.TrimSpace(strings.TrimSuffix(s, "const")), "*"), "&"))
		if s == before {
			break
		}
	}
	if lt := strings.IndexAny(s, "<["); lt > 0 {
		outer := s[:lt]
		base := outer
		if i := strings.LastIndexAny(base, ":."); i >= 0 {
			base = base[i+1:]
		}
		if wrapperTypes[base] {
			inner := s[lt+1:]
			inner = strings.TrimSuffix(strings.TrimSuffix(inner, ">"), "]")
			return NormType(firstTopLevel(inner))
		}
		s = outer
	}
	s = strings.TrimSpace(s)
	if primitiveTypes[s] || s == "" {
		return ""
	}
	if strings.ContainsAny(s, " (){},;=") {
		return ""
	}
	return s
}

func firstTopLevel(s string) string {
	depth := 0
	for i, r := range s {
		switch r {
		case '<', '[', '(':
			depth++
		case '>', ']', ')':
			depth--
		case ',':
			if depth == 0 {
				return s[:i]
			}
		}
	}
	return s
}

var wrapperTypes = map[string]bool{
	"Box": true, "Rc": true, "Arc": true, "Mutex": true, "RwLock": true, "RefCell": true, "Cell": true, "Option": true,
	"Result": true, "Pin": true, "Cow": true, "MutexGuard": true, "Weak": true, "OnceCell": true, "OnceLock": true,
	"unique_ptr": true, "shared_ptr": true, "weak_ptr": true, "optional": true, "reference_wrapper": true, "atomic": true,
	"Optional": true, "Final": true, "ClassVar": true, "Type": true, "Annotated": true,
}

var primitiveTypes = map[string]bool{
	"int": true, "char": true, "short": true, "long": true, "float": true, "double": true, "bool": true, "void": true,
	"unsigned": true, "signed": true, "size_t": true, "ssize_t": true, "auto": true, "uint8_t": true, "uint16_t": true,
	"uint32_t": true, "uint64_t": true, "int8_t": true, "int16_t": true, "int32_t": true, "int64_t": true,
	"u8": true, "u16": true, "u32": true, "u64": true, "u128": true, "usize": true, "i8": true, "i16": true, "i32": true,
	"i64": true, "i128": true, "isize": true, "f32": true, "f64": true, "str": true, "String": true, "string": true,
	"byte": true, "rune": true, "error": true, "any": true, "interface{}": true, "uint": true, "float32": true,
	"float64": true, "int32": true, "int64": true, "uint32": true, "uint64": true, "dict": true, "list": true,
	"tuple": true, "set": true, "bytes": true, "None": true, "object": true, "Self": false,
}

// isTypeName guesses whether an identifier names a type (PascalCase).
func isTypeName(s string) bool {
	if s == "" {
		return false
	}
	r := []rune(s)
	return unicode.IsUpper(r[0]) && strings.ToUpper(s) != s
}

// retOf builds a deferred return-type expression for a recorded call.
func retOf(call string) string {
	if call == "" {
		return ""
	}
	return "@ret(" + call + ")"
}

// fieldOf builds a deferred field-type expression.
func fieldOf(typ, field string) string {
	if typ == "" || field == "" {
		return ""
	}
	return "@field(" + typ + "," + field + ")"
}

// transparentMethods return (a view of) their receiver: the type of
// x.lock().unwrap() is the type of x after unwrapping wrappers.
var transparentMethods = map[string]bool{
	"unwrap": true, "expect": true, "clone": true, "lock": true, "read": true, "write": true, "borrow": true,
	"borrow_mut": true, "as_ref": true, "as_mut": true, "to_owned": true, "get_mut": true, "deref": true,
	"unwrap_or_default": true, "get": false,
}

// ---------------- Python ----------------

func (w *walker) pyEnv(fn *sitter.Node) typeEnv {
	env := w.newEnv()
	if w.selfType != "" {
		env.set("self", w.selfType)
		env.set("cls", w.selfType)
	}
	if params := fn.ChildByFieldName("parameters"); params != nil {
		for i := 0; i < int(params.NamedChildCount()); i++ {
			p := params.NamedChild(i)
			switch p.Type() {
			case "typed_parameter":
				if p.NamedChildCount() > 0 {
					env.set(w.text(p.NamedChild(0)), NormType(strings.Trim(w.text(p.ChildByFieldName("type")), `"'`)))
				}
			case "typed_default_parameter":
				env.set(w.text(p.ChildByFieldName("name")), NormType(strings.Trim(w.text(p.ChildByFieldName("type")), `"'`)))
			}
		}
	}
	var visit func(*sitter.Node)
	visit = func(x *sitter.Node) {
		if x == nil {
			return
		}
		switch x.Type() {
		case "function_definition", "class_definition", "lambda":
			return
		case "assignment":
			left := x.ChildByFieldName("left")
			if left != nil && left.Type() == "identifier" {
				if t := x.ChildByFieldName("type"); t != nil {
					env.set(w.text(left), NormType(strings.Trim(w.text(t), `"'`)))
				} else if r := x.ChildByFieldName("right"); r != nil {
					if t := w.pyExprType(r, env); t != "" || w.scan != "" {
						env.set(w.text(left), t)
					}
				}
			}
		case "with_item":
			// with Foo() as f:
			if v := x.ChildByFieldName("value"); v != nil && v.Type() == "as_pattern" && v.NamedChildCount() >= 2 {
				if t := w.pyExprType(v.NamedChild(0), env); t != "" || w.scan != "" {
					env.set(w.text(v.NamedChild(int(v.NamedChildCount())-1)), t)
				}
			}
		}
		for i := 0; i < int(x.NamedChildCount()); i++ {
			visit(x.NamedChild(i))
		}
	}
	visit(fn.ChildByFieldName("body"))
	return env
}

func (w *walker) pyExprType(e *sitter.Node, env typeEnv) string {
	switch e.Type() {
	case "call":
		f := e.ChildByFieldName("function")
		if f != nil && f.Type() == "identifier" && isTypeName(w.text(f)) {
			return w.text(f) // constructor
		}
		call, _, _ := w.pyCallee(e, env)
		return retOf(call)
	case "identifier":
		return env[w.text(e)]
	case "attribute":
		return w.pyOperandType(e, env)
	case "await":
		if e.NamedChildCount() > 0 {
			return w.pyExprType(e.NamedChild(0), env)
		}
	}
	return ""
}

// pyOperandType types the object of an attribute access.
func (w *walker) pyOperandType(obj *sitter.Node, env typeEnv) string {
	switch obj.Type() {
	case "identifier":
		name := w.text(obj)
		if w.pkgs[name] {
			return name
		}
		return env[name]
	case "attribute":
		inner := obj.ChildByFieldName("object")
		attr := w.text(obj.ChildByFieldName("attribute"))
		if inner != nil && inner.Type() == "identifier" && w.pkgs[w.text(inner)] {
			return w.text(inner) + "." + attr // os.path
		}
		if t := w.pyOperandType(inner, env); t != "" {
			return fieldOf(t, attr)
		}
	case "call":
		return w.pyExprType(obj, env)
	}
	return ""
}

func lastDotted(s string) string { return s[strings.LastIndexByte(s, '.')+1:] }

func (w *walker) pyCallee(n *sitter.Node, env typeEnv) (string, *sitter.Node, bool) {
	if n.Type() != "call" {
		return "", nil, false
	}
	f := n.ChildByFieldName("function")
	args := n.ChildByFieldName("arguments")
	if f == nil {
		return "", nil, false
	}
	switch f.Type() {
	case "identifier":
		return w.text(f), args, false
	case "attribute":
		attr := w.text(f.ChildByFieldName("attribute"))
		obj := f.ChildByFieldName("object")
		if obj != nil && obj.Type() == "identifier" && w.pkgs[w.text(obj)] {
			return w.qualify(w.text(obj), attr), args, false
		}
		if obj != nil && obj.Type() == "call" {
			if of := obj.ChildByFieldName("function"); of != nil && w.text(of) == "super" {
				return w.qualify("@super("+w.selfType+")", attr), args, true
			}
		}
		if t := w.pyOperandType(obj, env); t != "" {
			if obj.Type() == "attribute" && !strings.HasPrefix(t, "@") && isTypeName(lastDotted(t)) {
				return w.qualify(t, attr), args, false // module.Class.method(obj)
			}
			return w.qualify(t, attr), args, true
		}
		if obj != nil && obj.Type() == "identifier" && isTypeName(w.text(obj)) {
			return w.qualify(w.text(obj), attr), args, false // Class.method(obj)
		}
		return attr, args, true
	}
	return "", nil, false
}

// ---------------- C / C++ ----------------

func (w *walker) cEnv(fn *sitter.Node, fd *sitter.Node) typeEnv {
	env := w.newEnv()
	if w.selfType != "" {
		env.set("this", w.selfType)
	}
	if fd != nil {
		if params := fd.ChildByFieldName("parameters"); params != nil {
			for i := 0; i < int(params.NamedChildCount()); i++ {
				p := params.NamedChild(i)
				if p.Type() == "parameter_declaration" || p.Type() == "optional_parameter_declaration" {
					if name := w.innermostName(p.ChildByFieldName("declarator")); name != "" {
						env.set(name, NormType(w.text(p.ChildByFieldName("type"))))
					}
				}
			}
		}
	}
	var visit func(*sitter.Node)
	visit = func(x *sitter.Node) {
		if x == nil {
			return
		}
		if x.Type() == "lambda_expression" {
			return
		}
		if x.Type() == "declaration" {
			typ := NormType(w.text(x.ChildByFieldName("type")))
			isAuto := strings.TrimSpace(w.text(x.ChildByFieldName("type"))) == "auto"
			for i := 0; i < int(x.NamedChildCount()); i++ {
				d := x.NamedChild(i)
				if d == x.ChildByFieldName("type") {
					continue
				}
				name := w.innermostName(d)
				if name == "" {
					continue
				}
				if isAuto && d.Type() == "init_declarator" {
					if v := d.ChildByFieldName("value"); v != nil {
						env.set(name, w.cExprType(v, env))
					}
				} else if typ != "" {
					env.set(name, typ)
				}
			}
		}
		for i := 0; i < int(x.NamedChildCount()); i++ {
			visit(x.NamedChild(i))
		}
	}
	visit(fn.ChildByFieldName("body"))
	return env
}

func (w *walker) cExprType(e *sitter.Node, env typeEnv) string {
	switch e.Type() {
	case "new_expression":
		return NormType(w.text(e.ChildByFieldName("type")))
	case "call_expression":
		f := e.ChildByFieldName("function")
		if f != nil && f.Type() == "template_function" {
			name := w.text(f.ChildByFieldName("name"))
			if strings.HasSuffix(name, "make_unique") || strings.HasSuffix(name, "make_shared") {
				return NormType(strings.Trim(w.text(f.ChildByFieldName("arguments")), "<>"))
			}
		}
		call, _, _ := w.cCallee(e, env)
		return retOf(call)
	case "identifier":
		return env[w.text(e)]
	case "field_expression", "this":
		return w.cOperandType(e, env)
	}
	return ""
}

func (w *walker) cOperandType(x *sitter.Node, env typeEnv) string {
	switch x.Type() {
	case "this":
		return w.selfType
	case "identifier":
		t, local := env[w.text(x)]
		if !local && w.lang == LangCPP {
			return fieldOf(w.selfType, w.text(x)) // this-> omitted
		}
		return t
	case "field_expression":
		if t := w.cOperandType(x.ChildByFieldName("argument"), env); t != "" {
			return fieldOf(t, w.text(x.ChildByFieldName("field")))
		}
	case "call_expression":
		return w.cExprType(x, env)
	case "parenthesized_expression", "pointer_expression":
		if x.NamedChildCount() > 0 {
			return w.cOperandType(x.NamedChild(int(x.NamedChildCount())-1), env)
		}
	case "subscript_expression":
		// arr[i] -> element type unknown; vectors of T are unwrapped by NormType
		return ""
	}
	return ""
}

func (w *walker) cCallee(n *sitter.Node, env typeEnv) (string, *sitter.Node, bool) {
	if n.Type() != "call_expression" {
		return "", nil, false
	}
	f := n.ChildByFieldName("function")
	args := n.ChildByFieldName("arguments")
	if f == nil {
		return "", nil, false
	}
	switch f.Type() {
	case "identifier":
		return w.text(f), args, false
	case "field_expression":
		field := w.text(f.ChildByFieldName("field"))
		if t := w.cOperandType(f.ChildByFieldName("argument"), env); t != "" {
			return w.qualify(t, field), args, true
		}
		return field, args, true
	case "qualified_identifier":
		name, quals := w.cName(f)
		return w.qualify(strings.Join(quals, "::"), name), args, false
	case "template_function":
		return w.text(f.ChildByFieldName("name")), args, false
	}
	return "", nil, false
}

// ---------------- Rust ----------------

func (w *walker) rsEnv(fn *sitter.Node) typeEnv {
	env := w.newEnv()
	if w.selfType != "" {
		env.set("self", w.selfType)
	}
	if params := fn.ChildByFieldName("parameters"); params != nil {
		for i := 0; i < int(params.NamedChildCount()); i++ {
			p := params.NamedChild(i)
			if p.Type() == "parameter" {
				if name := w.rsPatternName(p.ChildByFieldName("pattern")); name != "" {
					env.set(name, w.rsType(w.text(p.ChildByFieldName("type"))))
				}
			}
		}
	}
	var visit func(*sitter.Node)
	visit = func(x *sitter.Node) {
		if x == nil {
			return
		}
		if x.Type() == "closure_expression" || x.Type() == "function_item" {
			return
		}
		if x.Type() == "let_declaration" {
			name := w.rsPatternName(x.ChildByFieldName("pattern"))
			if name != "" {
				if t := x.ChildByFieldName("type"); t != nil {
					env.set(name, w.rsType(w.text(t)))
				} else if v := x.ChildByFieldName("value"); v != nil {
					if t := w.rsExprType(v, env); t != "" || w.scan != "" {
						env.set(name, t)
					}
				}
			}
		}
		for i := 0; i < int(x.NamedChildCount()); i++ {
			visit(x.NamedChild(i))
		}
	}
	visit(fn.ChildByFieldName("body"))
	return env
}

func (w *walker) rsType(s string) string {
	t := NormType(s)
	if t == "Self" {
		return w.selfType
	}
	return t
}

func (w *walker) rsPatternName(p *sitter.Node) string {
	if p == nil {
		return ""
	}
	switch p.Type() {
	case "identifier":
		return w.text(p)
	case "mut_pattern", "ref_pattern":
		for i := 0; i < int(p.NamedChildCount()); i++ {
			if n := w.rsPatternName(p.NamedChild(i)); n != "" {
				return n
			}
		}
	}
	return ""
}

func (w *walker) rsExprType(e *sitter.Node, env typeEnv) string {
	switch e.Type() {
	case "struct_expression":
		return w.rsType(w.text(e.ChildByFieldName("name")))
	case "call_expression":
		call, _, _ := w.rsCallee(e, env)
		if call == "" {
			return ""
		}
		q, name := SplitCall(call)
		if transparentMethods[name] && q != "" {
			return q
		}
		return retOf(call)
	case "reference_expression", "try_expression", "unary_expression", "parenthesized_expression", "await_expression":
		if e.NamedChildCount() > 0 {
			return w.rsExprType(e.NamedChild(int(e.NamedChildCount())-1), env)
		}
	case "identifier", "self":
		return env[w.text(e)]
	case "field_expression":
		return w.rsOperandType(e, env)
	}
	return ""
}

func (w *walker) rsOperandType(x *sitter.Node, env typeEnv) string {
	switch x.Type() {
	case "self":
		return w.selfType
	case "identifier":
		return env[w.text(x)]
	case "field_expression":
		if t := w.rsOperandType(x.ChildByFieldName("value"), env); t != "" {
			return fieldOf(t, w.text(x.ChildByFieldName("field")))
		}
	default:
		return w.rsExprType(x, env)
	}
	return ""
}

func (w *walker) rsCallee(n *sitter.Node, env typeEnv) (string, *sitter.Node, bool) {
	switch n.Type() {
	case "call_expression":
		f := n.ChildByFieldName("function")
		args := n.ChildByFieldName("arguments")
		for f != nil && f.Type() == "generic_function" {
			f = f.ChildByFieldName("function")
		}
		if f == nil {
			return "", nil, false
		}
		switch f.Type() {
		case "identifier":
			return w.text(f), args, false
		case "field_expression":
			field := w.text(f.ChildByFieldName("field"))
			if t := w.rsOperandType(f.ChildByFieldName("value"), env); t != "" {
				return w.qualify(t, field), args, true
			}
			return field, args, true
		case "scoped_identifier":
			name := w.text(f.ChildByFieldName("name"))
			qual := stripTemplate(w.text(f.ChildByFieldName("path")))
			if qual == "Self" || qual == "self" {
				qual = w.selfType
			}
			return w.qualify(qual, name), args, false
		}
	case "macro_invocation":
		m := w.text(n.ChildByFieldName("macro"))
		if i := strings.LastIndex(m, "::"); i >= 0 {
			m = m[i+2:]
		}
		switch m {
		case "println", "print", "eprintln", "eprint", "format", "write", "writeln", "vec", "assert", "assert_eq", "assert_ne", "debug_assert", "panic", "todo", "unimplemented", "unreachable":
			return "", nil, false // ubiquitous std macros add noise
		}
		return m + "!", nil, false
	}
	return "", nil, false
}

// ---------------- Go ----------------

// goEnv types the parameters and locals of a function or function literal.
// outer holds the variables a literal captures (nil for declarations).
func (w *walker) goEnv(fn *sitter.Node, outer typeEnv) typeEnv {
	env := w.newEnv()
	maps.Copy(env, outer)
	addParams := func(list *sitter.Node) {
		if list == nil {
			return
		}
		for i := 0; i < int(list.NamedChildCount()); i++ {
			p := list.NamedChild(i)
			if p.Type() != "parameter_declaration" && p.Type() != "variadic_parameter_declaration" {
				continue
			}
			t := NormType(w.text(p.ChildByFieldName("type")))
			elem := w.goElemType(p.ChildByFieldName("type"))
			if p.Type() == "variadic_parameter_declaration" {
				elem = t
			}
			for j := 0; j < int(p.NamedChildCount()); j++ {
				if c := p.NamedChild(j); c.Type() == "identifier" {
					env.set(w.text(c), t)
					env.set(w.text(c)+elemOf, elem)
				}
			}
		}
	}
	// declare types a new variable from its value, nil if that is not known
	declare := func(l, r *sitter.Node) {
		if l.Type() != "identifier" {
			return
		}
		t, elem := "", ""
		if r != nil {
			t, elem = w.goExprType(r, env), w.goElemOf(r, env)
		}
		if t != "" || w.scan != "" {
			env.set(w.text(l), t)
		}
		env.set(w.text(l)+elemOf, elem) // not that of a variable it shadows
	}
	addParams(fn.ChildByFieldName("receiver"))
	addParams(fn.ChildByFieldName("parameters"))
	var visit func(*sitter.Node)
	visit = func(x *sitter.Node) {
		if x == nil {
			return
		}
		if x.Type() == "func_literal" {
			return
		}
		switch x.Type() {
		case "short_var_declaration":
			left, right := x.ChildByFieldName("left"), x.ChildByFieldName("right")
			if left == nil || right == nil {
				break
			}
			for i := 0; i < int(left.NamedChildCount()); i++ {
				var r *sitter.Node
				if i == 0 || right.NamedChildCount() == left.NamedChildCount() { // or x, err := f()
					r = right.NamedChild(i)
				}
				declare(left.NamedChild(i), r)
			}
		case "assignment_statement":
			left, right := x.ChildByFieldName("left"), x.ChildByFieldName("right")
			if left != nil && right != nil && right.NamedChildCount() > 0 {
				if right.NamedChildCount() == left.NamedChildCount() {
					for i := 0; i < int(left.NamedChildCount()); i++ {
						if l := left.NamedChild(i); l.Type() == "identifier" {
							if t := w.goExprType(right.NamedChild(i), env); t != "" || w.scan != "" {
								env.set(w.text(l), t)
							}
						}
					}
				} else if l := left.NamedChild(0); l.Type() == "identifier" {
					// x, err := f()
					if t := w.goExprType(right.NamedChild(0), env); t != "" || w.scan != "" {
						env.set(w.text(l), t)
					}
				}
			}
		case "for_statement", "type_switch_statement", "communication_case":
			vars := w.goScopeVars(x, env)
			if vars == nil {
				break
			}
			// the variables exist in this statement only and may shadow others
			outer := typeEnv{}
			for v, t := range vars {
				if old, ok := env[v]; ok {
					outer[v] = old
				}
				env[v] = t
			}
			for i := 0; i < int(x.NamedChildCount()); i++ {
				visit(x.NamedChild(i))
			}
			for v, t := range vars {
				if env[v] != t {
					vars[v] = "" // redeclared with another type in the body
				}
				delete(env, v)
			}
			maps.Copy(env, outer)
			if w.scopes == nil {
				w.scopes = map[uint32]typeEnv{}
			}
			w.scopes[x.StartByte()] = vars
			return
		case "var_spec":
			if t := x.ChildByFieldName("type"); t != nil {
				nt, elem := NormType(w.text(t)), w.goElemType(t)
				for j := 0; j < int(x.NamedChildCount()); j++ {
					if c := x.NamedChild(j); c.Type() == "identifier" {
						env.set(w.text(c), nt)
						env.set(w.text(c)+elemOf, elem)
					}
				}
				break
			}
			// var x = f()
			value, n := x.ChildByFieldName("value"), 0
			if value == nil {
				break
			}
			for j := 0; j < int(x.NamedChildCount()); j++ {
				c := x.NamedChild(j)
				if c.Type() != "identifier" {
					continue
				}
				declare(c, value.NamedChild(n)) // nil beyond the last value
				n++
			}
		}
		for i := 0; i < int(x.NamedChildCount()); i++ {
			visit(x.NamedChild(i))
		}
	}
	visit(fn.ChildByFieldName("body"))
	return env
}

// goScopes are the statements whose variables goScopeVars returns.
var goScopes = map[string]bool{"for_statement": true, "type_switch_statement": true, "communication_case": true}

// goSeesOuter reports whether child c of a statement is evaluated before the
// variables that the statement declares exist.
func goSeesOuter(x, c *sitter.Node) bool {
	switch c.Type() {
	case "range_clause", "receive_statement":
		return true
	case "type_case", "default_case":
		return false
	}
	return x.Type() == "type_switch_statement"
}

// goScopeVars returns the variables that exist only in a range loop, a type
// switch or a case of a select, nil if it declares none.
func (w *walker) goScopeVars(x *sitter.Node, env typeEnv) typeEnv {
	var left *sitter.Node
	switch x.Type() {
	case "for_statement":
		return w.goLoopVars(x, env)
	case "type_switch_statement":
		left = x.ChildByFieldName("alias")
	case "communication_case":
		if r := x.ChildByFieldName("communication"); r != nil && r.Type() == "receive_statement" {
			if left = r.ChildByFieldName("left"); left != nil {
				if op := left.NextSibling(); op == nil || op.Type() != ":=" {
					return nil // assigns to existing variables
				}
			}
		}
	}
	if left == nil {
		return nil
	}
	vars := typeEnv{}
	for i := 0; i < int(left.NamedChildCount()); i++ {
		if v := left.NamedChild(i); v.Type() == "identifier" && w.text(v) != "_" {
			vars[w.text(v)], vars[w.text(v)+elemOf] = "", ""
		}
	}
	return vars
}

// goLoopVars returns the variables that "for k, v := range xs" declares, nil
// for other loops. A type that is not known is "".
func (w *walker) goLoopVars(loop *sitter.Node, env typeEnv) typeEnv {
	for i := 0; i < int(loop.NamedChildCount()); i++ {
		c := loop.NamedChild(i)
		left := c.ChildByFieldName("left")
		if c.Type() != "range_clause" || left == nil {
			continue
		}
		if op := left.NextSibling(); op == nil || op.Type() != ":=" {
			return nil // assigns to existing variables
		}
		vars := typeEnv{}
		for j := 0; j < int(left.NamedChildCount()); j++ {
			v := left.NamedChild(j)
			if v.Type() != "identifier" || w.text(v) == "_" {
				continue
			}
			t := ""
			if r := c.ChildByFieldName("right"); j == 1 && r != nil {
				t = w.goElemOf(r, env)
			}
			vars[w.text(v)], vars[w.text(v)+elemOf] = t, ""
		}
		return vars
	}
	return nil
}

// elemOf marks the entry of a typeEnv that holds the element type of a slice,
// array or map variable.
const elemOf = "[]"

// goElemType returns the type of the values that ranging over a value of a
// slice, array or map type yields, "" for other types.
func (w *walker) goElemType(t *sitter.Node) string {
	if t == nil {
		return ""
	}
	switch t.Type() {
	case "slice_type", "array_type":
		return NormType(w.text(t.ChildByFieldName("element")))
	case "map_type":
		return NormType(w.text(t.ChildByFieldName("value")))
	}
	return ""
}

// goElemOf is goElemType for the type of an expression.
func (w *walker) goElemOf(e *sitter.Node, env typeEnv) string {
	switch e.Type() {
	case "identifier":
		return env[w.text(e)+elemOf]
	case "composite_literal":
		return w.goElemType(e.ChildByFieldName("type"))
	case "slice_expression":
		if op := e.ChildByFieldName("operand"); op != nil {
			return w.goElemOf(op, env)
		}
	case "parenthesized_expression":
		if e.NamedChildCount() > 0 {
			return w.goElemOf(e.NamedChild(0), env)
		}
	case "call_expression":
		f, args := e.ChildByFieldName("function"), e.ChildByFieldName("arguments")
		if f == nil || args == nil || f.Type() != "identifier" || args.NamedChildCount() == 0 {
			break
		}
		switch w.text(f) {
		case "make":
			return w.goElemType(args.NamedChild(0))
		case "append":
			return w.goElemOf(args.NamedChild(0), env)
		}
	}
	return ""
}

func (w *walker) goExprType(e *sitter.Node, env typeEnv) string {
	switch e.Type() {
	case "composite_literal", "type_assertion_expression":
		return NormType(w.text(e.ChildByFieldName("type")))
	case "unary_expression":
		if op := e.ChildByFieldName("operand"); op != nil {
			return w.goExprType(op, env)
		}
	case "call_expression":
		f := e.ChildByFieldName("function")
		if f != nil && f.Type() == "identifier" && w.text(f) == "new" {
			if a := e.ChildByFieldName("arguments"); a != nil && a.NamedChildCount() > 0 {
				return NormType(w.text(a.NamedChild(0)))
			}
		}
		call, _, _ := w.goCallee(e, env)
		return retOf(call)
	case "identifier":
		return env[w.text(e)]
	case "selector_expression":
		return w.goOperandType(e, env)
	}
	return ""
}

func (w *walker) goOperandType(x *sitter.Node, env typeEnv) string {
	switch x.Type() {
	case "identifier":
		name := w.text(x)
		if t, ok := env[name]; ok {
			return t
		}
		if w.pkgs[name] {
			return name
		}
	case "selector_expression":
		op := x.ChildByFieldName("operand")
		field := w.text(x.ChildByFieldName("field"))
		if op != nil && op.Type() == "identifier" && w.pkgs[w.text(op)] && env[w.text(op)] == "" {
			return "" // pkg.Var: type unknown
		}
		if t := w.goOperandType(op, env); t != "" {
			return fieldOf(t, field)
		}
	case "call_expression", "composite_literal", "unary_expression":
		return w.goExprType(x, env)
	case "type_assertion_expression":
		return NormType(w.text(x.ChildByFieldName("type")))
	case "parenthesized_expression":
		if x.NamedChildCount() > 0 {
			return w.goOperandType(x.NamedChild(0), env)
		}
	}
	return ""
}

func (w *walker) goCallee(n *sitter.Node, env typeEnv) (string, *sitter.Node, bool) {
	if n.Type() != "call_expression" {
		return "", nil, false
	}
	f := n.ChildByFieldName("function")
	args := n.ChildByFieldName("arguments")
	if f == nil {
		return "", nil, false
	}
	switch f.Type() {
	case "identifier":
		return w.text(f), args, false
	case "selector_expression":
		field := w.text(f.ChildByFieldName("field"))
		op := f.ChildByFieldName("operand")
		if op != nil && op.Type() == "identifier" && w.pkgs[w.text(op)] && env[w.text(op)] == "" {
			return w.qualify(w.text(op), field), args, false
		}
		if t := w.goOperandType(op, env); t != "" {
			return w.qualify(t, field), args, true
		}
		return field, args, true
	}
	return "", nil, false
}

var (
	ttMethod = regexp.MustCompile(`(?:\b(self|[a-z_]\w*)\s*)?\.\s*([a-z_]\w*)\s*(?:::<[^>]*>)?\(`)
	ttPath   = regexp.MustCompile(`\b([A-Z]\w*)::([a-z_]\w*)\s*\(`)
	ttPlain  = regexp.MustCompile(`(?:^|[^.\w:])([a-z_]\w*)\s*\(`)
)

var rustKeywords = map[string]bool{"if": true, "while": true, "for": true, "match": true, "return": true, "fn": true, "move": true, "loop": true, "in": true, "as": true}

// tokenTreeCalls extracts calls from Rust macro arguments (assert!(x.f()),
// format!("{}", g()), vec![h()]) by scanning the token text.
func (w *walker) tokenTreeCalls(owner *model.Node, tt *sitter.Node, env typeEnv, seen map[string]bool) {
	txt := w.text(tt)
	line := int(tt.StartPoint().Row) + 1
	add := func(call string, off int, recv bool) {
		if call == "" {
			return
		}
		w.addCall(owner, seen, CallSite{Src: owner.ID, Call: call, Line: line + strings.Count(txt[:off], "\n"), Pos: -1, NArgs: -1, Recv: recv})
	}
	for _, m := range ttMethod.FindAllStringSubmatchIndex(txt, -1) {
		name := txt[m[4]:m[5]]
		qual := ""
		if m[2] >= 0 {
			qual = env[txt[m[2]:m[3]]]
		}
		if w.scan == name {
			w.members[int(tt.StartByte())+m[4]] = qual
		}
		add(w.qualify(qual, name), m[0], true)
	}
	for _, m := range ttPath.FindAllStringSubmatchIndex(txt, -1) {
		qual := txt[m[2]:m[3]]
		if qual == "Self" {
			qual = w.selfType
		}
		add(w.qualify(qual, txt[m[4]:m[5]]), m[0], false)
	}
	for _, m := range ttPlain.FindAllStringSubmatchIndex(txt, -1) {
		if name := txt[m[2]:m[3]]; !rustKeywords[name] {
			add(name, m[0], false)
		}
	}
}
