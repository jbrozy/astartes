package query

import (
	"bytes"
	"context"
	"fmt"
	"go/format"
	"os"
	"os/exec"
	"path"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/astartes/astartes/internal/lsp"
	"github.com/astartes/astartes/internal/model"
	"github.com/astartes/astartes/internal/parser"
)

// Refactoring: rename a symbol or change its parameters together with every
// call, in one step instead of one edit per site.
//
// Each file that contains the name is parsed again for exact byte ranges, and
// every occurrence is judged: it means the target, it means something else, or
// it is uncertain. A single uncertain occurrence stops the whole change until
// the caller decides about it, so nothing is edited on a guess.

// RefactorOptions describe the change. Args and Params are templates: $1, $2
// stand for the current items, $* for all of them.
type RefactorOptions struct {
	Rename string
	Args   *string
	Params *string
	// DryRun only reports what would change.
	DryRun bool
	// Uncertain decides about uncertain sites: "skip", "change", or a comma
	// separated list of the path:line to change.
	Uncertain string
}

type verdict int

const (
	no verdict = iota
	yes
	maybe
)

type refFile struct {
	path string
	src  []byte
	scan *parser.Scan
}

type refSite struct {
	f   *refFile
	occ *parser.Occurrence
	v   verdict
	why string
}

func (s *refSite) loc() string { return fmt.Sprintf("%s:%d", s.f.path, s.occ.Line) }

// iface is a Go interface that declares a method with the target's name.
type iface struct {
	name    string
	methods []string
	linked  bool // the target's type implements it
}

type refactoring struct {
	pasting map[string]bool // macros that use ##, by name
	e       *Engine
	p       *parser.Parser
	opt     RefactorOptions
	name    string
	lang    string
	target  *model.Node
	family  []*model.Node   // the target with its declarations, overrides and implementations
	in      map[string]bool // ids of family, plus constructors when a type is renamed
	others  []*model.Node   // unrelated symbols with the same name
	linked  []*model.Node   // methods of other types that implement a common interface
	only    map[string]bool // files that contain the name, nil if not known
	files   []*refFile
	byPath  map[string]*refFile
	paths   []string        // all indexed files of the language
	fields  bool            // some struct has a field with this name
	ifaces  []*iface        // Go interfaces that declare a method with this name
	crates  map[string]bool // Rust: directories with a lib.rs or main.rs
	notes   []string
	defs    map[*parser.Occurrence][]lsp.Location // answers of the language server
	server  string                                // its name, "" if it answered nothing
	problem string                                // why it did not answer everything

	isType, isMacro, isMethod, nested, local bool
}

// Refactor applies (or previews) a change to a symbol and all its uses.
func (e *Engine) Refactor(ctx context.Context, sess *Session, target string, o RefactorOptions) string {
	if o.Rename == "" && o.Args == nil && o.Params == nil {
		return "error: nothing to do; pass rename, params or args"
	}
	r := &refactoring{e: e, p: parser.New(), opt: o, in: map[string]bool{}, byPath: map[string]*refFile{}}
	defer r.p.Close()
	if msg := r.find(target); msg != "" {
		return msg
	}
	if err := r.load(ctx); err != nil {
		return "error: " + err.Error()
	}
	if msg := r.checkNewName(ctx); msg != "" {
		return msg
	}
	r.consult(ctx, nil)
	sites, texts := r.judge(ctx)
	r.addNotes()
	return r.run(ctx, sess, sites, texts)
}

// ---- target ----

func langGroup(l string) string {
	if l == "cpp" {
		return "c"
	}
	return l
}

// owner is the type a method belongs to.
func owner(n *model.Node) string { return stripTypeArgs(selfOf(n)) }

func stripTypeArgs(s string) string {
	if i := strings.IndexAny(s, "<["); i > 0 {
		return s[:i]
	}
	return s
}

func (e *Engine) isMember(n *model.Node) bool {
	if n.Kind != model.KindMethod && n.Kind != model.KindDeclaration {
		return false
	}
	if p, _ := e.st.Get(n.ParentID); p != nil && (p.Kind.IsType() || p.Kind == model.KindImpl) {
		return true
	}
	if n.Lang == "go" {
		return n.Kind == model.KindMethod
	}
	// out-of-line C++ definition: Type::name, but ns::name is a function. The
	// class may be missing in the index, e.g. in a generated header.
	for _, t := range e.symbolsNamed([]string{owner(n)}) {
		if langGroup(t.Lang) == "c" && t.Kind.IsType() {
			return true
		}
	}
	return n.Kind == model.KindMethod && langGroup(n.Lang) == "c" && !e.isNamespace(owner(n))
}

// fileLocal reports whether a C/C++ symbol is invisible to other files.
func (e *Engine) fileLocal(n *model.Node) bool {
	if langGroup(n.Lang) != "c" || isHeader(n.Path) {
		return false
	}
	if strings.Contains(n.QualName, "(anonymous)") || n.Kind == model.KindMacro {
		return true
	}
	if n.Kind.IsType() {
		// struct Outer::Inner {…} may belong to a class from a header
		for _, t := range e.ownerTypes(owner(n), n.Lang) {
			if t.Path != n.Path && e.isOwner(t, n) {
				return false
			}
		}
		return true
	}
	return slices.Contains(n.Modifiers, "static") && !e.isMember(n)
}

// sameSymbol reports whether two nodes declare or define the same thing.
func (e *Engine) sameSymbol(a, b *model.Node) bool {
	if a.ID == b.ID {
		return true
	}
	if langGroup(a.Lang) != langGroup(b.Lang) || nameToken(a) != nameToken(b) {
		return false
	}
	switch a.Lang {
	case "go":
		return a.QualName == b.QualName && path.Dir(a.Path) == path.Dir(b.Path)
	case "python":
		return a.QualName == b.QualName && a.Path == b.Path
	case "rust":
		return a.QualName == b.QualName && a.Path == b.Path && e.rustTrait(a) == e.rustTrait(b) && (a.Kind == model.KindMacro) == (b.Kind == model.KindMacro)
	}
	if (e.fileLocal(a) || e.fileLocal(b)) && a.Path != b.Path || a.Kind.IsType() != b.Kind.IsType() {
		return false
	}
	x, y := a.QualName, b.QualName
	if len(x) > len(y) {
		x, y = y, x
	}
	return x == y || strings.Contains(x, "::") && strings.HasSuffix(y, "::"+x)
}

// rustTrait names the trait that declares or prescribes a method.
func (e *Engine) rustTrait(n *model.Node) string {
	p, _ := e.st.Get(n.ParentID)
	switch {
	case p == nil:
	case p.Kind == model.KindTrait:
		return p.Name
	case p.Kind == model.KindImpl && len(p.Bases) > 0:
		return lastSeg(p.Bases[0])
	}
	return ""
}

// familyOf returns all nodes that must change together with n: declarations,
// definitions per platform, overrides and trait implementations.
func (e *Engine) familyOf(n *model.Node) []*model.Node {
	var same []*model.Node
	for _, s := range e.symbolsNamed([]string{n.Name}) {
		if langGroup(s.Lang) == langGroup(n.Lang) {
			same = append(same, s)
		}
	}
	in := map[string]bool{n.ID: true}
	fam := []*model.Node{n}
	trait := ""
	if n.Lang == "rust" {
		trait = e.rustTrait(n)
	}
	related := func(a, b *model.Node) bool {
		if e.sameSymbol(a, b) {
			return true
		}
		switch n.Lang {
		case "rust":
			return trait != "" && e.rustTrait(b) == trait
		case "go":
			return false
		}
		if !e.isMember(a) || !e.isMember(b) {
			return false
		}
		x, y := owner(a), owner(b)
		return slices.Contains(e.allBases(x), y) && e.meansOwner(a, b) || slices.Contains(e.allBases(y), x) && e.meansOwner(b, a)
	}
	for i := 0; i < len(fam); i++ {
		for _, s := range same {
			if !in[s.ID] && related(fam[i], s) {
				in[s.ID] = true
				fam = append(fam, s)
			}
		}
	}
	return fam
}

// ownerTypes returns the distinct types in the repository that share the name
// of n's owner.
func (e *Engine) ownerTypes(name, lang string) []*model.Node {
	var out []*model.Node
	seen := map[string]bool{}
	for _, t := range e.symbolsNamed([]string{name}) {
		if langGroup(t.Lang) != langGroup(lang) || !t.Kind.IsType() || t.Kind == model.KindTypedef {
			continue
		}
		key := t.QualName
		switch lang {
		case "go":
			key = path.Dir(t.Path)
		case "python", "rust":
			key += " " + t.Path
		}
		if !seen[key] {
			seen[key] = true
			out = append(out, t)
		}
	}
	return out
}

// isOwner reports whether type t is the owner of member n.
func (e *Engine) isOwner(t, n *model.Node) bool {
	switch n.Lang {
	case "go":
		return path.Dir(t.Path) == path.Dir(n.Path)
	case "python", "rust":
		return t.Path == n.Path
	}
	scope := strings.Join(namespaces(n), "::")
	name := strings.ReplaceAll(t.QualName, "(anonymous)::", "")
	return scope == name || strings.HasSuffix(name, "::"+scope)
}

// visibleType picks the type that a plain name means at a place: the innermost
// enclosing scope in C++, the package, file or its imports elsewhere.
func (e *Engine) visibleType(file, scope string, types []*model.Node) *model.Node {
	var hit *model.Node
	best := -1
	for _, t := range types {
		rank := -1
		switch t.Lang {
		case "go":
			if path.Dir(t.Path) == path.Dir(file) {
				rank = 1
			}
		case "python", "rust":
			if t.Path == file {
				rank = 1
				break
			}
			if f, _ := e.st.Get(parser.FileID(file)); f != nil {
				paths, _ := e.st.FilePaths()
				for _, imp := range f.Imports {
					if resolveImport(f, imp, paths) == t.Path {
						rank = 0
					}
				}
			}
		default:
			outer := ""
			if i := strings.LastIndex(t.QualName, "::"); i >= 0 {
				outer = t.QualName[:i]
			}
			if outer == "" || scope == outer || strings.HasPrefix(scope, outer+"::") {
				rank = len(outer)
			}
		}
		if rank > best {
			hit, best = t, rank
		} else if rank == best && rank >= 0 {
			hit = nil // two equally good candidates
		}
	}
	return hit
}

// meansOwner reports whether the name of b's type, used by a's type as a base,
// means b's type and not another one of the same name.
func (e *Engine) meansOwner(a, b *model.Node) bool {
	types := e.ownerTypes(owner(b), b.Lang)
	if len(types) < 2 {
		return true
	}
	t := e.visibleType(a.Path, a.QualName, types)
	return t != nil && e.isOwner(t, b)
}

