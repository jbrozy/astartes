package query

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/astartes/astartes/internal/model"
	"github.com/astartes/astartes/internal/parser"
	"github.com/astartes/astartes/internal/store"
)

// Context assembles everything needed to work on a target within a token
// budget, in one call: the target's signature, doc and body, its parent
// type, resolved callees, call sites (with the calling line), the repo
// types in its signature and the bodies of small helpers. Items are added
// by priority until the budget is used; what does not fit is listed so the
// agent can fetch it explicitly. Bodies already sent in this session are
// referenced instead of repeated.
//
// target may be anything resolve accepts, or a task description, in which
// case the best search hits are used as seeds.
func (e *Engine) Context(ctx context.Context, sess *Session, target string, budget int) string {
	if budget <= 0 {
		budget = 1500
	}
	seeds, err := e.resolve(target)
	if err != nil {
		return "error: " + err.Error()
	}
	how := ""
	if len(seeds) == 0 || len(seeds) > 3 {
		seeds = e.search(target, store.Filter{}, 3)
		how = "(no exact symbol; using best search hits)\n"
	}
	if len(seeds) == 0 {
		return fmt.Sprintf("nothing matches %q", target)
	}
	if len(seeds) == 1 && !seeds[0].Kind.IsSymbol() {
		return Budget(e.Explore(seeds[0].ID, 0), budget)
	}
	q := e.lookup(ctx)
	p := &packer{budget: budget * 4, sess: sess}
	p.add(0, how)
	seen := map[string]bool{}
	for _, s := range seeds {
		seen[s.ID] = true
	}
	for i, s := range seeds {
		pri := i * 10 // later seeds are less important
		var head strings.Builder
		fmt.Fprintf(&head, "## %s %s (%s) %s\n", s.Kind, s.QualName, s.ID, lines(s))
		if s.Signature != "" {
			head.WriteString("sig: " + s.Signature + "\n")
		}
		if s.Doc != "" {
			head.WriteString("doc: " + strings.ReplaceAll(trimLines(s.Doc, 6), "\n", " ") + "\n")
		}
		if len(s.Patterns) > 0 || len(s.Modifiers) > 0 {
			head.WriteString("meta: " + strings.Join(append(append([]string(nil), s.Modifiers...), s.Patterns...), " ") + "\n")
		}
		p.add(pri, head.String())

		// body / members
		if s.Kind.IsType() || s.Kind == model.KindImpl {
			kids, _ := e.st.Children(s.ID)
			if s.Lang == "go" {
				ms, _ := e.st.GoMethods(s.Name, filepathDir(s.Path))
				kids = append(kids, ms...)
			}
			for _, im := range e.implNodes(s) {
				ks, _ := e.st.Children(im.ID)
				kids = append(kids, ks...)
			}
			var m strings.Builder
			for _, k := range kids {
				m.WriteString("  " + symbolLine(k) + "\n")
			}
			if m.Len() > 0 {
				p.add(pri+1, "members:\n"+m.String())
			}
		} else {
			p.addBody(pri+1, sess, e, s, "body")
		}

		// enclosing type (fields) for methods
		if parent, _ := e.st.Get(s.ParentID); parent != nil && (parent.Kind.IsType() || parent.Kind == model.KindImpl) {
			p.add(pri+2, "in "+string(parent.Kind)+": `"+trim(parent.Signature, 400)+"`\n")
		} else if s.Kind == model.KindMethod && s.Lang == "go" {
			if ts, _ := e.st.FindByName(selfOf(s), false, 5); len(ts) > 0 {
				for _, t := range ts {
					if t.Kind.IsType() && filepathDir(t.Path) == filepathDir(s.Path) {
						p.add(pri+2, "receiver "+t.ID+": `"+trim(t.Signature, 400)+"`\n")
						break
					}
				}
			}
		}

		// callees
		res := e.callees(q, s)
		var callees []*model.Node
		var ext []string
		for _, c := range s.Calls {
			if r := res[c]; len(r) > 0 {
				if !seen[r[0].ID] {
					seen[r[0].ID] = true
					callees = append(callees, r[0])
				}
			} else {
				ext = append(ext, e.prettyCall(c, s.Lang))
			}
		}
		if len(callees) > 0 {
			var cb strings.Builder
			for _, c := range callees {
				cb.WriteString("  " + c.ID + " `" + trim(c.Signature, 140) + "`")
				if c.Summary != "" {
					cb.WriteString(" — " + trim(c.Summary, 100))
				}
				cb.WriteString("\n")
			}
			p.add(pri+3, "calls:\n"+cb.String())
		}
		if len(ext) > 0 {
			p.add(pri+6, "external calls: "+trim(strings.Join(ext, ", "), 400)+"\n")
		}

		// call sites with the calling line
		if s.Kind.IsCallable() || s.Kind == model.KindDeclaration || s.Kind == model.KindMacro {
			callers := e.callers(q, []*model.Node{s}, 30)
			ids := map[string]bool{}
			for _, c := range callers {
				ids[c.ID] = true
			}
			sites, _ := e.st.SitesCalling(nameToken(s))
			var sb strings.Builder
			n := 0
			for _, st := range sites {
				if !ids[st.Src] || n >= 12 {
					continue
				}
				n++
				src := strings.TrimSpace(e.sourceLine(st.Path, st.Line))
				fmt.Fprintf(&sb, "  %s:%d (in %s) %s\n", st.Path, st.Line, strings.TrimPrefix(st.Src, st.Path+"#"), trim(src, 140))
			}
			if n > 0 {
				if q.partial {
					sb.WriteString(partlyByName)
				}
				p.add(pri+4, fmt.Sprintf("called from (%d callers):\n%s", len(callers), sb.String()))
			}
		}

		// repo types used in the signature
		var tb strings.Builder
		for _, tn := range typeNamesIn(s.Signature) {
			if tn == s.Name {
				continue
			}
			for _, t := range e.symbolsNamed([]string{tn}) {
				if t.Kind.IsType() && t.Lang == s.Lang && !seen[t.ID] {
					seen[t.ID] = true
					tb.WriteString("  " + t.ID + " `" + trim(t.Signature, 300) + "`\n")
					break
				}
			}
		}
		if tb.Len() > 0 {
			p.add(pri+5, "types in signature:\n"+tb.String())
		}

		// small callee bodies
		for _, c := range callees {
			if c.Lines() <= maxHelper && c.Kind.IsCallable() {
				p.addBody(pri+7, sess, e, c, "helper")
			}
		}
	}
	return p.render()
}

