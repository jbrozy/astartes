package query

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"
	"unicode"

	"github.com/astartes/astartes/internal/model"
	"github.com/astartes/astartes/internal/parser"
	"github.com/astartes/astartes/internal/store"
)

// Arity checking: compare the number of arguments at each call site with
// the parameter count of the resolved target. Only reported when every
// candidate the call can resolve to rejects the argument count, so
// overloads and ambiguous names do not produce noise.

// paramRange returns the accepted argument count range of a callable.
// max is -1 for variadic functions; ok is false when the signature cannot
// be interpreted (operators, decorated functions, macros without params).
func paramRange(n *model.Node, viaReceiver bool) (lo, hi int, ok bool) {
	sig := n.Signature
	if n.Lang == "python" {
		for _, a := range n.Attrs {
			if !strings.HasPrefix(a, "@staticmethod") && !strings.HasPrefix(a, "@classmethod") && !strings.HasPrefix(a, "@property") &&
				!strings.HasPrefix(a, "@abstractmethod") && !strings.HasPrefix(a, "@abc.abstractmethod") && !strings.HasPrefix(a, "@override") {
				return 0, 0, false // decorators may change the signature
			}
		}
	}
	if slices.Contains(n.Modifiers, "operator") || strings.HasPrefix(n.Name, "operator") {
		return 0, 0, false
	}
	name := strings.TrimSuffix(n.Name, "!")
	var start int
	switch n.Lang {
	case "go":
		start = strings.Index(sig, " "+name+"(")
		if start >= 0 {
			start += len(name) + 1
		}
	case "c", "cpp":
		start = strings.Index(sig, name+"(")
		if start >= 0 {
			start += len(name)
		}
	default:
		start = strings.Index(sig, name+"(")
		if start < 0 {
			start = strings.Index(sig, name+"<")
			if start >= 0 {
				// skip the generics, which may contain parentheses: <F: Fn()>
				if end := closingAngle(sig, start+len(name)); end > 0 {
					start = end + 1 - len(name)
				}
			}
		}
		if start >= 0 {
			start += len(name)
		}
	}
	if start < 0 || start >= len(sig) || sig[start] != '(' {
		return 0, 0, false
	}
	end := matchParen(sig, start)
	if end < 0 {
		return 0, 0, false
	}
	params := splitTop(sig[start+1:end], ',')
	hi = 0
	variadic := false
	first := true
	for _, p := range params {
		p = strings.TrimSpace(p)
		if p == "" {
			continue
		}
		isFirst := first
		first = false
		switch n.Lang {
		case "python":
			if isFirst && !strings.HasPrefix(p, "*") && n.Kind == model.KindMethod && !slices.Contains(n.Modifiers, "static") {
				if !viaReceiver && !slices.Contains(n.Modifiers, "classmethod") {
					lo++
					hi++
				}
				continue
			}
			if p == "*" || p == "/" {
				continue
			}
			if strings.HasPrefix(p, "*") {
				variadic = true
				continue
			}
		case "rust":
			if isFirst && strings.Contains(p, "self") && !strings.Contains(p, ":") || strings.HasPrefix(p, "self:") || strings.HasPrefix(p, "mut self") {
				if !viaReceiver {
					lo++
					hi++
				}
				continue
			}
		case "go":
			if strings.Contains(p, "...") {
				variadic = true
				continue
			}
		case "c", "cpp":
			if p == "void" && len(params) == 1 {
				continue
			}
			if p == "..." || strings.Contains(p, "...") {
				variadic = true
				continue
			}
		}
		hi++
		if !strings.Contains(p, "=") {
			lo = hi
		}
	}
	if variadic {
		return lo, -1, true
	}
	if n.Kind == model.KindMacro && hi == 1 {
		lo = 0 // F() passes one empty argument
	}
	return lo, hi, true
}

// arityIssue is a call that does not fit the parameters of what it seems to
// call.
type arityIssue struct {
	site    store.Site
	targets []*model.Node // all that it can mean, none of them fits
	text    string
	open    bool // it is not certain that the site calls one of them
}

