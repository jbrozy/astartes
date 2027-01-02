# ASTartes

An MCP server that lets language models understand and change a codebase with as few tokens as possible.

Instead of grepping and reading whole files, the model asks questions that start broad and get more specific: repo → directory → file → type → function. It can also request a complete working context for one target in a single call, with a token budget. Everything that can be decided statically is computed by the server: call graphs with type-aware resolution, references, dead code, change impact, argument-count mismatches, broken references after edits, cycles and patterns. The model spends no tokens on any of it.

- **Languages:** C, C++, Rust, Python and Go
- **Uses the language's own tooling:** tree-sitter finds where a name occurs; `gopls`, `rust-analyzer`, `clangd` or `pyright`, if installed, decide what it means there ([language servers](#language-servers))
- **Fully local:** tree-sitter parsing, pure-Go SQLite, in-process embeddings (feature hashing by default, or a local ONNX transformer model). No network access, unless you opt in to the [Ollama embedder](#ollama-gpu); the language servers are started offline.
- **Real-time:** a file watcher re-indexes only the files whose content changed (debounced, ~10–20 ms per update)
- **Measured:** in an [A/B test with Claude Code](#ab-test-with-claude-code), finding all callers of a function cost **57% less** and took about a third of the turns. Renaming symbols or changing parameters cost **75% less** when bulk edits with `sed` or `perl` are not pre-approved. Fixing small bugs cost the same as without ASTartes, locating code the same or slightly more. Call resolution precision is **1.00** vs. 0.83 for name matching (see [Benchmark](#benchmark)).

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
| `references` | Every occurrence of an identifier in code, with line, enclosing symbol and the code line. The answer to "who calls this". A plain name lists every use of the name; `pkg.New`, `Type.size` or an id lists only that symbol's uses, with undecidable places apart and other uses of the name counted |
| `refactor` | Renames a symbol, or changes its parameters and all calls, in one step ([details](#refactoring)) |
| `explore` | Without a target: repo overview. File or directory: outline with summaries. Symbol (or a task description): everything needed to work on it, packed into a token budget: signature, doc, body, resolved callees, call sites with the calling line, repo types in the signature, small helper bodies. `view` limits it to one aspect (below) |
| `search` | Hybrid search: BM25 plus vector similarity over names, docs, signatures and calls. `by: "name"` or `"substring"` finds definitions by name |
| `verify` | After edits: call sites with a wrong argument count (apart, as possible problems, if the receiver type is unknown), removed symbols that are still referenced, new import cycles, C/C++ decl/def mismatches, signature changes with caller counts, new unreferenced symbols. Covers changes since the last `verify`, or since a git ref (`since: "HEAD"`) |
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

`explore`, `search`, `verify` and `analyze` accept `max_tokens` (answer cap, default 6000). If a read-only answer is identical to one already sent in this session, a one-line note is sent instead; asking once more sends it again. Short function bodies already sent are not repeated as helpers of another symbol.

### Guidance for the agent

- **Tool descriptions** say when to use a tool and when another one is better, with good and bad example queries. Only the instructions and the two upfront tools cost context in every session (about 800 tokens; a test keeps them below 1000).
- **Next step:** if there is a clearly better next step, an answer ends with one line `next: …`. After an edit by hand that changed the signature of something that is called, or removed a symbol whose name is still used, it suggests `verify`, once until `verify` is run. `refactor` verifies itself and causes no such line. Three `view: "source"` calls or three searches in a row, and the list of unused symbols, bring one tip each per session. There is no separate tool for this, because it would cost a definition and a turn.
- **Prompt templates** (MCP prompts) start a whole workflow. In Claude Code: `/mcp__astartes__understand <target>`, `/mcp__astartes__change <task>`, `/mcp__astartes__review [git ref]` and `/mcp__astartes__cleanup [path]`. They cost nothing until used.
- **Skill:** [`.claude/skills/astartes`](.claude/skills/astartes/SKILL.md) has the same workflows for the agent, and [query examples](.claude/skills/astartes/references/queries.md) with their results. Copy the directory into the `.claude/skills` of a project, or into `~/.claude/skills`.

Targets accept the ids the tools print (`src/a.py#Cls.method`, `file:src/a.py`, `dir:src`), plain paths, `path:line` or symbol names.

### Refactoring

```sh
astartes refactor Context.requestHeader -rename headerValue
astartes refactor ParseInternalKey -params '$*, bool strict' -args '$*, false'   # add a parameter
astartes refactor uv__cloexec -params '$2, $1' -args '$2, $1'                    # swap two
astartes refactor -steps steps.json                                              # several as one
astartes undo                                                                    # take the last one back
```

`$1`, `$2` are the current parameters or arguments, `$*` all of them. One call changes the definition, declarations, overrides, imports and every call. Files are parsed again for exact positions, and each occurrence of the name is judged, by the language server if there is one: it means the target, something else, or it is uncertain (for example `x.size()` when the type of `x` is unknown and two types have a `size`).

- **Nothing is changed if anything is uncertain.** The answer lists those places; the next call decides with `uncertain: "skip"`, `"change"` or a list of places. `dry_run` only shows what would change.
- **Several refactorings can be one transaction** (`steps`; `-steps` takes a JSON list). They are worked out in memory, each on the result of the one before, and only the end result is checked. If a step cannot be done or the result has problems, no file is changed (`force` accepts the problems):

  ```json
  [{"target": "a.Load", "rename": "Fetch"},
   {"target": "a.Fetch", "params": "$*, strict bool", "args": "$*, true"}]
  ```
- **All files are written or none.** A journal beside the index restores them if writing fails or the process dies; after a crash, the next start of ASTartes or the next refactoring does it. Files that were changed in the meantime are never overwritten.
- **`undo` takes the last refactoring back,** whether it had one step or several, unless one of its files was edited since.
- **Refused** are changes that cannot work: names already taken in the same scope, entry points, tests, operators, methods prescribed by a foreign trait or base class, calls that pass `*args` where a position is needed.
- **Afterwards** it lists the changed places, mentions left in comments, strings and docs, and what `verify` finds.
- **Not visible to it** are names that only matter at runtime: reflection, a Python command named after its function, or a foreign Go interface that happens to need the method. It adds a note where it can tell.

### Static checks (`analyze check=…`)

| Check | Finds |
|---|---|
| `summary` | Counts for all checks |
| `unused` | Never-referenced functions, methods, macros and types. Scope- and language-aware; skips entry points, tests, overrides, trait impls, framework decorators and `extern "C"` |
| `arity` | Call sites whose argument count no candidate target accepts. Handles defaults, variadics, `self`, constructors, macros and macro arguments that expand to several arguments. Each hit is confirmed like a refactoring site; `(receiver type unknown)` marks those that rest on a distinctive name alone. Calls that may mean something else are only counted |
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
- `lsp`, with `enabled`, `disable` (`["rust"]`) and `timeout_ms`
- `max_file_size`
- `languages`
- `watch_debounce_ms`
- `default_max_tokens`

**Ignore rules** follow gitignore semantics:
- every directory's `.gitignore`, plus `.git/info/exclude`, `.astartesignore` and the config patterns
- `!` negation (the last match wins; deeper files override higher ones)
- anchoring with `/`, `dir/`, `*`, `?`, `[…]`, `**` and `\` escapes

Changing a `.gitignore` triggers a rescan.

### Language servers

Nothing needs to be configured. A server is started when it is first needed, kept while ASTartes runs, and stopped after 15 idle minutes. `analyze` with `check: "index"` (or `astartes status`) shows which ones were found.

| Language | Server | Install | Project setup it reads |
|---|---|---|---|
| Go | `gopls` | `go install golang.org/x/tools/gopls@latest` | `go.mod`, `go.work` |
| Rust | `rust-analyzer` | `rustup component add rust-analyzer` | `Cargo.toml`, also below the root |
| C, C++ | `clangd` | with LLVM or Xcode | `compile_commands.json` in the root or `build/` (CMake: `-DCMAKE_EXPORT_COMPILE_COMMANDS=ON`) |
| Python | `basedpyright` or `pyright` | `npm install -g pyright` | `pyproject.toml`, `pyrightconfig.json`, packages in `$VIRTUAL_ENV`, `.venv` or `venv` |

They are searched in `$PATH`, then in the usual places (`~/go/bin`, `~/.cargo/bin`, `~/.local/bin`, Homebrew, Mason).

- **What they decide:** every use of a name in `references` (with an id or qualified name), `refactor` and the calls that `arity` and `verify` report, and the callers and callees in `explore`. Answers say `checked by gopls`.
- **What they do not:** `unused`, `untested`, cycles and search work on the index alone.
- **Fallback:** where a server has no answer, the [built-in inference](#how-it-works) decides as before. That happens without a server, in code excluded by build tags or `#if`, and for untyped Python values. If a server is too slow or fails, the answer says so; callers are then marked `name-based` or `partly name-based`, also for names with more than 400 call sites.
- **Offline and passive:** servers may not download modules (`GOPROXY=off`, `CARGO_NET_OFFLINE`), so run `go mod download` or `cargo fetch` once. Cargo build scripts and proc macros are not run, and the Python interpreter is not started, because the index is also used on code nobody has reviewed. Code generated by those macros is therefore not seen. `rust-analyzer` does run `cargo` and `rustc`, but always your default toolchain: compilers, wrappers and `rustflags` from `.cargo/config.toml` and the choice in `rust-toolchain.toml` are overridden, so code behind a `--cfg` set there counts as inactive.
- **Another command:** set `ASTARTES_LSP_GO`, `_RUST`, `_C` or `_PYTHON`, e.g. `ASTARTES_LSP_C="/opt/llvm/bin/clangd --background-index=false"`. This is an environment variable on purpose: `astartes.json` comes with the repository and must not be able to start programs.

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
internal/lsp        client for gopls, rust-analyzer, clangd, pyright
internal/store      SQLite (nodes, calls, callsites, bases, imports, refs,
                    patterns, FTS5) + in-memory vector index
internal/query      lookups, type evaluation, analyses, context packing,
                    verify, session dedupe, next-step suggestions
internal/txn        all-or-nothing writes of several files, undo
internal/mcpserver  MCP tool definitions, prompt templates
internal/config     astartes.json
```

**What a name means** is asked from the language server with go-to-definition, for exactly the positions tree-sitter found. The definition it names is matched with the symbol in the index. Declarations, overrides and implementations still count as one symbol.

**Built-in inference,** used where there is no answer. While parsing, every function gets a small type environment:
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
| Tokens to understand 26 functions of this repo | **23.4k** | reading the files: 425.4k (**18.2×**) |

`verify` and `arity` were also tested with injected bugs (missing arguments, extra arguments, removed but still-called functions, header/definition drift in C, Python and Rust). All were found, with no false positives on the clean samples, this repo and tree-sitter's C sources. On the pinned releases of gin, click, ripgrep, libuv and leveldb, which all work, `arity` reports 4 call sites, all false and marked `(receiver type unknown)`.

The numbers in this section are for the built-in inference, without language servers.

`references` with an id was compared with `gopls` on 66 sampled functions and methods of gin and this repo, about two thirds of them with a name that others share. Of the 354 lines `gopls` lists, 322 were reported as certain, 31 as uncertain and 1 was missed. No certain line was wrong; 242 further lines were listed as uncertain although they mean something else, mostly methods with common names. The other languages have no such comparison.

With language servers, on the same pinned releases (places reported as certain / uncertain):

| Symbol | Server | Inference only | With server |
|---|---|---|---|
| gin `Context.Get` | gopls | 21 / 7 | 21 / 0 |
| leveldb `DBImpl::Get` | clangd | 15 / 10 | 21 / 3 |
| leveldb `Slice::size` | clangd | 148 / 134 | 155 / 12 |
| click `BaseCommand.main` | pyright | 5 / 2 | 7 / 0 |
| click `Context.invoke` | pyright | 4 / 257 | 10 / 250 |

These are examples, not a benchmark. Some of the 148 "certain" places were wrong (`std::string::size`); after renaming `Slice::size` with clangd, leveldb still builds. Untyped Python stays uncertain: most of the 250 places are calls on a pytest fixture. With clangd, the first question about a very common name is slow (`size` in leveldb: about 15–20 s on an 8-core Mac), later ones are answered from memory until a file changes.

The token row compares against reading whole files, once per function, so it changes with every edit to this repo and grows with file size. It is an upper bound, not what an agent saves in practice; the A/B test below measures that.

### A/B test with Claude Code

`bench/ab/run.py` lets Claude Code solve the same 25 tasks with and without ASTartes (server and skill) on pinned versions of gin (Go), click (Python), ripgrep (Rust), libuv (C) and leveldb (C++). Per repo there is one task each to find all callers, locate code from a description, fix an injected bug, and do a refactoring (three renames, one parameter swap, one added parameter). A second set of caller tasks (`heldout`) was written after the first tuning, to check that improvements carry over; the tools have changed since those tasks were first run. Answers are checked against ground truth found without ASTartes, fixes with tests, refactorings against a reference solution plus a build or tests.

```sh
python3 bench/ab/run.py validate                       # free: checks the tasks themselves
python3 bench/ab/run.py run --tasks gin --reps 1       # small trial
python3 bench/ab/run.py run --model sonnet --reps 3    # full test, 150 runs, stops at --max-usd (25)
python3 bench/ab/run.py report --out bench/ab/results/<run>
```

Results with Sonnet 5.6 (2026-12-26, 3 repetitions, one experiment with 150 runs, $7.96; every run solved in both arms):

| Tasks | Cost | 95% CI | Turns |
|---|---|---|---|
| find callers (10, of which 5 held out) | **−57%** | −62% … −49% | −64% |
| only the 5 held-out ones | −56% | −64% … −46% | −58% |
| refactor (5) | **−75%** | −79% … −68% | −87% |
| fix a bug (5) | −1% | −8% … +5% | −4% |
| locate code (5) | +12% | +2% … +29% | −3% |
| all (25) | −48% | −59% … −33% | −66% |

Most of the +12% comes from one run that wrote about three times as much to the prompt cache as the others; without that pair it is +3%.

**The gains depend on permissions.** Runs use `acceptEdits`, where `sed -i` and `perl -pi` need an approval that nobody gives, while the ASTartes tools are allowed. In every baseline refactoring run Claude tried such a bulk edit, was denied, and then edited the places one by one (22 turns on average instead of 3). Where these commands are allowed, expect a smaller gain; that is not measured. There are no held-out refactoring tasks either. The caller tasks are affected too: in 29 of 30 baseline runs at least one command was denied, mostly `awk` or `python3` scripts and combined greps, against none in the 30 runs with ASTartes.

Claude used ASTartes for the caller and refactoring tasks and plain grep/Read for the others. The total therefore depends on the mix of tasks. The tasks are small; long sessions and other models are not measured. The runs predate the longer tool descriptions, the `next:` lines and the current skill.

It needs `claude`, Go, Rust, CMake and a C/C++ compiler. Runs use your Claude account. User settings, plugins and other MCP servers are switched off in both arms. Add `mcp` to `--arms` to measure the server without the skill. Interrupted runs continue with `--out`. The report gives cost, tokens, turns and solve rate with a confidence interval over tasks.

## Limitations

- Without a language server, type inference is local and heuristic, not a full type checker. Generics, trait objects, macros generating code, reflection and runtime-registered callbacks are only partly visible. When a type cannot be inferred, resolution falls back to name matching.
- In C and C++, an `#if` that cuts through a statement is reduced to its first active branch if the file cannot be parsed otherwise. Calls and definitions in the other branches are then missing from the call graph, and `refactor` lists unclear places there as uncertain. `status` and `verify` name files that are still only partly parsed.
- `arity` expands macro arguments only for calls that do not seem to fit, so a call with too many arguments can go unnoticed if it passes such a macro.
- `unused` for libraries reports the public API under `public`. Treat `private` hits as high confidence.
- The ONNX embedder supports WordPiece tokenizers only.
