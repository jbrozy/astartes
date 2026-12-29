package query

import (
	"path"
	"regexp"
	"slices"
	"strings"

	"github.com/astartes/astartes/internal/model"
	"github.com/astartes/astartes/internal/parser"
)

// Type evaluation for deferred call qualifiers (see parser/calls.go).
//
// The parser records receiver types it can infer locally and defers the
// rest as @ret(call) / @field(type,field) expressions. Here they are
// evaluated against the index: return types come from signatures, field
// types from struct/class member lists, and base classes / traits are
// followed so that circle.area() resolves to Shape::area when Circle does
// not override it.

// typeCache memoises evaluations for one index generation.
type typeCache struct {
	gen   uint64
	eval  map[string]evalResult
	bases map[string][]string
	types map[string]bool          // answers of isRepoType by language and name
	syms  map[string][]*model.Node // short name -> symbols (lazy)
	space map[string]bool          // names of C++ namespaces, set with syms
	mods  map[string]bool          // "lang name" of namespaces and modules, set with syms
}

// symbolsNamed returns all symbols with a short name, from an in-memory
// index loaded once per index generation.
func (e *Engine) symbolsNamed(names []string) []*model.Node {
	c := e.cache()
	e.mu.Lock()
	idx := c.syms
	e.mu.Unlock()
	if idx == nil {
		all, _ := e.st.AllSymbols("")
		idx = make(map[string][]*model.Node, len(all))
		space, mods := map[string]bool{}, map[string]bool{}
		for _, s := range all {
			if s.Kind == model.KindNamespace && langGroup(s.Lang) == "c" {
				for _, name := range strings.Split(s.Name, "::") { // namespace a::b
					space[name] = true
				}
			}
			if s.Kind == model.KindNamespace {
				mods[s.Lang+" "+s.Name] = true
			}
			if s.Kind == model.KindNamespace || s.Kind == model.KindImpl {
				continue
			}
			idx[s.Name] = append(idx[s.Name], s)
		}
		e.mu.Lock()
		c.syms, c.space, c.mods = idx, space, mods
		e.mu.Unlock()
	}
	var out []*model.Node
	seen := map[string]bool{}
	for _, n := range names {
		if seen[n] {
			continue
		}
		seen[n] = true
		out = append(out, idx[n]...)
	}
	return out
}

// isNamespace reports whether a C++ namespace has this name.
func (e *Engine) isNamespace(name string) bool {
	e.symbolsNamed(nil) // fills the cache
	c := e.cache()
	e.mu.Lock()
	defer e.mu.Unlock()
	return c.space[name]
}

type evalResult struct {
	t     string
	known bool
}

func (e *Engine) cache() *typeCache {
	e.mu.Lock()
	defer e.mu.Unlock()
	g := e.ix.Generation()
	if e.tc == nil || e.tc.gen != g {
		e.tc = &typeCache{gen: g, eval: map[string]evalResult{}, bases: map[string][]string{}, types: map[string]bool{}}
	}
	return e.tc
}

// qualMatch reports whether a recorded call qualifier can refer to n.
// Unknown inferred types fall back to name-based matching.
func (e *Engine) qualMatch(qual string, n *model.Node) bool {
	if qual == "" {
		return true
	}
	if strings.HasPrefix(qual, "@super(") {
		t := strings.TrimSuffix(strings.TrimPrefix(qual, "@super("), ")")
		for _, b := range e.allBases(t) {
			if e.scopeNames(n)[b] {
				return true
			}
		}
		return false
	}
	t, known := e.evalType(qual, n.Lang, 0)
	if !known {
		return true
	}
	return e.typeCovers(t, n)
}

// knownReceiver reports whether the type behind a call qualifier is known, so
// that a match by qualMatch is more than a match by name.
func (e *Engine) knownReceiver(qual, lang string) bool {
	if qual == "" {
		return false
	}
	if strings.HasPrefix(qual, "@super(") {
		return true
	}
	_, known := e.evalType(qual, lang, 0)
	return known
}

// typeCovers reports whether a member of type t (or of one of its bases)
// can be n.
func (e *Engine) typeCovers(t string, n *model.Node) bool {
	if t == external {
		return false
	}
	if n.Lang == "rust" && e.rustStd(t) {
		return false
	}
	names := e.scopeNames(n)
	seg := lastSeg(t)
	if names[seg] {
		if n.Lang == "go" {
			if i := strings.LastIndex(t, "."); i >= 0 {
				pkg := lastSeg(t[:i])
				return pkg == e.goPackage(n) || names[pkg]
			}
		}
		return true
	}
	for _, b := range e.allBases(seg) {
		if names[b] {
			return true
		}
	}
	return false
}

