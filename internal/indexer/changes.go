package indexer

import (
	"sync"

	"github.com/astartes/astartes/internal/model"
)

// ChangeKind classifies a symbol-level change.
type ChangeKind string

const (
	Added       ChangeKind = "added"
	Removed     ChangeKind = "removed"
	SigChanged  ChangeKind = "signature"
	BodyChanged ChangeKind = "body"
)

// Change is one symbol-level change detected while re-indexing.
type Change struct {
	Seq      uint64
	Kind     ChangeKind
	Path     string
	ID       string
	Name     string
	QualName string
	NodeKind model.Kind
	Lang     string
	OldSig   string
	NewSig   string
}

// changeLog is a bounded in-memory log of recent changes.
type changeLog struct {
	mu   sync.Mutex
	seq  uint64
	list []Change
}

const maxChanges = 20000

func (l *changeLog) add(cs []Change) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, c := range cs {
		l.seq++
		c.Seq = l.seq
		l.list = append(l.list, c)
	}
	if over := len(l.list) - maxChanges; over > 0 {
		l.list = append([]Change(nil), l.list[over:]...)
	}
}

// Changes returns the changes after seq and the latest sequence number.
func (ix *Indexer) Changes(after uint64) ([]Change, uint64) {
	l := &ix.changes
	l.mu.Lock()
	defer l.mu.Unlock()
	var out []Change
	for _, c := range l.list {
		if c.Seq > after {
			out = append(out, c)
		}
	}
	return out, l.seq
}

// DiffSymbols compares the symbols of one file before and after a change.
func DiffSymbols(path string, old, cur []*model.Node) []Change {
	idx := func(ns []*model.Node) map[string]*model.Node {
		m := map[string]*model.Node{}
		for _, n := range ns {
			if n.Kind.IsSymbol() {
				m[n.ID] = n
			}
		}
		return m
	}
	om, nm := idx(old), idx(cur)
	var out []Change
	mk := func(k ChangeKind, n *model.Node) Change {
		return Change{Kind: k, Path: path, ID: n.ID, Name: n.Name, QualName: n.QualName, NodeKind: n.Kind, Lang: n.Lang}
	}
	for _, n := range cur {
		if !n.Kind.IsSymbol() {
			continue
		}
		o, ok := om[n.ID]
		switch {
		case !ok:
			c := mk(Added, n)
			c.NewSig = n.Signature
			out = append(out, c)
		case o.Signature != n.Signature:
			c := mk(SigChanged, n)
			c.OldSig, c.NewSig = o.Signature, n.Signature
			out = append(out, c)
		case o.Hash != n.Hash || o.Lines() != n.Lines():
			out = append(out, mk(BodyChanged, n))
		}
	}
	for _, o := range old {
		if !o.Kind.IsSymbol() {
			continue
		}
		if _, ok := nm[o.ID]; !ok {
			c := mk(Removed, o)
			c.OldSig = o.Signature
			out = append(out, c)
		}
	}
	return out
}
