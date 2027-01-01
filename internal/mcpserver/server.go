// Package mcpserver exposes the query engine as MCP tools over stdio.
//
// Tool descriptions are kept short on purpose: they are sent to the model
// in every session, so each word costs tokens.
package mcpserver

import (
	"context"
	"encoding/json"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/astartes/astartes/internal/indexer"
	"github.com/astartes/astartes/internal/query"
)

const instructions = `Index of this codebase (AST + embeddings).
- Who calls or uses X: references(name). It is the whole answer, with enclosing functions and code lines; no grep and no opening the files. If other symbols share the name, pass pkg.X, Type.X or an id: only uses of that one, undecidable places apart.
- Rename X, or change its parameters and all calls: refactor(target). One call instead of one edit per place.
Both are loaded already. On demand via ToolSearch: explore (how X works: body, callees and call sites in one call; structure; callers, impact), search (by meaning or name), verify (after other edits: broken calls, dangling references), analyze (dead code, cycles, ...).
Text search is as good for string literals. Open code you are about to edit with Read, since Edit requires it.
Targets: ids as printed (path#Qual.name), paths, path:line or symbol names.`

// upfront lists the tools Claude Code loads at session start instead of on
// demand. Each costs context in every session, so only the most useful are here.
var upfront = map[string]bool{"references": true, "refactor": true}

// Version of the server.
const Version = "0.3.0"

type server struct {
	maxTokens int
	s         *mcp.Server
	ix        *indexer.Indexer
	eng       *query.Engine
	sess      *query.Session
}

// tool registers a tool whose handler renders text. maxTokens returns the cap
// the caller asked for, 0 for the default.
func tool[In any](sv *server, t *mcp.Tool, maxTokens func(In) int, run func(context.Context, In) string) {
	if upfront[t.Name] {
		t.Meta = mcp.Meta{"anthropic/alwaysLoad": true}
	}
	readOnly := t.Annotations == nil
	if readOnly {
		t.Annotations = &mcp.ToolAnnotations{ReadOnlyHint: true}
	}
	mcp.AddTool(sv.s, t,
		func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
			c, cancel := context.WithTimeout(ctx, 5*time.Minute)
			sv.ix.WaitReady(c)
			cancel()
			out := run(ctx, in)
			if readOnly {
				key, _ := json.Marshal(in)
				out = sv.sess.Dedupe(t.Name+string(key), out)
			}
			max := sv.maxTokens
			if n := maxTokens(in); n > 0 {
				max = n
			}
			out = query.Budget(out, max)
			return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: out}}}, nil, nil
		})
}