// rustStd reports whether a path such as io::Error starts in the standard
// library and not in a module of the repository.
func (e *Engine) rustStd(t string) bool {
	first, _, ok := strings.Cut(strings.TrimPrefix(t, "::"), "::")
	if !ok {
		return false
	}
	switch first {
	case "std", "core", "alloc":
		return true
	case "cell", "char", "cmp", "collections", "env", "ffi", "fmt", "fs", "hash", "io", "iter", "mem", "net", "num",
		"ops", "path", "process", "ptr", "rc", "slice", "str", "string", "sync", "thread", "time":
	default:
		return false
	}
	files, _ := e.st.FilePaths()
	for _, f := range files {
		if strings.HasSuffix(f, ".rs") && (strings.TrimSuffix(path.Base(f), ".rs") == first || path.Base(path.Dir(f)) == first) {
			return false
		}
	}
	return !slices.ContainsFunc(e.inlineMods(), func(m *model.Node) bool { return m.Name == first })
}

// allBases returns the transitive bases of a type name.
func (e *Engine) allBases(t string) []string {
	c := e.cache()
	e.mu.Lock()
	if b, ok := c.bases[t]; ok {
		e.mu.Unlock()
		return b
	}
	e.mu.Unlock()
	var out []string
	seen := map[string]bool{t: true}
	queue := []string{t}
	for len(queue) > 0 && len(out) < 32 {
		cur := queue[0]
		queue = queue[1:]
		bs, _ := e.st.BasesOf(cur)
		for _, b := range bs {
			if !seen[b] {
				seen[b] = true
				out = append(out, b)
				queue = append(queue, b)
			}
		}
	}
	e.mu.Lock()
	c.bases[t] = out
	e.mu.Unlock()
	return out
}

// evalType evaluates a qualifier to a type (or package) name. known is
// false when the expression cannot be resolved.
func (e *Engine) evalType(expr, lang string, depth int) (string, bool) {
	if !strings.HasPrefix(expr, "@") {
		return expr, true
	}
	if depth > 6 {
		return "", false
	}
	c := e.cache()
	key := lang + "\x00" + expr
	e.mu.Lock()
	r, ok := c.eval[key]
	e.mu.Unlock()
	if ok {
		return r.t, r.known
	}
	t, known := e.evalUncached(expr, lang, depth)
	e.mu.Lock()
	c.eval[key] = evalResult{t, known}
	e.mu.Unlock()
	return t, known
}

func (e *Engine) evalUncached(expr, lang string, depth int) (string, bool) {
	switch {
	case strings.HasPrefix(expr, "@field(") && strings.HasSuffix(expr, ")"):
		inner := expr[len("@field(") : len(expr)-1]
		i := lastTopLevelComma(inner)
		if i < 0 {
			return "", false
		}
		owner, field := inner[:i], inner[i+1:]
		ot, ok := e.evalType(owner, lang, depth+1)
		if !ok || ot == "" {
			return "", false
		}
		if ot == external {
			return external, true
		}
		ft := e.fieldType(ot, field, lang, 0)
		if ft == "" && !e.isRepoType(ot, lang) {
			return external, true // field of a library type
		}
		return ft, ft != ""
	case strings.HasPrefix(expr, "@ret(") && strings.HasSuffix(expr, ")"):
		call := expr[len("@ret(") : len(expr)-1]
		qual, name := parser.SplitCall(call)
		tq := ""
		if qual != "" {
			var ok bool
			tq, ok = e.evalType(qual, lang, depth+1)
			if !ok {
				return "", false
			}
			if tq == external {
				return external, true
			}
		}
		syms := e.symbolsNamed([]string{name})
		var rets []string
		seen := map[string]bool{}
		cands := 0
		for _, s := range syms {
			if s.Lang != lang || !(s.Kind.IsCallable() || s.Kind == model.KindDeclaration) {
				continue
			}
			if tq != "" && !e.typeCovers(tq, s) {
				continue
			}
			if tq == "" && s.Kind == model.KindMethod && lang != "cpp" && lang != "python" {
				continue // a plain call is a function, not a method
			}
			cands++
			if rt := returnType(s); rt != "" && !seen[rt] {
				seen[rt] = true
				rets = append(rets, rt)
			}
		}
		if len(rets) == 1 {
			return rets[0], true
		}
		if cands == 0 && (tq == "" || !e.isRepoType(tq, lang)) {
			return external, true // the callee is not in the repo, so its result is foreign
		}
		return "", false
	}
	return "", false
}

