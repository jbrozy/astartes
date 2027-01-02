// Package parser turns source files into ASTartes nodes using tree-sitter.
//
// Supported languages: C, C++, Rust, Python and Go. Each language has its own
// walker that knows which syntax nodes define symbols; everything shared
// (comments, signatures, calls, complexity) lives in this file.
package parser

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"path"
	"regexp"
	"slices"
	"strings"

	sitter "github.com/smacker/go-tree-sitter"
	"github.com/smacker/go-tree-sitter/c"
	"github.com/smacker/go-tree-sitter/cpp"
	"github.com/smacker/go-tree-sitter/golang"
	"github.com/smacker/go-tree-sitter/python"
	"github.com/smacker/go-tree-sitter/rust"

	"github.com/astartes/astartes/internal/model"
)

// Lang identifies a supported language.
type Lang string

const (
	LangC      Lang = "c"
	LangCPP    Lang = "cpp"
	LangRust   Lang = "rust"
	LangPython Lang = "python"
	LangGo     Lang = "go"
)

// Version changes whenever extraction output changes; a different stored
// version triggers a full re-index.
const Version = "19"

// maxBody caps the raw text kept per node for pattern detection.
const maxBody = 32 * 1024

// DetectLang returns the language for a file path. Header files (.h) are
// treated as C++ when preferCPPHeaders is set, because the C++ grammar is a
// superset that handles both well enough.
func DetectLang(p string, preferCPPHeaders bool) (Lang, bool) {
	switch strings.ToLower(path.Ext(p)) {
	case ".c":
		return LangC, true
	case ".h":
		if preferCPPHeaders {
			return LangCPP, true
		}
		return LangC, true
	case ".cc", ".cpp", ".cxx", ".c++", ".hpp", ".hh", ".hxx", ".h++", ".ipp", ".tpp", ".inl":
		return LangCPP, true
	case ".rs":
		return LangRust, true
	case ".py", ".pyi":
		return LangPython, true
	case ".go":
		return LangGo, true
	}
	return "", false
}

// IsCPPSource reports whether a path is an unambiguous C++ source file.
func IsCPPSource(p string) bool {
	l, ok := DetectLang(p, false)
	return ok && l == LangCPP
}

func language(l Lang) *sitter.Language {
	switch l {
	case LangC:
		return c.GetLanguage()
	case LangCPP:
		return cpp.GetLanguage()
	case LangRust:
		return rust.GetLanguage()
	case LangPython:
		return python.GetLanguage()
	case LangGo:
		return golang.GetLanguage()
	}
	return nil
}

// Result is the outcome of parsing one file.
type Result struct {
	File    *model.Node
	Symbols []*model.Node
	// Refs maps every identifier used in the file to its occurrences
	// (definition sites included). It powers references, unused-symbol
	// detection and impact analysis.
	Refs map[string]*Ref
	// Todos are TODO/FIXME/HACK/XXX/BUG comments.
	Todos []Todo
	// Sites are all call expressions with line and argument count.
	Sites []CallSite
}

// Ref counts the occurrences of one identifier in a file.
type Ref struct {
	Count int
	Lines []int // first maxRefLines distinct lines
}

// Todo is a marker comment.
type Todo struct {
	Line int
	Text string
}

const maxRefLines = 40

var identTypes = map[string]bool{
	"identifier": true, "field_identifier": true, "type_identifier": true, "namespace_identifier": true,
	"package_identifier": true, "property_identifier": true, "shorthand_field_identifier": true,
	"statement_identifier": true,
}

var identTok = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)

var todoRe = regexp.MustCompile(`(?m)^[\s/*#!-]*(TODO|FIXME|HACK|XXX|BUG|OPTIMIZE|DEPRECATED)\b`)

