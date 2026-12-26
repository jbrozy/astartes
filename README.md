# ASTartes

An MCP server that lets language models understand a codebase with as few tokens as possible.

Instead of grepping and reading whole files, the model asks questions that start broad and get more specific: repo → directory → file → type → function. Each answer is compact text with exact locations. Everything that can be answered statically (call graphs, references, dead code, impact of a change, patterns, cycles…) is computed by the server, so the model spends no tokens working it out.

- **Languages:** C, C++, Rust, Python (plus Go, so the project can index itself)
- **Fully local:** tree-sitter parsing, pure-Go SQLite, in-process embeddings. No external services, no model downloads, no network.
- **Real-time:** a file watcher re-indexes only the files whose content changed (debounced, ~10–20 ms per update)
- **Fast:** ~175 files in 0.6 s on a laptop; queries take milliseconds

## Quick start

```sh
go build -o bin/astartes ./cmd/astartes   # needs cgo (tree-sitter)

# Claude Code: register for a project (or use the included .mcp.json)
claude mcp add astartes -- /path/to/bin/astartes serve -root .

# or query from the shell (same engine as the MCP tools)
bin/astartes overview
bin/astartes explore internal/query
bin/astartes describe Engine.Describe
bin/astartes analyze summary
```

The index lives in `<root>/.astartes/index.db`. It is a cache that is rebuilt automatically when the parser or schema version changes.

## Tools

Workflow: `overview` → `explore` → `search` / `find_symbol` → `describe` → `read_source` only when the body matters.

| Tool | Answers |
|---|---|
| `overview` | What is this repo? Languages, top-level dirs and files with summaries, entry points, most-called symbols, pattern counts |
| `explore` | What's in this dir, file or type? Dirs list children with summaries. Files give an outline (imports, nested symbols with signatures and lines). Types list their members |
| `search` | Where is X handled? Hybrid BM25 + vector search over names, docs, signatures and calls |
| `find_symbol` | Where is `foo` defined or declared? |
| `describe` | How does this function or type work? Signature, doc, modifiers, patterns, parent, resolved callees, callers, overrides, bases, implementors, members |
| `read_source` | Numbered source of a symbol, or a line range |
| `call_graph` | Transitive callees or callers as a tree |
| `type_hierarchy` | Base classes and traits (up), derived types and implementors (down) |
| `dependencies` | Imports of a file or dir (in-repo vs external), and who imports it |
| `patterns` | Which design patterns and idioms are used? (singleton, factory, builder, observer, visitor, interface, RAII, error-result, concurrency, unsafe, …) |
| `references` | Every occurrence of an identifier in code, with file, line and enclosing symbol. Replaces grep |
| `impact` | What breaks if I change X? Callers by level, affected files, tests reaching it, overriders, importing files |
| `analyze` | Static checks (below) |
| `index_status` | Stats; force a re-sync |

Targets accept the ids the tools print (`src/a.py#Cls.method`, `file:src/a.py`, `dir:src`), plain paths, `path:line` (the innermost symbol at that line) or symbol names.

### Static checks (`analyze check=…`)

| Check | Finds |
|---|---|
| `summary` | Counts for all checks |
| `unused` | Functions, methods, macros and types never referenced. Scope-aware (Go unexported, C `static`, Python `_private`), and skips entry points, tests, overrides, trait impls, framework decorators and `extern "C"` |
| `hotspots` | Highest complexity, longest functions, fan-in/fan-out, largest types |
| `cycles` | Import/include cycles (Tarjan SCC). Go is checked at package level |
| `duplicates` | Functions with identical bodies |
| `decl-mismatch` | C/C++ declarations whose parameters differ from the definition, and declarations that are never defined |
| `undocumented` | Public API without doc comments (a doc on a header declaration counts for the definition) |
| `untested` | Public functions not reached from any test within 4 call levels |
| `todos` | TODO / FIXME / HACK / XXX / BUG markers |

## How it works

```
cmd/astartes        CLI + `serve` (MCP over stdio)
internal/parser     tree-sitter walkers per language → nodes, calls, refs, TODOs
internal/patterns   heuristic pattern/idiom detection per file
internal/indexer    incremental sync (mtime/size → sha256), parallel parsing,
                    summaries, dir/repo tree, fsnotify watcher
internal/embed      local feature-hashing embedder (identifier splitting,
                    stemming, code synonyms, char trigrams), Embedder interface
internal/store      SQLite (nodes, calls, bases, imports, refs, patterns, FTS5)
                    + in-memory vector index
internal/query      all lookups and analyses, rendered as compact text
internal/mcpserver  MCP tool definitions
```

**The tree.** Every node (repo, dir, file, namespace, class/struct/trait/enum, impl, function/method, declaration, macro, typedef) stores its scope chain, location, signature, doc and a short summary. Each one also carries modifiers, attributes, bases, calls, imports, detected patterns, complexity and a body hash. Summaries come from doc comments and AST structure, so generating them costs no LLM tokens.

**Call resolution.** Calls are recorded with their qualifier when one exists (`fmt.Sprintf`, `HashMap::new`, `Self::helper`, `std::move`, `module.func`). A qualified call only resolves to a symbol whose type, namespace, package or module matches. Unqualified receiver calls (`obj.method()`) fall back to matching by name, ranked by same file, then same directory, then same language.

**Search.** Results from FTS5/BM25 and cosine similarity are combined with reciprocal-rank fusion. The default embedder is deterministic and needs no model files. Implement `embed.Embedder` to plug in a neural model; the index re-embeds automatically when the embedder name changes.

## Limitations

- Call graphs, `unused` and `impact` are static and partly name-based. They don't do type inference, so dynamic dispatch through a variable of unknown type (`x.method()`) can match same-named methods. Reflection, callbacks registered at runtime and macro-generated code are only partly visible (identifiers inside macro bodies *are* counted as references).
- `unused` for libraries reports the public API under `public`. Treat `private` hits as high confidence.
- The embedder is lexical and semantic-ish (synonyms, n-grams), not neural.
- `.gitignore` support is a simple subset (no negation).
