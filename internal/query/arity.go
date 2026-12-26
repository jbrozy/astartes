package query

import (
	"fmt"
	"sort"
	"strings"
	"unicode"

	"github.com/astartes/astartes/internal/model"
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
	if has(n.Modifiers, "operator") || strings.HasPrefix(n.Name, "operator") {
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
				start = strings.Index(sig[start:], "(") + start - len(name)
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
			if isFirst && (p == "self" || p == "cls" || strings.HasPrefix(p, "self:") || strings.HasPrefix(p, "cls:")) && n.Kind == model.KindMethod && !has(n.Modifiers, "static") {
				if !viaReceiver {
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

// arityIssues checks call sites under prefix (or in the given files).
func (e *Engine) arityIssues(sites []store.Site) []string {
	srcIDs := map[string]bool{}
	for _, s := range sites {
		srcIDs[s.Src] = true
	}
	ids := make([]string, 0, len(srcIDs))
	for id := range srcIDs {
		ids = append(ids, id)
	}
	srcs, _ := e.st.GetMany(ids)
	var out []string
	for _, s := range sites {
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
		if !s.Recv && s.Qual == "" && (from.Lang == "go" || from.Lang == "rust" || from.Lang == "python") {
			var plain []*model.Node
			for _, c := range cands {
				if c.Kind != model.KindMethod {
					plain = append(plain, c)
				}
			}
			if len(plain) < len(cands) && e.isRepoType(s.Callee, from.Lang) {
				continue // T(x) is a conversion / constructor
			}
			cands = plain
		}
		if len(cands) == 0 || len(cands) > 4 {
			continue
		}
		fits := false
		var expect []string
		var target *model.Node
		for _, c := range cands {
			t := c
			if c.Kind == model.KindClass && c.Lang == "python" {
				inits, _ := e.st.FindByName(c.QualName+".__init__", false, 1)
				if len(inits) == 0 {
					fits = true // dataclass / inherited __init__: unknown
					break
				}
				t = inits[0]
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
			if s.NArgs >= lo && (hi < 0 || s.NArgs <= hi) {
				fits = true
				break
			}
			target = t
			switch {
			case hi < 0:
				expect = append(expect, fmt.Sprintf("≥%d", lo))
			case lo == hi:
				expect = append(expect, fmt.Sprint(lo))
			default:
				expect = append(expect, fmt.Sprintf("%d-%d", lo, hi))
			}
		}
		if fits || target == nil {
			continue
		}
		out = append(out, fmt.Sprintf("  %s:%d %s(%d args) expects %s: %s `%s`", s.Path, s.Line, s.Callee, s.NArgs,
			strings.Join(dedupeStrings(expect), " or "), target.ID, trim(target.Signature, 120)))
	}
	sort.Strings(out)
	return out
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

func dedupeStrings(l []string) []string {
	seen := map[string]bool{}
	var out []string
	for _, s := range l {
		if !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

func (e *Engine) arity(prefix string) []string {
	sites, _ := e.st.SitesIn(prefix)
	return e.arityIssues(sites)
}