func (r *refactoring) find(target string) string {
	e := r.e
	ns, err := e.resolve(target)
	if err != nil {
		return "error: " + err.Error()
	}
	if len(ns) == 0 {
		_, msg := e.one(target)
		return msg
	}
	rest := r.aim(ns)
	t := r.target
	if t == nil {
		return fmt.Sprintf("error: %s is a %s; only functions, methods, types and macros can be refactored", ns[0].ID, ns[0].Kind)
	}
	if len(rest) > 0 {
		var b strings.Builder
		fmt.Fprintf(&b, "nothing changed: %q names several unrelated symbols; pass one of these ids:\n", target)
		for _, n := range append([]*model.Node{t}, rest...) {
			b.WriteString("  " + n.ID + " " + lines(n) + " `" + trim(n.Signature, 100) + "`\n")
		}
		return b.String()
	}
	if msg := r.unsupported(); msg != "" {
		return "nothing changed: " + msg
	}
	return ""
}

// aim makes one of ns the target and collects its family and its namesakes.
// It returns the symbols of ns that are not part of the family. The target
// stays nil if ns are not symbols with uses, but files or namespaces.
func (r *refactoring) aim(ns []*model.Node) (rest []*model.Node) {
	e, t := r.e, ns[0]
	for _, n := range ns { // a type before its constructors
		if n.Kind.IsType() && owner(t) == n.Name {
			t = n
		}
	}
	if !t.Kind.IsSymbol() || t.Kind == model.KindNamespace || t.Kind == model.KindImpl {
		return nil
	}
	r.target, r.name, r.lang = t, nameToken(t), t.Lang
	r.family = e.familyOf(t)
	for _, n := range r.family {
		r.in[n.ID] = true
	}
	for _, n := range ns {
		if !r.in[n.ID] && !(t.Kind.IsType() && owner(n) == t.Name && n.Name == t.Name) {
			rest = append(rest, n)
		}
	}
	r.isType, r.isMacro, r.isMethod = t.Kind.IsType(), t.Kind == model.KindMacro, e.isMember(t)
	r.local = e.fileLocal(t)
	if p, _ := e.st.Get(t.ParentID); p != nil && p.Kind.IsCallable() {
		r.nested = true
	}
	for _, n := range e.symbolsNamed([]string{t.Name, r.name, r.name + "!", "~" + r.name}) {
		if r.in[n.ID] || langGroup(n.Lang) != langGroup(r.lang) {
			continue
		}
		if r.isType && owner(n) == r.name && (slices.Contains(n.Modifiers, "constructor") || slices.Contains(n.Modifiers, "destructor")) &&
			slices.ContainsFunc(r.family, func(t *model.Node) bool { return e.isOwner(t, n) }) {
			r.in[n.ID] = true
			continue
		}
		r.others = append(r.others, n)
	}
	return rest
}

var goTest = regexp.MustCompile(`^func (Test|Benchmark|Fuzz|Example)\w*\((\w+ \*testing\.[TBF])?\)`)

// unsupported explains why the target cannot be changed safely.
func (r *refactoring) unsupported() string {
	e, t := r.e, r.target
	if !r.isMethod && (r.name == "main" || r.name == "init" && r.lang == "go") {
		return t.ID + " is an entry point"
	}
	if r.lang == "rust" && r.isType && owner(t) != "" {
		if p, _ := e.st.Get(t.ParentID); p != nil && (p.Kind == model.KindImpl || p.Kind == model.KindTrait) {
			return t.ID + " is an associated type"
		}
	}
	if strings.HasPrefix(t.Name, "operator") || strings.HasPrefix(t.Name, "~") {
		return t.ID + " is an operator or destructor"
	}
	if r.lang == "python" && strings.HasPrefix(r.name, "__") && strings.HasSuffix(r.name, "__") {
		return t.ID + " is a special method that Python calls itself"
	}
	if slices.Contains(t.Modifiers, "constructor") {
		return t.ID + " is a constructor; rename the type instead"
	}
	if r.opt.Args != nil && r.isType {
		return "args only applies to functions, methods and macros"
	}
	if (r.opt.Args != nil || r.opt.Params != nil) && (r.lang == "rust" && slices.ContainsFunc(t.Attrs, func(a string) bool { return strings.HasSuffix(strings.TrimSuffix(a, "]"), "test") }) ||
		r.lang == "go" && strings.HasSuffix(t.Path, "_test.go") && goTest.MatchString(t.Signature)) {
		return t.ID + " is a test; the test runner calls it"
	}
	for _, n := range r.family {
		for _, a := range n.Attrs {
			if r.opt.Rename != "" && strings.Contains(a, "fixture") {
				return n.ID + " is a pytest fixture; tests request it by parameter name"
			}
		}
		if r.lang == "rust" {
			if tr := e.rustTrait(n); tr != "" && !e.isRepoType(tr, "rust") {
				return fmt.Sprintf("%s implements %s, which is defined outside this repository", n.ID, tr)
			}
		}
		if n.Lang == "cpp" && slices.Contains(n.Modifiers, "override") {
			found := false
			for _, m := range r.family {
				found = found || slices.Contains(e.allBases(owner(n)), owner(m))
			}
			if !found {
				return n.ID + " overrides a method of a class outside this repository"
			}
		}
	}
	if (r.opt.Args != nil || r.opt.Params != nil) && langGroup(r.lang) == "c" {
		// overloads: same name and scope, different parameters
		seen := map[string]string{}
		for _, n := range r.family {
			ps, ok := paramTypes(n.Signature)
			if !ok || n.Lang != "cpp" {
				continue
			}
			key := n.Path + " " + n.QualName
			sig := strings.Join(ps, ",")
			if old, dup := seen[key]; dup && old != sig {
				return n.QualName + " is overloaded; calls to the overloads cannot be told apart"
			}
			seen[key] = sig
		}
	}
	return ""
}

// ---- files ----

// scanned holds the parsed files that contain a name. Judges of several
// symbols with this name can share it.
type scanned struct {
	files  []*refFile
	byPath map[string]*refFile
	paths  []string // all indexed files of the language
}

func (r *refactoring) load(ctx context.Context) error {
	sc, err := r.scan(ctx)
	if err != nil {
		return err
	}
	r.use(sc)
	return nil
}

func (r *refactoring) scan(ctx context.Context) (*scanned, error) {
	files, err := r.e.st.AllFiles()
	if err != nil {
		return nil, err
	}
	sc := &scanned{byPath: map[string]*refFile{}}
	word := []byte(r.name)
	for _, n := range files {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		if langGroup(n.Lang) != langGroup(r.lang) {
			continue
		}
		sc.paths = append(sc.paths, n.Path)
		if r.only != nil && !r.only[n.Path] {
			continue
		}
		src, err := os.ReadFile(r.abs(n.Path))
		if err != nil {
			return nil, err
		}
		if !bytes.Contains(src, word) {
			continue
		}
		f := &refFile{path: n.Path, src: src}
		if f.scan, err = r.p.Scan(ctx, parser.Lang(n.Lang), n.Path, src, r.name); err != nil {
			return nil, fmt.Errorf("%s: %w", n.Path, err)
		}
		sc.files = append(sc.files, f)
		sc.byPath[n.Path] = f
	}
	sort.Slice(sc.files, func(i, j int) bool { return sc.files[i].path < sc.files[j].path })
	return sc, nil
}

// use takes the scanned files and derives what they say about the target.
func (r *refactoring) use(sc *scanned) {
	r.files, r.byPath, r.paths = sc.files, sc.byPath, sc.paths
	for _, f := range r.files {
		for i := range f.scan.Occurrences {
			o := &f.scan.Occurrences[i]
			if o.Field || o.Assigned {
				r.fields = true
			}
			if o.Role == parser.RoleDef && r.lang == "go" && defAt(f, o, r.name) == nil {
				if in := innermost(f, o.Line); in != nil && in.Kind == model.KindTrait {
					i := &iface{name: in.Name}
					src := strings.Join(strings.Split(string(f.src), "\n")[in.StartLine-1:in.EndLine], "\n")
					for _, m := range ifaceMethod.FindAllStringSubmatch(src, -1) {
						i.methods = append(i.methods, m[1])
					}
					r.ifaces = append(r.ifaces, i)
				}
			}
		}
	}
	if r.isMethod {
		var rest []*model.Node
		for _, i := range r.ifaces {
			i.linked = r.implements(r.target, i)
		}
		for _, n := range r.others {
			hit := false
			for _, i := range r.ifaces {
				hit = hit || i.linked && r.e.isMember(n) && r.implements(n, i)
			}
			if hit {
				r.linked = append(r.linked, n)
			} else {
				rest = append(rest, n)
			}
		}
		r.others = rest
	}
}

var ifaceMethod = regexp.MustCompile(`(?:[{;]|\n)\s*([A-Za-z_]\w*)\(`)

// implements reports whether the type of Go method n has all methods of i.
func (r *refactoring) implements(n *model.Node, i *iface) bool {
	have := map[string]bool{}
	types := append([]string{owner(n)}, r.e.allBases(owner(n))...)
	for _, m := range r.e.symbolsNamed(i.methods) {
		if m.Lang == "go" && slices.Contains(types, owner(m)) && (owner(m) != owner(n) || path.Dir(m.Path) == path.Dir(n.Path)) {
			have[m.Name] = true
		}
	}
	for _, m := range i.methods {
		if !have[m] {
			return false
		}
	}
	return true
}

// shared names the interface the target cannot leave alone.
func (r *refactoring) shared() string {
	var names []string
	for _, i := range r.ifaces {
		if i.linked {
			names = append(names, i.name)
		}
	}
	if len(names) == 0 {
		return ""
	}
	why := "interface " + strings.Join(model.Dedupe(names), ", ") + " requires this method"
	if len(r.linked) > 0 {
		var ts []string
		for _, n := range r.linked {
			ts = append(ts, owner(n))
		}
		why += "; also implemented by " + capStr(model.Dedupe(ts), 5)
	}
	return why
}

func (r *refactoring) abs(rel string) string { return r.e.abs(rel) }

// file returns the scan of any indexed file, loading it on demand.
func (r *refactoring) file(p string) *refFile {
	if f, ok := r.byPath[p]; ok {
		return f
	}
	var f *refFile
	if src, err := os.ReadFile(r.abs(p)); err == nil {
		if s, err := r.p.Scan(context.Background(), parser.Lang(r.lang), p, src, r.name); err == nil {
			f = &refFile{path: p, src: src, scan: s}
		}
	}
	r.byPath[p] = f
	return f
}

