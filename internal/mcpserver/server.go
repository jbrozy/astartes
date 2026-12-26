// Package mcpserver exposes the query engine as MCP tools over stdio.
//
// Tool descriptions are kept short on purpose: they are sent to the model
// in every session, so each word costs tokens.
package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/astartes/astartes/internal/indexer"
	"github.com/astartes/astartes/internal/query"
)

const instructions = `Index of this codebase (AST tree + local embeddings). It saves steps where text search needs several:
- Who calls or uses X: references(name) lists every site with its enclosing function and code line. That is the whole answer; no grep and no opening the files.
- How X works: context(symbol) gives body, callees and call sites in one call.
- After changing a signature, or removing or renaming a symbol: verify finds broken call sites and dangling references.
Text search is as good for string literals. Open code you are about to edit with Read, since Edit requires it.
More: overview, explore (structure), search (by meaning), find_symbol, describe, read_source, call_graph, impact, analyze (dead code, cycles, ...).
Targets: ids as printed (path#Qual.name, file:path, dir:path), plain paths, path:line or symbol names.
All tools: max_tokens caps the answer (default 6000); identical repeat answers are elided, fresh=true resends them.`

// upfront lists the tools Claude Code loads at session start instead of on
// demand. Each costs context in every session, so only the most useful are here.
var upfront = map[string]bool{"context": true, "references": true}

// Version of the server.
const Version = "0.2.0"

// Common are options every tool accepts.
type Common struct {
	MaxTokens int  `json:"max_tokens,omitempty"`
	Fresh     bool `json:"fresh,omitempty"`
}

type server struct {
	maxTokens int
	s         *mcp.Server
	ix        *indexer.Indexer
	eng       *query.Engine
	sess      *query.Session
}

