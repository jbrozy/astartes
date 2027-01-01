package indexer

import (
	"fmt"
	"path"
	"path/filepath"
	"sort"
	"strings"

	"github.com/astartes/astartes/internal/model"
	"github.com/astartes/astartes/internal/parser"
)

// Summaries are generated deterministically from the AST and doc comments.
// They are short on purpose: an agent reads many of them while drilling
// down, so every word costs tokens.

// firstSentence returns the first sentence of a doc comment, capped.
func firstSentence(doc string) string {
	doc = strings.TrimSpace(doc)
	if doc == "" {
		return ""
	}
	// first paragraph only
	if i := strings.Index(doc, "\n\n"); i >= 0 {
		doc = doc[:i]
	}
	doc = strings.Join(strings.Fields(doc), " ")
	for i := 0; i < len(doc)-1; i++ {
		if (doc[i] == '.' || doc[i] == '!' || doc[i] == '?') && doc[i+1] == ' ' && i > 10 {
			doc = doc[:i+1]
			break
		}
	}
	if len(doc) > 200 {
		doc = model.Truncate(doc, 197)
	}
	return doc
}

func summarizeSymbol(n *model.Node) {
	n.Summary = firstSentence(n.Doc)
}

// summarizeFile builds "doc. Defines: class A, B; fn c, d (+N)".
func summarizeFile(f *model.Node, syms []*model.Node) {
	var parts []string
	if s := firstSentence(f.Doc); s != "" {
		parts = append(parts, s)
	}
	if d := definesList(f.ID, syms, 10); d != "" {
		parts = append(parts, "Defines "+d)
	}
	f.Summary = strings.Join(parts, " ")
}

// definesList lists the direct (and namespace-nested) children of parentID
// grouped by kind.
func definesList(parentID string, syms []*model.Node, max int) string {
	byParent := map[string][]*model.Node{}
	for _, s := range syms {
		byParent[s.ParentID] = append(byParent[s.ParentID], s)
	}
	var top []*model.Node
	var collect func(id string)
	collect = func(id string) {
		for _, c := range byParent[id] {
			if c.Kind == model.KindNamespace {
				collect(c.ID)
				continue
			}
			if c.Kind == model.KindImpl {
				continue // methods are reported under their types
			}
			top = append(top, c)
		}
	}
	collect(parentID)
	// drop declarations that have a definition in the same file
	defined := map[string]bool{}
	for _, s := range top {
		if s.Kind != model.KindDeclaration {
			defined[s.QualName] = true
		}
	}
	order := []model.Kind{model.KindClass, model.KindStruct, model.KindTrait, model.KindEnum, model.KindUnion, model.KindTypedef, model.KindFunction, model.KindDeclaration, model.KindMacro}
	label := map[model.Kind]string{model.KindClass: "class", model.KindStruct: "struct", model.KindTrait: "trait", model.KindEnum: "enum",
		model.KindUnion: "union", model.KindTypedef: "type", model.KindFunction: "fn", model.KindDeclaration: "decl", model.KindMacro: "macro"}
	groups := map[model.Kind][]string{}
	total := 0
	for _, s := range top {
		if s.Kind == model.KindDeclaration && defined[s.QualName] {
			continue
		}
		if s.Kind == model.KindMethod {
			continue
		}
		groups[s.Kind] = append(groups[s.Kind], s.Name)
		total++
	}
	var out []string
	shown := 0
	for _, k := range order {
		names := groups[k]
		if len(names) == 0 || shown >= max {
			continue
		}
		take := min(len(names), max-shown)
		out = append(out, label[k]+" "+strings.Join(names[:take], ", "))
		shown += take
	}
	if len(out) == 0 {
		return ""
	}
	s := strings.Join(out, "; ")
	if total > shown {
		s += fmt.Sprintf(" (+%d more)", total-shown)
	}
	return s
}

// buildTree creates repo and directory nodes from the indexed files.
func buildTree(root string, files []*model.Node) []*model.Node {
	type dirInfo struct {
		node    *model.Node
		files   []*model.Node
		subdirs []string
		langs   map[string]int
		nfiles  int // recursive
	}
	dirs := map[string]*dirInfo{}
	var ensure func(d string) *dirInfo
	ensure = func(d string) *dirInfo {
		if di, ok := dirs[d]; ok {
			return di
		}
		di := &dirInfo{langs: map[string]int{}}
		dirs[d] = di
		if d == "." {
			di.node = &model.Node{ID: parser.RepoID, Kind: model.KindRepo, Name: filepath.Base(root), QualName: ".", Path: "."}
		} else {
			parent := path.Dir(d)
			di.node = &model.Node{ID: parser.DirID(d), ParentID: parser.DirID(parent), Kind: model.KindDir, Name: path.Base(d), QualName: d, Path: d}
			p := ensure(parent)
			p.subdirs = append(p.subdirs, d)
		}
		return di
	}
	ensure(".")
	for _, f := range files {
		d := path.Dir(f.Path)
		di := ensure(d)
		di.files = append(di.files, f)
		for x := d; ; x = path.Dir(x) {
			dx := ensure(x)
			dx.langs[f.Lang]++
			dx.nfiles++
			if x == "." {
				break
			}
		}
	}
	var out []*model.Node
	keys := make([]string, 0, len(dirs))
	for k := range dirs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		di := dirs[k]
		sort.Strings(di.subdirs)
		sort.Slice(di.files, func(i, j int) bool { return di.files[i].Path < di.files[j].Path })
		var parts []string
		parts = append(parts, fmt.Sprintf("%d files (%s)", di.nfiles, langList(di.langs)))
		if len(di.subdirs) > 0 {
			var names []string
			for _, s := range di.subdirs {
				names = append(names, path.Base(s)+"/")
			}
			parts = append(parts, "dirs: "+capList(names, 12))
		}
		// prefer files with a doc sentence as representative
		var described []string
		for _, f := range di.files {
			if s := firstSentence(f.Doc); s != "" {
				described = append(described, f.Name+": "+trimTo(s, 80))
			}
		}
		if len(described) > 0 {
			parts = append(parts, strings.Join(described[:min(4, len(described))], " | "))
		} else if len(di.files) > 0 {
			var names []string
			for _, f := range di.files {
				names = append(names, f.Name)
			}
			parts = append(parts, "files: "+capList(names, 10))
		}
		di.node.Summary = strings.Join(parts, "; ")
		out = append(out, di.node)
	}
	return out
}

func langList(m map[string]int) string {
	type kv struct {
		k string
		v int
	}
	var l []kv
	for k, v := range m {
		l = append(l, kv{k, v})
	}
	sort.Slice(l, func(i, j int) bool { return l[i].v > l[j].v || l[i].v == l[j].v && l[i].k < l[j].k })
	var s []string
	for _, x := range l {
		s = append(s, fmt.Sprintf("%s %d", x.k, x.v))
	}
	return strings.Join(s, ", ")
}

func capList(l []string, n int) string {
	if len(l) <= n {
		return strings.Join(l, " ")
	}
	return strings.Join(l[:n], " ") + fmt.Sprintf(" (+%d)", len(l)-n)
}

func trimTo(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return model.Truncate(s, n-1)
}
