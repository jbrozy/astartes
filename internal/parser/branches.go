package parser

import (
	"bytes"
	"context"
	"regexp"
	"slices"
	"strings"

	sitter "github.com/smacker/go-tree-sitter"
)

// Conditionals that cut through a statement can make tree-sitter lose the
// whole file, because its grammar allows them only between statements:
//
//	#ifdef A                 if(a)
//	  if(x) {                  f();
//	#else                    #ifdef B
//	  if(y) {                else if(b)
//	#endif                     g();
//	    f();                 #endif
//	  }
//
// They are reduced to one branch before parsing.

// parseTree parses src, which has the same offsets as the tree. macros are the
// blanked macro uses, hidden the blanked parts of conditionals.
func (p *Parser) parseTree(ctx context.Context, lang Lang, src []byte) (tree *sitter.Tree, macros, hidden [][2]int, err error) {
	masked, macros := maskMacros(lang, src)
	tree, err = p.p.ParseCtx(ctx, nil, masked)
	if err != nil || lang != LangC && lang != LangCPP || !tree.RootNode().HasError() {
		return tree, macros, nil, err
	}
	least := errorBytes(tree.RootNode())
	tried := 0
	for _, statements := range []bool{false, true} {
		cut := splitBranches(masked, statements)
		if len(cut) == tried {
			continue // nothing (more) to cut
		}
		tried = len(cut)
		one, err := p.p.ParseCtx(ctx, nil, blank(masked, cut))
		if err != nil {
			tree.Close()
			return nil, nil, nil, err
		}
		n := errorBytes(one.RootNode())
		if n >= least {
			one.Close()
			continue
		}
		tree.Close()
		tree, hidden, least = one, cut, n
	}
	return tree, macros, hidden, nil
}

// blank overwrites ranges with spaces; line breaks stay.
func blank(src []byte, ranges [][2]int) []byte {
	out := slices.Clone(src)
	for _, r := range ranges {
		for i := r[0]; i < r[1]; i++ {
			if out[i] != '\n' && out[i] != '\r' {
				out[i] = ' '
			}
		}
	}
	return out
}

// errorBytes is the size of the code that could not be parsed.
func errorBytes(n *sitter.Node) int {
	if !n.HasError() {
		return 0
	}
	if n.IsError() {
		return int(n.EndByte() - n.StartByte())
	}
	sum := 0
	for i := 0; i < int(n.ChildCount()); i++ {
		sum += errorBytes(n.Child(i))
	}
	return sum
}

type segment int

const (
	segCode segment = iota
	segComment
	segString
)

// cSegment returns the kind and end of the comment, literal or single
// character of code at i.
func cSegment(src []byte, i int) (segment, int) {
	switch c := src[i]; {
	case c == '/' && i+1 < len(src) && src[i+1] == '*':
		if e := bytes.Index(src[i+2:], []byte("*/")); e >= 0 {
			return segComment, i + 2 + e + 2
		}
		return segComment, len(src)
	case c == '/' && i+1 < len(src) && src[i+1] == '/':
		return segComment, lineEnd(src, i)
	case c == '"', c == '\'' && (i == 0 || !isWordByte(src[i-1])): // 1'000 is a number
		for j := i + 1; j < len(src) && src[j] != '\n'; j++ {
			if src[j] == '\\' {
				j++
			} else if src[j] == c {
				return segString, j + 1
			}
		}
	}
	return segCode, i + 1
}

func isWordByte(c byte) bool {
	return c == '_' || c >= '0' && c <= '9' || c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z'
}