// maxHelper is the length in lines up to which the body of a callee is included.
const maxHelper = 15

// bodyKey identifies a version of a symbol's source within a session.
func bodyKey(n *model.Node) string {
	return fmt.Sprintf("%s:%d-%d#%s", n.Path, n.StartLine, n.EndLine, n.Hash)
}

func filepathDir(p string) string { return filepath.ToSlash(filepath.Dir(p)) }

var typeTok = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)

// typeNamesIn lists identifiers in a signature that look like types.
func typeNamesIn(sig string) []string {
	var out []string
	seen := map[string]bool{}
	for _, t := range typeTok.FindAllString(sig, -1) {
		if seen[t] || primitive(t) {
			continue
		}
		seen[t] = true
		if isUpperStart(t) || strings.HasSuffix(t, "_t") {
			out = append(out, t)
		}
	}
	return out
}

func isUpperStart(s string) bool { return s != "" && s[0] >= 'A' && s[0] <= 'Z' }

func primitive(t string) bool {
	return parser.NormType(t) == "" || t == "Self" || t == "Result" || t == "Option"
}

// sourceLine reads one line of a file.
func (e *Engine) sourceLine(rel string, line int) string {
	l := e.readLines(rel, line, line)
	if len(l) == 0 {
		return ""
	}
	return l[0]
}

func (e *Engine) readLines(rel string, start, end int) []string {
	src, err := e.ix.ReadFile(rel)
	if err != nil {
		return nil
	}
	sc := bufio.NewScanner(bytes.NewReader(src))
	sc.Buffer(make([]byte, 1024*1024), 1024*1024)
	var out []string
	for ln := 1; sc.Scan(); ln++ {
		if ln < start {
			continue
		}
		if ln > end {
			break
		}
		out = append(out, sc.Text())
	}
	return out
}

// packer fills a byte budget with prioritised sections.
type packer struct {
	budget  int
	sess    *Session
	items   []packItem
	skipped []string
}

type packItem struct {
	pri     int
	ord     int
	text    string
	note    string // shown if the item does not fit
	bodyKey string // marked as shown in the session once included
}

func (p *packer) add(pri int, text string) {
	if text == "" {
		return
	}
	p.items = append(p.items, packItem{pri: pri, ord: len(p.items), text: text})
}

// addBody adds a symbol's numbered source. Helper bodies the session already
// received are only named; the target's own body is always sent, because the
// client may have dropped the earlier answer from its context.
func (p *packer) addBody(pri int, sess *Session, e *Engine, n *model.Node, label string) {
	key := bodyKey(n)
	if label == "helper" && sess.shownBody(key) {
		p.add(pri, fmt.Sprintf("helper %s %s: shown earlier; explore it to see it again\n", n.ID, lines(n)))
		return
	}
	ls := e.readLines(n.Path, n.StartLine, n.EndLine)
	if len(ls) == 0 {
		return
	}
	var b strings.Builder
	fmt.Fprintf(&b, "%s %s:%d-%d\n", label, n.Path, n.StartLine, n.EndLine)
	for i, l := range ls {
		fmt.Fprintf(&b, "%d\t%s\n", n.StartLine+i, l)
	}
	p.items = append(p.items, packItem{pri: pri, ord: len(p.items), text: b.String(), bodyKey: key,
		note: fmt.Sprintf("%s of %s (%d lines, ~%d tokens): explore view=source %s", label, n.ID, len(ls), EstimateTokens(b.String()), n.ID)})
}

func (p *packer) render() string {
	order := make([]int, len(p.items))
	for i := range order {
		order[i] = i
	}
	sort.SliceStable(order, func(a, b int) bool { return p.items[order[a]].pri < p.items[order[b]].pri })
	keep := make([]bool, len(p.items))
	used := 0
	for _, i := range order {
		if used+len(p.items[i].text) <= p.budget {
			keep[i] = true
			used += len(p.items[i].text)
			if p.items[i].bodyKey != "" {
				p.sess.markBody(p.items[i].bodyKey)
			}
		} else if p.items[i].note != "" {
			p.skipped = append(p.skipped, p.items[i].note)
		} else {
			p.skipped = append(p.skipped, firstLine(p.items[i].text)+" …")
		}
	}
	var b strings.Builder
	for i, it := range p.items {
		if keep[i] {
			b.WriteString(it.text)
		}
	}
	if len(p.skipped) > 0 {
		b.WriteString("not included (budget):\n")
		for _, s := range p.skipped {
			b.WriteString("  " + s + "\n")
		}
	}
	fmt.Fprintf(&b, "(~%d tokens)\n", EstimateTokens(b.String()))
	return b.String()
}
