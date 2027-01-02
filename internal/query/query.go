// Package query implements the lookups exposed to language models. Every
// function returns compact plain text: one line per item, stable ids that
// can be passed back as targets, and source only when explicitly asked for.
// The aim is to let an agent understand a codebase with as few tokens as
// possible: start broad (Overview), narrow down (Explore, Search), then go
// deep on one symbol (Describe, CallGraph, Source).
package query

import (
	"bufio"
	"cmp"
	"context"
	"fmt"
	"maps"
	"os"
	"path"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/astartes/astartes/internal/embed"
	"github.com/astartes/astartes/internal/indexer"
	"github.com/astartes/astartes/internal/lsp"
	"github.com/astartes/astartes/internal/model"
	"github.com/astartes/astartes/internal/parser"
	"github.com/astartes/astartes/internal/patterns"
	"github.com/astartes/astartes/internal/store"
)

// Engine answers queries against one index.
type Engine struct {
	ix  *indexer.Indexer
	st  *store.Store
	emb embed.Embedder
	mu  sync.Mutex
	tc  *typeCache

	rootOnce sync.Once
	rootPkg  string // Go package name of the repository root

	servers *lsp.Manager // nil if not used
	lspWait time.Duration

	editing sync.Mutex        // held while a refactoring runs
	base    map[string][]byte // in a fork: what the changed files were before
}

// New creates an engine.
func New(ix *indexer.Indexer) *Engine {
	return &Engine{ix: ix, st: ix.Store(), emb: ix.Embedder()}
}

// ---- formatting helpers ----

func lines(n *model.Node) string {
	if n.StartLine == 0 {
		return ""
	}
	if n.StartLine == n.EndLine {
		return fmt.Sprintf("L%d", n.StartLine)
	}
	return fmt.Sprintf("L%d-%d", n.StartLine, n.EndLine)
}

// line renders one node as a single line: id, lines, kind, summary.
func line(n *model.Node, withSig bool) string {
	var b strings.Builder
	b.WriteString(n.ID)
	if l := lines(n); l != "" && n.Kind.IsSymbol() {
		b.WriteString(" " + l)
	}
	b.WriteString(" " + string(n.Kind))
	if withSig && n.Signature != "" && n.Kind.IsSymbol() {
		b.WriteString(" `" + trim(n.Signature, 160) + "`")
	}
	if n.Summary != "" {
		b.WriteString(" — " + trim(n.Summary, 200))
	}
	if len(n.Patterns) > 0 {
		b.WriteString(" [" + strings.Join(n.Patterns, ",") + "]")
	}
	return b.String()
}

func trim(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) <= n {
		return s
	}
	return model.Truncate(s, n-1)
}

// ---- target resolution ----

// resolve maps a user-supplied target to nodes. Accepted forms:
// node id ("src/a.py#Cls.fn", "file:src/a.py", "dir:src"), a repo-relative
// path (file or directory), "path:line" (innermost symbol at that line), or a
// symbol name / qualified name.
func (e *Engine) resolve(target string) ([]*model.Node, error) {
	t := strings.TrimSpace(target)
	if t == "" || t == "." || t == "/" {
		n, err := e.st.Get(parser.RepoID)
		if n == nil {
			return nil, err
		}
		return []*model.Node{n}, err
	}
	t = strings.TrimPrefix(t, "./")
	if n, err := e.st.Get(t); err != nil || n != nil {
		if n == nil {
			return nil, err
		}
		return []*model.Node{n}, nil
	}
	clean := strings.TrimSuffix(t, "/")
	for _, id := range []string{parser.FileID(clean), parser.DirID(clean)} {
		if n, _ := e.st.Get(id); n != nil {
			return []*model.Node{n}, nil
		}
	}
	// path:line
	if i := strings.LastIndex(t, ":"); i > 0 {
		if ln, err := strconv.Atoi(t[i+1:]); err == nil {
			if n := e.symbolAt(t[:i], ln); n != nil {
				return []*model.Node{n}, nil
			}
		}
	}
	// path#name with a slightly different qualifier: another symbol of that
	// file may be meant, but none elsewhere, or a refactoring would change it
	file, most := "", 20
	if i := strings.Index(t, "#"); i > 0 {
		file, t, most = t[:i], t[i+1:], 1000
	}
	elsewhere := func(n *model.Node) bool { return file != "" && n.Path != file }
	ns, err := e.st.FindByName(t, false, most)
	if err != nil {
		return nil, err
	}
	ns = slices.DeleteFunc(ns, elsewhere)
	// exact-case matches win over case-insensitive ones
	var exact []*model.Node
	for _, n := range ns {
		if n.Name == t || n.QualName == t || strings.HasSuffix(n.QualName, "."+t) || strings.HasSuffix(n.QualName, "::"+t) {
			exact = append(exact, n)
		}
	}
	if len(exact) > 0 {
		ns = exact
	}
	if pkg, name, ok := strings.Cut(t, "."); ok && len(ns) == 0 {
		// Go package: pkg.Func, pkg.Type.Method
		all, _ := e.st.FindByName(name, false, 1000)
		for _, n := range all {
			if n.Lang == "go" && n.QualName == name && e.goPackage(n) == pkg {
				ns = append(ns, n)
			}
		}
	}
	if qual, name := parser.SplitCall(t); qual != "" && len(ns) == 0 {
		// Python and Rust modules: module.func, module::func
		for _, n := range e.symbolsNamed([]string{name}) {
			if (n.Lang == "python" || n.Lang == "rust") && !slices.Contains([]string{"crate", "super", "self"}, lastSeg(qual)) && e.scopeNames(n)[lastSeg(qual)] {
				ns = append(ns, n)
			}
		}
	}
	return preferDefinitions(slices.DeleteFunc(ns, elsewhere)), nil
}