// collectRefs walks the whole tree once, gathering identifiers and marker
// comments.
func (w *walker) collectRefs(root *sitter.Node) (map[string]*Ref, []Todo) {
	refs := map[string]*Ref{}
	var todos []Todo
	var visit func(n *sitter.Node)
	visit = func(n *sitter.Node) {
		t := n.Type()
		if identTypes[t] {
			name := w.text(n)
			r := refs[name]
			if r == nil {
				r = &Ref{}
				refs[name] = r
			}
			r.Count++
			ln := int(n.StartPoint().Row) + 1
			if len(r.Lines) < maxRefLines && (len(r.Lines) == 0 || r.Lines[len(r.Lines)-1] != ln) {
				r.Lines = append(r.Lines, ln)
			}
			return
		}
		if t == "preproc_arg" || t == "token_tree" && n.NamedChildCount() == 0 {
			// macro bodies are unparsed text: count identifier tokens in them
			ln := int(n.StartPoint().Row) + 1
			for _, m := range identTok.FindAllStringIndex(w.text(n), -1) {
				txt := w.text(n)
				name := txt[m[0]:m[1]]
				r := refs[name]
				if r == nil {
					r = &Ref{}
					refs[name] = r
				}
				r.Count++
				l := ln + strings.Count(txt[:m[0]], "\n")
				if len(r.Lines) < maxRefLines && (len(r.Lines) == 0 || r.Lines[len(r.Lines)-1] != l) {
					r.Lines = append(r.Lines, l)
				}
			}
			return
		}
		if t == "comment" || t == "line_comment" || t == "block_comment" {
			txt := w.text(n)
			if loc := todoRe.FindStringSubmatchIndex(txt); loc != nil {
				line := int(n.StartPoint().Row) + 1 + strings.Count(txt[:loc[2]], "\n")
				rest := txt[loc[2]:]
				if i := strings.IndexByte(rest, '\n'); i >= 0 {
					rest = rest[:i]
				}
				rest = strings.TrimSpace(strings.TrimSuffix(strings.TrimSpace(rest), "*/"))
				if len(rest) > 200 {
					rest = model.Truncate(rest, 200)
				}
				todos = append(todos, Todo{Line: line, Text: rest})
			}
			return
		}
		// macro invocations in C (preprocessor args) and Rust token trees
		// contain identifiers as plain tokens; tree-sitter still exposes
		// them as identifier nodes in most cases.
		for i := 0; i < int(n.ChildCount()); i++ {
			visit(n.Child(i))
		}
	}
	visit(root)
	return refs, todos
}

// bodyHash hashes a body with whitespace collapsed, for change and duplicate
// detection. Trivial bodies get a TrivialHash prefix.
func (w *walker) bodyHash(body *sitter.Node) string {
	if body == nil {
		return ""
	}
	t := collapse(w.text(body))
	sum := sha256.Sum256([]byte(t))
	h := hex.EncodeToString(sum[:8])
	if len(t) < 60 {
		return TrivialHash + h
	}
	return h
}

// TrivialHash marks the hash of a body too short to be an interesting duplicate.
const TrivialHash = "~"

// Parser wraps a tree-sitter parser. It is not safe for concurrent use;
// create one per goroutine.
type Parser struct {
	p *sitter.Parser
}

// New creates a parser.
func New() *Parser { return &Parser{p: sitter.NewParser()} }

// Close releases parser resources.
func (p *Parser) Close() { p.p.Close() }

// Parse parses a file. relPath must be repo-relative and slash separated.
func (p *Parser) Parse(ctx context.Context, lang Lang, relPath string, src []byte) (*Result, error) {
	tl := language(lang)
	if tl == nil {
		return nil, fmt.Errorf("unsupported language %q", lang)
	}
	p.p.SetLanguage(tl)
	tree, macros, hidden, err := p.parseTree(ctx, lang, src)
	if err != nil {
		return nil, err
	}
	defer tree.Close()
	w, file := newWalk(lang, relPath, src, tree.RootNode(), "")
	refs, todos := w.collectRefs(tree.RootNode())
	addRef := func(start, end int) {
		name, ln := string(src[start:end]), 1+bytes.Count(src[:start], []byte("\n"))
		r := refs[name]
		if r == nil {
			r = &Ref{}
			refs[name] = r
		}
		r.Count++
		if !slices.Contains(r.Lines, ln) && len(r.Lines) < maxRefLines {
			r.Lines = append(r.Lines, ln)
			slices.Sort(r.Lines)
		}
	}
	for _, m := range macros {
		for _, t := range identTok.FindAllIndex(src[m[0]:m[1]], -1) {
			addRef(m[0]+t[0], m[0]+t[1])
		}
	}
	hiddenWords(src, hidden, func(h hiddenWord) {
		if h.seg == segCode {
			addRef(h.start, h.end)
		}
	})
	return &Result{File: file, Symbols: w.out, Refs: refs, Todos: todos, Sites: w.sites}, nil
}