// external marks a value of a type defined outside the repository.
const external = "~external"

// isRepoType reports whether t names a type (or Go package / Python
// module) defined in the repository.
func (e *Engine) isRepoType(t, lang string) bool {
	seg := lastSeg(t)
	c, key := e.cache(), lang+" "+seg
	e.mu.Lock()
	is, ok := c.types[key]
	e.mu.Unlock()
	if !ok {
		is = e.findRepoType(seg, lang)
		e.mu.Lock()
		c.types[key] = is
		e.mu.Unlock()
	}
	return is
}

func (e *Engine) findRepoType(seg, lang string) bool {
	for _, n := range e.symbolsNamed([]string{seg}) {
		if n.Lang == lang && n.Kind.IsType() {
			return true
		}
	}
	c := e.cache()
	e.mu.Lock()
	mod := c.mods[lang+" "+seg]
	e.mu.Unlock()
	if mod {
		return true
	}
	if lang == "go" || lang == "python" {
		files, _ := e.st.FilePaths()
		for _, f := range files {
			if path.Base(path.Dir(f)) == seg || strings.TrimSuffix(path.Base(f), path.Ext(f)) == seg {
				return true
			}
		}
	}
	return false
}

// prettyCall renders a recorded call with its evaluated receiver type:
// "@field(MemBackend,map)::get" -> "HashMap::get", unknown -> "?.get".
func (e *Engine) prettyCall(c, lang string) string {
	qual, name := parser.SplitCall(c)
	if !strings.HasPrefix(qual, "@") {
		return c
	}
	sep := "::"
	if lang == "go" || lang == "python" {
		sep = "."
	}
	if t, ok := e.evalType(qual, lang, 0); ok && t != external && t != "" {
		return t + sep + name
	}
	return "?" + sep + name
}

