package query

import (
	"regexp"
	"strings"

	"github.com/astartes/astartes/internal/model"
	"github.com/astartes/astartes/internal/parser"
	"github.com/astartes/astartes/internal/store"
)

// macroArgs counts the arguments of a C or C++ call after macro expansion:
// with "#define LIT(s) s, sizeof(s) - 1", put(LIT("x")) passes two. ok is
// false if the number depends on something the index does not know.
func (e *Engine) macroArgs(s store.Site) (n int, ok bool) {
	src, err := e.ix.ReadFile(s.Path)
	if err != nil || s.Pos < 0 || s.Pos >= len(src) || src[s.Pos] != '(' {
		return s.NArgs, true
	}
	args, ok := parser.SplitArgs(src[s.Pos:])
	if !ok {
		return s.NArgs, true
	}
	if len(args) == 1 && args[0] == "" {
		return 0, true
	}
	for _, a := range args {
		k, ok := e.expandsTo(a, 0)
		if !ok {
			return 0, false
		}
		n += k
	}
	return n, true
}

var (
	wholeMacro = regexp.MustCompile(`(?s)^([A-Za-z_]\w*)\s*(\(.*\))?$`)
	defineHead = regexp.MustCompile(`^#define \w+(\([^()]*\))?\s*`)
	cIdent     = regexp.MustCompile(`[A-Za-z_]\w*`)
)

// expandsTo returns the number of arguments that one argument becomes.
func (e *Engine) expandsTo(arg string, depth int) (int, bool) {
	if depth > 8 {
		return 0, false
	}
	if m := wholeMacro.FindStringSubmatch(arg); m != nil {
		if inner, ok := parser.SplitArgs([]byte(m[2])); m[2] == "" || ok && len(inner) > 0 {
			return e.macroItems(m[1], m[2] != "", depth)
		}
	}
	// part of a larger expression: a comma in there is beyond counting
	level := 0
	for i := 0; i < len(arg); i++ {
		switch c := arg[i]; c {
		case '(', '[', '{':
			level++
		case ')', ']', '}':
			level--
		case '"', '\'':
			for i++; i < len(arg) && arg[i] != c; i++ {
				if arg[i] == '\\' {
					i++
				}
			}
		default:
			id := ""
			if loc := cIdent.FindStringIndex(arg[i:]); loc != nil && loc[0] == 0 {
				id = arg[i : i+loc[1]]
			}
			if id == "" {
				continue
			}
			i += len(id) - 1
			if level == 0 {
				called := strings.HasPrefix(strings.TrimSpace(arg[i+1:]), "(")
				if n, ok := e.macroItems(id, called, depth); !ok || n != 1 {
					return 0, false
				}
			}
		}
	}
	return 1, true
}

// macroItems returns the number of arguments a macro expands to. All its
// definitions have to agree.
func (e *Engine) macroItems(name string, called bool, depth int) (int, bool) {
	n := 0
	for _, d := range e.symbolsNamed([]string{name}) {
		if d.Kind != model.KindMacro || langGroup(d.Lang) != "c" {
			continue
		}
		head := defineHead.FindStringSubmatch(d.Signature)
		if head == nil || head[1] != "" && !called {
			continue
		}
		value := d.Signature[len(head[0]):]
		if value == "" || value == "…" || strings.Contains(value, "__VA_ARGS__") {
			return 0, false
		}
		items, ok := parser.SplitArgs([]byte(value))
		if !ok {
			return 0, false
		}
		sum := 0
		for _, it := range items {
			k := 1
			if len(items) > 1 || it != name {
				if k, ok = e.expandsTo(it, depth+1); !ok {
					return 0, false
				}
			}
			sum += k
		}
		if n != 0 && n != sum {
			return 0, false
		}
		n = sum
	}
	return max(n, 1), true
}