// newWalk extracts the symbols and call sites of a parsed file. With scan
// set it also records the receiver types of all members with that name.
func newWalk(lang Lang, relPath string, src []byte, root *sitter.Node, scan string) (*walker, *model.Node) {
	sum := sha256.Sum256(src)
	file := &model.Node{
		ID:        FileID(relPath),
		ParentID:  DirID(path.Dir(relPath)),
		Kind:      model.KindFile,
		Name:      path.Base(relPath),
		QualName:  relPath,
		Lang:      string(lang),
		Path:      relPath,
		StartLine: 1,
		EndLine:   int(root.EndPoint().Row) + 1,
		Hash:      hex.EncodeToString(sum[:]),
	}
	w := &walker{src: src, lang: lang, file: file, ids: map[string]int{}, pkgs: map[string]bool{}, scan: scan, members: map[int]string{}}
	switch lang {
	case LangPython:
		w.sep = "."
		w.python(root, scope{parentID: file.ID})
	case LangC, LangCPP:
		w.sep = "::"
		w.clike(root, scope{parentID: file.ID})
	case LangRust:
		w.sep = "::"
		w.rust(root, scope{parentID: file.ID})
	case LangGo:
		w.sep = "."
		w.golang(root, scope{parentID: file.ID})
	}
	file.Imports = dedupe(file.Imports)
	return w, file
}

// FileID returns the node id of a file.
func FileID(relPath string) string { return "file:" + relPath }

// DirID returns the node id of a directory ("." is the repo root dir).
func DirID(relDir string) string {
	if relDir == "" || relDir == "." {
		return RepoID
	}
	return "dir:" + relDir
}

// RepoID is the id of the repository root node.
const RepoID = "repo:."

// scope is the lexical context while walking.
type scope struct {
	parentID string
	qual     []string   // qualified name parts
	kind     model.Kind // kind of the enclosing symbol ("" at file level)
	typeName string     // enclosing class / impl type name, for methods
}

func (s scope) child(parentID, name string, kind model.Kind) scope {
	q := append(append([]string(nil), s.qual...), name)
	tn := s.typeName
	if kind.IsType() || kind == model.KindImpl {
		tn = name
	}
	return scope{parentID: parentID, qual: q, kind: kind, typeName: tn}
}

func (s scope) inType() bool {
	switch s.kind {
	case model.KindClass, model.KindStruct, model.KindUnion, model.KindTrait, model.KindImpl:
		return true
	}
	return false
}

type walker struct {
	src  []byte
	lang Lang
	file *model.Node
	sep  string
	out  []*model.Node
	ids  map[string]int
	// pkgs are names bound by imports (Go package names, Python modules and
	// imported names). Calls through them are recorded qualified, e.g.
	// "fmt.Sprintf", so they are not confused with same-named repo symbols.
	pkgs map[string]bool
	// selfType is the enclosing type while extracting calls (Rust Self::x).
	selfType string
	// externC is set inside extern "C" { ... } blocks.
	externC bool
	// broken is set inside code that could not be parsed.
	broken bool
	sites  []CallSite
	// scopes holds the types of the variables that a Go statement in goScopes
	// declares, by its start.
	scopes map[uint32]typeEnv
	// scan is a member name whose receiver types go to members, by the byte
	// offset of the name.
	scan    string
	members map[int]string
}

