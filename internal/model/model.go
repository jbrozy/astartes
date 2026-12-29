// Package model defines the node tree that ASTartes builds for a codebase.
//
// The tree mirrors the structure an agent needs to understand code:
// repo -> directory -> file -> namespace/class/... -> function/method.
// Every node carries a short summary so an agent can drill down level by
// level instead of reading whole files.
package model

import "strings"

// Kind is the kind of a node in the code tree.
type Kind string

const (
	KindRepo        Kind = "repo"
	KindDir         Kind = "dir"
	KindFile        Kind = "file"
	KindNamespace   Kind = "namespace" // C++ namespace, Rust mod
	KindClass       Kind = "class"
	KindStruct      Kind = "struct"
	KindUnion       Kind = "union"
	KindEnum        Kind = "enum"
	KindTrait       Kind = "trait"
	KindImpl        Kind = "impl" // Rust impl block
	KindFunction    Kind = "function"
	KindMethod      Kind = "method"
	KindDeclaration Kind = "declaration" // function prototype without body (C/C++ headers)
	KindMacro       Kind = "macro"
	KindTypedef     Kind = "typedef"
)

// IsSymbol reports whether the kind is a code symbol (not repo/dir/file).
func (k Kind) IsSymbol() bool {
	return k != KindRepo && k != KindDir && k != KindFile
}

// IsCallable reports whether nodes of this kind can contain calls.
func (k Kind) IsCallable() bool {
	return k == KindFunction || k == KindMethod
}

// IsType reports whether the kind declares a type.
func (k Kind) IsType() bool {
	switch k {
	case KindClass, KindStruct, KindUnion, KindEnum, KindTrait, KindTypedef:
		return true
	}
	return false
}

// Node is one element of the code tree.
type Node struct {
	ID        string   `json:"id"`
	ParentID  string   `json:"parent_id,omitempty"`
	Kind      Kind     `json:"kind"`
	Name      string   `json:"name"`
	QualName  string   `json:"qual_name"` // scope chain, e.g. ns::Class::method or pkg.mod.Class.method
	Lang      string   `json:"lang,omitempty"`
	Path      string   `json:"path"` // repo-relative, slash separated
	StartLine int      `json:"start_line,omitempty"`
	EndLine   int      `json:"end_line,omitempty"`
	Signature string   `json:"signature,omitempty"`
	Doc       string   `json:"doc,omitempty"`
	Summary   string   `json:"summary,omitempty"`
	Modifiers []string `json:"modifiers,omitempty"` // static, virtual, async, pub, unsafe, const, abstract ...
	Attrs     []string `json:"attrs,omitempty"`     // decorators / attributes, e.g. @property, #[derive(Debug)]
	Bases     []string `json:"bases,omitempty"`     // base classes / implemented traits
	Calls     []string `json:"calls,omitempty"`     // names of called functions (unresolved)
	Imports   []string `json:"imports,omitempty"`   // for files: includes / imports / uses
	Patterns  []string `json:"patterns,omitempty"`  // detected design / idiom patterns
	Complex   int      `json:"complexity,omitempty"`
	Hash      string   `json:"hash,omitempty"`

	// Body is the raw text of the node. It is used during indexing for
	// pattern detection and is not persisted.
	Body string `json:"-"`
}

// Lines returns the line count of the node.
func (n *Node) Lines() int {
	if n.EndLine < n.StartLine {
		return 0
	}
	return n.EndLine - n.StartLine + 1
}

// EmbeddingText is the text the embedder sees for this node. It favours
// natural language (summary, doc) and identifiers over raw code because
// agents query in natural language.
func (n *Node) EmbeddingText() string {
	var b strings.Builder
	b.WriteString(string(n.Kind))
	b.WriteByte(' ')
	b.WriteString(n.QualName)
	b.WriteByte(' ')
	b.WriteString(n.Path)
	b.WriteByte(' ')
	b.WriteString(n.Signature)
	b.WriteByte(' ')
	b.WriteString(n.Doc)
	b.WriteByte(' ')
	b.WriteString(n.Summary)
	for _, l := range [][]string{n.Attrs, n.Bases, n.Calls, n.Imports, n.Patterns} {
		for _, s := range l {
			b.WriteByte(' ')
			b.WriteString(s)
		}
	}
	return b.String()
}

// Dedupe returns l without repeated strings, in the order of first occurrence.
func Dedupe(l []string) []string {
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
