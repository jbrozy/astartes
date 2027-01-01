package query

import (
	"context"
	"fmt"
	"os/exec"
	"path/filepath"
	"slices"
	"sort"
	"strings"

	"github.com/astartes/astartes/internal/indexer"
	"github.com/astartes/astartes/internal/model"
	"github.com/astartes/astartes/internal/parser"
	"github.com/astartes/astartes/internal/store"
)

// Verify checks recent changes statically, so an agent learns about broken
// call sites, dangling references or new cycles without compiling or
// re-reading code.
//
// Without since, it covers the changes the index saw since the previous
// verify in this session (or since the server started). With since set to
// a git ref (e.g. "HEAD", "main"), it diffs the working tree against that
// ref by parsing the old file versions.
func (e *Engine) Verify(ctx context.Context, sess *Session, since string) string {
	var changes []indexer.Change
	var files []string
	if since != "" {
		var err error
		changes, files, err = e.gitChanges(ctx, since)
		if err != nil {
			return "error: " + err.Error()
		}
	} else {
		var after uint64
		if sess != nil {
			sess.mu.Lock()
			after = sess.verifySeq
			sess.mu.Unlock()
		}
		var seq uint64
		changes, seq = e.ix.Changes(after)
		if sess != nil {
			defer func() {
				if ctx.Err() != nil {
					return // cancelled: the next verify covers these changes again
				}
				sess.mu.Lock()
				sess.verifySeq = max(sess.verifySeq, seq)
				sess.mu.Unlock()
			}()
		}
		seen := map[string]bool{}
		for _, c := range changes {
			if !seen[c.Path] {
				seen[c.Path] = true
				files = append(files, c.Path)
			}
		}
	}
	if len(changes) == 0 && len(files) == 0 {
		return "verify: no changes detected since the last verify\n"
	}
	changes = collapseChanges(changes)
	sort.Strings(files)
	var b strings.Builder
	count := map[indexer.ChangeKind]int{}
	for _, c := range changes {
		count[c.Kind]++
	}
	fmt.Fprintf(&b, "verify: %d files (%s); symbols +%d -%d ~sig %d ~body %d\n", len(files), capStr(files, 10),
		count[indexer.Added], count[indexer.Removed], count[indexer.SigChanged], count[indexer.BodyChanged])

	var problems, possible, info []string
	changedFiles := map[string]bool{}
	for _, f := range files {
		changedFiles[f] = true
	}

	if p := e.partlyParsed(changedFiles); len(p) > 0 {
		info = append(info, "  only partly parsed, problems there may be missed: "+capStr(p, 10))
	}

	// 1. dangling references to removed symbols
	defined := map[string]bool{}
	for _, c := range changes {
		if c.Kind != indexer.Removed {
			continue
		}
		key := c.Lang + "\x00" + strings.TrimSuffix(c.Name, "!")
		if defined[key] {
			continue
		}
		// still defined elsewhere (moved / overload)?
		if others := e.symbolsNamed([]string{c.Name}); len(others) > 0 {
			same := false
			for _, o := range others {
				if o.Lang == c.Lang {
					same = true
				}
			}
			if same {
				info = append(info, fmt.Sprintf("  moved/kept elsewhere: %s (removed from %s)", c.QualName, c.Path))
				continue
			}
		}
		defined[key] = true
		sites, _ := e.st.References(strings.TrimSuffix(c.Name, "!"))
		var refs []string
		for _, s := range sites {
			f, _ := e.st.Get(parser.FileID(s.Path))
			if f == nil || f.Lang != c.Lang {
				continue
			}
			for _, ln := range s.Lines {
				refs = append(refs, fmt.Sprintf("%s:%d", s.Path, ln))
			}
		}
		if len(refs) > 0 {
			problems = append(problems, fmt.Sprintf("  removed %s %s is still referenced at %s", c.NodeKind, c.QualName, capStr(refs, 10)))
		}
	}

	// 2. argument counts: call sites in changed symbols + calls to changed
	// signatures. Untouched code in the same file is not the edit's fault.
	changedIDs := map[string]bool{}
	for _, c := range changes {
		changedIDs[c.ID] = true
	}
	q := e.lookup(ctx)
	var sites []store.Site
	for _, f := range files {
		ss, _ := e.st.SitesIn(f)
		for _, s := range ss {
			if s.Path == f && (changedIDs[s.Src] || s.Src == parser.FileID(f)) {
				sites = append(sites, s)
			}
		}
	}
	for _, c := range changes {
		if c.Kind == indexer.SigChanged || c.Kind == indexer.Added {
			ss, _ := e.st.SitesCalling(strings.TrimSuffix(c.Name, "!"))
			for _, s := range ss {
				if !changedIDs[s.Src] {
					sites = append(sites, s)
				}
			}
		}
		if c.Kind == indexer.SigChanged {
			n, _ := e.st.Get(c.ID)
			callers := 0
			if n != nil {
				callers = len(e.callers(q, []*model.Node{n}, 1000))
			}
			info = append(info, fmt.Sprintf("  signature changed: %s `%s` → `%s` (%d callers)", c.ID, trim(c.OldSig, 100), trim(c.NewSig, 100), callers))
		}
	}
	issues, err := e.arityIssues(ctx, sites)
	if err != nil {
		return "error: " + err.Error()
	}
	oldSig := map[string]string{}
	for _, c := range changes {
		if c.Kind == indexer.SigChanged {
			oldSig[c.ID] = c.OldSig
		}
	}
	for _, i := range issues {
		switch {
		case !i.open:
			problems = append(problems, i.text)
		case changedIDs[i.site.Src] || slices.ContainsFunc(i.targets, func(t *model.Node) bool { return fitted(i.site, t, oldSig[t.ID]) }):
			possible = append(possible, i.text)
		}
	}

	// 3. new import cycles touching changed files
	for _, cyc := range e.cycles("") {
		for f := range changedFiles {
			if strings.Contains(cyc, f) {
				problems = append(problems, "  import cycle:"+strings.TrimPrefix(cyc, " "))
				break
			}
		}
	}

	// 4. C/C++ declaration/definition mismatches of new or changed signatures
	for _, m := range e.declMismatch("") {
		if strings.Contains(m, "params differ") {
			for _, c := range changes {
				if (c.Kind == indexer.SigChanged || c.Kind == indexer.Added) && strings.Contains(m, " "+c.ID+" ") {
					problems = append(problems, m)
					break
				}
			}
		}
	}

	// 5. newly added symbols nobody uses yet
	added := map[string]bool{}
	for _, c := range changes {
		if c.Kind == indexer.Added {
			added[c.ID] = true
		}
	}
	if len(added) > 0 {
		for _, u := range e.unused("") {
			for id := range added {
				if strings.Contains(u, " "+id+" ") {
					info = append(info, "  new but unreferenced:"+strings.TrimPrefix(strings.TrimPrefix(strings.TrimPrefix(u, " "), " public"), " private"))
					break
				}
			}
		}
	}

	if len(problems) == 0 && len(possible) == 0 {
		b.WriteString("problems: none\n")
	}
	if len(problems) > 0 {
		fmt.Fprintf(&b, "problems (%d):\n%s\n", len(problems), strings.Join(model.Dedupe(problems), "\n"))
	}
	if possible = model.Dedupe(possible); len(possible) > 0 {
		fmt.Fprintf(&b, "%s (%d), check whether these mean the symbol:\n%s\n", possibleProblems, len(possible), strings.Join(possible[:min(len(possible), 20)], "\n"))
		if len(possible) > 20 {
			fmt.Fprintf(&b, "  (+%d more)\n", len(possible)-20)
		}
	}
	if len(info) > 0 {
		fmt.Fprintf(&b, "info:\n%s\n", strings.Join(model.Dedupe(info), "\n"))
	}
	return b.String()
}

