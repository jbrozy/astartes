package query

import (
	"bytes"
	"context"
	"errors"
	"log"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/astartes/astartes/internal/config"
	"github.com/astartes/astartes/internal/lsp"
	"github.com/astartes/astartes/internal/model"
	"github.com/astartes/astartes/internal/parser"
	"github.com/astartes/astartes/internal/store"
)

// Language servers decide what a name means, tree-sitter where it occurs. The
// inference of this package is only used for places the server cannot answer:
// no server installed, code excluded by build tags or #if, untyped receivers.

// exploreWait is how long read-only views wait for a server that is still
// loading. References, refactorings and checks wait for the full timeout.
const exploreWait = 3 * time.Second

// UseLSP lets the engine ask language servers. Close stops them.
func (e *Engine) UseLSP(c config.LSP, l *log.Logger) (stop func()) {
	if c.Enabled != nil && !*c.Enabled {
		return func() {}
	}
	e.lspWait = time.Duration(c.TimeoutMs) * time.Millisecond
	e.servers = lsp.New(lsp.Options{Root: e.ix.Root(), Log: l, Disable: c.Disable, Files: e.indexedFiles})
	return e.servers.Close
}

// indexedFiles returns the content hashes of the indexed files, or nil if
// they did not change since a generation of the index.
func (e *Engine) indexedFiles(since uint64) (uint64, map[string]string) {
	gen := e.ix.Generation()
	if gen == since {
		return gen, nil
	}
	states, err := e.st.Files()
	if err != nil {
		return since, nil
	}
	out := make(map[string]string, len(states))
	for p, s := range states {
		out[p] = s.Hash
	}
	return gen, out
}

// definitions asks the server of a language. The error is "" if there is
// nothing to tell the user, which includes that no server is installed.
func (e *Engine) definitions(ctx context.Context, lang string, files []lsp.File, wait time.Duration) (map[string]map[int][]lsp.Location, string) {
	if e.servers == nil || len(files) == 0 {
		return nil, ""
	}
	ctx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	out, err := e.servers.Definitions(ctx, langGroup(lang), files, e.ix.Overlay())
	if err == nil || errors.Is(err, lsp.ErrNone) {
		return out, ""
	}
	return out, err.Error()
}

// ---- occurrences ----

// consult asks the language server about occurrences, all if pick is nil.
// Classify uses the answers.
func (r *refactoring) consult(ctx context.Context, pick func(*refFile, *parser.Occurrence) bool) {
	if r.e.servers == nil {
		return
	}
	var files []lsp.File
	open := map[string]bool{}
	at := map[string]map[int]*parser.Occurrence{}
	for _, f := range r.files {
		if r.outOfReach(f) {
			continue
		}
		q := lsp.File{Path: f.path, Src: f.src}
		for i := range f.scan.Occurrences {
			o := &f.scan.Occurrences[i]
			switch o.Role {
			case parser.RolePlain, parser.RoleMember, parser.RoleScoped, parser.RoleImport:
			default:
				continue
			}
			if o.Bound >= 0 && !o.Rebound || pick != nil && !pick(f, o) {
				continue // bound to a local variable
			}
			if at[f.path] == nil {
				at[f.path] = map[int]*parser.Occurrence{}
			}
			at[f.path][o.Start] = o
			q.Offsets = append(q.Offsets, o.Start)
			if v, why := r.syntactic(f, o); v == maybe || why != "" {
				open[f.path] = true
			}
		}
		if len(q.Offsets) > 0 {
			files = append(files, q)
		}
	}
	// if time runs out, the open questions should have been answered
	sort.SliceStable(files, func(i, j int) bool { return open[files[i].Path] && !open[files[j].Path] })
	ans, problem := r.e.definitions(ctx, r.lang, files, r.e.lspWait)
	if problem != "" {
		r.problem = problem + "; the rest is judged by syntax only"
	}
	if r.defs == nil {
		r.defs = map[*parser.Occurrence][]lsp.Location{}
	}
	for p, m := range ans {
		for off, locs := range m {
			r.defs[at[p][off]] = locs
		}
	}
	if len(ans) > 0 {
		r.server, _ = r.e.servers.Name(langGroup(r.lang))
	}
}

