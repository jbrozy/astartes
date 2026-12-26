# ASTartes

An MCP server that lets language models understand and change a codebase with as few tokens as possible.

Instead of grepping and reading whole files, the model asks questions that start broad and get more specific: repo → directory → file → type → function. It can also request a complete working context for one target in a single call, with a token budget. Everything that can be decided statically is computed by the server: call graphs with type-aware resolution, references, dead code, change impact, argument-count mismatches, broken references after edits, cycles and patterns. The model spends no tokens on any of it.

- **Languages:** C, C++, Rust, Python (plus Go, so the project can index itself)
- **Fully local:** tree-sitter parsing, pure-Go SQLite, in-process embeddings (feature hashing by default, or a local ONNX transformer model). No network access, unless you opt in to the [Ollama embedder](#ollama-gpu).
- **Real-time:** a file watcher re-indexes only the files whose content changed (debounced, ~10–20 ms per update)
- **Measured:** in an [A/B test with Claude Code](#ab-test-with-claude-code), finding all callers of a function cost **45% less** and took half the turns. Renaming symbols or changing parameters cost **68% less** when bulk edits with `sed` or `perl` are not pre-approved. Fixing small bugs and locating code cost the same as without ASTartes. Call resolution precision is **1.00** vs. 0.83 for name matching (see [Benchmark](#benchmark)).

## Quick start

```sh
go build -o bin/astartes ./cmd/astartes   # needs cgo (tree-sitter)

# Claude Code: register for a project (or use the included .mcp.json)
claude mcp add astartes -- /path/to/bin/astartes serve -root .

# or query from the shell (same engine as the MCP tools)
bin/astartes overview
bin/astartes context Engine.Describe -budget 1500
bin/astartes verify                 # after edits
bin/astartes analyze summary
```

The index lives in `<root>/.astartes/index.db`. It is a cache that is rebuilt automatically when the parser, schema or embedder changes.

## Tools

| Tool | Does |
|---|---|
| `references` | Every occurrence of an identifier in code, with line, enclosing symbol and the code line. The answer to "who calls this" |
| `refactor` | Renames a symbol, or changes its parameters and all calls, in one step ([details](#refactoring)) |
| `explore` | Without a target: repo overview. File or directory: outline with summaries. Symbol (or a task description): everything needed to work on it, packed into a token budget: signature, doc, body, resolved callees, call sites with the calling line, repo types in the signature, small helper bodies. `view` limits it to one aspect (below) |
| `search` | Hybrid search: BM25 plus vector similarity over names, docs, signatures and calls. `by: "name"` or `"substring"` finds definitions by name |
| `verify` | After edits: call sites with a wrong argument count, removed symbols that are still referenced, new import cycles, C/C++ decl/def mismatches, signature changes with caller counts, new unreferenced symbols. Covers changes since the last `verify`, or since a git ref (`since: "HEAD"`) |
| `analyze` | Repo-wide static checks ([below](#static-checks-analyze-check)), design patterns, index statistics, re-sync |

Views of `explore`:

| `view` | Shows |
|---|---|
| `outline` | Children with signatures and lines (members of a type, symbols of a file) |
| `source` | Numbered source of a symbol, or of a line range with `start` and `end` |
| `describe` | Signature, doc, modifiers, patterns, parent, callees, callers, overrides, bases, implementors, members |
| `callers`, `callees` | Transitive call graph |
| `types` | Bases and traits (up), derived types and implementors (down) |
| `imports` | Imports of a file or dir (in-repo vs external), and who imports it |
| `impact` | Callers by level, affected files, tests reaching the symbol, overriders, importing files |

Claude Code loads `references` and `refactor` at session start and the other tools on demand (`anthropic/alwaysLoad`), because every definition costs context in every session.

`explore`, `search`, `verify` and `analyze` accept `max_tokens` (answer cap, default 6000). If a read-only answer is identical to one already sent in this session, a one-line note is sent instead; asking once more sends it again.

Targets accept the ids the tools print (`src/a.py#Cls.method`, `file:src/a.py`, `dir:src`), plain paths, `path:line` or symbol names.

### Refactoring

```sh
astartes refactor Context.requestHeader -rename headerValue
astartes refactor ParseInternalKey -params '$*, bool strict' -args '$*, false'   # add a parameter
astartes refactor uv__cloexec -params '$2, $1' -args '$2, $1'                    # swap two
```

`$1`, `$2` are the current parameters or arguments, `$*` all of them. One call changes the definition, declarations, overrides, imports and every call. Files are parsed again for exact positions, and each occurrence of the name is judged: it means the target, something else, or it is uncertain (for example `x.size()` when the type of `x` is unknown and two types have a `size`).

- **Nothing is changed if anything is uncertain.** The answer lists those places; the next call decides with `uncertain: "skip"`, `"change"` or a list of places. `dry_run` only shows what would change.
- **Refused** are changes that cannot work: names already taken in the same scope, entry points, tests, operators, methods prescribed by a foreign trait or base class, calls that pass `*args` where a position is needed.
- **Afterwards** it lists the changed places, mentions left in comments, strings and docs, and what `verify` finds.
- **Not visible to it** are names that only matter at runtime: reflection, a Python command named after its function, or a foreign Go interface that happens to need the method. It adds a note where it can tell.

### Static checks (`analyze check=…`)

| Check | Finds |
|---|---|
| `summary` | Counts for all checks |
| `unused` | Never-referenced functions, methods, macros and types. Scope- and language-aware; skips entry points, tests, overrides, trait impls, framework decorators and `extern "C"` |
| `arity` | Call sites whose argument count no candidate target accepts. Handles defaults, variadics, `self`, constructors and macros |
| `hotspots` | Complexity, length, fan-in/fan-out, largest types |
| `cycles` | Import/include cycles (Tarjan SCC; Go at package level) |
| `duplicates` | Functions with identical bodies |
| `decl-mismatch` | C/C++ declarations whose parameters differ from the definition, and declarations that are never defined |
| `undocumented` | Public API without docs |
| `untested` | Public functions not reached from any test within 4 call levels |
| `todos` | TODO / FIXME / HACK / XXX / BUG markers |

## Configuration

Optional: put `astartes.json` in the repository root (see [`astartes.example.json`](astartes.example.json); `//` comments are allowed). Settings:
- `embedder`
- `ignore`, with extra gitignore-style patterns
- `max_file_size`
- `languages`
- `watch_debounce_ms`
- `default_max_tokens`

**Ignore rules** follow gitignore semantics:
- every directory's `.gitignore`, plus `.git/info/exclude`, `.astartesignore` and the config patterns
- `!` negation (the last match wins; deeper files override higher ones)
- anchoring with `/`, `dir/`, `*`, `?`, `[…]`, `**` and `\` escapes

Changing a `.gitignore` triggers a rescan.

### Local embedding model

The default `hashing` embedder needs no files. It handles identifiers, synonyms and typos well, but not paraphrases. For real semantic search, use a local ONNX model:

1. Get the onnxruntime shared library, version **1.31.0** (the version `onnxruntime_go` is built against), from the [onnxruntime releases](https://github.com/microsoft/onnxruntime/releases), e.g. `onnxruntime-osx-arm64-1.31.0.tgz`.
2. Download a BERT-style model with a WordPiece tokenizer: `model.onnx` plus `tokenizer.json` (or `vocab.txt`).
3. Configure `embedder` as in the example.

**Recommended model:** [`BAAI/bge-small-en-v1.5`](https://huggingface.co/BAAI/bge-small-en-v1.5), with files `onnx/model.onnx` and `tokenizer.json`, `pooling: "cls"`, and the query prefix from the example. It has 384 dimensions, runs fast on CPU, and is strong for its size. ASTartes embeds summaries, docs, signatures and split identifiers rather than raw code, so a strong general text model fits well; exact identifiers are covered by BM25 anyway.

| Model | Size | Pooling | Notes |
|---|---|---|---|
| `BAAI/bge-small-en-v1.5` | 33M, 384d | `cls` | recommended |
| `sentence-transformers/all-MiniLM-L6-v2` | 22M, 384d | `mean` | fastest, slightly weaker |
| `intfloat/e5-small-v2` | 33M, 384d | `mean` | prefixes `"query: "` / `"passage: "` |

Tokenizers other than WordPiece (BPE/SentencePiece, used by e.g. Jina code models) are not supported yet.

With bge-small, indexing this repo (465 nodes) takes ~13 s once; after that, only changed files are re-embedded. In a paraphrase test (queries sharing no words with the code), bge found the right function first for questions where hashing did not, for example "how do we stop sending the same answer twice" → `Session.Dedupe`.

### Ollama (GPU)

[Ollama](https://ollama.com) can compute the embeddings instead. It uses the GPU automatically when it supports it (Metal on Apple Silicon, CUDA, ROCm, Vulkan), needs no onnxruntime, and is not limited to WordPiece tokenizers.

```sh
ollama pull nomic-embed-text
```

```json
{
  "embedder": {
    "type": "ollama",
    "model": "nomic-embed-text",
    "query_prefix": "search_query: ",
    "doc_prefix": "search_document: "
  }
}
```

- **Prefixes** depend on the model; the ones above are for `nomic-embed-text`. Leave them out for `all-minilm`.
- **Server:** set `url` to use another address. The default is `$OLLAMA_HOST`, then `http://127.0.0.1:11434`. With a remote server, symbol names, signatures, docs and summaries are sent to that machine.
- **GPU check:** `astartes index` and `serve` log where the model runs, e.g. `embedder: nomic-embed-text on 100% GPU`. `ollama ps` shows the same.
- **Outages:** Ollama must be running when ASTartes starts. If it fails later, indexing and text search keep working, and the missing embeddings are added by the next full sync (`analyze` with `check: "reindex"` can force one).
- `max_seq_len`, `pooling`, `tokenizer`, `runtime` and `dim` are not used; the model defines them.

## How it works

```
cmd/astartes        CLI + `serve` (MCP over stdio)
internal/parser     tree-sitter walkers per language → nodes, call sites
                    (line, arg count, inferred receiver type), refs, TODOs
internal/patterns   heuristic pattern/idiom detection per file
internal/indexer    incremental sync (mtime/size → sha256), parallel parsing,
                    summaries, dir/repo tree, gitignore, symbol-level change
                    log, fsnotify watcher
internal/embed      hashing, ONNX (+ WordPiece tokenizer) and Ollama embedders
internal/store      SQLite (nodes, calls, callsites, bases, imports, refs,
                    patterns, FTS5) + in-memory vector index
internal/query      lookups, type evaluation, analyses, context packing,
                    verify, session dedupe
internal/mcpserver  MCP tool definitions
internal/config     astartes.json
```

**Type-aware call resolution.** While parsing, every function gets a small type environment:
- parameters and their annotations
- `let x: T` / `T x;` / `var x T`
- constructors and literals: `T(...)`, `T{...}`, `new T`, `make_unique<T>`
- `self`/`this`, and Python `self.x = Foo()` fields

Receiver calls are recorded with the inferred type, or with a deferred expression such as `@field(Store,inner)::put` or `@ret(NewServer).Run`. At query time these are evaluated against the whole index: return types come from signatures, field types from member lists, wrappers (`Arc<Mutex<T>>`, `unique_ptr<T>`, `Option<T>`, …) are unwrapped, and base classes and traits are followed. Calls on library types (`strings.Builder.String`, `HashMap::get`) are recognised as external instead of matching a repo method with the same name. Receivers that cannot be inferred fall back to name matching, ranked by file, directory and language.

**Search** combines normalised BM25 and cosine scores. Lexical matching is weighted higher with the hashing embedder, semantic matching higher with a neural model.

## Benchmark

`go test ./internal/query -run 'Benchmark|TokenSavings' -v` runs against ground truth in `testdata/sample` (including deliberately ambiguous same-named methods) and against this repository. The tests fail if quality regresses.

| Metric | ASTartes | Baseline |
|---|---|---|
| Call resolution precision / recall (11 functions, 5 languages) | **1.00 / 1.00** | name matching 0.83 / 1.00 |
| Search MRR (8 questions, hashing embedder) | **1.00** (8/8 top-1) | — |
| Tokens to understand 27 functions of this repo | **19.9k** | reading the files: 291.8k (**14.6×**) |

`verify` and `arity` were also tested with injected bugs (missing arguments, extra arguments, removed but still-called functions, header/definition drift in C, Python and Rust). All were found, with no false positives on the clean samples, this repo and tree-sitter's C sources.

The token row compares against reading whole files, once per function. It is an upper bound, not what an agent saves in practice; the A/B test below measures that.

### A/B test with Claude Code

`bench/ab/run.py` lets Claude Code solve the same 25 tasks with and without ASTartes (server and skill) on pinned versions of gin (Go), click (Python), ripgrep (Rust), libuv (C) and leveldb (C++). Per repo there is one task each to find all callers, locate code from a description, fix an injected bug, and do a refactoring (three renames, one parameter swap, one added parameter). A second set of caller tasks (`heldout`) was written after tuning, to check that improvements carry over. Answers are checked against ground truth found without ASTartes, fixes with tests, refactorings against a reference solution plus a build or tests.

```sh
python3 bench/ab/run.py validate                       # free: checks the tasks themselves
python3 bench/ab/run.py run --tasks gin --reps 1       # small trial
python3 bench/ab/run.py run --model sonnet --reps 3    # full test, 150 runs, stops at --max-usd (25)
python3 bench/ab/run.py report --out bench/ab/results/<run>
```

Results with Sonnet 5.6 (2026-12-26, 3 repetitions; all scored runs solved in both arms). The refactorings were a separate experiment on the same day, with 14 of 15 pairs scored; the other rows come from one experiment with 120 runs:

| Tasks | Cost | 95% CI | Turns |
|---|---|---|---|
| find callers (10, of which 5 held out) | **−45%** | −54% … −35% | −50% |
| only the 5 held-out ones | −48% | −59% … −34% | −51% |
| refactor (5) | **−68%** | −76% … −56% | −86% |
| fix a bug (5) | ±0% | −10% … +8% | −4% |
| locate code (5) | ±0% | −12% … +10% | ±0% |

**The refactoring gain depends on permissions.** Runs use `acceptEdits`, where `sed -i` and `perl -pi` need an approval that nobody gives, while the ASTartes tools are allowed. In every baseline run Claude tried such a bulk edit, was denied, and then edited the places one by one (23 turns on average instead of 3). Where these commands are allowed, expect a smaller gain; that is not measured. There are no held-out refactoring tasks either.

Claude used ASTartes for the caller and refactoring tasks and plain grep/Read for the others. The total therefore depends on the mix of tasks. The tasks are small; long sessions and other models are not measured.

It needs `claude`, Go, Rust, CMake and a C/C++ compiler. Runs use your Claude account. User settings, plugins and other MCP servers are switched off in both arms. Add `mcp` to `--arms` to measure the server without the skill. Interrupted runs continue with `--out`. The report gives cost, tokens, turns and solve rate with a confidence interval over tasks.

## Limitations

- Type inference is local and heuristic, not a full type checker. Generics, trait objects, macros generating code, reflection and runtime-registered callbacks are only partly visible. When a type cannot be inferred, resolution falls back to name matching.
- `unused` for libraries reports the public API under `public`. Treat `private` hits as high confidence.
- The ONNX embedder supports WordPiece tokenizers only.