// lineEnd returns the offset of the line break that ends the logical line at i.
func lineEnd(src []byte, i int) int {
	for ; i < len(src); i++ {
		if src[i] == '\n' && !bytes.HasSuffix(bytes.TrimSuffix(src[:i], []byte("\r")), []byte(`\`)) {
			return i
		}
	}
	return len(src)
}

// directiveEnd is lineEnd for a directive, which a comment may continue.
func directiveEnd(src []byte, i int) int {
	for end := lineEnd(src, i); i < end; {
		var seg segment
		if seg, i = cSegment(src, i); seg == segComment && i > end {
			end = lineEnd(src, i)
		}
		if i >= end {
			return end
		}
	}
	return i
}

type branch struct {
	start, end int // the directive that opens it
	skip       bool
	brackets   []byte // those without a partner in this branch
	first      string // first and last token
	last       string
}

// open reports whether the branch starts or ends within a statement. A label
// belongs to the statement after it.
func (b branch) open() bool {
	return b.first == "else" || b.last == ":" || b.last != "" && !ends(b.last)
}

// ends reports whether a statement or list item can end with this token.
func ends(tok string) bool { return len(tok) == 1 && strings.Contains(";{}:,", tok) }

type conditional struct {
	branches []branch
	foreign  bool // about __cplusplus: the grammar knows that idiom
	inside   bool // starts within a statement of a function
	nested   bool // in the braces of a function (or a type)
}

var (
	directiveRe = regexp.MustCompile(`^#[ \t]*(\w+)`)
	zeroRe      = regexp.MustCompile(`^#[ \t]*(?:el)?if[ \t]+0[ \t]*(?:$|[\r/])`)
)

// splitBranches finds the conditionals with a branch whose brackets do not
// match, with statements also those that start or end within a statement. It
// returns what to blank so that only their first active branch remains.
func splitBranches(src []byte, statements bool) [][2]int {
	var out [][2]int
	var open []*conditional
	var file branch
	current := func() *branch {
		if len(open) == 0 {
			return &file
		}
		top := open[len(open)-1]
		return &top.branches[len(top.branches)-1]
	}
	token := func(t string) {
		b := current()
		if b.first == "" {
			b.first = t
		}
		b.last = t
	}
	push := func(c byte) {
		b := current()
		if n := len(b.brackets); n > 0 && (b.brackets[n-1] == '{' && c == '}' || b.brackets[n-1] == '(' && c == ')') {
			b.brackets = b.brackets[:n-1]
			return
		}
		b.brackets = append(b.brackets, c)
	}
	first := true // only blanks so far on this line
	for i := 0; i < len(src); {
		if first && src[i] == '#' {
			end := directiveEnd(src, i)
			line := src[i:end]
			word := ""
			if m := directiveRe.FindSubmatch(line); m != nil {
				word = string(m[1])
			}
			b := branch{start: i, end: end, skip: zeroRe.Match(line)}
			switch {
			case word == "if" || word == "ifdef" || word == "ifndef":
				c := &conditional{branches: []branch{b}, foreign: bytes.Contains(line, []byte("__cplusplus"))}
				c.nested = bytes.IndexByte(file.brackets, '{') >= 0
				for _, o := range open {
					c.nested = c.nested || bytes.IndexByte(o.branches[len(o.branches)-1].brackets, '{') >= 0
				}
				before := current().last
				if before == "" && len(open) > 0 {
					c.inside = open[len(open)-1].inside
				} else {
					c.inside = before != "" && !ends(before)
				}
				open = append(open, c)
			case len(open) == 0:
			case strings.HasPrefix(word, "el"):
				top := open[len(open)-1]
				top.branches = append(top.branches, b)
			case word == "endif":
				top := open[len(open)-1]
				open = open[:len(open)-1]
				if kept := top.reduce(b, statements, &out); kept.last != "" {
					token(kept.first)
					current().last = kept.last
					for _, c := range kept.brackets {
						push(c)
					}
				}
			}
			i = end
			continue
		}
		seg, next := cSegment(src, i)
		switch {
		case seg == segString:
			token(`""`)
			first = false
		case seg == segComment:
		case src[i] == '\n':
			first = true
		case src[i] == ' ', src[i] == '\t', src[i] == '\r', src[i] == '\\':
		default:
			for isWordByte(src[i]) && next < len(src) && isWordByte(src[next]) {
				next++
			}
			token(string(src[i:next]))
			if strings.IndexByte("{}()", src[i]) >= 0 {
				push(src[i])
			}
			first = false
		}
		i = next
	}
	return merge(out)
}

// reduce appends what to blank to out, if the conditional has to go, and
// returns the branch that stays.
func (c *conditional) reduce(endif branch, statements bool, out *[][2]int) branch {
	keep := max(0, slices.IndexFunc(c.branches, func(b branch) bool { return !b.skip }))
	left := c.branches[keep]
	if left.skip {
		left = branch{}
	}
	split := slices.ContainsFunc(c.branches, func(b branch) bool {
		return len(b.brackets) > 0 || statements && c.nested && (c.inside || b.open())
	})
	if c.foreign || !split {
		left.brackets = nil
		return left
	}
	for i, b := range c.branches {
		end := endif.start
		if i+1 < len(c.branches) {
			end = c.branches[i+1].start
		}
		if i == keep && !b.skip {
			end = b.end
		}
		*out = append(*out, [2]int{b.start, end})
	}
	*out = append(*out, [2]int{endif.start, endif.end})
	return left
}

// merge sorts ranges and joins those that overlap.
func merge(rs [][2]int) [][2]int {
	slices.SortFunc(rs, func(a, b [2]int) int { return a[0] - b[0] })
	var out [][2]int
	for _, r := range rs {
		if n := len(out); n > 0 && r[0] <= out[n-1][1] {
			out[n-1][1] = max(out[n-1][1], r[1])
			continue
		}
		out = append(out, r)
	}
	return out
}

// hiddenWord is an identifier in a blanked part of a conditional.
type hiddenWord struct {
	start, end int
	seg        segment
	directive  bool // in the condition itself
}

// hiddenWords calls fn for every identifier in the given ranges.
func hiddenWords(src []byte, ranges [][2]int, fn func(hiddenWord)) {
	for _, r := range ranges {
		first, directive := true, 0
		for i := r[0]; i < r[1]; {
			if first && src[i] == '#' {
				directive = directiveEnd(src, i)
				i += len(directiveRe.Find(src[i:directive]))
				first = false
				continue
			}
			seg, next := cSegment(src, i)
			if seg == segCode {
				if isWordByte(src[i]) {
					for next < r[1] && isWordByte(src[next]) {
						next++
					}
				}
				if c := src[i]; c == '\n' {
					first = true
				} else if c != ' ' && c != '\t' && c != '\r' {
					first = false
				}
			}
			next = min(max(next, i+1), r[1])
			for _, m := range identTok.FindAllIndex(src[i:next], -1) {
				fn(hiddenWord{i + m[0], i + m[1], seg, i < directive})
			}
			i = next
		}
	}
}

// hidden adds the occurrences of the name in blanked parts of conditionals.
func (s *occScan) hidden(ranges [][2]int) {
	src := s.w.src
	hiddenWords(src, ranges, func(h hiddenWord) {
		if string(src[h.start:h.end]) != s.name {
			return
		}
		o := Occurrence{Start: h.start, End: h.end, Line: 1 + bytes.Count(src[:h.start], []byte("\n")), Bound: -1}
		switch {
		case h.seg == segComment:
			o.Role = RoleText
		case h.seg == segString:
			o.Role = RoleString
		case !h.directive:
			before := string(src[max(0, h.start-200):h.start])
			if q := memberBefore.FindStringSubmatch(before); q != nil {
				o.Role, o.Qual = RoleMember, q[1]
			} else if q := scopeBefore.FindStringSubmatch(before); q != nil {
				o.Role, o.Qual = RoleScoped, q[1]
			}
			o.Args = s.textList(h.end, len(src))
			// "int f(" declares f, and a plain word may be a variable
			w := lastWord.FindStringSubmatch(before)
			o.Inactive = o.Role == RolePlain && (o.Args == nil || w != nil && !slices.Contains(beforeCall, w[1]))
		}
		s.occ = append(s.occ, o)
	})
}

var (
	lastWord   = regexp.MustCompile(`(\w+|\*)\s*$`)
	beforeCall = []string{"return", "else", "do", "case", "sizeof"}
)

// SplitArgs splits C source at its top-level commas. With src[0] == '(' it
// reads the list in these parentheses, otherwise all of src. Comments are
// dropped. ok is false if the brackets do not match.
func SplitArgs(src []byte) (args []string, ok bool) {
	depth, list := 0, len(src) > 0 && src[0] == '('
	base := 0
	if list {
		base = 1
	}
	var cur []byte
	end := func() { args = append(args, string(bytes.TrimSpace(cur))); cur = nil }
	for i := 0; i < len(src); {
		seg, next := cSegment(src, i)
		if seg == segComment {
			cur = append(cur, ' ')
			i = next
			continue
		}
		if seg == segCode {
			switch src[i] {
			case '(', '[', '{':
				if depth++; list && i == 0 {
					i = next
					continue
				}
			case ')', ']', '}':
				if depth--; depth < base {
					end()
					return args, list && depth == 0
				}
			case ',':
				if depth == base {
					end()
					i = next
					continue
				}
			}
		}
		cur = append(cur, src[i:next]...)
		i = next
	}
	end()
	return args, !list && depth == 0
}
