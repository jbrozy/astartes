// Command astartes indexes a codebase and serves it to language models over
// MCP (stdio). The same queries are available from the command line.
//
//	astartes serve  [-root DIR]          run the MCP server (indexes + watches)
//	astartes index  [-root DIR]          incremental index update
//	astartes <tool> [-root DIR] args...  run a query, e.g.
//	    astartes overview
//	    astartes explore internal/query
//	    astartes search "parse c function declarator"
//	    astartes describe Engine.Describe -source
//	    astartes analyze unused
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"os/signal"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/astartes/astartes/internal/config"
	"github.com/astartes/astartes/internal/embed"
	"github.com/astartes/astartes/internal/indexer"
	"github.com/astartes/astartes/internal/mcpserver"
	"github.com/astartes/astartes/internal/query"
)

const usage = `usage: astartes <command> [flags] [args]

commands:
  serve                        MCP server over stdio (initial index + file watcher)
  index                        update the index incrementally and print stats
  overview
  explore [target] [-depth N]
  search <query> [-kind k,k] [-path P] [-lang L] [-limit N]
  find <name> [-kind k,k] [-fuzzy] [-path P] [-lang L]
  describe <target> [-source]
  source <target> [-start N -end M]
  callgraph <target> [-dir callees|callers|both] [-depth N]
  hierarchy <type>
  deps <file|dir>
  patterns [pattern] [-path P]
  analyze [check] [-path P] [-limit N]   checks: summary unused hotspots cycles duplicates arity decl-mismatch undocumented untested todos
  refs <name|pkg.name|id> [-path P] [-limit N]   a plain name lists every use of the name, the others only that symbol's
  impact <target> [-depth N]
  context <target|task> [-budget N]
  refactor <target> [-rename NEW] [-args TPL] [-params TPL] [-dry] [-uncertain skip|change|path:line,...]
                                 rename a symbol or change its parameters and all calls; $1.. = current items, $* = all
  refactor -steps FILE [-dry] [-force]
                                 several refactorings as one, all or none; FILE (- = stdin) holds a JSON list of
                                 {"target", "rename", "params", "args", "uncertain"}
  undo                           take the last refactoring back
  verify [-since GITREF]         static checks on changes since the last index run (or a git ref)
  status

global flags: -root DIR (default .), -db PATH (default <root>/.astartes/index.db), -quiet
`