// possibleProblems heads the calls that do not fit, but may mean something
// else because the type of their receiver is not known.
const possibleProblems = "possible problems"

// fitted reports whether an untouched call matched the parameters before
// they changed. If it did not, it most likely calls something else.
func fitted(s store.Site, t *model.Node, oldSig string) bool {
	if oldSig == "" {
		return false
	}
	old := *t
	old.Signature = oldSig
	lo, hi, ok := paramRange(&old, s.Recv || s.Callee != old.Name)
	return !ok || s.NArgs >= lo && (hi < 0 || s.NArgs <= hi)
}

// collapseChanges keeps the latest change per symbol (a symbol edited
// several times appears once).
func collapseChanges(cs []indexer.Change) []indexer.Change {
	last := map[string]int{}
	for i, c := range cs {
		if prev, ok := last[c.ID]; ok {
			// removed then added again = changed
			if cs[prev].Kind == indexer.Removed && c.Kind == indexer.Added {
				c.Kind = indexer.SigChanged
				c.OldSig = cs[prev].OldSig
				if c.OldSig == c.NewSig {
					c.Kind = indexer.BodyChanged
				}
				cs[i] = c
			} else if cs[prev].Kind == indexer.Added && c.Kind != indexer.Removed {
				c.Kind = indexer.Added
				cs[i] = c
			} else if cs[prev].OldSig != "" && c.Kind == indexer.SigChanged {
				c.OldSig = cs[prev].OldSig
				cs[i] = c
			}
		}
		last[c.ID] = i
	}
	var out []indexer.Change
	for i, c := range cs {
		if last[c.ID] == i {
			if c.Kind == indexer.SigChanged && c.OldSig == c.NewSig {
				c.Kind = indexer.BodyChanged
			}
			out = append(out, c)
		}
	}
	return out
}

