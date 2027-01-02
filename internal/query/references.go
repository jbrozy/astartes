package query

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/astartes/astartes/internal/model"
	"github.com/astartes/astartes/internal/parser"
)

// References lists where a symbol is used, with the enclosing symbol and the
// code line; comments and strings are left out. A plain name lists every
// occurrence of the name. A qualified name or an id (pkg.New, a.go#T.size)
// lists only what means this symbol, judged like a refactoring: places that
// cannot be decided are listed apart, other uses of the name are counted.
func (e *Engine) References(ctx context.Context, target, prefix string, limit int) string {
	target = strings.TrimSpace(target)
	if limit <= 0 {
		limit = 100
	}
	name := target
	if i := strings.LastIndexAny(name, ".:#"); i >= 0 {
		name = name[i+1:]
	}
	if name = strings.TrimSuffix(name, "!"); name == strings.TrimSuffix(target, "!") {
		return e.named(name, prefix, limit) + e.namesakes(name)
	}
	ns, err := e.resolve(target)
	if err != nil {
		return "error: " + err.Error()
	}
	if len(ns) == 0 {
		return fmt.Sprintf("no symbol matches %q; every use of the name:\n", target) + e.named(name, prefix, limit) + e.namesakes(name)
	}
	r := &refactoring{e: e, p: parser.New(), in: map[string]bool{}, byPath: map[string]*refFile{}, only: map[string]bool{}}
	defer r.p.Close()
	rest := r.aim(ns)
	if r.target == nil {
		return fmt.Sprintf("%s is a %s; pass a function, method, type or macro\n", ns[0].ID, ns[0].Kind)
	}
	if len(rest) > 0 {
		return fmt.Sprintf("%q means several symbols; every use of the name:\n", target) + e.named(r.name, prefix, limit) + e.namesakes(r.name)
	}
	sites, err := e.st.References(r.name)
	if err != nil {
		return "error: " + err.Error()
	}
	for _, s := range sites {
		r.only[s.Path] = true
	}
	if err := r.load(ctx); err != nil {
		return "error: " + err.Error()
	}
	r.consult(ctx, func(f *refFile, _ *parser.Occurrence) bool { return strings.HasPrefix(f.path, prefix) })
	return r.uses(prefix, limit)
}

// uses renders the judged occurrences of the target.
func (r *refactoring) uses(prefix string, limit int) string {
	var sure, open strings.Builder
	count, files, unsure, other, shown := 0, 0, 0, 0, 0
	for _, f := range r.files {
		if !strings.HasPrefix(f.path, prefix) {
			continue
		}
		last, found := 0, false
		for i := range f.scan.Occurrences {
			o := &f.scan.Occurrences[i]
			if o.Role == parser.RoleText || o.Role == parser.RoleString {
				continue
			}
			v, why := r.classify(f, o)
			switch v {
			case no:
				other++
				continue
			case yes:
				count++
			case maybe:
				unsure++
			}
			if v == yes && !found {
				found = true
				files++
				if shown < limit {
					sure.WriteString(f.path + "\n")
				}
			}
			if v == yes && o.Line == last || shown >= limit {
				continue
			}
			shown++
			at := enclosing(f.scan.Symbols, o.Line) + ": " + trim(sourceLineOf(f, o.Line), 100)
			if v == yes {
				last = o.Line
				if why != "" {
					at += "  [" + why + "]"
				}
				fmt.Fprintf(&sure, "  %d%s\n", o.Line, at)
			} else {
				fmt.Fprintf(&open, "  %s:%d%s  [%s]\n", f.path, o.Line, at, why)
			}
		}
	}
	var b strings.Builder
	by := ""
	if r.server != "" {
		by = " (checked by " + r.server + ")"
	}
	fmt.Fprintf(&b, "%s: %d occurrences in %d files%s\n", r.target.ID, count, files, by)
	if r.problem != "" {
		b.WriteString("note: " + r.problem + "\n")
	}
	b.WriteString(sure.String())
	if unsure > 0 {
		fmt.Fprintf(&b, "uncertain: %d\n%s", unsure, open.String())
	}
	if shown >= limit {
		b.WriteString("(possibly more; raise limit)\n")
	}
	if other > 0 {
		fmt.Fprintf(&b, "%d uses of %q for something else left out\n", other, r.name)
	}
	return b.String()
}

// named lists every occurrence of an identifier, whatever it means.
func (e *Engine) named(name, prefix string, limit int) string {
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
		in := ""
		if prefix != "" {
			in = " in " + prefix
		}
		return fmt.Sprintf("no references to %q%s; strings and comments are not covered, grep finds those\n", name, in)
	}
	return fmt.Sprintf("%q: %d occurrences in %d files\n", name, total, files) + b.String()
}

// namesakes tells how to ask for one symbol if unrelated ones share the name.
func (e *Engine) namesakes(name string) string {
	in := map[string]bool{}
	var ids []string
	for _, n := range preferDefinitions(e.symbolsNamed([]string{name, name + "!"})) {
		if in[n.ID] || slices.Contains(n.Modifiers, "constructor") || slices.Contains(n.Modifiers, "destructor") {
			continue
		}
		for _, f := range e.familyOf(n) {
			in[f.ID] = true
		}
		ids = append(ids, n.ID)
	}
	if len(ids) < 2 {
		return ""
	}
	sort.Strings(ids)
	return fmt.Sprintf("%d unrelated symbols have this name; pass an id to get only its uses: %s\n", len(ids), capStr(ids, 8))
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