// outOfReach reports files where the language hides the target.
func (r *refactoring) outOfReach(f *refFile) bool {
	return r.lang == "go" && r.private() && path.Dir(f.path) != path.Dir(r.target.Path) || r.local && f.path != r.target.Path
}

// classify decides whether an occurrence means the target.
func (r *refactoring) classify(f *refFile, o *parser.Occurrence) (verdict, string) {
	v, why := r.syntactic(f, o)
	locs, asked := r.defs[o]
	if !asked {
		return v, why
	}
	hit, miss, open := false, "", ""
	for _, l := range locs {
		switch lv, lwhy := r.defines(f, o, l); lv {
		case yes:
			hit = true
		case maybe:
			open = lwhy
		case no:
			if miss = "something outside this repository"; l.Path != "" {
				miss = l.Path + ":" + itoa(l.Line)
			}
		}
	}
	switch {
	case open != "":
		return maybe, open
	case hit && miss != "":
		return maybe, "may also mean " + miss
	case hit:
		if langGroup(r.lang) == "c" && r.opt.Rename != "" {
			if m := r.pastingMacro(f, o); m != "" {
				return maybe, m + " builds another name from it with ##"
			}
		}
		return yes, ""
	}
	return no, ""
}

// defines judges a definition that the server reported for occurrence o.
func (r *refactoring) defines(f *refFile, o *parser.Occurrence, l lsp.Location) (verdict, string) {
	d := r.byPath[l.Path]
	if l.Path == "" || d == nil {
		return no, ""
	}
	for i := range d.scan.Occurrences {
		x := &d.scan.Occurrences[i]
		if l.Offset < x.Start || l.Offset >= x.End {
			continue
		}
		if x == o {
			break // defined where it is used, e.g. a forward declaration
		}
		if x.Role == parser.RoleDef {
			if s := defAt(d, x, r.name); s != nil && r.in[s.ID] {
				return yes, ""
			}
		}
		return r.syntactic(d, x) // or an embedded field, a using declaration, ...
	}
	// Class() leads to Class.__init__
	if s := innermost(d, l.Line); s != nil && (l.Word == "__init__" || l.Word == "__new__") && s.Name == l.Word {
		if r.in[s.ID] || r.in[s.ParentID] {
			return yes, ""
		}
		return no, ""
	}
	if x := o; f == d && l.Offset >= x.Start && l.Offset < x.End {
		return r.syntactic(f, o)
	}
	return no, ""
}

// ---- call graph ----

// callee is what the language server says about one call.
type callee struct {
	known bool
	node  *model.Node // nil if defined outside the index
	// dynamic calls go through a Go interface: any implementation can be meant
	dynamic bool
}

// lookup limits what one query asks language servers. A call graph asks for
// every symbol in it: the waits must not add up.
type lookup struct {
	ctx     context.Context
	until   time.Time       // no questions after it, set by the first one
	off     map[string]bool // languages whose server failed or was too slow
	partial bool            // some questions were not answered
}

func (e *Engine) lookup(ctx context.Context) *lookup {
	return &lookup{ctx: ctx, off: map[string]bool{}}
}

// ask is definitions within the limits of the query.
func (e *Engine) ask(q *lookup, lang string, files []lsp.File) map[string]map[int][]lsp.Location {
	if q.until.IsZero() {
		q.until = time.Now().Add(e.lspWait)
	}
	wait := min(exploreWait, e.lspWait, time.Until(q.until))
	if q.off[lang] || wait <= 0 || q.ctx.Err() != nil {
		q.partial = true
		return nil
	}
	ans, problem := e.definitions(q.ctx, lang, files, wait)
	if problem != "" {
		q.off[lang], q.partial = true, true
	}
	return ans
}