func main() {
	if len(os.Args) < 2 || os.Args[1] == "-h" || os.Args[1] == "--help" || os.Args[1] == "help" {
		fmt.Print(usage)
		return
	}
	cmd := os.Args[1]
	fs := flag.NewFlagSet(cmd, flag.ExitOnError)
	root := fs.String("root", ".", "repository root")
	db := fs.String("db", "", "index database path")
	quiet := fs.Bool("quiet", false, "no progress logging")
	depth := fs.Int("depth", 0, "depth")
	limit := fs.Int("limit", 0, "result limit")
	kind := fs.String("kind", "", "kind filter (comma separated)")
	pathF := fs.String("path", "", "path prefix filter")
	lang := fs.String("lang", "", "language filter")
	fuzzy := fs.Bool("fuzzy", false, "fuzzy name match")
	source := fs.Bool("source", false, "include source")
	start := fs.Int("start", 0, "start line")
	end := fs.Int("end", 0, "end line")
	dir := fs.String("dir", "both", "call graph direction")
	budget := fs.Int("budget", 0, "token budget for context")
	since := fs.String("since", "", "git ref for verify")
	rename := fs.String("rename", "", "new name for refactor")
	argsT := fs.String("args", "", "argument template for refactor")
	paramsT := fs.String("params", "", "parameter template for refactor")
	dry := fs.Bool("dry", false, "preview a refactoring")
	stepsF := fs.String("steps", "", "JSON file with several refactorings")
	force := fs.Bool("force", false, "write steps although the result has problems")
	uncertain := fs.String("uncertain", "", "what refactor does with uncertain sites")
	args := parseInterspersed(fs, os.Args[2:])
	arg := strings.Join(args, " ")

	logOut := io.Writer(os.Stderr)
	if *quiet {
		logOut = io.Discard
	}
	logger := log.New(logOut, "astartes: ", log.Ltime)
	cfg, err := config.Load(*root)
	if err != nil {
		log.Fatal(err)
	}
	emb, err := embed.New(cfg.Embedder)
	if err != nil {
		log.Fatalf("embedder: %v", err)
	}
	if d, ok := emb.(interface{ Device() string }); ok && (cmd == "serve" || cmd == "index") {
		logger.Printf("embedder: %s on %s", cfg.Embedder.Model, d.Device())
	}
	ix, err := indexer.New(indexer.Options{Root: *root, DBPath: *db, Logger: logger, Embedder: emb,
		MaxFileSize: cfg.MaxFileSize, Ignore: cfg.Ignore, Languages: cfg.Languages})
	if err != nil {
		log.Fatal(err)
	}
	defer ix.Close()
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	eng := query.New(ix)
	defer eng.UseLSP(cfg.LSP, logger)()

	if note, err := eng.Recover(ctx); note != "" || err != nil {
		if note != "" {
			logger.Print(strings.TrimSpace(note))
		}
		if err != nil {
			logger.Print(err)
		}
	}

	if cmd == "serve" {
		go func() {
			rep, err := ix.Sync(ctx)
			if err != nil {
				logger.Printf("initial index: %v", err)
				return
			}
			logger.Printf("initial index: %s", rep)
			if err := ix.Watch(ctx, time.Duration(cfg.WatchDebounceMs)*time.Millisecond); err != nil {
				logger.Printf("watch: %v", err)
			}
		}()
		srv := mcpserver.New(ix, eng, cfg.DefaultMaxTokens)
		if err := srv.Run(ctx, &mcp.StdioTransport{}); err != nil && ctx.Err() == nil {
			log.Fatal(err)
		}
		return
	}

	// every CLI query first brings the index up to date (cheap when unchanged)
	rep, err := ix.Sync(ctx)
	if err != nil {
		log.Fatal(err)
	}
	if rep.Parsed+rep.Deleted > 0 || cmd == "index" {
		logger.Print(rep)
	}

	var out string
	var kinds []string
	if *kind != "" {
		kinds = strings.Split(*kind, ",")
	}
	switch cmd {
	case "index", "status":
		out = eng.Status()
	case "overview":
		out = eng.Overview()
	case "explore":
		out = eng.Explore(arg, *depth)
	case "search":
		out = eng.Search(arg, query.SearchOptions{Kinds: kinds, Path: *pathF, Lang: *lang, Limit: *limit})
	case "find":
		out = eng.FindSymbol(arg, *fuzzy, query.SearchOptions{Kinds: kinds, Path: *pathF, Lang: *lang, Limit: *limit})
	case "describe":
		out = eng.Describe(ctx, arg, *source)
	case "source":
		out = eng.Source(arg, *start, *end, *limit)
	case "callgraph":
		out = eng.CallGraph(ctx, arg, *dir, *depth)
	case "hierarchy":
		out = eng.TypeHierarchy(arg, *depth)
	case "deps":
		out = eng.Dependencies(arg)
	case "patterns":
		out = eng.Patterns(arg, *pathF, *limit)
	case "analyze":
		out = eng.Analyze(ctx, arg, *pathF, *limit)
	case "refs":
		out = eng.References(ctx, arg, *pathF, *limit)
	case "impact":
		out = eng.Impact(ctx, arg, *depth)
	case "context":
		out = eng.Context(ctx, nil, arg, *budget)
	case "undo":
		out = eng.Undo(ctx)
	case "refactor":
		if *stepsF != "" {
			if arg+*rename+*argsT+*paramsT+*uncertain != "" {
				log.Fatal("-steps goes without a target and its flags")
			}
			steps, err := readSteps(*stepsF)
			if err != nil {
				log.Fatalf("steps: %v", err)
			}
			out = eng.RefactorSteps(ctx, nil, steps, *dry, *force)
			break
		}
		o := query.RefactorOptions{Rename: *rename, DryRun: *dry, Uncertain: *uncertain}
		fs.Visit(func(f *flag.Flag) { // an empty template is valid: no arguments
			switch f.Name {
			case "args":
				o.Args = argsT
			case "params":
				o.Params = paramsT
			}
		})
		out = eng.Refactor(ctx, nil, arg, o)
	case "verify":
		out = eng.Verify(ctx, nil, *since)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
	fmt.Print(out)
	if !strings.HasSuffix(out, "\n") {
		fmt.Println()
	}
}

// readSteps reads the refactorings of -steps.
func readSteps(file string) ([]query.Step, error) {
	in := io.Reader(os.Stdin)
	if file != "-" {
		f, err := os.Open(file)
		if err != nil {
			return nil, err
		}
		defer f.Close()
		in = f
	}
	var list []struct {
		Target, Rename, Uncertain string
		Params, Args              *string
	}
	d := json.NewDecoder(in)
	d.DisallowUnknownFields()
	if err := d.Decode(&list); err != nil {
		return nil, err
	}
	var steps []query.Step
	for _, s := range list {
		steps = append(steps, query.Step{Target: s.Target, RefactorOptions: query.RefactorOptions{Rename: s.Rename, Params: s.Params, Args: s.Args, Uncertain: s.Uncertain}})
	}
	return steps, nil
}

// parseInterspersed lets flags appear before or after positional args.
func parseInterspersed(fs *flag.FlagSet, args []string) []string {
	var pos []string
	for len(args) > 0 {
		fs.Parse(args)
		args = fs.Args()
		if len(args) == 0 {
			break
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
	return pos
}