func (e *Engine) symbolAt(p string, ln int) *model.Node {
	ns, _ := e.st.FileNodes(p)
	var best *model.Node
	for _, n := range ns {
		if n.Kind == model.KindFile || ln < n.StartLine || ln > n.EndLine {
			continue
		}
		if best == nil || n.Lines() < best.Lines() {
			best = n
		}
	}
	if best == nil && len(ns) > 0 {
		return ns[0]
	}
	return best
}

// preferDefinitions drops declarations when a definition with the same
// qualified name exists.
func preferDefinitions(ns []*model.Node) []*model.Node {
	def := map[string]bool{}
	for _, n := range ns {
		if n.Kind != model.KindDeclaration {
			def[n.QualName] = true
		}
	}
	var out []*model.Node
	for _, n := range ns {
		if n.Kind == model.KindDeclaration && def[n.QualName] {
			continue
		}
		out = append(out, n)
	}
	return out
}

func (e *Engine) one(target string) (*model.Node, string) {
	ns, err := e.resolve(target)
	if err != nil {
		return nil, "error: " + err.Error()
	}
	switch len(ns) {
	case 0:
		hint := ""
		if hits := e.search(target, store.Filter{}, 5); len(hits) > 0 {
			var l []string
			for _, h := range hits {
				l = append(l, "  "+line(h, false))
			}
			hint = "\nclosest matches:\n" + strings.Join(l, "\n")
		}
		return nil, fmt.Sprintf("no node matches %q%s", target, hint)
	case 1:
		return ns[0], ""
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%q is ambiguous (%d matches); pass one of these ids:\n", target, len(ns))
	for _, n := range ns {
		b.WriteString("  " + line(n, true) + "\n")
	}
	return nil, b.String()
}

// ---- Overview ----

// Overview describes the repository at the highest level.
func (e *Engine) Overview() string {
	repo, _ := e.st.Get(parser.RepoID)
	if repo == nil {
		return "index is empty (no supported source files found: C, C++, Rust, Python, Go)"
	}
	st, _ := e.st.Stats()
	var b strings.Builder
	fmt.Fprintf(&b, "repo %s: %s\n", repo.Name, repo.Summary)
	var kinds []string
	for _, k := range []model.Kind{model.KindClass, model.KindStruct, model.KindTrait, model.KindEnum, model.KindFunction, model.KindMethod, model.KindMacro} {
		if c := st.ByKind[string(k)]; c > 0 {
			kinds = append(kinds, fmt.Sprintf("%s %d", k, c))
		}
	}
	fmt.Fprintf(&b, "symbols: %s\n", strings.Join(kinds, ", "))
	kids, _ := e.st.Children(parser.RepoID)
	if len(kids) > 0 {
		b.WriteString("top level:\n")
		for _, k := range capNodes(kids, 40) {
			b.WriteString("  " + line(k, false) + "\n")
		}
		if len(kids) > 40 {
			fmt.Fprintf(&b, "  (+%d more)\n", len(kids)-40)
		}
	}
	if hubs := e.hubs(10); len(hubs) > 0 {
		b.WriteString("most-called internal symbols:\n")
		for _, h := range hubs {
			b.WriteString("  " + h + "\n")
		}
	}
	if pcs, _ := e.st.PatternCounts(""); len(pcs) > 0 {
		var l []string
		for _, p := range pcs {
			if p.Name == "constructor" || p.Name == "destructor" {
				continue
			}
			l = append(l, fmt.Sprintf("%s %d", p.Name, p.Count))
		}
		b.WriteString("patterns: " + strings.Join(l[:min(len(l), 18)], ", ") + "\n")
	}
	return b.String()
}

func capNodes(ns []*model.Node, n int) []*model.Node {
	if len(ns) > n {
		return ns[:n]
	}
	return ns
}

// hubs lists the symbols of the repo with the most call sites. A call through
// a receiver of unknown type, like err.Error(), can mean any method of that
// name: such calls do not count, they are only mentioned.
func (e *Engine) hubs(n int) []string {
	counts, _ := e.st.CallCounts(400)
	forms := map[string][]store.CallCount{}
	total := map[string]int{}
	for _, c := range counts {
		forms[c.Callee] = append(forms[c.Callee], c)
		total[c.Callee] += c.Count
	}
	names := slices.SortedFunc(maps.Keys(forms), func(a, b string) int {
		return cmp.Or(total[b]-total[a], strings.Compare(a, b))
	})
	syms, _ := e.st.SymbolsByNames(names)
	byName := map[string][]*model.Node{}
	for _, s := range syms {
		if s.Kind.IsCallable() || s.Kind == model.KindMacro {
			byName[s.Name] = append(byName[s.Name], s)
		}
	}
	type hub struct {
		label string
		node  *model.Node
		count int
	}
	hubs := map[string]*hub{}
	var order []*hub
	unknown := map[string]int{}
	shape := e.callShape()
	for _, name := range names {
		// no symbol has more call sites than its name, so the rest cannot get in
		if len(order) >= n && order[n-1].count > total[name] {
			break
		}
		member := map[string]bool{}
		for _, s := range byName[name] {
			member[s.ID] = e.isMember(s)
		}
		for _, c := range forms[name] {
			var match []*model.Node
			for _, s := range byName[name] {
				if langGroup(s.Lang) != langGroup(c.Lang) || !shape.reaches(c.CallSite, s, member[s.ID]) || !e.qualMatch(c.Qual, s) {
					continue
				}
				// a Go function is only reached through a receiver that is its package
				if c.Recv && !e.knownReceiver(c.Qual, s.Lang) && (s.Lang != "go" || member[s.ID]) {
					unknown[s.ID] += c.Count
					continue
				}
				match = append(match, s)
			}
			if len(match) == 0 {
				continue
			}
			label := match[0].ID
			if len(match) > 1 {
				label = name + " (" + itoa(len(match)) + " same-named, e.g. " + label + ")"
			}
			if hubs[label] == nil {
				hubs[label] = &hub{label: label, node: match[0]}
				order = append(order, hubs[label])
			}
			hubs[label].count += c.Count
		}
		slices.SortFunc(order, func(a, b *hub) int {
			return cmp.Or(b.count-a.count, strings.Compare(a.label, b.label))
		})
	}
	var out []string
	for _, h := range order[:min(n, len(order))] {
		if h.count < 2 {
			break
		}
		l := "×" + itoa(h.count) + " " + h.label
		if u := unknown[h.node.ID]; u > 0 {
			l += " (+" + itoa(u) + " on receivers of unknown type)"
		}
		out = append(out, l)
	}
	return out
}

func itoa(i int) string { return strconv.Itoa(i) }

// ---- Explore ----

// Explore shows a node and its children: the drill-down step. For the repo
// and directories it lists subdirectories and files with summaries; for a
// file it gives the outline (imports and nested symbols with signatures);
// for a type it lists members.
func (e *Engine) Explore(target string, depth int) string {
	n, msg := e.one(target)
	if n == nil {
		return msg
	}
	if depth <= 0 {
		depth = 1
		if n.Kind == model.KindFile || n.Kind.IsType() || n.Kind == model.KindNamespace || n.Kind == model.KindImpl {
			depth = 3
		}
	}
	var b strings.Builder
	b.WriteString(line(n, true) + "\n")
	if n.Kind == model.KindFile {
		if n.Doc != "" && firstLine(n.Doc) != n.Summary {
			b.WriteString("doc: " + trim(n.Doc, 400) + "\n")
		}
		if len(n.Imports) > 0 {
			b.WriteString("imports: " + trim(strings.Join(n.Imports, ", "), 600) + "\n")
		}
	}
	count := 0
	var walk func(id string, d int, indent string)
	walk = func(id string, d int, indent string) {
		kids, _ := e.st.Children(id)
		for i, k := range kids {
			if count >= 150 {
				fmt.Fprintf(&b, "%s(+%d more, explore a child to see them)\n", indent, len(kids)-i)
				return
			}
			count++
			if k.Kind.IsSymbol() {
				b.WriteString(indent + symbolLine(k) + "\n")
			} else {
				b.WriteString(indent + line(k, false) + "\n")
			}
			if d > 1 {
				walk(k.ID, d-1, indent+"  ")
			}
		}
	}
	walk(n.ID, depth, "  ")
	return b.String()
}

// symbolLine is the outline form: lines, kind, signature, summary. The id is
// derivable as <file>#<qualname> so only the qualified name is printed.
func symbolLine(n *model.Node) string {
	var b strings.Builder
	b.WriteString(lines(n) + " " + string(n.Kind) + " " + n.QualName)
	if n.Signature != "" {
		b.WriteString(" `" + trim(n.Signature, 160) + "`")
	}
	if n.Summary != "" {
		b.WriteString(" — " + trim(n.Summary, 160))
	}
	if len(n.Patterns) > 0 {
		b.WriteString(" [" + strings.Join(n.Patterns, ",") + "]")
	}
	return b.String()
}

func firstLine(s string) string {
	if i := strings.IndexByte(s, '\n'); i >= 0 {
		return s[:i]
	}
	return s
}

// ---- Search ----

// SearchOptions filter a search.
type SearchOptions struct {
	Kinds []string
	Path  string
	Lang  string
	Limit int
}

// filters names the filters that are set, for answers without a hit.
func (o SearchOptions) filters() string {
	var l []string
	if len(o.Kinds) > 0 {
		l = append(l, "kinds="+strings.Join(o.Kinds, ","))
	}
	if o.Path != "" {
		l = append(l, "path="+o.Path)
	}
	if o.Lang != "" {
		l = append(l, "lang="+o.Lang)
	}
	if len(l) == 0 {
		return ""
	}
	return " with " + strings.Join(l, " ")
}

// Search runs a hybrid (BM25 + vector) search.
func (e *Engine) Search(q string, o SearchOptions) string {
	f := store.Filter{Prefix: strings.TrimPrefix(o.Path, "./"), Lang: o.Lang}
	for _, k := range o.Kinds {
		f.Kinds = append(f.Kinds, model.Kind(strings.TrimSpace(k)))
	}
	if o.Limit <= 0 {
		o.Limit = 10
	}
	hits := e.search(q, f, o.Limit)
	if len(hits) == 0 {
		return "no results" + o.filters() + "\n"
	}
	var b strings.Builder
	for _, h := range hits {
		b.WriteString(line(h, true) + "\n")
	}
	return b.String()
}

func (e *Engine) search(q string, f store.Filter, limit int) []*model.Node {
	const k = 60
	terms := embed.Tokenize(q)
	textHits, _ := e.st.TextSearch(terms, f, k)
	vecHits := e.st.VectorSearch(embed.EmbedQuery(e.emb, q), f, k)
	// Weighted fusion of normalised scores. The lexical channel is precise
	// for identifiers; the vector channel finds paraphrases. A neural
	// embedder is trusted more than the hashing one.
	wText, wVec := 0.7, 0.3
	if !strings.HasPrefix(e.emb.Name(), "hashing") {
		wText, wVec = 0.4, 0.6
	}
	score := map[string]float64{}
	if len(textHits) > 0 && textHits[0].Score > 0 {
		top := textHits[0].Score
		for _, h := range textHits {
			score[h.ID] += wText * h.Score / top
		}
	}
	if len(vecHits) > 0 && vecHits[0].Score > 0 {
		top := vecHits[0].Score
		for _, h := range vecHits {
			if h.Score <= 0 {
				break
			}
			score[h.ID] += wVec * h.Score / top
		}
	}
	ids := make([]string, 0, len(score))
	for id := range score {
		ids = append(ids, id)
	}
	nodes, _ := e.st.GetMany(ids)
	ql := strings.ToLower(strings.TrimSpace(q))
	qterms := map[string]bool{}
	for _, t := range terms {
		qterms[t] = true
	}
	for id, n := range nodes {
		name := strings.ToLower(n.Name)
		switch {
		case name == ql || strings.ToLower(n.QualName) == ql:
			score[id] += 0.5
		case qterms[strings.ReplaceAll(name, "_", "")]:
			score[id] += 0.1
		}
		switch n.Kind {
		case model.KindDeclaration:
			score[id] -= 0.05 // prefer definitions
		case model.KindFile, model.KindDir, model.KindRepo, model.KindImpl:
			score[id] *= 0.8 // containers match broadly; prefer the symbol itself
		}
	}
	sort.Slice(ids, func(i, j int) bool {
		if score[ids[i]] != score[ids[j]] {
			return score[ids[i]] > score[ids[j]]
		}
		return ids[i] < ids[j]
	})
	var out []*model.Node
	for _, id := range ids {
		if n := nodes[id]; n != nil {
			out = append(out, n)
			if len(out) >= limit {
				break
			}
		}
	}
	return out
}

// ---- FindSymbol ----

// FindSymbol looks up symbols by name.
func (e *Engine) FindSymbol(name string, fuzzy bool, o SearchOptions) string {
	limit := o.Limit
	if limit <= 0 {
		limit = 20
	}
	ns, err := e.st.FindByName(name, fuzzy, limit*3)
	if err != nil {
		return "error: " + err.Error()
	}
	if len(ns) == 0 && !fuzzy {
		ns, _ = e.st.FindByName(name, true, limit*3)
	}
	var out []string
	for _, n := range ns {
		if len(o.Kinds) > 0 && !slices.Contains(o.Kinds, string(n.Kind)) || !strings.HasPrefix(n.Path, o.Path) || o.Lang != "" && n.Lang != o.Lang {
			continue
		}
		out = append(out, line(n, true))
		if len(out) >= limit {
			break
		}
	}
	if len(out) == 0 {
		return fmt.Sprintf("no symbol named %q%s; try a shorter part of the name, or by=meaning with a description\n", name, o.filters())
	}
	return strings.Join(out, "\n") + "\n"
}

// ---- Describe ----

// Describe explains one symbol: what it is, where it lives, what it calls,
// who calls it, its type relations and detected patterns. Optionally
// includes the source.
func (e *Engine) Describe(ctx context.Context, target string, withSource bool) string {
	n, msg := e.one(target)
	if n == nil {
		return msg
	}
	if !n.Kind.IsSymbol() {
		return e.Explore(n.ID, 0)
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s (%s) %s %s, %d lines", n.Kind, n.QualName, n.Lang, n.ID, lines(n), n.Lines())
	if n.Complex > 1 {
		fmt.Fprintf(&b, ", complexity %d", n.Complex)
	}
	b.WriteString("\n")
	if n.Signature != "" {
		b.WriteString("sig: " + n.Signature + "\n")
	}
	if n.Doc != "" {
		b.WriteString("doc: " + strings.ReplaceAll(trimLines(n.Doc, 12), "\n", "\n     ") + "\n")
	}
	var meta []string
	if len(n.Modifiers) > 0 {
		meta = append(meta, "modifiers: "+strings.Join(n.Modifiers, " "))
	}
	if len(n.Attrs) > 0 {
		meta = append(meta, "attrs: "+strings.Join(n.Attrs, " "))
	}
	if len(n.Patterns) > 0 {
		var ps []string
		for _, p := range n.Patterns {
			ps = append(ps, p)
		}
		meta = append(meta, "patterns: "+strings.Join(ps, ", "))
	}
	if len(meta) > 0 {
		b.WriteString(strings.Join(meta, " | ") + "\n")
	}
	if p, _ := e.st.Get(n.ParentID); p != nil {
		b.WriteString("in: " + p.ID + " (" + string(p.Kind) + ")\n")
	}
	// related declaration/definition elsewhere (header vs source)
	if others, _ := e.st.FindByName(n.QualName, false, 10); len(others) > 1 {
		var l []string
		for _, o := range others {
			if o.ID != n.ID && o.QualName == n.QualName {
				l = append(l, o.ID+" "+lines(o)+" ("+string(o.Kind)+")")
			}
		}
		if len(l) > 0 {
			b.WriteString("also declared/defined: " + strings.Join(l, ", ") + "\n")
		}
	}
	// types: bases, derived, members
	if n.Kind.IsType() || n.Kind == model.KindImpl {
		if len(n.Bases) > 0 {
			b.WriteString("bases: " + strings.Join(n.Bases, ", ") + "\n")
		}
		if impls, _ := e.st.ImplsOf(n.Name); len(impls) > 0 {
			var l []string
			for _, im := range impls {
				l = append(l, im.Name+" ("+im.Path+" "+lines(im)+")")
			}
			b.WriteString("impls: " + strings.Join(l, "; ") + "\n")
		}
		if der, _ := e.st.Derived(n.Name); len(der) > 0 {
			var l []string
			for _, d := range der {
				l = append(l, d.ID)
			}
			b.WriteString("derived/implementors: " + trim(strings.Join(l, ", "), 800) + "\n")
		}
		kids, _ := e.st.Children(n.ID)
		if n.Lang == "go" {
			ms, _ := e.st.GoMethods(n.Name, path.Dir(n.Path))
			for _, m := range ms {
				if path.Dir(m.Path) == path.Dir(n.Path) {
					kids = append(kids, m)
				}
			}
		}
		if n.Kind == model.KindStruct || n.Kind == model.KindClass {
			for _, im := range e.implNodes(n) {
				ks, _ := e.st.Children(im.ID)
				kids = append(kids, ks...)
			}
		}
		if len(kids) > 0 {
			b.WriteString("members:\n")
			for i, k := range kids {
				if i >= 60 {
					fmt.Fprintf(&b, "  (+%d more)\n", len(kids)-i)
					break
				}
				loc := ""
				if k.Path != n.Path {
					loc = k.Path + ":"
				}
				b.WriteString("  " + loc + symbolLine(k) + "\n")
			}
		}
	}
	// overrides: same-named method in a base type
	if n.Kind == model.KindMethod || n.Kind == model.KindDeclaration {
		if ov := e.overrides(n); ov != "" {
			b.WriteString("overrides/implements: " + ov + "\n")
		}
	}
	q := e.lookup(ctx)
	if len(n.Calls) > 0 {
		b.WriteString("calls: " + e.renderCallees(q, n) + "\n")
	}
	if n.Kind.IsCallable() || n.Kind == model.KindDeclaration || n.Kind == model.KindMacro {
		callers := e.callers(q, []*model.Node{n}, 40)
		var l []string
		for _, c := range callers {
			if c.ID == n.ID {
				continue
			}
			l = append(l, c.ID+" "+lines(c))
		}
		if len(l) > 0 {
			b.WriteString("called by" + e.callersBy(q, n.Lang) + ": " + trim(strings.Join(l, ", "), 1200) + "\n")
		} else {
			b.WriteString("called by: (no callers found in index)\n")
		}
	}
	if withSource {
		b.WriteString(e.Source(n.ID, 0, 0, 400))
	}
	return b.String()
}

func trimLines(s string, n int) string {
	ls := strings.Split(s, "\n")
	if len(ls) > n {
		return strings.Join(ls[:n], "\n") + "\n…"
	}
	return s
}

// implNodes returns Rust impl blocks / Go method containers for a type.
func (e *Engine) implNodes(n *model.Node) []*model.Node {
	impls, _ := e.st.ImplsOf(n.Name)
	return impls
}

// overrides finds a same-named member in base types of the enclosing type.
func (e *Engine) overrides(n *model.Node) string {
	parent, _ := e.st.Get(n.ParentID)
	if parent == nil {
		return ""
	}
	typeName := parent.Name
	var bases []string
	if parent.Kind == model.KindImpl {
		bases = parent.Bases
		typeName = store.ImplType(parent.Name)
	} else {
		bases, _ = e.st.BasesOf(typeName)
	}
	var out []string
	seen := map[string]bool{}
	for len(bases) > 0 && len(seen) < 20 {
		base := bases[0]
		bases = bases[1:]
		if seen[base] {
			continue
		}
		seen[base] = true
		ms, _ := e.st.FindByName(base+"::"+n.Name, false, 5)
		ms2, _ := e.st.FindByName(base+"."+n.Name, false, 5)
		for _, m := range append(ms, ms2...) {
			if m.ID != n.ID {
				out = append(out, m.ID+" "+lines(m))
			}
		}
		more, _ := e.st.BasesOf(base)
		bases = append(bases, more...)
	}
	return strings.Join(out, ", ")
}

// renderCallees resolves call names to indexed symbols.
func (e *Engine) renderCallees(q *lookup, n *model.Node) string {
	res := e.callees(q, n)
	var internal, external []string
	for _, c := range n.Calls {
		r := res[c]
		switch {
		case len(r) == 0:
			external = append(external, e.prettyCall(c, n.Lang))
		case len(r) == 1:
			internal = append(internal, r[0].ID)
		default:
			internal = append(internal, fmt.Sprintf("%s (+%d candidates)", r[0].ID, len(r)-1))
		}
	}
	var parts []string
	if len(internal) > 0 {
		parts = append(parts, strings.Join(internal, ", "))
	}
	if len(external) > 0 {
		parts = append(parts, "external/unresolved: "+strings.Join(external, ", "))
	}
	return trim(strings.Join(parts, "; "), 1500)
}

// ---- CallGraph ----

// CallGraph walks callers or callees up to depth levels.
func (e *Engine) CallGraph(ctx context.Context, target, direction string, depth int) string {
	n, msg := e.one(target)
	if n == nil {
		return msg
	}
	if depth <= 0 {
		depth = 2
	}
	depth = min(depth, 5)
	var b strings.Builder
	b.WriteString(line(n, true) + "\n")
	q := e.lookup(ctx)
	if direction == "" || direction == "callees" || direction == "both" {
		b.WriteString("callees:\n")
		seen := map[string]bool{n.ID: true}
		e.walkCallees(q, &b, n, depth, "  ", seen)
	}
	if direction == "callers" || direction == "both" || direction == "" {
		seen := map[string]bool{n.ID: true}
		var callers strings.Builder
		e.walkCallers(q, &callers, n, depth, "  ", seen)
		b.WriteString("callers" + e.callersBy(q, n.Lang) + ":\n" + callers.String())
	}
	return b.String()
}

func (e *Engine) walkCallees(q *lookup, b *strings.Builder, n *model.Node, depth int, indent string, seen map[string]bool) {
	if depth == 0 || len(n.Calls) == 0 {
		return
	}
	res := e.callees(q, n)
	var ext []string
	for _, c := range n.Calls {
		r := res[c]
		if len(r) == 0 {
			ext = append(ext, e.prettyCall(c, n.Lang))
			continue
		}
		t := r[0]
		if seen[t.ID] {
			fmt.Fprintf(b, "%s%s %s (seen)\n", indent, t.ID, lines(t))
			continue
		}
		seen[t.ID] = true
		sum := ""
		if t.Summary != "" {
			sum = " — " + trim(t.Summary, 100)
		}
		fmt.Fprintf(b, "%s%s %s%s\n", indent, t.ID, lines(t), sum)
		e.walkCallees(q, b, t, depth-1, indent+"  ", seen)
	}
	if len(ext) > 0 {
		fmt.Fprintf(b, "%sexternal: %s\n", indent, trim(strings.Join(ext, ", "), 300))
	}
}

func (e *Engine) walkCallers(q *lookup, b *strings.Builder, n *model.Node, depth int, indent string, seen map[string]bool) {
	if depth == 0 {
		return
	}
	callers := e.callers(q, []*model.Node{n}, 50)
	for _, c := range callers {
		if seen[c.ID] {
			continue
		}
		seen[c.ID] = true
		fmt.Fprintf(b, "%s%s %s\n", indent, c.ID, lines(c))
		e.walkCallers(q, b, c, depth-1, indent+"  ", seen)
	}
}

// ---- TypeHierarchy ----

// TypeHierarchy shows bases (up) and derived types/implementors (down).
func (e *Engine) TypeHierarchy(target string, depth int) string {
	ns, err := e.resolve(target)
	if err != nil {
		return "error: " + err.Error()
	}
	name := target
	var b strings.Builder
	if len(ns) > 0 {
		var types []*model.Node
		for _, n := range ns {
			if n.Kind.IsType() {
				types = append(types, n)
			}
		}
		if len(types) > 0 {
			name = types[0].Name
			for _, t := range types {
				b.WriteString(line(t, true) + "\n")
			}
		} else if ns[0].Kind == model.KindImpl {
			name = store.ImplType(ns[0].Name)
		}
	}
	if i := strings.LastIndexAny(name, ":.#"); i >= 0 {
		name = name[i+1:]
	}
	if depth <= 0 {
		depth = 3
	}
	b.WriteString("bases (up):\n")
	up := 0
	var walkUp func(n string, d int, indent string, seen map[string]bool)
	walkUp = func(n string, d int, indent string, seen map[string]bool) {
		if d == 0 {
			return
		}
		bases, _ := e.st.BasesOf(n)
		for _, bs := range bases {
			if seen[bs] {
				continue
			}
			seen[bs] = true
			up++
			loc := ""
			if defs, _ := e.st.FindByName(bs, false, 3); len(defs) > 0 {
				for _, d := range defs {
					if d.Kind.IsType() {
						loc = " " + d.ID
						break
					}
				}
			}
			if loc == "" {
				loc = " (external)"
			}
			fmt.Fprintf(&b, "%s%s%s\n", indent, bs, loc)
			walkUp(bs, d-1, indent+"  ", seen)
		}
	}
	walkUp(name, depth, "  ", map[string]bool{name: true})
	if up == 0 {
		b.WriteString("  (none)\n")
	}
	b.WriteString("derived / implementors (down):\n")
	down := 0
	var walkDown func(n string, d int, indent string, seen map[string]bool)
	walkDown = func(n string, d int, indent string, seen map[string]bool) {
		if d == 0 {
			return
		}
		der, _ := e.st.Derived(n)
		for _, x := range der {
			child := x.Name
			if x.Kind == model.KindImpl {
				child = store.ImplType(x.Name)
			}
			if seen[x.ID] {
				continue
			}
			seen[x.ID] = true
			down++
			fmt.Fprintf(&b, "%s%s %s %s\n", indent, child, x.ID, lines(x))
			walkDown(child, d-1, indent+"  ", seen)
		}
	}
	walkDown(name, depth, "  ", map[string]bool{})
	if down == 0 {
		b.WriteString("  (none)\n")
	}
	return b.String()
}

// ---- Source ----

// Source returns numbered source lines for a target (symbol, file) or an
// explicit line range of a file. maxLines caps the output.
func (e *Engine) Source(target string, start, end, maxLines int) string {
	if maxLines <= 0 {
		maxLines = 200
	}
	var rel string
	if start > 0 {
		rel = strings.TrimPrefix(strings.TrimPrefix(target, "file:"), "./")
		if i := strings.Index(rel, "#"); i >= 0 {
			rel = rel[:i]
		}
		if end < start {
			end = start + maxLines - 1
		}
	} else {
		n, msg := e.one(target)
		if n == nil {
			return msg
		}
		if n.Kind == model.KindDir || n.Kind == model.KindRepo {
			return "target is a directory; use explore"
		}
		rel, start, end = n.Path, n.StartLine, n.EndLine
	}
	abs := filepath.Join(e.ix.Root(), filepath.FromSlash(rel))
	if !strings.HasPrefix(abs, e.ix.Root()) {
		return "path outside repository"
	}
	f, err := os.Open(abs)
	if err != nil {
		return "error: " + err.Error()
	}
	defer f.Close()
	var b strings.Builder
	fmt.Fprintf(&b, "%s:%d-%d\n", rel, start, end)
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	ln, shown := 0, 0
	for sc.Scan() {
		ln++
		if ln < start {
			continue
		}
		if ln > end {
			break
		}
		if shown >= maxLines {
			fmt.Fprintf(&b, "… truncated at %d lines (request a line range to see more)\n", maxLines)
			break
		}
		fmt.Fprintf(&b, "%d\t%s\n", ln, sc.Text())
		shown++
	}
	return b.String()
}

// ---- Dependencies ----

// Dependencies lists what a file (or directory) imports, resolved to repo
// files where possible, and which files import it.
func (e *Engine) Dependencies(target string) string {
	n, msg := e.one(target)
	if n == nil {
		return msg
	}
	all, _ := e.st.FilePaths()
	var files []*model.Node
	switch n.Kind {
	case model.KindFile:
		files = []*model.Node{n}
	case model.KindDir, model.KindRepo:
		fs, _ := e.st.AllOfKinds(model.KindFile)
		for _, f := range fs {
			if n.Kind == model.KindRepo || strings.HasPrefix(f.Path, n.Path+"/") {
				files = append(files, f)
			}
		}
	default:
		f, _ := e.st.Get(parser.FileID(n.Path))
		if f == nil {
			return "no file for " + n.ID
		}
		files = []*model.Node{f}
		n = f
	}
	inScope := map[string]bool{}
	for _, f := range files {
		inScope[f.Path] = true
	}
	internal := map[string]int{}
	external := map[string]int{}
	for _, f := range files {
		for _, imp := range f.Imports {
			if p := resolveImport(f, imp, all); p != "" {
				if !inScope[p] {
					internal[p]++
				}
			} else {
				external[imp]++
			}
		}
	}
	var b strings.Builder
	b.WriteString(n.ID + "\n")
	b.WriteString("imports (in repo): " + countList(internal, 60) + "\n")
	b.WriteString("imports (external): " + countList(external, 60) + "\n")
	// reverse dependencies
	users := map[string]bool{}
	for _, f := range files {
		ub, _ := e.st.ImportedBy(importKeys(f.Path))
		for _, u := range ub {
			if !inScope[u] {
				// confirm the import really resolves to one of our files
				uf, _ := e.st.Get(parser.FileID(u))
				if uf == nil {
					continue
				}
				for _, imp := range uf.Imports {
					if inScope[resolveImport(uf, imp, all)] {
						users[u] = true
						break
					}
				}
			}
		}
	}
	ul := make([]string, 0, len(users))
	for u := range users {
		ul = append(ul, u)
	}
	sort.Strings(ul)
	b.WriteString("imported by: " + orNone(trim(strings.Join(ul, ", "), 2000)) + "\n")
	return b.String()
}

func orNone(s string) string {
	if s == "" {
		return "(none)"
	}
	return s
}

func countList(m map[string]int, n int) string {
	type kv struct {
		k string
		v int
	}
	var l []kv
	for k, v := range m {
		l = append(l, kv{k, v})
	}
	sort.Slice(l, func(i, j int) bool { return l[i].v > l[j].v || l[i].v == l[j].v && l[i].k < l[j].k })
	var out []string
	for i, x := range l {
		if i >= n {
			out = append(out, fmt.Sprintf("(+%d)", len(l)-n))
			break
		}
		if x.v > 1 {
			out = append(out, fmt.Sprintf("%s×%d", x.k, x.v))
		} else {
			out = append(out, x.k)
		}
	}
	return orNone(strings.Join(out, ", "))
}

// importKeys returns the strings other files might use to import p.
func importKeys(p string) []string {
	keys := []string{p, path.Base(p)}
	parts := strings.Split(p, "/")
	for i := 1; i < len(parts); i++ {
		keys = append(keys, strings.Join(parts[i:], "/"))
	}
	ext := path.Ext(p)
	switch ext {
	case ".py", ".pyi":
		mod := strings.TrimSuffix(p, ext)
		mod = strings.TrimSuffix(mod, "/__init__")
		segs := strings.Split(mod, "/")
		for i := 0; i < len(segs); i++ {
			keys = append(keys, strings.Join(segs[i:], "."))
		}
	case ".go":
		dir := path.Dir(p)
		segs := strings.Split(dir, "/")
		for i := 0; i < len(segs); i++ {
			keys = append(keys, strings.Join(segs[i:], "/"))
		}
	case ".rs":
		keys = append(keys, "mod "+strings.TrimSuffix(path.Base(p), ext))
	}
	return keys
}

// resolveImport maps an import string of file f to a repo file path.
func resolveImport(f *model.Node, imp string, all []string) string {
	switch f.Lang {
	case "c", "cpp":
		// relative to the including file first, then any suffix match
		rel := path.Clean(path.Join(path.Dir(f.Path), imp))
		for _, p := range all {
			if p == rel {
				return p
			}
		}
		for _, p := range all {
			if p == imp || strings.HasSuffix(p, "/"+imp) {
				return p
			}
		}
	case "python":
		mod := strings.TrimLeft(imp, ".")
		dots := len(imp) - len(mod)
		base := ""
		if dots > 0 {
			base = path.Dir(f.Path)
			for i := 1; i < dots; i++ {
				base = path.Dir(base)
			}
		}
		rel := strings.ReplaceAll(mod, ".", "/")
		var cands []string
		if base != "" && base != "." {
			cands = append(cands, path.Join(base, rel)+".py", path.Join(base, rel, "__init__.py"))
		} else {
			cands = append(cands, rel+".py", rel+"/__init__.py")
		}
		for _, c := range cands {
			for _, p := range all {
				if p == c || strings.HasSuffix(p, "/"+c) {
					return p
				}
			}
		}
	case "go":
		for _, p := range all {
			if strings.HasSuffix(p, ".go") && !strings.HasSuffix(p, "_test.go") {
				d := path.Dir(p)
				if strings.HasSuffix(imp, "/"+d) || imp == d {
					return d + "/"
				}
			}
		}
	case "rust":
		name := ""
		switch {
		case strings.HasPrefix(imp, "mod "):
			name = strings.TrimPrefix(imp, "mod ")
			dir := path.Dir(f.Path)
			for _, c := range []string{path.Join(dir, name+".rs"), path.Join(dir, name, "mod.rs"),
				path.Join(dir, strings.TrimSuffix(path.Base(f.Path), ".rs"), name+".rs")} {
				for _, p := range all {
					if p == c {
						return p
					}
				}
			}
		case strings.HasPrefix(imp, "crate::") || strings.HasPrefix(imp, "super::") || strings.HasPrefix(imp, "self::"):
			segs := strings.Split(strings.SplitN(imp, "{", 2)[0], "::")
			for i := len(segs) - 1; i >= 1; i-- {
				cand := strings.Join(segs[1:i+1], "/")
				if cand == "" {
					continue
				}
				for _, p := range all {
					if strings.HasSuffix(p, "/"+cand+".rs") || strings.HasSuffix(p, "/"+cand+"/mod.rs") {
						return p
					}
				}
			}
		}
	}
	return ""
}

// ---- Patterns ----

// Patterns lists detected patterns with counts and examples, or the nodes
// carrying one pattern.
func (e *Engine) Patterns(pattern, prefix string, limit int) string {
	prefix = strings.TrimPrefix(prefix, "./")
	if limit <= 0 {
		limit = 30
	}
	var b strings.Builder
	if pattern == "" {
		pcs, err := e.st.PatternCounts(prefix)
		if err != nil {
			return "error: " + err.Error()
		}
		if len(pcs) == 0 {
			return "no patterns detected"
		}
		for _, p := range pcs {
			ex, _ := e.st.NodesWithPattern(p.Name, prefix, 3)
			var l []string
			for _, x := range ex {
				l = append(l, x.ID)
			}
			fmt.Fprintf(&b, "%s ×%d — %s; e.g. %s\n", p.Name, p.Count, patterns.Descriptions[p.Name], strings.Join(l, ", "))
		}
		// polymorphism: interfaces and their implementations
		ifaces, _ := e.st.NodesWithPattern("interface", prefix, 50)
		var poly []string
		for _, i := range ifaces {
			der, _ := e.st.Derived(i.Name)
			if len(der) > 0 {
				var names []string
				for _, d := range der {
					if d.Kind == model.KindImpl {
						names = append(names, store.ImplType(d.Name))
					} else {
						names = append(names, d.Name)
					}
				}
				poly = append(poly, fmt.Sprintf("%s ← %s", i.Name, capStr(names, 8)))
			}
		}
		if len(poly) > 0 {
			b.WriteString("interfaces → implementations: " + strings.Join(poly, "; ") + "\n")
		}
		b.WriteString("(call with pattern=<name> to list all occurrences)\n")
		return b.String()
	}
	ns, err := e.st.NodesWithPattern(pattern, prefix, limit)
	if err != nil {
		return "error: " + err.Error()
	}
	if len(ns) == 0 {
		var known []string
		for k := range patterns.Descriptions {
			known = append(known, k)
		}
		sort.Strings(known)
		return fmt.Sprintf("no occurrences of %q. known patterns: %s", pattern, strings.Join(known, ", "))
	}
	fmt.Fprintf(&b, "%s — %s\n", pattern, patterns.Descriptions[pattern])
	for _, n := range ns {
		b.WriteString(line(n, true) + "\n")
	}
	return b.String()
}

func capStr(l []string, n int) string {
	if len(l) <= n {
		return strings.Join(l, ", ")
	}
	return strings.Join(l[:n], ", ") + fmt.Sprintf(" (+%d)", len(l)-n)
}

// ---- Status ----

// partlyParsed lists the files, of the given ones or of all, in which a longer
// stretch of code could not be parsed.
func (e *Engine) partlyParsed(only map[string]bool) []string {
	files, _ := e.st.AllFiles()
	var out []string
	for _, f := range files {
		if slices.Contains(f.Modifiers, parser.PartlyParsed) && (only == nil || only[f.Path]) {
			out = append(out, f.Path)
		}
	}
	sort.Strings(out)
	return out
}

// Status reports index statistics.
func (e *Engine) Status() string {
	st, err := e.st.Stats()
	if err != nil {
		return "error: " + err.Error()
	}
	var kinds []string
	for k, v := range st.ByKind {
		kinds = append(kinds, fmt.Sprintf("%s %d", k, v))
	}
	sort.Strings(kinds)
	var langs []string
	for k, v := range st.ByLang {
		langs = append(langs, fmt.Sprintf("%s %d", k, v))
	}
	sort.Strings(langs)
	partly := ""
	if p := e.partlyParsed(nil); len(p) > 0 {
		partly = fmt.Sprintf("partly parsed, symbols and calls may be missing: %d files (%s)\n", len(p), capStr(p, 10))
	}
	return fmt.Sprintf("root: %s\nfiles: %d (%s)\n%snodes: %d (%s)\nvectors: %d, embedder: %s\n%slast tree build: %s\n",
		e.ix.Root(), st.Files, strings.Join(langs, ", "), partly, st.Nodes, strings.Join(kinds, ", "), st.Vectors, e.emb.Name(), e.lspStatus(st.ByLang), e.st.Meta("tree"))
}