// defAt returns the symbol whose name is written at a definition occurrence.
func defAt(f *refFile, o *parser.Occurrence, name string) *model.Node {
	var best *model.Node
	for _, s := range f.scan.Symbols {
		if s.Kind == model.KindNamespace || s.Kind == model.KindImpl || nameToken(s) != name || o.Line < s.StartLine || o.Line > s.EndLine {
			continue
		}
		if s.Lang == "go" && s.Kind == model.KindTrait && o.Params != nil {
			continue // a method of an interface with the same name
		}
		if best == nil || s.Lines() <= best.Lines() {
			best = s
		}
	}
	return best
}

func innermost(f *refFile, ln int) *model.Node {
	var best *model.Node
	for _, s := range f.scan.Symbols {
		if ln < s.StartLine || ln > s.EndLine {
			continue
		}
		if best == nil || s.Lines() <= best.Lines() {
			best = s
		}
	}
	return best
}

// ---- judging occurrences ----

func (r *refactoring) judge(ctx context.Context) (sites, texts []*refSite) {
	clean := len(r.others) == 0 && !r.fields && distinctive(r.name)
	for _, f := range r.files {
		for i := range f.scan.Occurrences {
			o := &f.scan.Occurrences[i]
			s := &refSite{f: f, occ: o}
			if o.Role == parser.RoleText || o.Role == parser.RoleString {
				texts = append(texts, s)
				continue
			}
			s.v, s.why = r.classify(f, o)
			if s.v == yes {
				s.why = "" // reasons are for open decisions
			}
			if s.v == no {
				clean = clean && (o.Role != parser.RoleLocal && o.Bound < 0)
				continue
			}
			sites = append(sites, s)
		}
	}
	if r.opt.Rename == "" {
		return sites, nil
	}
	r.markShadowed(ctx, sites)
	sites = append(sites, r.pasted()...)
	for _, s := range texts {
		if s.occ.Role == parser.RoleText && (clean || r.ownDoc(s)) {
			s.v = yes
		}
	}
	return sites, texts
}

// pasted finds C macros that build the name from pieces (UV__ ## name). Such
// uses cannot be renamed.
func (r *refactoring) pasted() []*refSite {
	if langGroup(r.lang) != "c" {
		return nil
	}
	var out []*refSite
	for _, p := range r.paths {
		src, err := os.ReadFile(r.abs(p))
		if err != nil || !bytes.Contains(src, []byte("##")) {
			continue
		}
		for _, m := range tokenPaste.FindAllSubmatchIndex(src, -1) {
			piece := func(i int) string {
				if m[i] < 0 {
					return ""
				}
				return string(src[m[i]:m[i+1]])
			}
			pre, suf := piece(2), piece(4)
			// single words are usually macro parameters
			if len(pre) > 2 && strings.HasSuffix(pre, "_") && strings.HasPrefix(r.name, pre) && len(r.name) > len(pre) ||
				len(suf) > 2 && strings.HasPrefix(suf, "_") && strings.HasSuffix(r.name, suf) && len(r.name) > len(suf) {
				out = append(out, &refSite{f: &refFile{path: p, src: src}, v: maybe, why: "## may build this name; edit such uses by hand",
					occ: &parser.Occurrence{Start: m[0], End: m[1], Line: bytes.Count(src[:m[0]], []byte("\n")) + 1, Role: parser.RoleString}})
			}
		}
	}
	return out
}

var tokenPaste = regexp.MustCompile(`(\w+)?[ \t]*##[ \t]*(\w+)?`)

// stdMethods are Go methods that types often have to satisfy an interface of
// the standard library.
var stdMethods = strings.Fields("Read Write Close Seek ReadAt WriteAt ReadFrom WriteTo ReadByte WriteByte WriteString String GoString Format Error Unwrap Is As Len Less Swap Push Pop ServeHTTP RoundTrip Header WriteHeader Flush Hijack MarshalJSON UnmarshalJSON MarshalText UnmarshalText MarshalBinary UnmarshalBinary Scan Value Set Lock Unlock Open Stat Readdir ReadDir Name Size Mode ModTime IsDir Sys Deadline Done Err ProtoReflect ProtoMessage Reset")

// addNotes warns about uses that no source code shows.
func (r *refactoring) addNotes() {
	if r.lang == "go" && r.isMethod && slices.Contains(stdMethods, r.name) {
		r.notes = append(r.notes, owner(r.target)+" may no longer satisfy a standard library interface that requires "+r.name)
	}
	if r.lang == "python" {
		for _, n := range r.family {
			for _, a := range n.Attrs {
				switch strings.TrimPrefix(strings.SplitN(a, "(", 2)[0], "@") {
				case "property", "staticmethod", "classmethod", "abstractmethod", "abc.abstractmethod", "override", "t.overload", "typing.overload", "overload", "functools.wraps", "wraps":
				default:
					r.notes = append(r.notes, fmt.Sprintf("%s is decorated with %s, which may depend on its name or parameters", n.ID, trim(a, 40)))
					return
				}
			}
			for _, b := range r.e.allBases(owner(n)) {
				if r.isMethod && r.opt.Rename != "" && !r.e.isRepoType(b, "python") && !slices.Contains([]string{"object", "ABC", "Protocol", "Generic", "Exception", "Enum", "NamedTuple", "TypedDict"}, lastSeg(b)) {
					r.notes = append(r.notes, fmt.Sprintf("base class %s is not in this repository; check that it does not define %s", b, r.name))
					return
				}
			}
		}
	}
}

// ownDoc reports whether a comment belongs to the target's definition.
func (r *refactoring) ownDoc(s *refSite) bool {
	for _, n := range r.family {
		if n.Path != s.f.path || s.occ.Line > n.EndLine {
			continue
		}
		start := n.StartLine
		src := strings.Split(string(s.f.src), "\n")
		for start > 1 && commentLine.MatchString(src[start-2]) {
			start--
		}
		if s.occ.Line >= start {
			return true
		}
	}
	return false
}

var commentLine = regexp.MustCompile(`^\s*(//|#[^\w]|/?\*|#$)`)

// distinctive names are unlikely to be used by foreign code for something else.
func distinctive(s string) bool {
	t := strings.Trim(s, "_")
	return len(t) >= 8 && (strings.Contains(t, "_") || strings.ToLower(t[1:]) != t[1:])
}

// private reports whether the name can only belong to code of this package.
func (r *refactoring) private() bool {
	switch r.lang {
	case "go":
		return strings.ToLower(r.name[:1]) == r.name[:1]
	case "python":
		return strings.HasPrefix(r.name, "_")
	}
	return false
}

// syntactic judges an occurrence by the index alone.
func (r *refactoring) syntactic(f *refFile, o *parser.Occurrence) (verdict, string) {
	if r.lang == "go" && r.private() && path.Dir(f.path) != path.Dir(r.target.Path) {
		return no, ""
	}
	if r.lang == "rust" && o.Role != parser.RoleImport && o.Role != parser.RoleLocal && o.Macro != r.isMacro {
		return no, ""
	}
	if o.TypeIdent != r.isType && langGroup(r.lang) == "c" && o.Role != parser.RoleDef {
		// struct foo and the function foo live side by side in C
		for _, n := range r.others {
			if n.Kind.IsType() != r.isType {
				return no, ""
			}
		}
	}
	switch o.Role {
	case parser.RoleDef:
		if s := defAt(f, o, r.name); s != nil {
			if r.in[s.ID] {
				return yes, ""
			}
			for _, n := range r.linked {
				if n.ID == s.ID {
					return maybe, r.shared()
				}
			}
			return no, ""
		}
		if in := innermost(f, o.Line); r.lang == "go" && in != nil && in.Kind == model.KindTrait {
			return r.viaInterface(in.Name)
		}
		if r.isMethod {
			return maybe, "defined in a local class, which may override it"
		}
		return r.plain(f, o)
	case parser.RoleLocal:
		if o.Key && r.isType && r.lang == "go" {
			if d, _ := r.e.st.Derived(r.name); len(d) > 0 {
				return maybe, "may set the embedded field " + r.name
			}
		}
		if r.lang == "python" && !r.isMethod && f.path == r.target.Path && (o.Top && !r.nested || o.Rebound && r.nested) {
			return maybe, "assignment to the same name"
		}
		return no, ""
	case parser.RoleImport:
		if r.isMethod || r.nested {
			return no, ""
		}
		if r.lang == "python" {
			return when(r.pyProvides(r.pyModule(f, o.Qual), r.name, 0)), ""
		}
		return r.rsScoped(f, o)
	case parser.RoleScoped:
		return r.scoped(f, o)
	case parser.RoleMember:
		return r.member(f, o)
	}
	return r.plain(f, o)
}

// viaInterface judges uses of an interface's own method.
func (r *refactoring) viaInterface(name string) (verdict, string) {
	for _, i := range r.ifaces {
		if i.name == name && i.linked {
			return maybe, r.shared()
		}
	}
	return no, ""
}

func when(b bool) verdict {
	if b {
		return yes
	}
	return no
}

func (r *refactoring) plain(f *refFile, o *parser.Occurrence) (verdict, string) {
	if o.Bound >= 0 {
		b := &f.scan.Occurrences[o.Bound]
		if b.Role == parser.RoleDef {
			if s := defAt(f, b, r.name); s != nil && r.in[s.ID] {
				if o.Rebound {
					return maybe, "the name is also assigned in this scope"
				}
				return yes, ""
			}
		}
		return no, ""
	}
	if r.nested {
		return no, ""
	}
	in := innermost(f, o.Line)
	if r.isMethod {
		switch {
		case r.lang == "python" && in != nil:
			// the class body sees its own methods, other code does not
			cls := in
			if in.Kind == model.KindMethod && strings.HasPrefix(strings.TrimSpace(sourceLineOf(f, o.Line)), "@") {
				cls, _ = r.e.st.Get(in.ParentID)
			}
			if cls != nil && cls.Kind == model.KindClass {
				return r.ofType(f, o, cls.Name)
			}
		case langGroup(r.lang) == "c" && in != nil:
			// this-> may be omitted
			t := in.Name
			if !in.Kind.IsType() {
				t = owner(in)
			}
			types := []string{t}
			if m := macroDef.FindStringSubmatch(in.Signature); m != nil && !r.e.isMember(in) {
				// TEST_F(Fixture, Name) { … } is a method of a class derived from Fixture
				types = strings.Split(m[1], ",")
			}
			for _, t := range types {
				if t = strings.TrimSpace(t); t == "" {
					continue
				}
				if v, why := r.covered(f, o, t); v == yes || why != "" {
					return v, why
				}
			}
		case o.Raw && o.Args == nil:
			return maybe, "passed to a macro, which may use it as a method name"
		}
		return no, ""
	}
	switch r.lang {
	case "go":
		if path.Dir(f.path) == path.Dir(r.target.Path) {
			t := r.byPath[r.target.Path]
			return when(t == nil || t.scan.Package == f.scan.Package), ""
		}
		for _, i := range f.scan.Imports {
			if i.Local == "." && r.goImports(i.Module) {
				return yes, ""
			}
		}
		return no, ""
	case "python":
		return when(r.pyProvides(f.path, r.name, 0)), ""
	case "rust":
		return r.rsPlain(f, o)
	}
	return r.cPlain(f, o, in)
}