// qualify joins a qualifier and a name with the language separator.
func (w *walker) qualify(qual, name string) string {
	if qual == "" || name == "" {
		return name
	}
	return qual + w.sep + name
}

// SplitCall splits a recorded call "qual.name" / "qual::name" into its
// qualifier and short name.
func SplitCall(c string) (qual, name string) {
	depth := 0
	for i := len(c) - 1; i >= 0; i-- {
		switch c[i] {
		case ')':
			depth++
		case '(':
			depth--
		case '.':
			if depth == 0 {
				return c[:i], c[i+1:]
			}
		case ':':
			if depth == 0 && i > 0 && c[i-1] == ':' {
				return c[:i-1], c[i+1:]
			}
		}
	}
	return "", c
}

func (w *walker) text(n *sitter.Node) string {
	if n == nil {
		return ""
	}
	return n.Content(w.src)
}

// emit creates a symbol node. outer is the outermost syntax node of the
// definition (including decorators/templates) used for location and docs.
func (w *walker) emit(sc scope, kind model.Kind, name string, outer *sitter.Node) *model.Node {
	qualParts := append(append([]string(nil), sc.qual...), name)
	qual := strings.Join(qualParts, w.sep)
	id := w.file.Path + "#" + qual
	if c := w.ids[id]; c > 0 {
		w.ids[id] = c + 1
		id = fmt.Sprintf("%s~%d", id, c+1)
	} else {
		w.ids[id] = 1
	}
	body := w.text(outer)
	if len(body) > maxBody {
		body = body[:maxBody]
	}
	n := &model.Node{
		ID:        id,
		ParentID:  sc.parentID,
		Kind:      kind,
		Name:      name,
		QualName:  qual,
		Lang:      string(w.lang),
		Path:      w.file.Path,
		StartLine: int(outer.StartPoint().Row) + 1,
		EndLine:   endLine(outer),
		Body:      body,
	}
	w.out = append(w.out, n)
	return n
}

// signature returns the source text from the start of n up to the start of
// body (or the whole node if body is nil), whitespace-collapsed.
func (w *walker) signature(n, body *sitter.Node) string {
	end := n.EndByte()
	if body != nil {
		end = body.StartByte()
	}
	s := collapse(w.withoutComments(n, end))
	s = strings.TrimRight(s, " {:;=")
	if len(s) > 400 {
		s = model.Truncate(s, 400)
	}
	return s
}

// withoutComments returns the source of n up to end. Comments between
// parameters would be taken for a part of them.
func (w *walker) withoutComments(n *sitter.Node, end uint32) string {
	var b strings.Builder
	pos := n.StartByte()
	var visit func(*sitter.Node)
	visit = func(x *sitter.Node) {
		for i := 0; i < int(x.ChildCount()); i++ {
			c := x.Child(i)
			if c.StartByte() >= end {
				return
			}
			switch c.Type() {
			case "comment", "line_comment", "block_comment":
				b.Write(w.src[pos:c.StartByte()])
				b.WriteByte(' ')
				pos = min(c.EndByte(), end)
			default:
				visit(c)
			}
		}
	}
	visit(n)
	b.Write(w.src[pos:end])
	return b.String()
}

// leadingComments collects comments directly above n (no blank-line gap).
// skip lists sibling node types that may sit between the comment and n
// (e.g. Rust attributes).
func (w *walker) leadingComments(n *sitter.Node, skip ...string) string {
	var parts []string
	cur := n
	expect := int(n.StartPoint().Row)
	for {
		prev := cur.PrevSibling()
		if prev == nil {
			break
		}
		t := prev.Type()
		if slices.Contains(skip, t) {
			cur = prev
			expect = int(prev.StartPoint().Row)
			continue
		}
		if t != "comment" && t != "line_comment" && t != "block_comment" {
			break
		}
		if expect-int(prev.EndPoint().Row) > 1 {
			break
		}
		txt := w.text(prev)
		if w.lang == LangRust && strings.HasPrefix(txt, "//!") {
			break // inner doc belongs to the enclosing item
		}
		parts = append([]string{txt}, parts...)
		cur = prev
		expect = int(prev.StartPoint().Row)
	}
	return cleanComment(strings.Join(parts, "\n"))
}

