package query

import (
	"fmt"
	"path"
	"regexp"
	"sort"
	"strings"

	"github.com/astartes/astartes/internal/model"
	"github.com/astartes/astartes/internal/parser"
)

// Static analysis: questions answered from the index alone so a model does
// not spend tokens reading code to find out. All checks are heuristic but
// conservative (they prefer missing an issue over reporting noise).

// Checks lists the available analyze checks with a one-line description.
var Checks = map[string]string{
	"unused":        "functions/methods/macros/types never referenced outside their definition",
	"hotspots":      "most complex, longest, highest fan-in/fan-out functions and largest types",
	"cycles":        "import/include cycles between files (or Go packages)",
	"duplicates":    "functions with identical bodies (copy-paste)",
	"arity":         "call sites whose argument count no candidate target accepts",
	"decl-mismatch": "C/C++ declarations whose parameters differ from the definition, and declarations never defined",
	"undocumented":  "public API without doc comments",
	"untested":      "public functions not reached from any test (call graph, depth 4)",
	"todos":         "TODO/FIXME/HACK/XXX/BUG comments",
	"summary":       "counts of every check (cheap health report)",
}

// Analyze runs one static check under an optional path prefix.
func (e *Engine) Analyze(check, prefix string, limit int) string {
	prefix = strings.TrimPrefix(prefix, "./")
	if limit <= 0 {
		limit = 40
	}
	switch check {
	case "unused":
		return render("unused", e.unused(prefix), limit)
	case "hotspots":
		return e.hotspots(prefix, limit)
	case "cycles":
		return render("import cycles", e.cycles(prefix), limit)
	case "duplicates":
		return render("duplicate bodies", e.duplicates(prefix), limit)
	case "arity":
		return render("argument count mismatches", e.arity(prefix), limit)
	case "decl-mismatch":
		return render("declaration issues", e.declMismatch(prefix), limit)
	case "undocumented":
		return render("undocumented public symbols", e.undocumented(prefix), limit)
	case "untested":
		return render("untested public functions", e.untested(prefix), limit)
	case "todos":
		return e.todos(prefix, limit)
	case "summary", "":
		return e.healthSummary(prefix)
	}
	var names []string
	for k, v := range Checks {
		names = append(names, k+": "+v)
	}
	sort.Strings(names)
	return "unknown check " + fmt.Sprintf("%q", check) + ". available:\n  " + strings.Join(names, "\n  ")
}