// macroDef matches the signature of a function that a macro defines.
var macroDef = regexp.MustCompile(`^[A-Z][A-Z0-9_]*\(([^()]*)\)$`)

func sourceLineOf(f *refFile, ln int) string {
	l := strings.SplitN(string(f.src), "\n", ln+1)
	if ln-1 < len(l) {
		return l[ln-1]
	}
	return ""
}

func (r *refactoring) scoped(f *refFile, o *parser.Occurrence) (verdict, string) {
	seg := lastSeg(stripTypeArgs(o.Qual))
	switch r.lang {
	case "go":
		for _, i := range f.scan.Imports {
			if i.Local == o.Qual {
				return when(!r.isMethod && r.goImports(i.Module)), ""
			}
		}
		return no, ""
	case "python":
		if file := r.pyDotted(f, o.Qual); file != "" {
			return when(!r.isMethod && r.pyProvides(file, r.name, 0)), ""
		}
		return r.pyObject(f, o, seg)
	case "rust":
		if seg == "Self" {
			if in := innermost(f, o.Line); in != nil {
				seg = owner(in)
			}
		}
		if r.isMethod {
			if seg == "" {
				return r.unknown(o, "")
			}
			if strings.ToLower(seg[:1]) == seg[:1] {
				return no, "" // a module: free functions only
			}
			return r.ofType(f, o, seg)
		}
		if seg == "" || seg != "" && strings.ToLower(seg[:1]) != seg[:1] {
			return no, "" // associated items
		}
		return r.rsScoped(f, o)
	}
	if r.isMethod {
		return r.ofType(f, o, seg)
	}
	ns := namespaces(r.target)
	switch {
	case o.Qual == "":
		return when(len(ns) == 0), ""
	case slices.Contains(ns, seg):
		return yes, ""
	case len(ns) == 0 || r.e.isRepoType(seg, r.lang):
		return no, ""
	case len(r.others) == 0 && distinctive(r.name):
		return yes, ""
	}
	return maybe, "scope " + o.Qual + " not resolved"
}

func (r *refactoring) member(f *refFile, o *parser.Occurrence) (verdict, string) {
	if !r.isMethod {
		switch {
		case r.isMacro && r.lang != "rust":
			return maybe, "the macro also replaces member names"
		case r.lang == "go" && r.isType:
			d, _ := r.e.st.Derived(r.name)
			if len(d) == 0 {
				return no, ""
			}
			if t, known := r.e.evalType(o.Type, r.lang, 0); o.Type != "" && known {
				return when(slices.Contains(r.e.allBases(lastSeg(t)), r.name)), ""
			}
			return maybe, "may be the embedded field " + r.name
		case r.lang == "go":
			// the package name is not always the last element of its path
			if t := r.byPath[r.target.Path]; t != nil && t.scan.Package == o.Qual {
				for _, i := range f.scan.Imports {
					if r.goImports(i.Module) {
						return yes, ""
					}
				}
			}
		case r.lang == "python":
			if file := r.pyDotted(f, o.Qual); file != "" {
				return when(r.pyProvides(file, r.name, 0)), ""
			}
			return when(r.e.scopeNames(r.target)[lastSeg(o.Qual)] && r.isType && owner(r.target) != ""), ""
		}
		return no, ""
	}
	if o.Args == nil && (r.lang == "rust" || langGroup(r.lang) == "c") {
		return no, "" // a field: methods are always called there
	}
	if o.Assigned {
		return maybe, "assignment to an attribute of the same name"
	}
	if r.lang == "python" || r.lang == "rust" { // Class.method, unit structs
		if seg := lastSeg(o.Qual); dottedRe.MatchString(o.Qual) && r.e.isRepoType(seg, r.lang) && strings.ToLower(seg[:1]) != seg[:1] {
			return r.ofType(f, o, seg)
		}
	}
	if o.Type == "" {
		return r.unknown(o, "")
	}
	if strings.HasPrefix(o.Type, "@super(") {
		for _, n := range r.family {
			if r.e.qualMatch(o.Type, n) {
				return yes, ""
			}
		}
		return no, ""
	}
	t, known := r.e.evalType(o.Type, r.lang, 0)
	if !known || t == "" {
		return r.unknown(o, "")
	}
	if t == external {
		if r.foreign(o.Type) {
			return no, ""
		}
		return r.unknown(o, "")
	}
	return r.ofType(f, o, t)
}

// foreign reports whether a value whose type comes from outside the repository
// cannot be one of our types after all, as with max(x) or it.next().
func (r *refactoring) foreign(expr string) bool {
	if !strings.HasPrefix(expr, "@") {
		return !r.e.isRepoType(expr, r.lang) && len(expr) > 2
	}
	t, _ := r.e.evalType(expr, r.lang, 0)
	if t != external && t != "" {
		return r.foreign(t)
	}
	inner := expr[strings.IndexByte(expr, '(')+1 : len(expr)-1]
	if strings.HasPrefix(expr, "@field(") {
		if i := lastTopLevelComma(inner); i > 0 {
			return r.foreign(inner[:i])
		}
		return false
	}
	if r.lang != "go" {
		return false // containers and iterators are generic everywhere
	}
	qual, _ := parser.SplitCall(inner)
	switch first, _, _ := strings.Cut(qual, "."); first {
	case "", "slices", "maps", "atomic", "sync", "cmp", "iter", "reflect":
		return false
	}
	return r.foreign(qual)
}

var dottedRe = regexp.MustCompile(`^[A-Za-z_][\w.]*$`)

// pyObject handles Imported.name where Imported is not a module.
func (r *refactoring) pyObject(f *refFile, o *parser.Occurrence, seg string) (verdict, string) {
	if r.e.isRepoType(seg, r.lang) && strings.ToLower(seg[:1]) != seg[:1] {
		if r.isMethod {
			return r.ofType(f, o, seg)
		}
		return when(r.isType && owner(r.target) == seg), ""
	}
	for _, i := range f.scan.Imports {
		if i.Local == o.Qual && r.pyModule(f, i.Module) == "" {
			return no, "" // from another project
		}
	}
	if !r.isMethod {
		return no, ""
	}
	return r.unknown(o, "")
}

// covered reports whether a member of type t is the target: yes, no, or maybe
// when neither the target nor another symbol fits.
func (r *refactoring) covered(f *refFile, o *parser.Occurrence, t string) (verdict, string) {
	owns := func(ns []*model.Node, t string) bool {
		for _, n := range ns {
			if owner(n) == t && r.e.isMember(n) {
				return true
			}
		}
		return false
	}
	t = lastSeg(stripTypeArgs(t))
	for _, c := range append([]string{t}, r.e.allBases(t)...) {
		c = lastSeg(stripTypeArgs(c))
		a, b, l := owns(r.family, c), owns(r.others, c), owns(r.linked, c)
		switch {
		case a && !b && !l:
			return yes, ""
		case b && !a && !l:
			return no, ""
		case l && !a && !b:
			return maybe, r.shared()
		case a || b || l:
			if v := r.byContext(f, o, c); v != maybe {
				return v, ""
			}
			return maybe, "several types are named " + c
		}
	}
	return maybe, ""
}

// byContext decides between same-named types, both with a member of the name.
func (r *refactoring) byContext(f *refFile, o *parser.Occurrence, name string) verdict {
	in := innermost(f, o.Line)
	if in == nil {
		return maybe
	}
	// only types written at this place, or fields of the enclosing type
	if strings.HasPrefix(o.Type, "@") && !strings.HasPrefix(o.Type, "@field("+owner(in)+",") || strings.Count(o.Type, "@") > 1 {
		return maybe
	}
	t := r.e.visibleType(f.path, in.QualName, r.e.ownerTypes(name, r.lang))
	if t == nil {
		return maybe
	}
	for _, n := range r.family {
		if owner(n) == name && r.e.isOwner(t, n) {
			for _, x := range r.others {
				if owner(x) == name && r.e.isOwner(t, x) {
					return maybe // e.g. an inherent and a trait method
				}
			}
			return yes
		}
	}
	return no
}

func (r *refactoring) ofType(f *refFile, o *parser.Occurrence, t string) (verdict, string) {
	seg := lastSeg(stripTypeArgs(t))
	if r.lang == "go" {
		// same type name in another package
		if i := strings.LastIndex(t, "."); i >= 0 {
			hit := false
			for _, n := range r.family {
				hit = hit || r.e.typeCovers(t, n)
			}
			for _, i := range r.ifaces {
				hit = hit || i.name == seg
			}
			for _, n := range r.linked {
				hit = hit || r.e.typeCovers(t, n)
			}
			if !hit {
				return no, ""
			}
		}
	}
	if v, why := r.covered(f, o, t); v != maybe || why != "" {
		return v, why
	}
	for _, i := range r.ifaces {
		if i.name == seg {
			return r.viaInterface(seg)
		}
	}
	if r.e.isRepoType(seg, r.lang) {
		if r.e.fieldType(seg, r.name, r.lang, 0) != "" {
			return no, ""
		}
		if base := r.outsideBase(seg); base != "" && !r.private() {
			if o.Args == nil && r.lang == "go" {
				return no, "" // a field of the foreign type
			}
			return maybe, "receiver " + seg + " may have it from " + base
		}
		return r.unknown(o, "receiver "+seg+" does not define it")
	}
	if typeParam(f, o, seg) {
		return r.unknown(o, "receiver is the type parameter "+seg)
	}
	return no, "" // a type from outside the repository
}

// outsideBase names a type from outside the repository whose members t has.
func (r *refactoring) outsideBase(t string) string {
	for _, b := range r.e.allBases(t) {
		switch lastSeg(stripTypeArgs(b)) {
		case "object", "Generic", "Protocol", "ABC":
			continue
		}
		if !r.e.isRepoType(stripTypeArgs(b), r.lang) {
			return b
		}
	}
	if r.lang == "go" {
		ns, _ := r.e.st.FindByName(t, false, 10)
		for _, n := range ns {
			if m := goDefined.FindStringSubmatch(n.Signature); m != nil && n.Name == t && !r.e.isRepoType(m[1], r.lang) {
				return m[1]
			}
		}
	}
	return ""
}

