package query

import (
	"maps"
	"os"
	"path"
	"path/filepath"
	"regexp"
	"slices"
	"sort"
	"strings"

	"github.com/astartes/astartes/internal/model"
	"github.com/astartes/astartes/internal/parser"
	"github.com/astartes/astartes/internal/store"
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
func (e *Engine) callers(q *lookup, targets []*model.Node, limit int) []*model.Node {
	byName := map[string][]*model.Node{}
	var names []string
	for _, t := range targets {
		tok := nameToken(t)
		if _, ok := byName[tok]; !ok {
			names = append(names, tok)
		}
		byName[tok] = append(byName[tok], t)
	}
	member := map[string]bool{}
	for _, t := range targets {
		member[t.ID] = e.isMember(t)
	}
	sites, _ := e.st.CallSites(names)
	shape := e.callShape()
	srcs := map[string]bool{}
	for _, c := range sites {
		if srcs[c.Src] {
			continue
		}
		for _, t := range byName[c.Callee] {
			if shape.reaches(c, t, member[t.ID]) && e.qualMatch(c.Qual, t) {
				srcs[c.Src] = true
				break
			}
		}
	}
	e.checkCallers(q, srcs, names, targets)
	nodes, _ := e.st.GetMany(slices.Collect(maps.Keys(srcs)))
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

// callShape decides which symbols the form of a call can mean. It is made for
// one query and remembers what it read from files.
type callShape struct {
	e       *Engine
	pkgs    map[string]string // declared Go package name by file
	imports map[string]string // import path of a Go package by directory
}

func (e *Engine) callShape() *callShape {
	return &callShape{e: e, pkgs: map[string]string{}, imports: map[string]string{}}
}

// reaches reports whether a call written like c can mean t: x.f() is a member
// (in Python, x may also be a module), f() is one only in C++, and in Go f()
// stays inside the package. Whether a qualifier fits is up to qualMatch.
func (cs *callShape) reaches(c store.CallSite, t *model.Node, member bool) bool {
	switch {
	case c.Recv:
		if member || t.Lang == "python" {
			return true
		}
		// The parser guesses package names from import paths. If the guess is
		// wrong, pkg.F() looks like a method call.
		return t.Lang == "go" && c.Qual == "" && slices.Contains(t.Modifiers, "exported") &&
			cs.pkg(t) != parser.GoPackageName(cs.importPath(t)) && cs.importsPkg(c.Path, t, false)
	case c.Qual != "":
		return true
	case t.Lang == "go":
		return !member && (path.Dir(c.Path) == path.Dir(t.Path) || slices.Contains(t.Modifiers, "exported") && cs.importsPkg(c.Path, t, true))
	case t.Lang == "python" || t.Lang == "rust":
		return !member
	}
	return true
}

// pkg is the package name in the file of Go symbol t.
func (cs *callShape) pkg(t *model.Node) string {
	name, ok := cs.pkgs[t.Path]
	if !ok {
		if b, err := os.ReadFile(cs.e.abs(t.Path)); err == nil {
			if m := goPackageClause.FindSubmatch(b); m != nil {
				name = string(m[1])
			}
		}
		cs.pkgs[t.Path] = name
	}
	return name
}

func (cs *callShape) importPath(t *model.Node) string {
	dir := path.Dir(t.Path)
	imp, ok := cs.imports[dir]
	if !ok {
		imp = cs.e.goImportPath(dir)
		cs.imports[dir] = imp
	}
	return imp
}

// importsPkg reports whether a file imports the package of Go symbol t, with
// dot only as import . "path".
func (cs *callShape) importsPkg(file string, t *model.Node, dot bool) bool {
	f, _ := cs.e.st.Get(parser.FileID(file))
	if f == nil || !slices.Contains(f.Imports, cs.importPath(t)) {
		return false
	}
	if !dot {
		return true
	}
	b, err := os.ReadFile(cs.e.abs(file))
	if err != nil {
		return false
	}
	for _, m := range goDotImport.FindAllSubmatch(b, -1) {
		if string(m[1]) == cs.importPath(t) {
			return true
		}
	}
	return false
}

var (
	goPackageClause = regexp.MustCompile(`(?m)^package\s+(\w+)`)
	goDotImport     = regexp.MustCompile("(?m)^\\s*(?:import\\s*\\(?\\s*)?\\.\\s*[\"`]([^\"`\\n]+)[\"`]")
)

func (e *Engine) abs(rel string) string {
	return filepath.Join(e.ix.Root(), filepath.FromSlash(rel))
}

// goImportPath returns the path under which a directory is imported. Without
// a go.mod it is the directory itself.
func (e *Engine) goImportPath(dir string) string {
	for d := dir; ; d = path.Dir(d) {
		if b, err := os.ReadFile(e.abs(path.Join(d, "go.mod"))); err == nil {
			if m := goModule.FindSubmatch(b); m != nil {
				rel := strings.TrimPrefix(strings.TrimPrefix(dir, d), "/")
				if d == "." {
					rel = dir
				}
				return path.Join(string(m[1]), rel)
			}
		}
		if d == "." || d == "/" {
			return dir
		}
	}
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