// arityIssues checks the given call sites. It stops when ctx is done.
func (e *Engine) arityIssues(ctx context.Context, sites []store.Site) ([]arityIssue, error) {
	srcIDs := map[string]bool{}
	for _, s := range sites {
		srcIDs[s.Src] = true
	}
	ids := make([]string, 0, len(srcIDs))
	for id := range srcIDs {
		ids = append(ids, id)
	}
	srcs, _ := e.st.GetMany(ids)
	js := &judges{e: e, p: parser.New(), byID: map[string]*refactoring{}, scans: map[string]*scanned{}}
	defer js.p.Close()
	// one time limit for all sites, not one for each
	ask, cancel := context.WithTimeout(ctx, e.lspWait)
	defer cancel()
	js.ask = ask
	shape := e.callShape()
	var out []arityIssue
	for _, s := range sites {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if s.NArgs < 0 {
			continue
		}
		from := srcs[s.Src]
		if from == nil || callsParam(from, s) {
			continue
		}
		call := s.Callee
		if s.Qual != "" {
			sep := "::"
			if from.Lang == "go" || from.Lang == "python" {
				sep = "."
			}
			call = s.Qual + sep + s.Callee
		}
		cands := e.resolveCalls(from, []string{call})[call]
		form := store.CallSite{Src: s.Src, Path: s.Path, Callee: s.Callee, Qual: s.Qual, Recv: s.Recv}
		fit := slices.DeleteFunc(slices.Clone(cands), func(c *model.Node) bool { return !shape.reaches(form, c, e.isMember(c)) })
		if len(fit) < len(cands) && !s.Recv && s.Qual == "" && e.isRepoType(s.Callee, from.Lang) {
			continue // T(x) is a conversion / constructor
		}
		cands = fit
		if from.Lang == "python" && !s.Recv && s.Qual == "" {
			// a class of the same file hides those of other files
			if i := slices.IndexFunc(cands, func(c *model.Node) bool {
				return c.Kind == model.KindClass && c.Path == s.Path && c.QualName == c.Name
			}); i >= 0 {
				cands = cands[i : i+1]
			}
		}
		if len(cands) == 0 || len(cands) > 4 {
			continue
		}
		fits := false
		var ranges [][2]int
		var expect []string
		var targets []*model.Node
		for _, c := range cands {
			t := c
			if c.Kind == model.KindClass && c.Lang == "python" {
				members, _ := e.st.Children(c.ID)
				i := slices.IndexFunc(members, func(m *model.Node) bool { return m.Name == "__init__" })
				if i < 0 {
					fits = true // dataclass / inherited __init__: unknown
					break
				}
				t = members[i]
			} else if !(c.Kind.IsCallable() || c.Kind == model.KindDeclaration || c.Kind == model.KindMacro) {
				fits = true
				break
			}
			viaRecv := s.Recv || t != c // T(...) binds self like a receiver call
			lo, hi, ok := paramRange(t, viaRecv)
			if !ok {
				fits = true
				break
			}
			if s.NArgs >= lo && (hi < 0 || s.NArgs <= hi) || e.declAccepts(t, s.NArgs) {
				fits = true
				break
			}
			targets = append(targets, t)
			ranges = append(ranges, [2]int{lo, hi})
			switch {
			case hi < 0:
				expect = append(expect, fmt.Sprintf("≥%d", lo))
			case lo == hi:
				expect = append(expect, fmt.Sprint(lo))
			default:
				expect = append(expect, fmt.Sprintf("%d-%d", lo, hi))
			}
		}
		if fits || len(targets) == 0 {
			continue
		}
		if langGroup(from.Lang) == "c" {
			n, ok := e.macroArgs(s)
			if !ok {
				continue
			}
			if n != s.NArgs {
				if slices.ContainsFunc(ranges, func(r [2]int) bool { return n >= r[0] && (r[1] < 0 || n <= r[1]) }) ||
					slices.ContainsFunc(targets, func(t *model.Node) bool { return e.declAccepts(t, n) }) {
					continue
				}
				s.NArgs = n
			}
		}
		target := targets[len(targets)-1]
		sure, note, open := false, "", ""
		for _, c := range cands {
			v, why, err := js.means(ctx, s, c)
			if err != nil {
				return nil, err
			}
			if v == maybe && open == "" {
				open = why
			}
			if v != yes {
				continue
			}
			if sure, note = true, ""; why == "" {
				break
			}
			note = " (" + why + ")"
		}
		if !sure {
			if open == "" {
				continue
			}
			note = " (" + open + ")"
		}
		out = append(out, arityIssue{site: s, targets: targets, open: !sure,
			text: fmt.Sprintf("  %s:%d %s(%d args) expects %s%s: %s `%s`", s.Path, s.Line, s.Callee, s.NArgs,
				strings.Join(model.Dedupe(expect), " or "), note, target.ID, trim(target.Signature, 120))})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].text < out[j].text })
	return out, ctx.Err()
}