// goDefined matches a type defined as one of another package.
var goDefined = regexp.MustCompile(`^type \w+ \*?(\w+\.\w+)$`)

// typeParam reports whether t is a generic parameter at an occurrence.
func typeParam(f *refFile, o *parser.Occurrence, t string) bool {
	if len(t) <= 2 {
		return true
	}
	re := regexp.MustCompile(`[<\[,(](\s|class|typename|const)*` + regexp.QuoteMeta(t) + `\s*[:,>\] ]`)
	for _, s := range f.scan.Symbols {
		if o.Line >= s.StartLine && o.Line <= s.EndLine && re.MatchString(s.Signature) {
			return true
		}
	}
	return false
}

// unknownRecv is the reason given for a yes that rests on the name alone.
const unknownRecv = "receiver type unknown"

// unknown decides about a member of a value whose type is not known. It is
// the target only if nothing else can be meant.
func (r *refactoring) unknown(o *parser.Occurrence, why string) (verdict, string) {
	if why == "" {
		why = "type of " + trim(orThis(o.Qual), 40) + " unknown"
	}
	var alt []string
	for _, n := range r.others {
		if r.e.isMember(n) && (r.lang != "go" || !r.private() || path.Dir(n.Path) == path.Dir(r.target.Path)) {
			alt = append(alt, n.QualName)
		}
	}
	for _, i := range r.ifaces {
		if !i.linked {
			alt = append(alt, "interface "+i.name)
		}
	}
	if r.fields && r.lang != "rust" {
		alt = append(alt, "a field")
	}
	if len(alt) > 0 {
		return maybe, why + "; could be " + capStr(model.Dedupe(alt), 3)
	}
	if w := r.shared(); w != "" {
		return maybe, w
	}
	if r.private() || distinctive(r.name) {
		return yes, unknownRecv
	}
	return maybe, why
}

func orThis(s string) string {
	if s == "" {
		return "the receiver"
	}
	return s
}

// ---- Go ----

// goImports reports whether an import path is the target's package.
func (r *refactoring) goImports(imp string) bool {
	dir := path.Dir(r.target.Path)
	p := r.e.goImportPath(dir)
	return imp == p || p == dir && strings.HasSuffix(imp, "/"+dir) // no go.mod
}

// ---- Python ----

func (r *refactoring) pyModule(f *refFile, module string) string {
	return resolveImport(&model.Node{Lang: "python", Path: f.path}, module, r.paths)
}

// pyDotted resolves "m" or "pkg.mod" in front of a name to a module file.
func (r *refactoring) pyDotted(f *refFile, qual string) string {
	if !dottedRe.MatchString(qual) {
		return ""
	}
	first, rest, _ := strings.Cut(qual, ".")
	for _, i := range f.scan.Imports {
		mod := ""
		switch {
		case i.Local == qual && i.Name == "":
			return r.pyModule(f, i.Module)
		case i.Local == first && i.Name == "":
			mod = i.Module
		case i.Local == first && i.Name != "*":
			mod = strings.TrimSuffix(i.Module, ".") + "." + i.Name
			if strings.HasSuffix(i.Module, ".") {
				mod = i.Module + i.Name
			}
		case strings.HasPrefix(i.Local, first+".") && i.Name == "":
			mod = first // import a.b binds a
		default:
			continue
		}
		if rest != "" {
			mod += "." + rest
		}
		if file := r.pyModule(f, mod); file != "" {
			return file
		}
	}
	return ""
}

// pyProvides reports whether name in the module file p is the target, defined
// there or imported from elsewhere.
func (r *refactoring) pyProvides(p, name string, depth int) bool {
	if p == "" || depth > 6 {
		return false
	}
	if name == r.name {
		for _, n := range r.family {
			if n.Path == p && owner(n) == "" {
				return true
			}
		}
	}
	f := r.file(p)
	if f == nil {
		return false
	}
	star := []string{}
	for _, i := range f.scan.Imports {
		if i.Local == name && i.Name != "" {
			return r.pyProvides(r.pyModule(f, i.Module), i.Name, depth+1)
		}
		if i.Local == "*" {
			star = append(star, i.Module)
		}
	}
	for _, m := range star {
		if q := r.pyModule(f, m); q != p && r.pyProvides(q, name, depth+1) {
			return true
		}
	}
	return false
}

// ---- Rust ----

// rsMod is a module: its crate directory and path inside the crate.
type rsMod struct{ crate, path string }

// fileMod finds the module of a file. Its crate is the closest directory above
// with a lib.rs or main.rs; without one (tests/, examples/) the directory.
func (r *refactoring) fileMod(p string) rsMod {
	if r.crates == nil {
		r.crates = map[string]bool{}
		for _, q := range r.paths {
			if b := path.Base(q); b == "lib.rs" || b == "main.rs" {
				r.crates[path.Dir(q)] = true
			}
		}
	}
	crate := path.Dir(p)
	for d := crate; ; d = path.Dir(d) {
		if r.crates[d] {
			crate = d
			break
		}
		if d == "." || d == "/" {
			break
		}
	}
	rest := strings.TrimSuffix(strings.TrimPrefix(p, crate+"/"), ".rs")
	for _, s := range []string{"mod", "lib", "main"} {
		if rest == s {
			rest = ""
		}
		rest = strings.TrimSuffix(rest, "/"+s)
	}
	if !r.crates[crate] && (rest == path.Base(crate) || rest == "build") {
		rest = "" // tests/tests.rs is the root of the modules beside it
	}
	return rsMod{crate, strings.ReplaceAll(rest, "/", "::")}
}

func (m rsMod) child(p string) rsMod {
	return rsMod{m.crate, strings.Trim(m.path+"::"+p, ":")}
}

func (m rsMod) parent() rsMod {
	if i := strings.LastIndex(m.path, "::"); i >= 0 {
		return rsMod{m.crate, m.path[:i]}
	}
	return rsMod{m.crate, ""}
}

// rsModAt is the module around a line, inline modules included.
func (r *refactoring) rsModAt(f *refFile, ln int) rsMod {
	m := r.fileMod(f.path)
	for _, s := range f.scan.Symbols {
		if s.Kind == model.KindNamespace && s.StartLine < s.EndLine && ln >= s.StartLine && ln <= s.EndLine {
			m = m.child(s.Name)
		}
	}
	return m
}

// rsResolve maps a path in front of a name to a module; ok is false for
// foreign crates.
func (r *refactoring) rsResolve(f *refFile, ln int, p string) *rsMod {
	m := r.rsPath(f, r.rsModAt(f, ln), p, 0)
	if m == nil || m.path == "" || r.rsExists(*m) {
		return m
	}
	// a::b may be a re-export: pub use x as b, pub extern crate x as b
	cur := rsMod{m.crate, ""}
	for _, seg := range strings.Split(m.path, "::") {
		next := cur.child(seg)
		if !r.rsExists(next) {
			if q := r.rsReexport(cur, seg); q != nil {
				next = *q
			}
		}
		cur = next
	}
	return &cur
}

// rsReexport resolves a module that m only passes on under the given name.
func (r *refactoring) rsReexport(m rsMod, name string) *rsMod {
	for _, p := range r.paths {
		if r.fileMod(p) != m {
			continue
		}
		f := r.file(p)
		if f == nil {
			continue
		}
		for _, i := range f.scan.Imports {
			if i.Local != name {
				continue
			}
			mod, last := i.Module, i.Name
			if mod == "" {
				mod, last = i.Name, "" // use x as name
			}
			if q := r.rsPath(f, m, mod, 1); q != nil {
				if last != "" {
					*q = q.child(last)
				}
				return q
			}
		}
	}
	return nil
}

// rsScoped judges path::name and names in use declarations.
func (r *refactoring) rsScoped(f *refFile, o *parser.Occurrence) (verdict, string) {
	m := r.rsResolve(f, o.Line, o.Qual)
	if r.rsProvides(m, r.name, 0) {
		return yes, ""
	}
	if seg := lastSeg(o.Qual); m != nil && seg != "" && strings.ToLower(seg[:1]) == seg[:1] && !r.rsExists(*m) {
		return maybe, "module " + o.Qual + " not found"
	}
	return no, ""
}

func (r *refactoring) rsPath(f *refFile, cur rsMod, p string, depth int) *rsMod {
	if p == "" {
		return &cur
	}
	first, rest, _ := strings.Cut(strings.ReplaceAll(p, " ", ""), "::")
	next := func(m rsMod) *rsMod {
		for rest == "super" || strings.HasPrefix(rest, "super::") {
			m, rest = m.parent(), strings.TrimPrefix(strings.TrimPrefix(rest, "super"), "::")
		}
		if rest != "" {
			m = m.child(rest)
		}
		return &m
	}
	switch first {
	case "crate", "$crate":
		return next(rsMod{cur.crate, ""})
	case "self":
		return next(cur)
	case "super":
		return next(cur.parent())
	case "":
		return r.rsPath(f, cur, rest, depth)
	}
	if r.rsExists(cur.child(first)) {
		return next(cur.child(first))
	}
	if depth < 4 {
		for _, i := range f.scan.Imports {
			if i.Local == first && i.Module != "" {
				if m := r.rsPath(f, cur, i.Module, depth+1); m != nil {
					return next(m.child(i.Name))
				}
			}
		}
	}
	if !r.crates[cur.crate] && r.rsExists(rsMod{cur.crate, first}) {
		return next(rsMod{cur.crate, first}) // mod util; in any root file of tests/
	}
	for d := range r.crates {
		if r.rsCrateName(d) == first {
			return next(rsMod{d, ""})
		}
	}
	return nil
}

func (r *refactoring) rsExists(m rsMod) bool {
	for _, p := range r.paths {
		if r.fileMod(p) == m {
			return true
		}
	}
	for _, n := range r.e.inlineMods() {
		if n.Lines() > 1 && r.fileMod(n.Path).child(n.QualName) == m {
			return true
		}
	}
	return false
}

func (e *Engine) inlineMods() []*model.Node {
	ns, _ := e.st.AllOfKinds(model.KindNamespace)
	return ns
}

func (r *refactoring) rsCrateName(dir string) string {
	if path.Base(dir) == "src" {
		dir = path.Dir(dir)
	}
	b, err := os.ReadFile(r.abs(path.Join(dir, "Cargo.toml")))
	if m := cargoName.FindSubmatch(b); err == nil && m != nil {
		return strings.ReplaceAll(string(m[1]), "-", "_")
	}
	return strings.ReplaceAll(path.Base(dir), "-", "_")
}

var cargoName = regexp.MustCompile(`(?m)^name\s*=\s*"([^"]+)"`)

