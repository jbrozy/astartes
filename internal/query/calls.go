package query

import (
	"os"
	"path"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/astartes/astartes/internal/model"
	"github.com/astartes/astartes/internal/parser"
)

// Call resolution. Calls are recorded as "name" (receiver unknown, e.g.
// obj.method()) or "qual.name"/"qual::name" (package, module, type or
// namespace qualifier). A qualified call only resolves to a symbol whose
// scope matches the qualifier, so fmt.Sprintf never resolves to a repo
// function named Sprintf.

// lastSeg returns the last component of a qualifier.
func lastSeg(q string) string {
	if i := strings.LastIndex(q, "::"); i >= 0 {
		q = q[i+2:]
	}
	if i := strings.LastIndex(q, "."); i >= 0 {
		q = q[i+1:]
	}
	return q
}

// scopeNames returns the qualifier names under which n can be called:
// enclosing types/namespaces, its Go package, its Python/Rust module.
func (e *Engine) scopeNames(n *model.Node) map[string]bool {
	out := map[string]bool{"crate": true, "super": true, "self": true}
	sep := "::"
	if n.Lang == "go" || n.Lang == "python" {
		sep = "."
	}
	parts := strings.Split(n.QualName, sep)
	for _, p := range parts[:max(0, len(parts)-1)] {
		out[p] = true
	}
	switch n.Lang {
	case "go":
		out[e.goPackage(n)] = true
	case "python", "rust":
		base := strings.TrimSuffix(path.Base(n.Path), path.Ext(n.Path))
		if base == "__init__" || base == "mod" || base == "lib" {
			base = path.Base(path.Dir(n.Path))
		}
		out[base] = true
	}
	return out
}

// goPackage is the name under which other packages use n's package. For the
// repository root it comes from go.mod.
func (e *Engine) goPackage(n *model.Node) string {
	dir := path.Dir(n.Path)
	if dir != "." {
		return path.Base(dir)
	}
	e.rootOnce.Do(func() {
		e.rootPkg = "."
		if b, err := os.ReadFile(filepath.Join(e.ix.Root(), "go.mod")); err == nil {
			if m := goModule.FindSubmatch(b); m != nil {
				e.rootPkg = parser.GoPackageName(string(m[1]))
			}
		}
	})
	return e.rootPkg
}

var goModule = regexp.MustCompile(`(?m)^module\s+"?([^\s"]+)`)

// callers returns the symbols that call any of targets, honouring call
// qualifiers.
func (e *Engine) callers(targets []*model.Node, limit int) []*model.Node {
	byName := map[string][]*model.Node{}
	var names []string
	for _, t := range targets {
		tok := nameToken(t)
		if _, ok := byName[tok]; !ok {
			names = append(names, tok)
		}
		byName[tok] = append(byName[tok], t)
	}
	sites, _ := e.st.CallSites(names)
	srcs := map[string]bool{}
	var ids []string
	for _, c := range sites {
		if srcs[c.Src] {
			continue
		}
		for _, t := range byName[c.Callee] {
			if e.qualMatch(c.Qual, t) {
				srcs[c.Src] = true
				ids = append(ids, c.Src)
				break
			}
		}
	}
	nodes, _ := e.st.GetMany(ids)
	out := make([]*model.Node, 0, len(nodes))
	for _, n := range nodes {
		// a caller in another language cannot call this symbol
		if len(targets) > 0 && n.Lang != targets[0].Lang {
			continue
		}
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	if len(out) > limit {
		out = out[:limit]
	}
	return out
}

// resolveCalls maps recorded calls of from to candidate definitions, best
// first: same file, same directory, same language; definitions before
// declarations. Calls that cannot be resolved are absent from the map.
func (e *Engine) resolveCalls(from *model.Node, calls []string) map[string][]*model.Node {
	var names []string
	for _, c := range calls {
		_, n := parser.SplitCall(c)
		names = append(names, n)
	}
	syms := e.symbolsNamed(names)
	byName := map[string][]*model.Node{}
	for _, s := range syms {
		if s.Lang != from.Lang {
			continue
		}
		if s.Kind.IsType() && s.Kind != model.KindClass && s.Kind != model.KindStruct {
			continue
		}
		byName[s.Name] = append(byName[s.Name], s)
	}
	rank := func(s *model.Node) int {
		r := 0
		if s.Path == from.Path {
			r -= 100
		} else if path.Dir(s.Path) == path.Dir(from.Path) {
			r -= 50
		}
		if s.Kind == model.KindDeclaration {
			r += 10
		}
		return r
	}
	out := map[string][]*model.Node{}
	for _, c := range calls {
		qual, name := parser.SplitCall(c)
		var cands []*model.Node
		for _, s := range byName[name] {
			if e.qualMatch(qual, s) {
				cands = append(cands, s)
			}
		}
		if from.Lang == "go" && qual == "" {
			// unqualified Go calls stay inside the package (or are methods)
			var same []*model.Node
			for _, s := range cands {
				if path.Dir(s.Path) == path.Dir(from.Path) || s.Kind == model.KindMethod {
					same = append(same, s)
				}
			}
			cands = same
		}
		if len(cands) == 0 {
			continue
		}
		if qual != "" && len(cands) > 1 {
			// members of the receiver's own type beat inherited/trait ones
			if t, ok := e.evalType(qual, from.Lang, 0); ok {
				var direct []*model.Node
				for _, s := range cands {
					if e.scopeNames(s)[lastSeg(t)] {
						direct = append(direct, s)
					}
				}
				if len(direct) > 0 {
					cands = direct
				}
			}
		}
		sort.SliceStable(cands, func(i, j int) bool { return rank(cands[i]) < rank(cands[j]) })
		out[c] = preferDefinitions(cands)
	}
	return out
}