// calleesAt asks where the functions called at the given sites are defined.
func (e *Engine) calleesAt(q *lookup, sites []store.Site) []callee {
	out := make([]callee, len(sites))
	if e.servers == nil {
		return out
	}
	files := map[string]*lsp.File{}
	byLang := map[string][]string{}
	at := make([]int, len(sites))
	for i, s := range sites {
		at[i] = -1
		if s.Pos < 0 {
			continue
		}
		f := files[s.Path]
		if f == nil {
			n, _ := e.st.Get(parser.FileID(s.Path))
			src, err := e.ix.ReadFile(s.Path)
			if n == nil || err != nil {
				continue
			}
			f = &lsp.File{Path: s.Path, Src: src}
			files[s.Path] = f
			byLang[langGroup(n.Lang)] = append(byLang[langGroup(n.Lang)], s.Path)
		}
		if at[i] = nameBefore(f.Src, s.Pos, s.Callee); at[i] >= 0 && !slices.Contains(f.Offsets, at[i]) {
			f.Offsets = append(f.Offsets, at[i])
		}
	}
	ans := map[string]map[int][]lsp.Location{}
	for lang, paths := range byLang {
		var fs []lsp.File
		for _, p := range paths {
			fs = append(fs, *files[p])
		}
		for p, m := range e.ask(q, lang, fs) {
			ans[p] = m
		}
	}
	for i, s := range sites {
		locs := ans[s.Path][at[i]]
		if at[i] < 0 || len(locs) == 0 {
			continue
		}
		c := callee{known: true}
		for _, l := range locs {
			n, dynamic := e.definedAt(l)
			c.dynamic = c.dynamic || dynamic
			if c.node == nil {
				c.node = n
			}
		}
		out[i] = c
	}
	return out
}

// nameBefore finds a called name in front of its argument list, or -1.
func nameBefore(src []byte, pos int, name string) int {
	name = strings.TrimSuffix(name, "!")
	if pos > len(src) || name == "" {
		return -1
	}
	from := max(0, pos-300)
	for end := pos; ; {
		i := bytes.LastIndex(src[from:end], []byte(name))
		if i < 0 {
			return -1
		}
		i += from
		if (i == 0 || !wordByte(src[i-1])) && (i+len(name) == len(src) || !wordByte(src[i+len(name)])) {
			return i
		}
		end = i + len(name) - 1
	}
}

func wordByte(c byte) bool {
	return c == '_' || c >= 0x80 || c|0x20 >= 'a' && c|0x20 <= 'z' || c >= '0' && c <= '9'
}

// definedAt returns the symbol whose name is written at a location, and
// whether it is a method of a Go interface.
func (e *Engine) definedAt(l lsp.Location) (*model.Node, bool) {
	if l.Path == "" {
		return nil, false
	}
	ns, _ := e.st.FileNodes(l.Path)
	var in, named *model.Node
	for _, n := range ns {
		if n.Kind == model.KindFile || l.Line < n.StartLine || l.Line > n.EndLine {
			continue
		}
		if in == nil || n.Lines() <= in.Lines() {
			in = n
		}
		if nameToken(n) == l.Word && (named == nil || n.Lines() <= named.Lines()) {
			named = n
		}
	}
	if in != nil && in.Lang == "go" && in != named {
		// Run() in an interface, which may be anonymous; a field is Run func()
		if in.Kind == model.KindTrait || named == nil && strings.Contains(e.sourceLine(l.Path, l.Line), l.Word+"(") {
			return nil, true
		}
	}
	if named != nil && named.Lines() > in.Lines() {
		return nil, false // a local name inside of it
	}
	return named, false
}

// constructs reports whether n is a constructor of type t.
func constructs(n, t *model.Node) bool {
	return t.Kind.IsType() && (n.ParentID == t.ID || owner(n) == t.Name) &&
		(n.Name == "__init__" || n.Name == "__new__" || slices.Contains(n.Modifiers, "constructor"))
}