// rsProvides reports whether name in module m is the target, defined there or
// re-exported.
func (r *refactoring) rsProvides(m *rsMod, name string, depth int) bool {
	if m == nil || depth > 6 {
		return false
	}
	if name == r.name {
		for _, n := range r.family {
			at := r.fileMod(n.Path)
			if i := strings.LastIndex(n.QualName, "::"); i >= 0 {
				at = at.child(n.QualName[:i])
			}
			if at == *m {
				return true
			}
		}
	}
	for _, f := range r.files {
		if r.fileMod(f.path) != *m {
			continue
		}
		for _, i := range f.scan.Imports {
			if i.Local == name || i.Local == "*" {
				n := i.Name
				if i.Local == "*" {
					n = name
				}
				if q := r.rsPath(f, *m, i.Module, 0); q != nil && *q != *m && r.rsProvides(q, n, depth+1) {
					return true
				}
			}
		}
	}
	return false
}

func (r *refactoring) rsPlain(f *refFile, o *parser.Occurrence) (verdict, string) {
	cur := r.rsModAt(f, o.Line)
	if r.rsProvides(&cur, r.name, 0) {
		return yes, ""
	}
	if r.isMacro {
		return when(len(r.others) == 0 || cur.crate == r.fileMod(r.target.Path).crate), ""
	}
	open := false
	for _, i := range f.scan.Imports {
		if i.Local != r.name && i.Local != "*" {
			continue
		}
		m := r.rsPath(f, cur, i.Module, 0)
		if m == nil {
			if i.Local == r.name {
				return no, "" // from another crate
			}
			continue
		}
		if i.Local == r.name {
			return when(r.rsProvides(m, i.Name, 0)), ""
		}
		if r.rsProvides(m, r.name, 0) {
			return yes, ""
		}
	}
	// defined here, but not the target
	for _, n := range r.others {
		if n.Path == f.path && !r.e.isMember(n) {
			return no, ""
		}
	}
	open = o.Args != nil || o.TypeIdent
	if open {
		return maybe, "cannot tell where it is imported from"
	}
	return no, ""
}

// ---- C / C++ ----

func namespaces(n *model.Node) []string {
	parts := strings.Split(n.QualName, "::")
	var out []string
	for _, p := range parts[:len(parts)-1] {
		if p != "(anonymous)" {
			out = append(out, p)
		}
	}
	return out
}

func (r *refactoring) cPlain(f *refFile, o *parser.Occurrence, in *model.Node) (verdict, string) {
	v, why := r.cVisible(f, o, in)
	if v == yes && r.opt.Rename != "" && macroDef.FindString(r.target.Signature) == "" {
		if m := r.pastingMacro(f, o); m != "" {
			return maybe, m + " builds another name from it with ##"
		}
	}
	return v, why
}

var macroArg = regexp.MustCompile(`([A-Za-z_]\w*)\s*\([^()]*$`)

// pastingMacro names the macro that an occurrence is an argument of, if it
// pastes tokens.
func (r *refactoring) pastingMacro(f *refFile, o *parser.Occurrence) string {
	m := macroArg.FindSubmatch(f.src[max(0, o.Start-200):o.Start])
	if m == nil {
		return ""
	}
	name := string(m[1])
	pastes, known := r.pasting[name]
	if !known {
		for _, n := range r.e.symbolsNamed([]string{name}) {
			pastes = pastes || n.Kind == model.KindMacro && strings.Contains(strings.Join(r.e.readLines(n.Path, n.StartLine, n.EndLine), "\n"), "##")
		}
		if r.pasting == nil {
			r.pasting = map[string]bool{}
		}
		r.pasting[name] = pastes
	}
	if !pastes {
		return ""
	}
	return name
}

func (r *refactoring) cVisible(f *refFile, o *parser.Occurrence, in *model.Node) (verdict, string) {
	if r.local && f.path != r.target.Path {
		return no, ""
	}
	here := []string{}
	if in != nil {
		here = namespaces(in)
		if in.Kind.IsType() || in.Kind == model.KindNamespace {
			here = append(here, in.Name)
		}
	}
	depth := func(n *model.Node) int { // -1: not visible without a using declaration
		ns := namespaces(n)
		if len(ns) > len(here) || strings.Join(ns, "::") != strings.Join(here[:len(ns)], "::") {
			return -1
		}
		return len(ns)
	}
	mine := depth(r.target)
	if outer := owner(r.target); mine < 0 && r.isType && len(r.e.ownerTypes(outer, r.lang)) > 0 {
		// nested in a class: only its members and those of derived classes see it
		for _, c := range here {
			if slices.Contains(r.e.allBases(c), outer) {
				return yes, ""
			}
		}
		return no, ""
	}
	for _, n := range r.others {
		if n.Kind.IsType() != r.isType {
			continue
		}
		if r.e.isMember(n) {
			if in != nil && owner(in) != "" && (owner(in) == owner(n) || slices.Contains(r.e.allBases(owner(in)), owner(n))) {
				return no, "" // the method hides it
			}
			continue
		}
		if r.e.fileLocal(n) {
			if n.Path == f.path {
				return no, ""
			}
			continue
		}
		if d := depth(n); d > mine {
			return no, ""
		} else if d == mine {
			return maybe, "could also be " + n.QualName
		}
	}
	return yes, ""
}

// ---- new name ----

var keywords = map[string]string{
	"go":     "break case chan const continue default defer else fallthrough for func go goto if import interface map package range return select struct switch type var",
	"python": "False None True and as assert async await break class continue def del elif else except finally for from global if import in is lambda nonlocal not or pass raise return try while with yield",
	"rust":   "as async await break const continue crate dyn else enum extern false fn for if impl in let loop match mod move mut pub ref return self Self static struct super trait true type unsafe use where while abstract become box do final macro override priv typeof unsized virtual yield try",
	"c":      "auto break case char const continue default do double else enum extern float for goto if inline int long register restrict return short signed sizeof static struct switch typedef union unsigned void volatile while class delete explicit export friend mutable namespace new operator private protected public template this throw try typeid typename using virtual catch bool true false nullptr",
}

// checkNewName refuses names that already mean something in the same scope.
func (r *refactoring) checkNewName(ctx context.Context) string {
	to := r.opt.Rename
	if to == "" {
		return ""
	}
	if to == r.name {
		return "nothing changed: that is already the name\n"
	}
	if !regexp.MustCompile(`^[A-Za-z_]\w*$`).MatchString(to) || slices.Contains(strings.Fields(keywords[langGroup(r.lang)]), to) {
		return fmt.Sprintf("error: %q is not a valid name; pass only the new short name\n", to)
	}
	taken := func(where string) string {
		return fmt.Sprintf("nothing changed: %s already exists in the same scope: %s\n", to, where)
	}
	for _, n := range r.e.symbolsNamed([]string{to, to + "!"}) {
		if langGroup(n.Lang) != langGroup(r.lang) || (n.Kind == model.KindMacro) != r.isMacro && r.lang == "rust" {
			continue
		}
		for _, m := range r.family {
			same := r.e.isMember(n) == r.isMethod
			switch {
			case r.isMethod:
				a, b := owner(m), owner(n)
				same = same && (a == b || slices.Contains(r.e.allBases(a), b) || slices.Contains(r.e.allBases(b), a)) && (r.lang != "go" || path.Dir(m.Path) == path.Dir(n.Path))
			case r.lang == "go":
				same = same && path.Dir(m.Path) == path.Dir(n.Path)
			case r.lang == "python" || r.lang == "rust":
				same = same && m.Path == n.Path && owner(m) == owner(n)
			default:
				same = same && (m.Path == n.Path || !r.e.fileLocal(n) && !r.e.fileLocal(m)) && strings.Join(namespaces(m), "::") == strings.Join(namespaces(n), "::")
			}
			if same {
				return taken(n.ID + " " + lines(n))
			}
		}
	}
	if r.isMethod {
		return ""
	}
	// uses of a builtin or import of that name would now mean the target
	for _, p := range r.paths {
		inScope := p == r.target.Path || r.lang == "go" && path.Dir(p) == path.Dir(r.target.Path)
		if !inScope {
			continue
		}
		src, err := os.ReadFile(r.abs(p))
		if err != nil || !bytes.Contains(src, []byte(to)) {
			continue
		}
		s, err := r.p.Scan(ctx, parser.Lang(r.target.Lang), p, src, to)
		if err != nil {
			continue
		}
		for _, o := range s.Occurrences {
			if o.Role == parser.RoleImport || o.Role == parser.RolePlain && o.Bound < 0 && (r.lang != "rust" || o.Macro == r.isMacro) || o.Role == parser.RoleLocal && o.Top {
				return taken(fmt.Sprintf("%s:%d", p, o.Line))
			}
		}
	}
	return ""
}

// markShadowed makes sites uncertain where the new name is a local variable.
func (r *refactoring) markShadowed(ctx context.Context, sites []*refSite) {
	scans := map[string]*parser.Scan{}
	for _, s := range sites {
		if s.v != yes || s.occ.Role != parser.RolePlain || !bytes.Contains(s.f.src, []byte(r.opt.Rename)) {
			continue
		}
		sc, ok := scans[s.f.path]
		if !ok {
			lang, _ := parser.DetectLang(s.f.path, r.target.Lang == "cpp")
			sc, _ = r.p.Scan(ctx, lang, s.f.path, s.f.src, r.opt.Rename)
			scans[s.f.path] = sc
		}
		in := innermost(s.f, s.occ.Line)
		if sc == nil || in == nil {
			continue
		}
		for _, o := range sc.Occurrences {
			if o.Role == parser.RoleLocal && !o.Field && !o.Key && !o.Top && o.Line >= in.StartLine && o.Line <= in.EndLine {
				s.v, s.why = maybe, fmt.Sprintf("%s is a local name here (line %d)", r.opt.Rename, o.Line)
			}
		}
	}
}

// ---- editing ----

type edit struct {
	start, end int
	text       func() string
}

// applied returns a source range with all edits inside it applied.
func applied(src []byte, edits []edit, a, b int) string {
	var out strings.Builder
	for _, e := range edits {
		if e.start < a || e.end > b {
			continue
		}
		out.Write(src[a:e.start])
		out.WriteString(e.text())
		a = e.end
	}
	out.Write(src[a:b])
	return out.String()
}