func render(title string, items []string, limit int) string {
	if len(items) == 0 {
		return title + ": none found\n"
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s: %d\n", title, len(items))
	for i, it := range items {
		if i >= limit {
			fmt.Fprintf(&b, "(+%d more; raise limit or narrow path)\n", len(items)-i)
			break
		}
		b.WriteString(it + "\n")
	}
	return b.String()
}

func (e *Engine) healthSummary(prefix string) string {
	var b strings.Builder
	counts := []struct {
		name string
		n    int
	}{
		{"unused", len(e.unused(prefix))},
		{"cycles", len(e.cycles(prefix))},
		{"duplicates", len(e.duplicates(prefix))},
		{"arity", len(e.arity(prefix))},
		{"decl-mismatch", len(e.declMismatch(prefix))},
		{"undocumented", len(e.undocumented(prefix))},
		{"untested", len(e.untested(prefix))},
	}
	_, todos, _ := e.st.Todos(prefix, 100000)
	for _, c := range counts {
		fmt.Fprintf(&b, "%s: %d — %s\n", c.name, c.n, Checks[c.name])
	}
	fmt.Fprintf(&b, "todos: %d\n", len(todos))
	b.WriteString("(analyze check=<name> for details; check=hotspots for complexity)\n")
	return b.String()
}

// ---- visibility ----

// isPublic decides whether a symbol is part of the module's public API.
func isPublic(n *model.Node) bool {
	switch n.Lang {
	case "python":
		if strings.HasPrefix(n.Name, "_") {
			return false
		}
		return !strings.Contains(n.ParentID, "#") || !isNestedFunc(n)
	case "rust":
		for _, m := range n.Modifiers {
			if strings.HasPrefix(m, "pub") {
				return true
			}
		}
		return false
	case "go":
		return has(n.Modifiers, "exported")
	case "c", "cpp":
		if has(n.Modifiers, "static") && !(n.Kind == model.KindMethod || n.Kind == model.KindDeclaration) {
			return false
		}
		if has(n.Modifiers, "private") || has(n.Modifiers, "protected") {
			return false
		}
		if strings.HasPrefix(n.QualName, "(anonymous)") || strings.Contains(n.QualName, "::(anonymous)") ||
			strings.Contains(n.QualName, "detail::") || strings.Contains(n.QualName, "internal::") {
			return false
		}
		return true
	}
	return true
}

// isNestedFunc reports whether a python node is defined inside a function
// (its parent id names a function, which we cannot know without a lookup;
// methods are qualified Class.method, nested functions fn.inner).
func isNestedFunc(n *model.Node) bool {
	return n.Kind == model.KindFunction && strings.Contains(n.QualName, ".")
}

func has(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

func isTestNode(n *model.Node) bool { return has(n.Patterns, "test") || isTestPath(n.Path) }

func isTestPath(p string) bool {
	b := path.Base(p)
	return strings.HasPrefix(b, "test_") || strings.HasSuffix(b, "_test.py") || strings.HasSuffix(b, "_test.go") ||
		strings.HasSuffix(b, "_test.cpp") || strings.HasSuffix(b, "_test.cc") || strings.HasSuffix(b, "_test.c") ||
		strings.Contains(p, "/tests/") || strings.HasPrefix(p, "tests/") || strings.Contains(p, "/test/") || strings.HasPrefix(p, "test/")
}

var dunder = regexp.MustCompile(`^__\w+__$`)

// entryLike reports symbols that are invoked by a runtime/framework rather
// than by code in the repo, so "no references" says nothing about them.
func entryLike(n *model.Node) bool {
	switch {
	case n.Name == "main" || n.Name == "init" && n.Lang == "go":
		return true
	case isTestNode(n):
		return true
	case dunder.MatchString(n.Name):
		return true
	case has(n.Modifiers, "constructor"), has(n.Modifiers, "destructor"), has(n.Modifiers, "operator"),
		has(n.Modifiers, "override"), has(n.Modifiers, "virtual"), has(n.Modifiers, "pure-virtual"), has(n.Modifiers, "deleted"):
		return true
	case n.Lang == "rust" && (n.Name == "new" || n.Name == "drop" || n.Name == "fmt" || n.Name == "from" || n.Name == "default"):
		return true
	case n.Lang == "python":
		for _, a := range n.Attrs {
			if !strings.HasPrefix(a, "@staticmethod") && !strings.HasPrefix(a, "@classmethod") && !strings.HasPrefix(a, "@property") &&
				!strings.HasPrefix(a, "@abstractmethod") && !strings.HasPrefix(a, "@abc.abstractmethod") {
				return true // framework decorators (routes, fixtures, cli commands) register the function
			}
		}
	case n.Lang == "rust":
		for _, a := range n.Attrs {
			if strings.Contains(a, "no_mangle") || strings.Contains(a, "proc_macro") || strings.Contains(a, "export") {
				return true
			}
		}
		if has(n.Modifiers, "extern") {
			return true
		}
	case n.Lang == "c" || n.Lang == "cpp":
		if has(n.Modifiers, "extern") {
			return true
		}
	}
	return false
}

// ---- unused ----

func (e *Engine) unused(prefix string) []string {
	syms, _ := e.st.AllSymbols("")
	totals, _ := e.st.RefTotals()
	defs := map[string]int{}
	for _, s := range syms {
		if s.Kind == model.KindImpl {
			continue
		}
		defs[s.Lang+"\x00"+nameToken(s)]++
	}
	// methods inside Rust trait impls are dispatched through the trait
	implParents := map[string]bool{}
	for _, s := range syms {
		if s.Kind == model.KindImpl && len(s.Bases) > 0 {
			implParents[s.ID] = true
		}
	}
	entryQual := map[string]bool{}
	for _, s := range syms {
		if entryLike(s) {
			entryQual[s.QualName] = true
		}
	}
	var priv, pub []string
	for _, s := range syms {
		if !strings.HasPrefix(s.Path, prefix) || entryQual[s.QualName] {
			continue
		}
		switch s.Kind {
		case model.KindFunction, model.KindMethod, model.KindMacro, model.KindClass, model.KindStruct, model.KindEnum, model.KindTypedef, model.KindTrait:
		default:
			continue
		}
		if entryLike(s) || implParents[s.ParentID] || s.Name == "(anonymous)" {
			continue
		}
		tok := nameToken(s)
		key := s.Lang + "\x00" + tok
		if totals[key]-defs[key] > 0 {
			if scope := privateScope(s); scope == "" || e.usedIn(s, tok, scope, syms) {
				continue
			}
		}
		if s.Kind == model.KindMethod && e.overrides(s) != "" {
			continue // called through the base type
		}
		item := line(s, false)
		if isPublic(s) {
			pub = append(pub, "  public  "+item)
		} else {
			priv = append(priv, "  private "+item)
		}
	}
	return append(priv, pub...) // private first: highest confidence
}

// privateScope returns the visibility scope of a non-public symbol: "file"
// (C static, Python _private, Rust private items) or "dir" (Go unexported:
// the package). "" means visible repo-wide.
func privateScope(n *model.Node) string {
	switch n.Lang {
	case "go":
		if !has(n.Modifiers, "exported") {
			return "dir"
		}
	case "c", "cpp":
		if has(n.Modifiers, "static") && n.Kind == model.KindFunction && !isHeader(n.Path) {
			return "file" // static in a header is visible to every includer
		}
	case "python":
		if strings.HasPrefix(n.Name, "_") && !strings.HasPrefix(n.Name, "__") {
			return "file"
		}
	case "rust":
		if !isPublic(n) && n.Kind != model.KindMethod {
			return "file"
		}
	}
	return ""
}

// usedIn reports whether tok occurs within n's scope more often than it is
// defined there.
func (e *Engine) usedIn(n *model.Node, tok, scope string, syms []*model.Node) bool {
	in := func(p string) bool {
		if scope == "file" {
			return p == n.Path
		}
		return path.Dir(p) == path.Dir(n.Path)
	}
	sites, _ := e.st.References(tok)
	occ := 0
	for _, s := range sites {
		if in(s.Path) {
			occ += s.Count
		}
	}
	defs := 0
	for _, s := range syms {
		if nameToken(s) == tok && in(s.Path) && s.Kind != model.KindImpl {
			defs++
		}
	}
	return occ > defs
}

// nameToken is the identifier as it appears in source (macros in Rust are
// stored with a trailing "!").
func nameToken(n *model.Node) string {
	name := strings.TrimSuffix(n.Name, "!")
	if strings.HasPrefix(name, "~") {
		name = name[1:]
	}
	return name
}

// ---- hotspots ----

func (e *Engine) hotspots(prefix string, limit int) string {
	syms, _ := e.st.AllSymbols(prefix)
	var fns, types []*model.Node
	members := map[string]int{}
	goTypes := map[string]string{} // dir|Type -> type node id
	for _, s := range syms {
		if s.Lang == "go" && s.Kind.IsType() {
			goTypes[path.Dir(s.Path)+"|"+s.Name] = s.ID
		}
	}
	for _, s := range syms {
		members[s.ParentID]++
		if s.Lang == "go" && s.Kind == model.KindMethod {
			if recv, _, ok := strings.Cut(s.QualName, "."); ok {
				members[goTypes[path.Dir(s.Path)+"|"+recv]]++
			}
		}
		if s.Kind.IsCallable() {
			fns = append(fns, s)
		}
		if s.Kind == model.KindClass || s.Kind == model.KindStruct || s.Kind == model.KindImpl {
			types = append(types, s)
		}
	}
	n := min(limit, 15)
	var b strings.Builder
	section := func(title string, list []*model.Node, val func(*model.Node) int, unit string) {
		sort.SliceStable(list, func(i, j int) bool { return val(list[i]) > val(list[j]) })
		fmt.Fprintf(&b, "%s:\n", title)
		for i, x := range list {
			if i >= n || val(x) <= 1 {
				break
			}
			fmt.Fprintf(&b, "  %d %s %s %s\n", val(x), unit, x.ID, lines(x))
		}
	}
	section("highest complexity", fns, func(x *model.Node) int { return x.Complex }, "cx")
	section("longest functions", append([]*model.Node(nil), fns...), func(x *model.Node) int { return x.Lines() }, "lines")
	section("highest fan-out (distinct callees)", append([]*model.Node(nil), fns...), func(x *model.Node) int { return len(x.Calls) }, "calls")
	section("largest types (members)", types, func(x *model.Node) int { return members[x.ID] }, "members")
	if hubs := e.hubs(n); len(hubs) > 0 {
		b.WriteString("highest fan-in (call sites):\n")
		for _, h := range hubs {
			b.WriteString("  " + h + "\n")
		}
	}
	return b.String()
}

// ---- cycles ----

func (e *Engine) importGraph() (map[string][]string, map[string]string) {
	files, _ := e.st.AllFiles()
	all, _ := e.st.FilePaths()
	graph := map[string][]string{}
	lang := map[string]string{}
	for _, f := range files {
		src := f.Path
		if f.Lang == "go" {
			src = path.Dir(f.Path) + "/" // Go: packages are the unit
		}
		lang[src] = f.Lang
		for _, imp := range f.Imports {
			if t := resolveImport(f, imp, all); t != "" && t != src {
				graph[src] = append(graph[src], t)
			}
		}
		if _, ok := graph[src]; !ok {
			graph[src] = nil
		}
	}
	return graph, lang
}

func (e *Engine) cycles(prefix string) []string {
	graph, _ := e.importGraph()
	// Tarjan's strongly connected components
	index := map[string]int{}
	low := map[string]int{}
	onStack := map[string]bool{}
	var stack []string
	var sccs [][]string
	i := 0
	var strong func(v string)
	strong = func(v string) {
		index[v], low[v] = i, i
		i++
		stack = append(stack, v)
		onStack[v] = true
		for _, w := range graph[v] {
			if _, seen := index[w]; !seen {
				strong(w)
				low[v] = min(low[v], low[w])
			} else if onStack[w] {
				low[v] = min(low[v], index[w])
			}
		}
		if low[v] == index[v] {
			var comp []string
			for {
				w := stack[len(stack)-1]
				stack = stack[:len(stack)-1]
				onStack[w] = false
				comp = append(comp, w)
				if w == v {
					break
				}
			}
			if len(comp) > 1 {
				sort.Strings(comp)
				sccs = append(sccs, comp)
			}
		}
	}
	keys := make([]string, 0, len(graph))
	for k := range graph {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		if _, seen := index[k]; !seen {
			strong(k)
		}
	}
	var out []string
	for _, c := range sccs {
		if prefix != "" {
			hit := false
			for _, p := range c {
				if strings.HasPrefix(p, prefix) {
					hit = true
				}
			}
			if !hit {
				continue
			}
		}
		out = append(out, fmt.Sprintf("  %d files: %s", len(c), capStr(c, 12)))
	}
	return out
}

// ---- duplicates ----

func (e *Engine) duplicates(prefix string) []string {
	syms, _ := e.st.AllSymbols(prefix)
	groups := map[string][]*model.Node{}
	for _, s := range syms {
		if s.Kind.IsCallable() && s.Hash != "" && !strings.HasPrefix(s.Hash, parser.TrivialHash) && s.Lines() >= 4 {
			groups[s.Hash] = append(groups[s.Hash], s)
		}
	}
	type grp struct {
		nodes []*model.Node
	}
	var gs []grp
	for _, g := range groups {
		if len(g) > 1 {
			gs = append(gs, grp{g})
		}
	}
	sort.Slice(gs, func(i, j int) bool {
		a, b := gs[i].nodes, gs[j].nodes
		if a[0].Lines()*len(a) != b[0].Lines()*len(b) {
			return a[0].Lines()*len(a) > b[0].Lines()*len(b)
		}
		return a[0].ID < b[0].ID
	})
	var out []string
	for _, g := range gs {
		var ids []string
		for _, n := range g.nodes {
			ids = append(ids, n.ID+" "+lines(n))
		}
		out = append(out, fmt.Sprintf("  %d×%d lines: %s", len(g.nodes), g.nodes[0].Lines(), strings.Join(ids, ", ")))
	}
	return out
}

// ---- declaration / definition consistency (C, C++) ----

var typeWords = map[string]bool{"int": true, "char": true, "short": true, "long": true, "float": true, "double": true, "bool": true,
	"void": true, "unsigned": true, "signed": true, "size_t": true, "const": true, "auto": true, "volatile": true, "struct": true,
	"enum": true, "union": true, "ssize_t": true, "uint8_t": true, "uint16_t": true, "uint32_t": true, "uint64_t": true,
	"int8_t": true, "int16_t": true, "int32_t": true, "int64_t": true, "wchar_t": true}

var identRe = regexp.MustCompile(`^[A-Za-z_]\w*$`)

// paramTypes extracts normalised parameter types from a C/C++ signature.
func paramTypes(sig string) ([]string, bool) {
	open := strings.Index(sig, "(")
	if open < 0 {
		return nil, false
	}
	depth := 0
	end := -1
	for i := open; i < len(sig); i++ {
		switch sig[i] {
		case '(':
			depth++
		case ')':
			depth--
			if depth == 0 {
				end = i
			}
		}
		if end >= 0 {
			break
		}
	}
	if end < 0 {
		return nil, false
	}
	inner := sig[open+1 : end]
	var params []string
	depth = 0
	start := 0
	for i := 0; i <= len(inner); i++ {
		if i == len(inner) || inner[i] == ',' && depth == 0 {
			params = append(params, inner[start:i])
			start = i + 1
			continue
		}
		switch inner[i] {
		case '(', '<', '[':
			depth++
		case ')', '>', ']':
			depth--
		}
	}
	var out []string
	for _, p := range params {
		if i := strings.Index(p, "="); i >= 0 {
			p = p[:i] // default arguments only appear in declarations
		}
		p = strings.NewReplacer("*", " * ", "&", " & ", "[", " [", "]", "] ").Replace(p)
		toks := strings.Fields(p)
		if len(toks) > 1 {
			last := toks[len(toks)-1]
			if identRe.MatchString(last) && !typeWords[last] {
				toks = toks[:len(toks)-1]
			}
		}
		t := strings.Join(toks, " ")
		if t == "void" && len(params) == 1 {
			continue
		}
		if t != "" {
			out = append(out, t)
		}
	}
	return out, true
}

func (e *Engine) declMismatch(prefix string) []string {
	decls, _ := e.st.AllOfKinds(model.KindDeclaration)
	defsList, _ := e.st.AllOfKinds(model.KindFunction, model.KindMethod)
	defs := map[string][]*model.Node{}
	for _, d := range defsList {
		if d.Lang == "c" || d.Lang == "cpp" {
			defs[d.QualName] = append(defs[d.QualName], d)
		}
	}
	var mismatch, undefined []string
	for _, d := range decls {
		if (d.Lang != "c" && d.Lang != "cpp") || !strings.HasPrefix(d.Path, prefix) {
			continue
		}
		if has(d.Modifiers, "pure-virtual") || has(d.Modifiers, "deleted") || has(d.Modifiers, "friend") || has(d.Modifiers, "extern") {
			continue
		}
		cands := defs[d.QualName]
		if len(cands) == 0 {
			undefined = append(undefined, "  declared, no definition in repo: "+d.ID+" "+lines(d)+" `"+trim(d.Signature, 120)+"`")
			continue
		}
		dp, ok := paramTypes(d.Signature)
		if !ok {
			continue
		}
		match := false
		var defSig string
		for _, c := range cands {
			cp, ok := paramTypes(c.Signature)
			if !ok || strings.Join(cp, ",") == strings.Join(dp, ",") {
				match = true
				break
			}
			defSig = c.ID + " " + lines(c) + " `" + trim(c.Signature, 120) + "`"
		}
		if !match && len(cands) == 1 {
			mismatch = append(mismatch, "  params differ: "+d.ID+" "+lines(d)+" `"+trim(d.Signature, 120)+"` vs "+defSig)
		}
	}
	return append(mismatch, undefined...)
}

// ---- undocumented ----

func (e *Engine) undocumented(prefix string) []string {
	syms, _ := e.st.AllSymbols(prefix)
	documented := map[string]bool{}
	all, _ := e.st.AllSymbols("")
	for _, s := range all {
		if s.Doc != "" {
			documented[s.QualName] = true // declaration in header counts for the definition
		}
	}
	var out []string
	for _, s := range syms {
		switch s.Kind {
		case model.KindFunction, model.KindMethod, model.KindClass, model.KindStruct, model.KindTrait, model.KindEnum:
		case model.KindDeclaration:
			if s.Lang != "c" && s.Lang != "cpp" {
				continue
			}
		default:
			continue
		}
		if documented[s.QualName] || !isPublic(s) || entryLike(s) {
			continue
		}
		if s.Kind.IsCallable() && s.Lines() <= 3 {
			continue // trivial accessors
		}
		out = append(out, "  "+s.ID+" "+lines(s)+" "+string(s.Kind))
	}
	return out
}

// ---- untested ----

func (e *Engine) untested(prefix string) []string {
	all, _ := e.st.AllSymbols("")
	byName := map[string][]*model.Node{}
	var tests []*model.Node
	for _, s := range all {
		if s.Kind.IsCallable() || s.Kind == model.KindMacro {
			byName[s.Name] = append(byName[s.Name], s)
		}
		if s.Kind.IsCallable() && isTestNode(s) {
			tests = append(tests, s)
		}
	}
	if len(tests) == 0 {
		return []string{"  (no tests found in index)"}
	}
	reached := map[string]bool{}
	frontier := tests
	for depth := 0; depth < 4 && len(frontier) > 0; depth++ {
		var next []*model.Node
		for _, f := range frontier {
			for _, c := range f.Calls {
				qual, name := parser.SplitCall(c)
				for _, t := range byName[name] {
					if t.Lang != f.Lang || !e.qualMatch(qual, t) {
						continue
					}
					if !reached[t.ID] {
						reached[t.ID] = true
						next = append(next, t)
					}
				}
			}
		}
		frontier = next
	}
	var out []string
	for _, s := range all {
		if !s.Kind.IsCallable() || !strings.HasPrefix(s.Path, prefix) || reached[s.ID] || isTestNode(s) || !isPublic(s) || entryLike(s) {
			continue
		}
		out = append(out, "  "+s.ID+" "+lines(s))
	}
	return out
}

// ---- todos ----

func (e *Engine) todos(prefix string, limit int) string {
	paths, todos, err := e.st.Todos(prefix, limit+1)
	if err != nil {
		return "error: " + err.Error()
	}
	if len(todos) == 0 {
		return "todos: none found\n"
	}
	var b strings.Builder
	for i, t := range todos {
		if i >= limit {
			b.WriteString("(more; raise limit)\n")
			break
		}
		fmt.Fprintf(&b, "%s:%d %s\n", paths[i].Path, t.Line, t.Text)
	}
	return b.String()
}

// ---- references ----

// References lists every file/line where an identifier occurs (definitions
// included, comments and strings excluded), with the enclosing symbol.
func (e *Engine) References(name string, prefix string, limit int) string {
	name = strings.TrimSpace(name)
	if i := strings.LastIndexAny(name, ".:#"); i >= 0 {
		name = name[i+1:]
	}
	name = strings.TrimSuffix(name, "!")
	if limit <= 0 {
		limit = 100
	}
	sites, err := e.st.References(name)
	if err != nil {
		return "error: " + err.Error()
	}
	var b strings.Builder
	total, files := 0, 0
	shown := 0
	for _, s := range sites {
		if !strings.HasPrefix(s.Path, prefix) {
			continue
		}
		total += s.Count
		files++
		if shown >= limit {
			continue
		}
		nodes, _ := e.st.FileNodes(s.Path)
		src := e.readLines(s.Path, 1, s.Lines[len(s.Lines)-1])
		more := ""
		if s.Count > len(s.Lines) {
			more = fmt.Sprintf(" (+%d)", s.Count-len(s.Lines))
		}
		fmt.Fprintf(&b, "%s%s\n", s.Path, more)
		for _, ln := range s.Lines {
			code := ""
			if ln <= len(src) {
				code = ": " + trim(src[ln-1], 100)
			}
			fmt.Fprintf(&b, "  %d%s%s\n", ln, enclosing(nodes, ln), code)
			shown++
		}
	}
	if files == 0 {
		return fmt.Sprintf("no references to %q\n", name)
	}
	return fmt.Sprintf("%q: %d occurrences in %d files\n", name, total, files) + b.String()
}

// enclosing names the innermost symbol containing a line, as "(in X)".
func enclosing(nodes []*model.Node, ln int) string {
	var best *model.Node
	for _, n := range nodes {
		if n.Kind == model.KindFile || ln < n.StartLine || ln > n.EndLine {
			continue
		}
		if best == nil || n.Lines() <= best.Lines() {
			best = n
		}
	}
	if best == nil {
		return ""
	}
	if best.StartLine == ln && best.Kind != model.KindNamespace {
		return " (def " + best.QualName + ")"
	}
	return " (in " + best.QualName + ")"
}

// ---- impact ----

// Impact answers "what is affected if I change X": transitive callers,
// files including the defining file, derived types, overriding methods and
// the tests that reach it.
func (e *Engine) Impact(target string, depth int) string {
	n, msg := e.one(target)
	if n == nil {
		return msg
	}
	if depth <= 0 {
		depth = 3
	}
	var b strings.Builder
	b.WriteString(line(n, true) + "\n")

	// callers, transitively
	if n.Kind.IsCallable() || n.Kind == model.KindDeclaration || n.Kind == model.KindMacro || n.Kind.IsType() {
		seen := map[string]bool{n.ID: true}
		frontier := []*model.Node{n}
		var levels [][]*model.Node
		var tests []string
		for d := 0; d < depth && len(frontier) > 0; d++ {
			callers := e.callers(frontier, 500)
			if n.Kind.IsType() && d == 0 {
				// constructors / type references count as uses
				callers = append(callers, e.typeUsers(n)...)
			}
			var lvl []*model.Node
			frontier = nil
			for _, c := range callers {
				if seen[c.ID] {
					continue
				}
				seen[c.ID] = true
				if isTestNode(c) {
					tests = append(tests, c.ID)
					continue
				}
				lvl = append(lvl, c)
				frontier = append(frontier, c)
			}
			levels = append(levels, lvl)
		}
		total := 0
		for i, lvl := range levels {
			if len(lvl) == 0 {
				continue
			}
			total += len(lvl)
			var ids []string
			for _, c := range lvl {
				ids = append(ids, c.ID)
			}
			fmt.Fprintf(&b, "callers depth %d (%d): %s\n", i+1, len(lvl), trim(strings.Join(ids, ", "), 1500))
		}
		if total == 0 {
			b.WriteString("callers: none found\n")
		}
		affected := map[string]bool{}
		for _, lvl := range levels {
			for _, c := range lvl {
				affected[c.Path] = true
			}
		}
		if len(affected) > 0 {
			var fs []string
			for f := range affected {
				fs = append(fs, f)
			}
			sort.Strings(fs)
			fmt.Fprintf(&b, "affected files (%d): %s\n", len(fs), capStr(fs, 30))
		}
		sort.Strings(tests)
		fmt.Fprintf(&b, "tests reaching it (%d): %s\n", len(tests), orNone(capStr(tests, 30)))
	}
	if n.Kind.IsType() {
		if der, _ := e.st.Derived(n.Name); len(der) > 0 {
			var ids []string
			for _, d := range der {
				ids = append(ids, d.ID)
			}
			fmt.Fprintf(&b, "derived/implementors: %s\n", capStr(ids, 30))
		}
	}
	if n.Kind == model.KindMethod || n.Kind == model.KindDeclaration {
		// overriders: same name in derived types
		if parent, _ := e.st.Get(n.ParentID); parent != nil && parent.Kind.IsType() {
			der, _ := e.st.Derived(parent.Name)
			var ov []string
			for _, d := range der {
				tn := d.Name
				if d.Kind == model.KindImpl {
					// methods of a Rust impl are qualified by the type
					ms, _ := e.st.Children(d.ID)
					for _, m := range ms {
						if m.Name == n.Name {
							ov = append(ov, m.ID)
						}
					}
					continue
				}
				for _, sep := range []string{"::", "."} {
					ms, _ := e.st.FindByName(tn+sep+n.Name, false, 5)
					for _, m := range ms {
						ov = append(ov, m.ID)
					}
				}
			}
			if len(ov) > 0 {
				fmt.Fprintf(&b, "overridden/implemented by: %s\n", capStr(ov, 20))
			}
		}
	}
	// header / module dependants
	f, _ := e.st.Get(parser.FileID(n.Path))
	if f != nil {
		users, _ := e.st.ImportedBy(importKeys(f.Path))
		all, _ := e.st.FilePaths()
		var real []string
		for _, u := range users {
			uf, _ := e.st.Get(parser.FileID(u))
			if uf == nil || u == f.Path {
				continue
			}
			for _, imp := range uf.Imports {
				if r := resolveImport(uf, imp, all); r == f.Path || (f.Lang == "go" && r == path.Dir(f.Path)+"/") {
					real = append(real, u)
					break
				}
			}
		}
		if len(real) > 0 {
			fmt.Fprintf(&b, "files importing %s (%d): %s\n", f.Path, len(real), capStr(real, 30))
		}
	}
	// textual references outside the call graph (function pointers, type uses)
	sites, _ := e.st.References(nameToken(n))
	files, occ := 0, 0
	for _, s := range sites {
		files++
		occ += s.Count
	}
	fmt.Fprintf(&b, "identifier %q occurs %d times in %d files (see references)\n", nameToken(n), occ, files)
	return b.String()
}

// typeUsers returns symbols whose body calls the type's name (constructors,
// Rust Type::new is caught via "new" only, so also check references).
func (e *Engine) typeUsers(n *model.Node) []*model.Node {
	sites, _ := e.st.References(n.Name)
	var out []*model.Node
	seen := map[string]bool{}
	for _, s := range sites {
		nodes, _ := e.st.FileNodes(s.Path)
		for _, ln := range s.Lines {
			var best *model.Node
			for _, x := range nodes {
				if !x.Kind.IsCallable() || ln < x.StartLine || ln > x.EndLine {
					continue
				}
				if best == nil || x.Lines() < best.Lines() {
					best = x
				}
			}
			if best != nil && !seen[best.ID] && !strings.HasPrefix(best.QualName, n.QualName) {
				seen[best.ID] = true
				out = append(out, best)
			}
		}
	}
	return out
}

func isHeader(p string) bool {
	switch path.Ext(p) {
	case ".h", ".hh", ".hpp", ".hxx", ".h++", ".inl", ".ipp", ".tpp":
		return true
	}
	return false
}