// callees maps the calls of a function to the symbols they reach.
func (e *Engine) callees(q *lookup, from *model.Node) map[string][]*model.Node {
	out := e.resolveCalls(from, from.Calls)
	if e.servers == nil || len(from.Calls) == 0 {
		return out
	}
	all, _ := e.st.SitesIn(from.Path)
	sites := slices.DeleteFunc(all, func(s store.Site) bool { return s.Src != from.ID || s.Path != from.Path })
	byCall := map[string][]callee{}
	for i, c := range e.calleesAt(q, sites) {
		key := sites[i].Qual + "\x00" + sites[i].Callee
		byCall[key] = append(byCall[key], c)
	}
	for _, call := range from.Calls {
		qual, name := parser.SplitCall(call)
		var exact []*model.Node
		sure := true
		cs := byCall[qual+"\x00"+name]
		for _, c := range cs {
			if !c.known || c.dynamic {
				sure = false
			} else if c.node != nil {
				exact = append(exact, e.definitionOf(c.node))
			}
		}
		if len(cs) == 0 || !sure && len(exact) == 0 {
			continue
		}
		if !sure {
			exact = append(exact, out[call]...)
		}
		seen := map[string]bool{}
		exact = slices.DeleteFunc(exact, func(n *model.Node) bool {
			dup := seen[n.ID]
			seen[n.ID] = true
			return dup
		})
		if delete(out, call); len(exact) > 0 {
			out[call] = exact
		}
	}
	return out
}

// definitionOf returns the definition of a declared function, and the class
// of a Python constructor.
func (e *Engine) definitionOf(n *model.Node) *model.Node {
	if n.Name == "__init__" || n.Name == "__new__" {
		if p, _ := e.st.Get(n.ParentID); p != nil && p.Kind == model.KindClass {
			return p
		}
	}
	if n.Kind == model.KindDeclaration {
		for _, s := range e.symbolsNamed([]string{n.Name}) {
			if s.Kind != model.KindDeclaration && e.sameSymbol(n, s) {
				return s
			}
		}
	}
	return n
}

// checkCallers corrects the callers found by name: ids are the symbols that
// seem to call one of targets, by the names of the targets.
func (e *Engine) checkCallers(q *lookup, ids map[string]bool, names []string, targets []*model.Node) {
	const most = 400 // more sites are not worth the wait
	if e.servers == nil {
		return
	}
	in := map[string]bool{}
	for _, t := range targets {
		for _, n := range e.familyOf(t) {
			in[n.ID] = true
		}
	}
	var sites []store.Site
	for _, name := range names {
		ss, _ := e.st.SitesCalling(name)
		sites = append(sites, ss...)
	}
	hit, open := map[string]bool{}, map[string]bool{}
	if len(sites) > most {
		sort.SliceStable(sites, func(i, j int) bool { return ids[sites[i].Src] && !ids[sites[j].Src] })
		for _, s := range sites[most:] {
			open[s.Src] = true
		}
		sites, q.partial = sites[:most], true
	}
	asked := map[string]bool{}
	for i, c := range e.calleesAt(q, sites) {
		src := sites[i].Src
		asked[src] = true
		switch {
		case !c.known || c.dynamic:
			open[src] = true
		case c.node != nil && (in[c.node.ID] || slices.ContainsFunc(targets, func(t *model.Node) bool { return constructs(c.node, t) || constructs(t, c.node) })):
			hit[src] = true
		}
	}
	for src := range asked {
		if hit[src] {
			ids[src] = true
		} else if !open[src] {
			delete(ids, src)
		}
	}
}

// callersBy tells how the callers of a finished query were found.
func (e *Engine) callersBy(q *lookup, lang string) string {
	switch {
	case e.servers == nil || !e.servers.Running(langGroup(lang)):
		return " (name-based)"
	case q.partial:
		return " (partly name-based)"
	}
	return ""
}

// lspStatus lists the servers of the indexed languages.
func (e *Engine) lspStatus(langs map[string]int) string {
	if e.servers == nil {
		return "language servers: off\n"
	}
	var out []string
	seen := map[string]bool{}
	for l := range langs {
		if g := langGroup(l); g != "" && !seen[g] {
			seen[g] = true
			out = append(out, g+": "+e.servers.Status(g))
		}
	}
	sort.Strings(out)
	return "language servers: " + strings.Join(out, ", ") + "\n"
}