// New builds the MCP server.
// defaultMaxTokens caps answers when the caller sets no max_tokens.
func New(ix *indexer.Indexer, eng *query.Engine, defaultMaxTokens int) *mcp.Server {
	if defaultMaxTokens <= 0 {
		defaultMaxTokens = 6000
	}
	sv := &server{
		maxTokens: defaultMaxTokens,
		s:         mcp.NewServer(&mcp.Implementation{Name: "astartes", Version: Version}, &mcp.ServerOptions{Instructions: instructions}),
		ix:        ix,
		eng:       eng,
		sess:      query.NewSession(),
	}

	type refsIn struct {
		Name  string `json:"name" jsonschema:"X = every use of the name; pkg.X, Type.X or an id = only that symbol"`
		Path  string `json:"path,omitempty" jsonschema:"prefix"`
		Limit int    `json:"limit,omitempty" jsonschema:"default 100"`
	}
	tool(sv, &mcp.Tool{Name: "references", Description: "Find all callers/usages of a function, type or variable: every occurrence in code (not comments/strings) with line, enclosing function and code line. One call instead of grep plus reading each file."},
		func(refsIn) int { return 0 },
		func(ctx context.Context, in refsIn) string {
			// a missing caller is worse than the wait: the watcher debounces
			ix.Sync(ctx)
			return eng.References(ctx, in.Name, in.Path, in.Limit)
		})

	type stepIn struct {
		Target    string  `json:"target"`
		Rename    string  `json:"rename,omitempty"`
		Params    *string `json:"params,omitempty"`
		Args      *string `json:"args,omitempty"`
		Uncertain string  `json:"uncertain,omitempty"`
	}
	type refactorIn struct {
		Target    string  `json:"target,omitempty" jsonschema:"symbol name or id"`
		Rename    string  `json:"rename,omitempty" jsonschema:"new name"`
		Params    *string `json:"params,omitempty" jsonschema:"new parameter list; $1 $2 are the current parameters, $* all of them: \"$*, strict bool\""`
		Args      *string `json:"args,omitempty" jsonschema:"new arguments of every call: \"$*, false\", \"$2, $1\""`
		Uncertain string  `json:"uncertain,omitempty" jsonschema:"answer to a refusal: skip | change | what to change (path:line, ...)"`
		DryRun    bool    `json:"dry_run,omitempty" jsonschema:"preview"`

		Steps []stepIn `json:"steps,omitempty" jsonschema:"instead of target: several refactorings in order, all or none; name targets as they are after the steps before"`
		Force bool     `json:"force,omitempty" jsonschema:"write steps although the result has problems"`
		Undo  bool     `json:"undo,omitempty" jsonschema:"only this: take the last refactoring back"`
	}
	tool(sv, &mcp.Tool{Name: "refactor", Annotations: &mcp.ToolAnnotations{Title: "Refactor"},
		Description: "Rename a function, method, type or macro, or change its parameters (add, remove, reorder), in all files at once: definition, declarations, overrides, imports and every call. Use it instead of editing each place. Changes nothing and lists the sites if any is ambiguous."},
		func(refactorIn) int { return 0 },
		func(ctx context.Context, in refactorIn) string {
			ix.Sync(ctx)
			switch single := in.Target != "" || in.Rename != "" || in.Params != nil || in.Args != nil || in.Uncertain != ""; {
			case in.Undo && (single || len(in.Steps) > 0 || in.DryRun || in.Force):
				return "error: undo goes alone\n"
			case in.Undo:
				return eng.Undo(ctx)
			case len(in.Steps) > 0 && single:
				return "error: pass either steps or a target with its change, not both\n"
			case len(in.Steps) > 0:
				var steps []query.Step
				for _, s := range in.Steps {
					steps = append(steps, query.Step{Target: s.Target, RefactorOptions: query.RefactorOptions{Rename: s.Rename, Params: s.Params, Args: s.Args, Uncertain: s.Uncertain}})
				}
				return eng.RefactorSteps(ctx, sv.sess, steps, in.DryRun, in.Force)
			case in.Target == "":
				return "error: pass target, steps or undo\n"
			}
			return eng.Refactor(ctx, sv.sess, in.Target, query.RefactorOptions{Rename: in.Rename, Params: in.Params, Args: in.Args,
				DryRun: in.DryRun, Uncertain: in.Uncertain})
		})

	type exploreIn struct {
		Target    string `json:"target,omitempty" jsonschema:"symbol, file, dir, path:line or a task description; empty = repo overview"`
		View      string `json:"view,omitempty" jsonschema:"outline | source | describe | callers | callees | types | imports | impact"`
		Depth     int    `json:"depth,omitempty" jsonschema:"levels of outline, callers, callees, types, impact"`
		Start     int    `json:"start,omitempty" jsonschema:"first line, for source"`
		End       int    `json:"end,omitempty"`
		MaxTokens int    `json:"max_tokens,omitempty" jsonschema:"default 1500 for symbols, else 6000"`
	}
	tool(sv, &mcp.Tool{Name: "explore", Description: "Understand code without opening files. Symbol: signature, doc, body, callees, call sites and related types in one answer. File or dir: outline with summaries. view shows one aspect only: outline (members), source (numbered lines), describe (signature, doc, relations), callers/callees (transitive), types (bases and implementors), imports, impact (what a change affects, tests included)."},
		func(in exploreIn) int { return in.MaxTokens },
		func(ctx context.Context, in exploreIn) string {
			return eng.Show(ctx, sv.sess, in.Target, query.ShowOptions{View: in.View, Depth: in.Depth, Start: in.Start, End: in.End, Budget: in.MaxTokens})
		})

	type searchIn struct {
		Query     string   `json:"query" jsonschema:"natural language or identifiers"`
		By        string   `json:"by,omitempty" jsonschema:"meaning (default) | name (exact) | substring (of a name)"`
		Kinds     []string `json:"kinds,omitempty" jsonschema:"function method class struct trait enum macro file dir ..."`
		Path      string   `json:"path,omitempty" jsonschema:"prefix"`
		Lang      string   `json:"lang,omitempty" jsonschema:"c cpp rust python go"`
		Limit     int      `json:"limit,omitempty" jsonschema:"default 10"`
		MaxTokens int      `json:"max_tokens,omitempty"`
	}
	tool(sv, &mcp.Tool{Name: "search", Description: "Find symbols, files and dirs by meaning (semantic + keyword search over docs, names, signatures, calls) or definitions by name."},
		func(in searchIn) int { return in.MaxTokens },
		func(ctx context.Context, in searchIn) string {
			o := query.SearchOptions{Kinds: in.Kinds, Path: in.Path, Lang: in.Lang, Limit: in.Limit}
			if in.By == "name" || in.By == "substring" {
				return eng.FindSymbol(in.Query, in.By == "substring", o)
			}
			return eng.Search(in.Query, o)
		})

	type verifyIn struct {
		Since     string `json:"since,omitempty" jsonschema:"git ref to diff against (e.g. HEAD); default: last verify"`
		MaxTokens int    `json:"max_tokens,omitempty"`
	}
	tool(sv, &mcp.Tool{Name: "verify", Description: "After edits: checks changed code for call-site argument-count mismatches, removed symbols still referenced, new import cycles, C/C++ decl/def mismatches; lists signature changes with caller counts."},
		func(in verifyIn) int { return in.MaxTokens },
		func(ctx context.Context, in verifyIn) string {
			// make sure the latest edits are indexed (the watcher debounces)
			ix.Sync(ctx)
			return eng.Verify(ctx, sv.sess, in.Since)
		})

	type analyzeIn struct {
		Check     string `json:"check,omitempty"`
		Pattern   string `json:"pattern,omitempty" jsonschema:"for patterns: list all places of one, e.g. singleton factory observer visitor raii concurrency"`
		Path      string `json:"path,omitempty" jsonschema:"prefix"`
		Limit     int    `json:"limit,omitempty" jsonschema:"default 40"`
		MaxTokens int    `json:"max_tokens,omitempty"`
	}
	tool(sv, &mcp.Tool{Name: "analyze", Description: "Repo-wide static checks. check: summary (counts) | unused (dead code) | hotspots (complexity) | cycles (imports) | duplicates (bodies) | arity (argument-count mismatches) | decl-mismatch (C/C++ decl/def) | undocumented | untested (public API) | todos | patterns (design patterns, idioms) | index (index statistics) | reindex (normally automatic)"},
		func(in analyzeIn) int { return in.MaxTokens },
		func(ctx context.Context, in analyzeIn) string {
			switch in.Check {
			case "patterns":
				return eng.Patterns(in.Pattern, in.Path, in.Limit)
			case "index":
				return eng.Status()
			case "reindex":
				rep, err := ix.Sync(ctx)
				if in.Path != "" {
					rep, err = ix.SyncPaths(ctx, []string{in.Path})
				}
				if err != nil {
					return "error: " + err.Error()
				}
				return rep.String() + "\n" + eng.Status()
			}
			return eng.Analyze(ctx, in.Check, in.Path, in.Limit)
		})
	return sv.s
}