// tool registers a read-only tool whose handler renders text.
func tool[In any](sv *server, name, desc string, common func(In) Common, run func(context.Context, In) string) {
	t := &mcp.Tool{Name: name, Description: desc, Annotations: &mcp.ToolAnnotations{ReadOnlyHint: true}}
	if upfront[name] {
		t.Meta = mcp.Meta{"anthropic/alwaysLoad": true}
	}
	mcp.AddTool(sv.s, t,
		func(ctx context.Context, _ *mcp.CallToolRequest, in In) (*mcp.CallToolResult, any, error) {
			c, cancel := context.WithTimeout(ctx, 5*time.Minute)
			sv.ix.WaitReady(c)
			cancel()
			out := run(ctx, in)
			opts := common(in)
			if !opts.Fresh {
				key, _ := json.Marshal(in)
				out = sv.sess.Dedupe(name+string(key), out)
			}
			max := opts.MaxTokens
			if max <= 0 {
				max = sv.maxTokens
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

	type contextIn struct {
		Target string `json:"target" jsonschema:"symbol/file/dir or task description"`
		Budget int    `json:"budget,omitempty" jsonschema:"default 1500"`
		Common
	}
	tool(sv, "context", "Working context in one call, within a token budget: signature, doc, body, parent type, resolved callees, call sites with their lines, types in the signature, small helper bodies. Skips bodies already sent this session.",
		func(i contextIn) Common { return i.Common },
		func(ctx context.Context, in contextIn) string { return eng.Context(sv.sess, in.Target, in.Budget) })

	type overviewIn struct{ Common }
	tool(sv, "overview", "Repo summary: languages, top-level dirs/files with summaries, entry points, most-called symbols, pattern counts. Start here.",
		func(i overviewIn) Common { return i.Common },
		func(ctx context.Context, in overviewIn) string { return eng.Overview() })

	type exploreIn struct {
		Target string `json:"target,omitempty" jsonschema:"id, path or symbol; empty = repo root"`
		Depth  int    `json:"depth,omitempty" jsonschema:"levels; default 1 for dirs, 3 for files/types"`
		Common
	}
	tool(sv, "explore", "Drill down: dir → subdirs/files with summaries; file → outline (imports, nested symbols with signatures and lines); type → members.",
		func(i exploreIn) Common { return i.Common },
		func(ctx context.Context, in exploreIn) string { return eng.Explore(in.Target, in.Depth) })

	type searchIn struct {
		Query string   `json:"query" jsonschema:"natural language or identifiers"`
		Kinds []string `json:"kinds,omitempty" jsonschema:"function method class struct trait enum macro file dir ..."`
		Path  string   `json:"path,omitempty" jsonschema:"prefix"`
		Lang  string   `json:"lang,omitempty" jsonschema:"c cpp rust python go"`
		Limit int      `json:"limit,omitempty" jsonschema:"default 10"`
		Common
	}
	tool(sv, "search", "Hybrid semantic + keyword search over symbols, files and dirs (docs, names, signatures, calls).",
		func(i searchIn) Common { return i.Common },
		func(ctx context.Context, in searchIn) string {
			return eng.Search(in.Query, query.SearchOptions{Kinds: in.Kinds, Path: in.Path, Lang: in.Lang, Limit: in.Limit})
		})

	type findIn struct {
		Name  string `json:"name" jsonschema:"plain or qualified"`
		Kind  string `json:"kind,omitempty"`
		Fuzzy bool   `json:"fuzzy,omitempty" jsonschema:"substring match"`
		Limit int    `json:"limit,omitempty"`
		Common
	}
	tool(sv, "find_symbol", "Find definitions/declarations by name.",
		func(i findIn) Common { return i.Common },
		func(ctx context.Context, in findIn) string {
			return eng.FindSymbol(in.Name, in.Kind, in.Fuzzy, in.Limit)
		})

	type describeIn struct {
		Target string `json:"target"`
		Source bool   `json:"source,omitempty" jsonschema:"include source code"`
		Common
	}
	tool(sv, "describe", "One symbol: signature, doc, modifiers, patterns, parent, resolved callees, callers, overrides; for types bases/members/impls.",
		func(i describeIn) Common { return i.Common },
		func(ctx context.Context, in describeIn) string { return eng.Describe(in.Target, in.Source) })

	type sourceIn struct {
		Target   string `json:"target" jsonschema:"symbol/file; file path when start is set"`
		Start    int    `json:"start,omitempty"`
		End      int    `json:"end,omitempty"`
		MaxLines int    `json:"max_lines,omitempty" jsonschema:"default 200"`
		Common
	}
	tool(sv, "read_source", "Numbered source of a symbol or file range. Use only when the body matters.",
		func(i sourceIn) Common { return i.Common },
		func(ctx context.Context, in sourceIn) string {
			return eng.Source(in.Target, in.Start, in.End, in.MaxLines)
		})

	type graphIn struct {
		Target    string `json:"target"`
		Direction string `json:"direction,omitempty" jsonschema:"callees | callers | both (default)"`
		Depth     int    `json:"depth,omitempty" jsonschema:"default 2, max 5"`
		Common
	}
	tool(sv, "call_graph", "Transitive callees/callers of a function as a tree.",
		func(i graphIn) Common { return i.Common },
		func(ctx context.Context, in graphIn) string { return eng.CallGraph(in.Target, in.Direction, in.Depth) })

	type hierIn struct {
		Target string `json:"target" jsonschema:"type name or id"`
		Depth  int    `json:"depth,omitempty"`
		Common
	}
	tool(sv, "type_hierarchy", "Bases/traits (up) and derived types/implementors (down) of a type.",
		func(i hierIn) Common { return i.Common },
		func(ctx context.Context, in hierIn) string { return eng.TypeHierarchy(in.Target, in.Depth) })

	type depIn struct {
		Target string `json:"target"`
		Common
	}
	tool(sv, "dependencies", "Imports of a file/dir (repo files vs external) and the files importing it.",
		func(i depIn) Common { return i.Common },
		func(ctx context.Context, in depIn) string { return eng.Dependencies(in.Target) })

	type patIn struct {
		Pattern string `json:"pattern,omitempty" jsonschema:"e.g. singleton factory builder observer visitor interface raii error-result concurrency test; empty = list all"`
		Path    string `json:"path,omitempty" jsonschema:"prefix"`
		Limit   int    `json:"limit,omitempty"`
		Common
	}
	tool(sv, "patterns", "Detected design patterns/idioms with counts/examples, or all occurrences of one.",
		func(i patIn) Common { return i.Common },
		func(ctx context.Context, in patIn) string { return eng.Patterns(in.Pattern, in.Path, in.Limit) })

	type analyzeIn struct {
		Check string `json:"check,omitempty"`
		Path  string `json:"path,omitempty" jsonschema:"prefix"`
		Limit int    `json:"limit,omitempty" jsonschema:"default 40"`
		Common
	}
	tool(sv, "analyze", "Repo-wide static checks. check: summary (counts) | unused (dead code) | hotspots (complexity) | cycles (imports) | duplicates (bodies) | arity (argument-count mismatches) | decl-mismatch (C/C++ decl/def) | undocumented | untested (public API) | todos",
		func(i analyzeIn) Common { return i.Common },
		func(ctx context.Context, in analyzeIn) string { return eng.Analyze(in.Check, in.Path, in.Limit) })

	type refsIn struct {
		Name  string `json:"name"`
		Path  string `json:"path,omitempty" jsonschema:"prefix"`
		Limit int    `json:"limit,omitempty" jsonschema:"default 100"`
		Common
	}
	tool(sv, "references", "Find all callers/usages of a function, type or variable: every occurrence in code (not comments/strings) with line, enclosing function and code line. One call instead of grep plus reading each file.",
		func(i refsIn) Common { return i.Common },
		func(ctx context.Context, in refsIn) string { return eng.References(in.Name, in.Path, in.Limit) })

	type impactIn struct {
		Target string `json:"target"`
		Depth  int    `json:"depth,omitempty" jsonschema:"caller levels, default 3"`
		Common
	}
	tool(sv, "impact", "Change impact of a symbol: transitive callers by level, affected files, tests reaching it, overriders/implementors, files importing its file.",
		func(i impactIn) Common { return i.Common },
		func(ctx context.Context, in impactIn) string { return eng.Impact(in.Target, in.Depth) })

	type verifyIn struct {
		Since string `json:"since,omitempty" jsonschema:"git ref to diff against (e.g. HEAD); default: last verify"`
		Common
	}
	tool(sv, "verify", "After edits: checks changed code for call-site argument-count mismatches, removed symbols still referenced, new import cycles, C/C++ decl/def mismatches; lists signature changes with caller counts.",
		func(i verifyIn) Common { return i.Common },
		func(ctx context.Context, in verifyIn) string {
			// make sure the latest edits are indexed (the watcher debounces)
			ix.Sync(ctx)
			return eng.Verify(ctx, sv.sess, in.Since)
		})

	type statusIn struct {
		Reindex bool   `json:"reindex,omitempty" jsonschema:"incremental sync now"`
		Paths   string `json:"paths,omitempty" jsonschema:"comma-separated paths to re-index"`
		Common
	}
	tool(sv, "index_status", "Index statistics; can force a re-sync (normally automatic via file watcher).",
		func(i statusIn) Common { return i.Common },
		func(ctx context.Context, in statusIn) string {
			msg := ""
			switch {
			case in.Paths != "":
				var ps []string
				for _, p := range strings.Split(in.Paths, ",") {
					if p = strings.TrimSpace(p); p != "" {
						ps = append(ps, p)
					}
				}
				rep, err := ix.SyncPaths(ctx, ps)
				if err != nil {
					return "error: " + err.Error()
				}
				msg = rep.String() + "\n"
			case in.Reindex:
				rep, err := ix.Sync(ctx)
				if err != nil {
					return "error: " + err.Error()
				}
				msg = rep.String() + "\n"
			}
			return msg + eng.Status()
		})
	return sv.s
}