// trailingComment returns a comment on the same line right after n.
func (w *walker) trailingComment(n *sitter.Node) string {
	next := n.NextSibling()
	if next != nil && next.Type() == "comment" && next.StartPoint().Row == n.EndPoint().Row {
		return cleanComment(w.text(next))
	}
	return ""
}

// callTargets walks n and returns the names of called functions. fn maps a
// call node to the callee name ("" to ignore).

var branchTypes = map[string]bool{
	// shared
	"if_statement": true, "for_statement": true, "while_statement": true, "conditional_expression": true,
	// python
	"elif_clause": true, "except_clause": true, "for_in_clause": true, "case_clause": true,
	// c / c++
	"do_statement": true, "case_statement": true, "catch_clause": true, "for_range_loop": true,
	// rust
	"if_expression": true, "for_expression": true, "while_expression": true, "loop_expression": true,
	"match_arm": true, "try_expression": true, "if_let_expression": true, "while_let_expression": true,
}

// complexity approximates cyclomatic complexity of a body.
func (w *walker) complexity(n *sitter.Node) int {
	if n == nil {
		return 0
	}
	c := 1
	var visit func(*sitter.Node)
	visit = func(x *sitter.Node) {
		t := x.Type()
		if branchTypes[t] {
			c++
		} else if t == "binary_expression" || t == "boolean_operator" {
			if op := x.ChildByFieldName("operator"); op != nil {
				switch w.text(op) {
				case "&&", "||", "and", "or":
					c++
				}
			}
		}
		for i := 0; i < int(x.NamedChildCount()); i++ {
			visit(x.NamedChild(i))
		}
	}
	visit(n)
	return c
}

// ---- small helpers ----

func collapse(s string) string { return strings.Join(strings.Fields(s), " ") }

func dedupe(l []string) []string {
	seen := map[string]bool{}
	out := l[:0]
	for _, s := range l {
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out
}

// cleanComment strips comment markers and returns the text, capped.
func cleanComment(s string) string {
	if s == "" {
		return ""
	}
	var lines []string
	for _, l := range strings.Split(s, "\n") {
		l = strings.TrimSpace(l)
		for _, p := range []string{"///", "//!", "//", "/**", "/*!", "/*", "*/", "#"} {
			if strings.HasPrefix(l, p) {
				l = l[len(p):]
				break
			}
		}
		l = strings.TrimSuffix(l, "*/")
		l = strings.TrimPrefix(strings.TrimSpace(l), "* ")
		if l == "*" {
			l = ""
		}
		l = strings.TrimSpace(l)
		if l != "" {
			lines = append(lines, l)
		}
	}
	out := strings.Join(lines, "\n")
	if len(out) > 1200 {
		out = model.Truncate(out, 1200)
	}
	return out
}

// stripGenerics turns "Vec<T>" into "Vec" and "a::b::C" into "C".
func stripGenerics(s string) string {
	if i := strings.IndexAny(s, "<("); i >= 0 {
		s = s[:i]
	}
	s = strings.TrimSpace(s)
	if i := strings.LastIndex(s, "::"); i >= 0 {
		s = s[i+2:]
	}
	if i := strings.LastIndex(s, "."); i >= 0 {
		s = s[i+1:]
	}
	s = strings.TrimLeft(s, "&*")
	return strings.TrimSpace(s)
}

// endLine returns the 1-based last line of n, ignoring a trailing newline
// that some grammars (preprocessor directives) include in the node.
func endLine(n *sitter.Node) int {
	end := int(n.EndPoint().Row)
	if n.EndPoint().Column == 0 && end > int(n.StartPoint().Row) {
		end--
	}
	return end + 1
}