// rewrite applies a template to an argument or parameter list and returns the
// new text between the parentheses.
func rewrite(src []byte, edits []edit, l *parser.List, tmpl string, clean func(string) string) string {
	type part struct {
		text string
		from int
	}
	item := func(i int) string {
		if l.Items[i].Text != "" {
			return l.Items[i].Text
		}
		return applied(src, edits, l.Items[i].Start, l.Items[i].End)
	}
	var parts []part
	for _, p := range splitItems(tmpl) {
		p = strings.TrimSpace(p)
		if p == "$*" {
			for i := range l.Items {
				parts = append(parts, part{item(i), i})
			}
			continue
		}
		if m := onlyRef.FindStringSubmatch(p); m != nil {
			i, _ := strconv.Atoi(m[1])
			parts = append(parts, part{item(i - 1), i - 1})
			continue
		}
		if p != "" {
			parts = append(parts, part{clean(refInText.ReplaceAllStringFunc(p, func(s string) string {
				i, _ := strconv.Atoi(s[1:])
				return item(i - 1)
			})), -1})
		}
	}
	n := len(l.Items)
	begin := l.Open + 1
	head, sep := "", ", "
	if l.Recv > 0 {
		head = string(src[begin:l.Recv])
		begin = l.Recv
	}
	if n == 0 {
		var texts []string
		if head != "" {
			texts = append(texts, head)
		}
		for _, p := range parts {
			texts = append(texts, p.text)
		}
		if len(texts) == 0 {
			return string(src[l.Open+1 : l.Close])
		}
		return strings.Join(texts, sep)
	}
	last := l.Items[n-1].End
	if n > 1 {
		if gap := string(src[l.Items[n-2].End:l.Items[n-1].Start]); strings.Contains(gap, "\n") && strings.TrimSpace(gap) == "," {
			sep = gap // one item per line
		}
	}
	keep := len(parts) >= n
	for i := 0; keep && i < n; i++ {
		keep = parts[i].from == i
	}
	switch {
	case keep: // items were only added at the end
		out := head + applied(src, edits, begin, last)
		for _, p := range parts[n:] {
			out += sep + p.text
		}
		return out + string(src[last:l.Close])
	case len(parts) == 0:
		return head
	case len(parts) == n: // same shape: replace in place
		out, at := head, begin
		for i, p := range parts {
			out += string(src[at:l.Items[i].Start]) + p.text
			at = l.Items[i].End
		}
		return out + string(src[at:l.Close])
	}
	var texts []string
	for _, p := range parts {
		texts = append(texts, p.text)
	}
	return head + string(src[begin:l.Items[0].Start]) + strings.Join(texts, sep) + string(src[last:l.Close])
}

var (
	onlyRef   = regexp.MustCompile(`^\$(\d+)$`)
	refInText = regexp.MustCompile(`\$\d+`)
	namedArg  = regexp.MustCompile(`^\w+\s*=[^=]`)
)

// splitItems splits a template at its top-level commas. Unlike splitTop it
// knows quotes, "->" and comparison operators.
func splitItems(s string) []string {
	var out []string
	depth, start := 0, 0
	for i := 0; i < len(s); i++ {
		switch c := s[i]; c {
		case '"', '\'', '`':
			if j := strings.IndexByte(s[i+1:], c); j >= 0 {
				for j > 0 && s[i+j] == '\\' {
					k := strings.IndexByte(s[i+j+2:], c)
					if k < 0 {
						break
					}
					j += k + 1
				}
				i += j + 1
			}
		case '(', '[', '{':
			depth++
		case ')', ']', '}':
			depth--
		case '<':
			if j := closingAngle(s, i); j > 0 {
				i = j
			}
		case ',':
			if depth == 0 {
				out = append(out, s[start:i])
				start = i + 1
			}
		}
	}
	return append(out, s[start:])
}

// closingAngle finds the end of a generic argument list opened at i, or 0.
func closingAngle(s string, i int) int {
	if i == 0 || !regexp.MustCompile(`[\w:]`).MatchString(s[i-1:i]) {
		return 0
	}
	depth := 0
	for j := i; j < len(s); j++ {
		switch s[j] {
		case '<':
			depth++
		case '>':
			if s[j-1] == '-' || s[j-1] == '=' {
				continue
			}
			if depth--; depth == 0 {
				return j
			}
		case ';', '"', '&', '|':
			if s[j] != '&' || j+1 < len(s) && s[j+1] == '&' {
				return 0
			}
		}
	}
	return 0
}

// maxRef is the highest $n in a template.
func maxRef(t string) int {
	hi := 0
	for _, m := range refInText.FindAllString(t, -1) {
		n, _ := strconv.Atoi(m[1:])
		hi = max(hi, n)
	}
	return hi
}

// argsOf returns the argument list of a call without an explicitly passed
// receiver (Type::method(&x, a), Class.method(obj, a)).
func (r *refactoring) argsOf(s *refSite) *parser.List {
	l := s.occ.Args
	if l == nil || !r.isMethod || len(l.Items) == 0 || slices.Contains(r.target.Modifiers, "static") || slices.Contains(r.target.Modifiers, "classmethod") {
		return l
	}
	seg := lastSeg(s.occ.Qual)
	explicit := r.lang == "rust" && s.occ.Role == parser.RoleScoped ||
		r.lang == "python" && dottedRe.MatchString(s.occ.Qual) && r.e.isRepoType(seg, "python") && strings.ToLower(seg[:1]) != seg[:1]
	if !explicit {
		return l
	}
	c := *l
	c.Recv, c.Items = l.Items[0].End, l.Items[1:]
	return &c
}

// fits explains why the template cannot be applied to a call.
func (r *refactoring) fits(l *parser.List, tmpl string) string {
	n, need := len(l.Items), maxRef(tmpl)
	all := strings.Contains(tmpl, "$*")
	switch {
	case l.Opaque:
		return "arguments are unpacked from a list"
	case n < need:
		return fmt.Sprintf("passes only %d arguments", n)
	}
	hi := 0
	for _, f := range r.family {
		if _, h, ok := paramRange(f, true); !ok || h < 0 {
			hi = max(hi, need)
		} else {
			hi = max(hi, h)
		}
	}
	if n > max(need, hi) && (!all || need > 0) {
		return fmt.Sprintf("passes %d arguments", n)
	}
	if l.Named && (need > 0 || !all) {
		return "has keyword arguments"
	}
	if l.Named && all {
		// positional arguments cannot follow keyword arguments
		if _, after, _ := strings.Cut(tmpl, "$*"); strings.Trim(after, ", ") != "" && !namedArg.MatchString(strings.Trim(after, ", ")) {
			return "has keyword arguments; append name=value instead"
		}
	}
	return ""
}

func (r *refactoring) edits(sites []*refSite) map[*refFile][]edit {
	out := map[*refFile][]edit{}
	declared := false
	for _, n := range r.family {
		declared = declared || n.Kind == model.KindDeclaration
	}
	for _, s := range sites {
		f, o := s.f, s.occ
		if r.opt.Rename != "" {
			out[f] = append(out[f], edit{o.Start, o.End, func() string { return r.opt.Rename }})
		}
		list := func(l *parser.List, tmpl string, clean func(string) string) {
			out[f] = append(out[f], edit{l.Open, l.Close + 1, func() string {
				return "(" + rewrite(f.src, out[f], l, tmpl, clean) + ")"
			}})
		}
		same := func(s string) string { return s }
		if l := r.argsOf(s); l != nil && r.opt.Args != nil && o.Role != parser.RoleDef {
			list(l, *r.opt.Args, same)
		}
		if o.Role == parser.RoleDef && o.Params != nil && r.opt.Params != nil {
			clean := same
			if n := defAt(f, o, r.name); declared && n != nil && n.Lang == "cpp" && n.Kind != model.KindDeclaration {
				clean = func(s string) string { return strings.TrimSpace(splitTop(s, '=')[0]) } // defaults belong in the declaration
			}
			list(o.Params, *r.opt.Params, clean)
		}
	}
	for _, es := range out {
		sort.SliceStable(es, func(i, j int) bool {
			return es[i].start < es[j].start || es[i].start == es[j].start && es[i].end > es[j].end
		})
	}
	return out
}

