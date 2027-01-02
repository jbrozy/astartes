package query

import (
	"fmt"
	"strings"

	"github.com/astartes/astartes/internal/indexer"
	"github.com/astartes/astartes/internal/model"
)

// Call is what Next needs to know about a tool call.
type Call struct {
	Tool string
	What string // view of explore, check of analyze
	Undo bool
}

// advice is what a session remembers to suggest a next step.
type advice struct {
	floor    uint64 // changes up to here need no verify
	warned   bool   // a verify was suggested ...
	warnedAt uint64 // ... for the changes after this one
	last     string // kind of the last call, and how often in a row
	row      int
	given    map[string]bool // tips already given
}

const inARow = 3 // calls of one kind before a better one is suggested

// maxPending bounds the changes looked at per call. After a branch switch
// there can be thousands.
const maxPending = 200

// Next returns a line with the step that makes sense after a call, or "". It
// costs tokens in the client's context, so there is at most one line per
// answer, each tip is given once per session, and verify is suggested once
// until it is run.
func (e *Engine) Next(sess *Session, c Call) string {
	if sess == nil {
		return ""
	}
	_, seq := e.ix.Changes(^uint64(0))
	sess.mu.Lock()
	a := &sess.advice
	if c.Tool == "verify" || c.Undo {
		a.floor = max(a.floor, seq)
	}
	tip := a.tip(c)
	floor := max(a.floor, sess.verifySeq, e.ix.StartSeq())
	warn := c.Tool != "verify" && c.Tool != "refactor" && seq > floor && !(a.warned && a.warnedAt == floor)
	sess.mu.Unlock()

	if warn {
		if p := e.pending(floor); p != "" {
			sess.mu.Lock()
			a.warned, a.warnedAt = true, floor
			sess.mu.Unlock()
			return "next: " + p + "; run verify once your edits are done\n"
		}
	}
	if tip == "" {
		return ""
	}
	sess.mu.Lock()
	defer sess.mu.Unlock()
	if a.given[tip] {
		return ""
	}
	if a.given == nil {
		a.given = map[string]bool{}
	}
	a.given[tip] = true
	return "next: " + tip + "\n"
}

// tip notes the call and returns what would serve better than more of it.
func (a *advice) tip(c Call) string {
	kind := c.Tool
	if c.What != "" {
		kind += " " + c.What
	}
	if kind != a.last {
		a.last, a.row = kind, 0
	}
	a.row++
	switch {
	case kind == "analyze unused":
		return "check references(id) before you delete one, since names used only at runtime are not seen; verify afterwards"
	case kind == "explore source" && a.row >= inARow:
		return "explore(symbol) without view gives the body, callees and call sites in one answer; max_tokens sets how much"
	case kind == "search" && a.row >= inARow:
		return "instead of rephrasing: references(name) if you know the identifier, explore(dir) for the structure, grep for string literals"
	}
	return ""
}

// pending describes the changes after seq that can break code elsewhere:
// changed parameters of something that is called, and removed symbols whose
// name is still in use. It is "" if there are none.
func (e *Engine) pending(after uint64) string {
	cs, _ := e.ix.Changes(after)
	existed := map[string]bool{}
	for _, c := range cs {
		if _, ok := existed[c.ID]; !ok {
			existed[c.ID] = c.Kind != indexer.Added
		}
	}
	cs = collapseChanges(cs)
	var found []string
	for _, c := range cs[:min(len(cs), maxPending)] {
		name := strings.TrimSuffix(c.Name, "!")
		switch {
		case c.Kind == indexer.SigChanged && (c.NodeKind.IsCallable() || c.NodeKind == model.KindDeclaration || c.NodeKind == model.KindMacro):
			if ss, _ := e.st.SitesCalling(name); len(ss) > 0 {
				found = append(found, "the signature of "+c.QualName+" changed")
			}
		case c.Kind == indexer.Removed && existed[c.ID]:
			if rs, _ := e.st.References(name); len(rs) > 0 && len(e.symbolsNamed([]string{c.Name})) == 0 {
				found = append(found, c.QualName+" is gone but its name is still used")
			}
		}
	}
	switch len(found) {
	case 0:
		return ""
	case 1:
		return found[0]
	}
	return fmt.Sprintf("%s (+%d more such changes)", found[0], len(found)-1)
}