// gitChanges diffs the working tree against a git ref by parsing the old
// version of every changed source file.
func (e *Engine) gitChanges(ctx context.Context, ref string) ([]indexer.Change, []string, error) {
	root := e.ix.Root()
	if strings.HasPrefix(ref, "-") {
		return nil, nil, fmt.Errorf("invalid ref %q", ref)
	}
	out, err := exec.CommandContext(ctx, "git", "-C", root, "diff", "--name-only", ref, "--").Output()
	if err != nil {
		return nil, nil, fmt.Errorf("git diff against %q failed (is this a git repository?): %v", ref, err)
	}
	untracked, _ := exec.CommandContext(ctx, "git", "-C", root, "ls-files", "--others", "--exclude-standard").Output()
	var files []string
	seen := map[string]bool{}
	for _, l := range strings.Split(string(out)+"\n"+string(untracked), "\n") {
		l = strings.TrimSpace(l)
		if l == "" || seen[l] {
			continue
		}
		if _, ok := parser.DetectLang(l, false); !ok {
			continue
		}
		seen[l] = true
		files = append(files, filepath.ToSlash(l))
	}
	p := parser.New()
	defer p.Close()
	var changes []indexer.Change
	for _, f := range files {
		cur, _ := e.st.FileNodes(f)
		var old []*model.Node
		if src, err := exec.CommandContext(ctx, "git", "-C", root, "show", ref+":"+f).Output(); err == nil {
			lang := parser.Lang(e.langOf(f, cur))
			if res, err := p.Parse(ctx, lang, f, src); err == nil {
				old = res.Symbols
			}
		}
		changes = append(changes, indexer.DiffSymbols(f, old, cur)...)
	}
	return changes, files, nil
}

func (e *Engine) langOf(path string, nodes []*model.Node) string {
	for _, n := range nodes {
		if n.Lang != "" {
			return n.Lang
		}
	}
	l, _ := parser.DetectLang(path, true)
	return string(l)
}