// declAccepts reports whether another declaration of a C++ function takes n
// arguments: default arguments are written in the header only.
func (e *Engine) declAccepts(t *model.Node, n int) bool {
	if t.Lang != "cpp" {
		return false
	}
	for _, d := range e.symbolsNamed([]string{t.Name}) {
		if d.ID == t.ID || !e.sameSymbol(t, d) {
			continue
		}
		if lo, hi, ok := paramRange(d, true); ok && n >= lo && (hi < 0 || n <= hi) {
			return true
		}
	}
	return false
}

// judges decide whether call sites mean a symbol, one judge per symbol.
type judges struct {
	e     *Engine
	p     *parser.Parser
	ask   context.Context         // limits the time spent on language servers
	byID  map[string]*refactoring // nil if the files could not be read
	scans map[string]*scanned     // by language and name, nil if unreadable
}

// means judges whether a call site calls t, like an occurrence in a
// refactoring; a yes with a reason rests on the name alone. The index alone
// resolves by name when it does not know the receiver, which is too weak to
// call something an error.
func (js *judges) means(ctx context.Context, s store.Site, t *model.Node) (verdict, string, error) {
	r, ok := js.byID[t.ID]
	if !ok {
		var err error
		if r, err = js.judge(ctx, t); err != nil {
			return no, "", err
		}
		js.byID[t.ID] = r
	}
	if r == nil {
		return maybe, "not all files with this name could be read", nil
	}
	if r.target == nil {
		return no, "", nil
	}
	f := r.byPath[s.Path]
	if f == nil {
		return no, "", nil
	}
	for i := range f.scan.Occurrences {
		if o := &f.scan.Occurrences[i]; o.Args != nil && o.Args.Open == s.Pos {
			r.consult(js.ask, func(g *refFile, x *parser.Occurrence) bool { return x == o })
			v, why := r.classify(f, o)
			return v, why, nil
		}
	}
	return no, "", nil
}

func (js *judges) judge(ctx context.Context, t *model.Node) (*refactoring, error) {
	r := &refactoring{e: js.e, p: js.p, in: map[string]bool{}, byPath: map[string]*refFile{}, only: map[string]bool{}}
	r.aim([]*model.Node{t})
	if r.target == nil {
		return r, nil
	}
	key := langGroup(r.lang) + " " + r.name
	sc, ok := js.scans[key]
	if !ok {
		refs, err := js.e.st.References(r.name)
		for _, x := range refs {
			r.only[x.Path] = true
		}
		if err == nil {
			sc, err = r.scan(ctx)
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		if err != nil {
			sc = nil
		}
		js.scans[key] = sc
	}
	if sc == nil {
		return nil, nil
	}
	r.use(sc)
	return r, nil
}

// callsParam reports whether a plain call invokes a callback parameter of the
// enclosing function rather than a repo symbol of the same name.
func callsParam(from *model.Node, s store.Site) bool {
	if s.Recv || s.Qual != "" || s.Callee == from.Name {
		return false
	}
	_, params, _ := strings.Cut(from.Signature, "(")
	for _, id := range strings.FieldsFunc(params, func(r rune) bool {
		return r != '_' && !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if id == s.Callee {
			return true
		}
	}
	return false
}

// arity returns the calls under a path prefix that are certainly wrong, and
// the number of those whose target is not certain.
func (e *Engine) arity(ctx context.Context, prefix string) (wrong []string, open int, err error) {
	sites, err := e.st.SitesIn(prefix)
	if err != nil {
		return nil, 0, err
	}
	issues, err := e.arityIssues(ctx, sites)
	for _, i := range issues {
		if i.open {
			open++
		} else {
			wrong = append(wrong, i.text)
		}
	}
	return wrong, open, err
}