func lastTopLevelComma(s string) int {
	depth := 0
	for i := len(s) - 1; i >= 0; i-- {
		switch s[i] {
		case ')':
			depth++
		case '(':
			depth--
		case ',':
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

// selfOf returns the enclosing type name of a method.
func selfOf(n *model.Node) string {
	sep := "::"
	if n.Lang == "go" || n.Lang == "python" {
		sep = "."
	}
	parts := strings.Split(n.QualName, sep)
	if len(parts) >= 2 {
		return parts[len(parts)-2]
	}
	return ""
}

var cDeclNoise = regexp.MustCompile(`\b(static|inline|virtual|explicit|constexpr|consteval|extern|friend|__attribute__\(\([^)]*\)\)|[A-Z][A-Z0-9_]*_(?:EXPORT\w*|EXTERN|API|PUBLIC|DECL|IMPORT|INLINE|UNUSED)|template\s*<[^>]*>)\s*`)

// returnType extracts the (normalised) return type from a signature.
func returnType(n *model.Node) string {
	sig := n.Signature
	var rt string
	switch n.Lang {
	case "rust", "python":
		i := strings.LastIndex(sig, "->")
		if i < 0 {
			return ""
		}
		rt = strings.Trim(strings.TrimSpace(sig[i+2:]), `"'`)
		if j := strings.Index(rt, " where "); j >= 0 {
			rt = rt[:j]
		}
	case "go":
		i := strings.Index(sig, " "+n.Name+"(")
		if i < 0 {
			i = strings.Index(sig, " "+n.Name+"[")
		}
		if i < 0 {
			return ""
		}
		rest := sig[i+1+len(n.Name):]
		end := matchParen(rest, strings.IndexByte(rest, '('))
		if end < 0 {
			return ""
		}
		rt = strings.TrimSpace(rest[end+1:])
		if strings.HasPrefix(rt, "(") {
			rt = firstTopLevelGo(strings.TrimSuffix(strings.TrimPrefix(rt, "("), ")"))
		}
	case "c", "cpp":
		if slices.Contains(n.Modifiers, "constructor") || slices.Contains(n.Modifiers, "destructor") {
			return ""
		}
		i := strings.Index(sig, n.Name+"(")
		if i < 0 {
			return ""
		}
		rt = sig[:i]
		if j := strings.LastIndex(rt, " "); j >= 0 && strings.HasSuffix(rt, "::") {
			rt = rt[:j] // strip "Foo::" of out-of-line methods
		}
		rt = strings.TrimSuffix(strings.TrimSpace(rt), "::")
		if j := strings.LastIndexAny(rt, " *&"); j >= 0 && strings.Contains(rt[j:], "::") {
			rt = rt[:j+1]
		}
		rt = cDeclNoise.ReplaceAllString(rt, "")
		if strings.HasPrefix(strings.TrimSpace(rt), "auto") {
			if k := strings.LastIndex(sig, "->"); k >= 0 {
				rt = sig[k+2:]
			}
		}
	}
	t := parser.NormType(rt)
	if t == "Self" || t == "self" {
		return selfOf(n)
	}
	return t
}

func matchParen(s string, open int) int {
	if open < 0 {
		return -1
	}
	depth := 0
	for i := open; i < len(s); i++ {
		switch s[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				return i
			}
		}
	}
	return -1
}

func firstTopLevelGo(s string) string {
	part := s
	depth := 0
	for i, r := range s {
		switch r {
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
		case ',':
			if depth == 0 {
				part = s[:i]
				goto done
			}
		}
	}
done:
	// named results "x *T" -> "*T"
	f := strings.Fields(part)
	if len(f) == 2 {
		return f[1]
	}
	return part
}

// fieldType finds the type of a field of typeName (following bases).
func (e *Engine) fieldType(typeName, field, lang string, depth int) string {
	if depth > 3 {
		return ""
	}
	seg := lastSeg(typeName)
	for _, t := range e.symbolsNamed([]string{seg}) {
		if t.Lang != lang || !(t.Kind == model.KindStruct || t.Kind == model.KindClass || t.Kind == model.KindUnion) || t.Name != seg {
			continue
		}
		if ft := memberType(t, field); ft != "" {
			if ft == "Self" {
				return seg
			}
			return ft
		}
	}
	for _, b := range e.allBases(seg) {
		if ft := e.fieldType(b, field, lang, depth+1); ft != "" {
			return ft
		}
	}
	return ""
}

var identOnly = regexp.MustCompile(`^[A-Za-z_]\w*$`)

// memberType parses "{ ... }" member lists rendered into signatures.
func memberType(t *model.Node, field string) string {
	sig := t.Signature
	open, end := strings.Index(sig, "{"), strings.LastIndex(sig, "}")
	if open < 0 || end < open {
		return ""
	}
	body := sig[open+1 : end]
	var members []string
	if t.Lang == "rust" {
		members = splitTop(body, ',')
	} else {
		members = splitTop(body, ';')
	}
	for _, m := range members {
		m = strings.TrimSpace(m)
		if m == "" {
			continue
		}
		switch t.Lang {
		case "rust", "python":
			m = strings.TrimSpace(strings.TrimPrefix(m, "pub "))
			if strings.HasPrefix(m, "pub(") {
				if i := strings.Index(m, ")"); i >= 0 {
					m = strings.TrimSpace(m[i+1:])
				}
			}
			name, typ, ok := strings.Cut(m, ":")
			if ok && strings.TrimSpace(name) == field {
				typ, _, _ = strings.Cut(typ, "=")
				return parser.NormType(typ)
			}
		case "go":
			f := strings.Fields(m)
			if len(f) == 1 { // embedded
				if lastSeg(parser.NormType(f[0])) == field {
					return parser.NormType(f[0])
				}
				continue
			}
			names := strings.Split(strings.Join(f[:len(f)-1], ""), ",")
			for _, nm := range names {
				if nm == field {
					return parser.NormType(f[len(f)-1])
				}
			}
		default: // c, cpp: "T name", "T *a, *b", "T name[4]"
			m = strings.NewReplacer("*", " * ", "&", " & ").Replace(m)
			if i := strings.Index(m, "["); i >= 0 {
				m = m[:i]
			}
			if i := strings.Index(m, "="); i >= 0 {
				m = m[:i]
			}
			if i := strings.Index(m, "{"); i >= 0 {
				m = m[:i]
			}
			decls := strings.Split(m, ",")
			first := strings.Fields(decls[0])
			if len(first) < 2 {
				continue
			}
			base := strings.Join(first[:len(first)-1], " ")
			for k, d := range decls {
				toks := strings.Fields(d)
				if len(toks) == 0 {
					continue
				}
				name := toks[len(toks)-1]
				if identOnly.MatchString(name) && name == field {
					if k == 0 {
						return parser.NormType(base)
					}
					return parser.NormType(strings.TrimRight(base, "*& "))
				}
			}
		}
	}
	return ""
}

func splitTop(s string, sep rune) []string {
	var out []string
	depth, start := 0, 0
	for i, r := range s {
		switch r {
		case '(', '<', '[', '{':
			depth++
		case ')', '>', ']', '}':
			depth--
		}
		if r == sep && depth == 0 {
			out = append(out, s[start:i])
			start = i + 1
		}
	}
	return append(out, s[start:])
}