func (r *refactoring) run(ctx context.Context, sess *Session, sites, texts []*refSite) string {
	var values []string
	all := sites
	sites = nil
	for _, s := range all {
		if r.opt.Rename != "" || s.occ.Role == parser.RoleDef && s.occ.Params != nil && r.opt.Params != nil || s.occ.Role != parser.RoleDef && r.argsOf(s) != nil && r.opt.Args != nil {
			sites = append(sites, s)
		}
		if s.occ.Role == parser.RoleDef || s.occ.Role == parser.RoleImport || r.opt.Args == nil && r.opt.Params == nil {
			continue
		}
		if l := r.argsOf(s); l == nil {
			if s.v == yes {
				values = append(values, s.loc())
			}
		} else if r.opt.Args == nil {
			continue
		} else if why := r.fits(l, *r.opt.Args); why != "" && s.why == "" {
			s.v, s.why = maybe, why
		}
	}
	if r.opt.Params != nil {
		for _, s := range sites {
			if l := s.occ.Params; s.occ.Role == parser.RoleDef && s.v == yes && l != nil && len(l.Items) < maxRef(*r.opt.Params) {
				return fmt.Sprintf("nothing changed: params uses $%d, but %s has %d parameters\n", maxRef(*r.opt.Params), s.loc(), len(l.Items))
			}
		}
	}
	if r.opt.Params != nil {
		for _, s := range sites {
			if l := s.occ.Params; s.occ.Role == parser.RoleDef && s.v == yes && l != nil && r.lang != "rust" {
				ps := splitItems(rewrite(s.f.src, nil, l, *r.opt.Params, func(s string) string { return s }))
				optional := ""
				for i, p := range ps {
					p = strings.TrimSpace(p)
					switch hasDefault := len(splitTop(p, '=')) > 1; {
					case r.lang == "python" && strings.HasPrefix(p, "*"):
						optional = "" // keyword-only parameters may come in any order
					case hasDefault:
						optional = p
					case optional != "" && p != "" && p != "/" && !strings.Contains(p, "..."):
						return fmt.Sprintf("nothing changed: at %s %q would follow %q, which has a default\n", s.loc(), p, optional)
					}
					if i == len(ps)-1 {
						break
					}
					if strings.HasPrefix(p, "**") || r.lang != "python" && strings.Contains(p, "...") && strings.TrimSpace(ps[i+1]) != "" {
						return fmt.Sprintf("nothing changed: at %s the variadic parameter %q must stay last\n", s.loc(), p)
					}
				}
			}
		}
	}
	var sure, open []*refSite
	pick := map[string]bool{}
	for _, l := range strings.Split(r.opt.Uncertain, ",") {
		pick[strings.TrimPrefix(strings.TrimSpace(l), "./")] = true
	}
	decided := r.opt.Uncertain != ""
	for _, s := range sites {
		switch {
		case s.v == yes:
			sure = append(sure, s)
		case decided && (r.opt.Uncertain == "change" || pick[s.loc()] || pick[s.f.path] || s.occ.Qual != "" && pick[s.occ.Qual]) && !r.impossible(s):
			sure = append(sure, s)
		default:
			open = append(open, s)
		}
	}
	var b strings.Builder
	if len(open) > 0 && !decided || r.opt.DryRun {
		if r.opt.DryRun {
			b.WriteString("preview, nothing changed. ")
		} else {
			if r.problem != "" {
				b.WriteString(r.problem + "\n")
			}
			fmt.Fprintf(&b, "nothing changed: %d uncertain sites. Decide, then repeat the call with uncertain=skip, uncertain=change, or a comma-separated list of what to change: path:line, path, or receiver (the x of x.%s).\n", len(open), r.name)
		}
		fmt.Fprintf(&b, "certain: %s\n", summarize(sure))
		if r.opt.DryRun {
			r.listChanges(&b, sure)
		}
		listOpen(&b, "uncertain:", open)
		return b.String()
	}
	edits := r.edits(append(sure, picked(texts)...))
	if len(edits) == 0 {
		return "nothing changed: no site matches\n"
	}
	files, err := r.write(edits)
	if err != nil {
		return "error: nothing changed: " + err.Error()
	}
	if _, err := r.e.ix.SyncPaths(ctx, files); err != nil {
		fmt.Fprintf(&b, "warning: index not updated: %v\n", err)
	}
	fmt.Fprintf(&b, "changed %s\n", summarize(sure))
	r.listChanges(&b, sure)
	listOpen(&b, "left unchanged (uncertain):", open)
	if len(values) > 0 {
		b.WriteString("used as a value, not called; check the expected signature: " + capStr(values, 10) + "\n")
	}
	if r.opt.Rename != "" {
		r.listTexts(ctx, &b, texts)
	}
	for _, n := range r.notes {
		b.WriteString("note: " + n + "\n")
	}
	final := r.opt.Rename
	if final == "" {
		final = r.name
	}
	if v := r.e.Verify(ctx, sess, ""); strings.Contains(v, "\nproblems (") {
		v, _, _ = strings.Cut(v[strings.Index(v, "\nproblems (")+1:], "\ninfo:")
		v, _, _ = strings.Cut(v, "\n"+possibleProblems) // uncertain calls are listed above
		var bad []string
		for _, l := range strings.Split(strings.TrimSpace(v), "\n")[1:] {
			// other things with the old name were judged above
			if strings.HasPrefix(l, "  import cycle") {
				continue // no import was added
			}
			if i := strings.Index(l, " args) expects "); i >= 0 && !strings.Contains(l[:i], " "+strings.TrimSuffix(final, "!")+"(") {
				continue // other calls are as they were
			}
			if r.opt.Rename == "" || !strings.HasPrefix(l, "  removed ") || !strings.Contains(l, " "+r.target.QualName+" ") {
				bad = append(bad, l)
			}
		}
		if len(bad) > 0 {
			fmt.Fprintf(&b, "problems (%d):\n%s\n", len(bad), strings.Join(bad, "\n"))
			return b.String()
		}
	}
	b.WriteString("verify: no broken call sites or dangling references\n")
	return b.String()
}

func picked(texts []*refSite) []*refSite {
	var out []*refSite
	for _, s := range texts {
		if s.v == yes {
			out = append(out, s)
		}
	}
	return out
}

// impossible reports sites that cannot be edited at all.
func (r *refactoring) impossible(s *refSite) bool {
	if s.occ.Role == parser.RoleString {
		return true
	}
	if r.opt.Args == nil || s.occ.Role == parser.RoleDef {
		return false
	}
	l := r.argsOf(s)
	return l != nil && r.fits(l, *r.opt.Args) != ""
}

func summarize(sites []*refSite) string {
	files := map[string]bool{}
	for _, s := range sites {
		files[s.f.path] = true
	}
	return fmt.Sprintf("%d sites in %d files", len(sites), len(files))
}

// listChanges prints the changed lines: only their numbers for a plain rename,
// where the new text is known, and the new code otherwise.
func (r *refactoring) listChanges(b *strings.Builder, sites []*refSite) {
	edits := r.edits(sites)
	for i := 0; i < len(sites); {
		f := sites[i].f
		var nums []string
		var code strings.Builder
		var out []string
		if es := edits[f]; r.opt.Args != nil || r.opt.Params != nil {
			out = strings.Split(applied(f.src, es, 0, len(f.src)), "\n")
		}
		prev := 0
		for ; i < len(sites) && sites[i].f == f; i++ {
			ln := sites[i].occ.Line
			if ln == prev {
				continue
			}
			prev = ln
			nums = append(nums, strconv.Itoa(ln))
			if out != nil {
				ln += strings.Count(applied(f.src, edits[f], 0, lineStart(f.src, ln)), "\n") - (ln - 1)
				if ln > 0 && ln <= len(out) {
					fmt.Fprintf(&code, "  %d: %s\n", ln, trim(out[ln-1], 100))
				}
			}
		}
		if out != nil {
			b.WriteString(f.path + "\n" + code.String())
		} else {
			b.WriteString("  " + f.path + ": " + capStr(nums, 40) + "\n")
		}
	}
}

func lineStart(src []byte, ln int) int {
	at := 0
	for i := 1; i < ln; i++ {
		j := bytes.IndexByte(src[at:], '\n')
		if j < 0 {
			return len(src)
		}
		at += j + 1
	}
	return at
}

// excerpt is the part of a source line around an offset.
func excerpt(src []byte, at, width int) string {
	a := bytes.LastIndexByte(src[:at], '\n') + 1
	b := len(src)
	if i := bytes.IndexByte(src[at:], '\n'); i >= 0 {
		b = at + i
	}
	pre, post := "", ""
	if at-a > width/2 && b-a > width {
		a, pre = at-width/2, "…"
	}
	if b-a > width {
		b, post = a+width, "…"
	}
	return pre + strings.Join(strings.Fields(strings.ToValidUTF8(string(src[a:b]), "")), " ") + post
}

func listOpen(b *strings.Builder, title string, open []*refSite) {
	if len(open) == 0 {
		return
	}
	b.WriteString(title + "\n")
	groups := map[string][]*refSite{}
	var order []string
	for _, s := range open {
		if groups[s.why] == nil {
			order = append(order, s.why)
		}
		groups[s.why] = append(groups[s.why], s)
	}
	sort.SliceStable(order, func(i, j int) bool { return len(groups[order[i]]) > len(groups[order[j]]) })
	for i, why := range order {
		if i == 20 {
			fmt.Fprintf(b, "  (+%d more reasons)\n", len(order)-i)
			break
		}
		g := groups[why]
		if len(g) == 1 {
			fmt.Fprintf(b, "  %s: %s — %s\n", g[0].loc(), excerpt(g[0].f.src, g[0].occ.Start, 90), why)
			continue
		}
		fmt.Fprintf(b, "  %s (%d sites):\n", why, len(g))
		show := len(g)
		if show > 4 {
			show = 3
		}
		for _, s := range g[:show] {
			fmt.Fprintf(b, "    %s: %s\n", s.loc(), excerpt(s.f.src, s.occ.Start, 90))
		}
		if show < len(g) {
			b.WriteString("    also " + places(g[show:], 40) + "\n")
		}
	}
}

// places lists sites compactly: a.go:1,2; b.go:3.
func places(sites []*refSite, limit int) string {
	var b strings.Builder
	last := ""
	for i, s := range sites {
		switch {
		case i == limit:
			fmt.Fprintf(&b, " (+%d)", len(sites)-i)
			return b.String()
		case s.f.path == last:
			fmt.Fprintf(&b, ",%d", s.occ.Line)
		default:
			if i > 0 {
				b.WriteString("; ")
			}
			b.WriteString(s.loc())
		}
		last = s.f.path
	}
	return b.String()
}

// listTexts names the mentions a rename did not touch.
func (r *refactoring) listTexts(ctx context.Context, b *strings.Builder, texts []*refSite) {
	var left []string
	comments := 0
	for _, s := range texts {
		if s.v == yes {
			comments++
		} else {
			left = append(left, s.loc()+": "+excerpt(s.f.src, s.occ.Start, 70))
		}
	}
	if comments > 0 {
		fmt.Fprintf(b, "also renamed in %d comments\n", comments)
	}
	out, _ := exec.CommandContext(ctx, "git", "-C", r.e.ix.Root(), "grep", "--untracked", "-nIwF", "-e", r.name).Output()
	known := map[string]bool{}
	for _, p := range r.paths {
		known[p] = true
	}
	for _, l := range strings.Split(string(out), "\n") {
		p, rest, ok := strings.Cut(l, ":")
		if ok && !known[p] {
			ln, code, _ := strings.Cut(rest, ":")
			left = append(left, p+":"+ln+": "+trim(code, 70))
		}
	}
	left = model.Dedupe(left)
	if len(left) > 5 && !distinctive(r.name) {
		fmt.Fprintf(b, "%d mentions of the word in comments, strings and other files left as they are\n", len(left))
	} else if len(left) > 0 {
		b.WriteString("mentions left as they are (comments, strings, other files):\n")
		for i, l := range left {
			if i == 10 {
				fmt.Fprintf(b, "  (+%d more)\n", len(left)-i)
				break
			}
			b.WriteString("  " + l + "\n")
		}
	}
}

// write applies the edits to disk: all files or none.
func (r *refactoring) write(edits map[*refFile][]edit) ([]string, error) {
	type change struct {
		f   *refFile
		out []byte
	}
	var changes []change
	for f, es := range edits {
		out := []byte(applied(f.src, es, 0, len(f.src)))
		if r.lang == "go" {
			// keep gofmt'ed files formatted: new lengths change the alignment
			if old, err := format.Source(f.src); err == nil && bytes.Equal(old, f.src) {
				if neu, err := format.Source(out); err == nil {
					out = neu
				}
			}
		}
		cur, err := os.ReadFile(r.abs(f.path))
		if err != nil {
			return nil, err
		}
		if !bytes.Equal(cur, f.src) {
			return nil, fmt.Errorf("%s was modified in the meantime", f.path)
		}
		if !bytes.Equal(out, f.src) {
			changes = append(changes, change{f, out})
		}
	}
	var files []string
	for i, c := range changes {
		if err := os.WriteFile(r.abs(c.f.path), c.out, 0o644); err != nil {
			for _, d := range changes[:i+1] {
				os.WriteFile(r.abs(d.f.path), d.f.src, 0o644)
			}
			return nil, err
		}
		files = append(files, c.f.path)
	}
	sort.Strings(files)
	return files, nil
}
