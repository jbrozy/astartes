package query

import (
	"context"
	"encoding/json"
	"io"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/astartes/astartes/internal/config"
	"github.com/astartes/astartes/internal/embed"
	"github.com/astartes/astartes/internal/indexer"
	"github.com/astartes/astartes/internal/store"
)

// question is a search query with every acceptable answer. Keyword questions
// reuse words of the target; paraphrases share none with the target's name
// (checked by the test).
type question struct {
	q       string
	para    bool
	answers []string
}

// questions about this repository (paths below internal/)
var selfQuestions = []question{
	{"parse gitignore rule", false, []string{"indexer/ignore.go#parseRule"}},
	{"translate glob to regex", false, []string{"indexer/ignore.go#globToRegex"}},
	{"cyclomatic complexity of a body", false, []string{"parser/parser.go#walker.complexity"}},
	{"estimate token count of a text", false, []string{"query/session.go#EstimateTokens"}},
	{"split identifier camelCase snake_case", false, []string{"embed/embed.go#splitIdent"}},
	{"strip comments from config file", false, []string{"config/config.go#stripComments"}},
	{"bm25 full-text query", false, []string{"store/store.go#Store.TextSearch"}},
	{"nearest nodes by cosine similarity", false, []string{"store/store.go#Store.VectorSearch"}},
	{"detect language of a file path", false, []string{"parser/parser.go#DetectLang"}},
	{"type hierarchy bases and implementors", false, []string{"query/query.go#Engine.TypeHierarchy"}},
	{"load wordpiece vocabulary", false, []string{"embed/wordpiece.go#LoadWordPiece"}},
	{"diff symbols before and after a change", false, []string{"indexer/changes.go#DiffSymbols"}},
	{"resolve import to repo file", false, []string{"query/query.go#resolveImport"}},
	{"watch file system changes debounced", false, []string{"indexer/watch.go#Indexer.Watch"}},
	{"call sites with wrong argument count", false, []string{"query/arity.go#Engine.arityIssues"}},

	{"how do we stop sending the same answer twice", true, []string{"query/session.go#Session.Dedupe"}},
	{"which paths are skipped when walking the project", true, []string{"indexer/ignore.go#ignorer", "indexer/ignore.go#ignorer.ignored", "indexer/ignore.go#ignorer.match"}},
	{"cut a reply short so it stays within the allowed size", true, []string{"query/session.go#Budget"}},
	{"wipe everything when the model is swapped", true, []string{"store/store.go#Store.Reset"}},
	{"react when somebody saves a source file", true, []string{"indexer/watch.go#Indexer.Watch"}},
	{"is the neural network running on the graphics card", true, []string{"embed/ollama.go#Ollama.Device"}},
	{"reduce words to their root form", true, []string{"embed/embed.go#stem"}},
	{"what could break if I touch this function", true, []string{"query/analyze.go#Engine.Impact"}},
	{"find code nobody needs", true, []string{"query/analyze.go#Engine.unused"}},
	{"modules that import each other in circles", true, []string{"query/analyze.go#Engine.cycles"}},
	{"copy-pasted functions", true, []string{"query/analyze.go#Engine.duplicates"}},
	{"bird's eye summary of the whole project", true, []string{"query/query.go#Engine.Overview"}},
	{"beginning of the documentation shown as short description", true, []string{"indexer/summary.go#firstSentence"}},
	{"gather all a developer needs to edit something in a single request", true, []string{"query/context.go#Engine.Context"}},
	{"what was modified since the last commit", true, []string{"query/verify.go#Engine.gitChanges"}},
	{"scale a list of numbers to unit length", true, []string{"embed/embed.go#normalize", "embed/onnx.go#l2"}},
	{"program settings read from disk at startup", true, []string{"config/config.go#Load"}},
	{"who invokes this function", true, []string{"query/calls.go#Engine.callers"}},
	{"cut text into subword units for the neural network", true, []string{"embed/wordpiece.go#WordPiece.Encode", "embed/wordpiece.go#WordPiece.wordPiece", "embed/wordpiece.go#WordPiece"}},
	{"work out the class of the object a method is invoked on", true, []string{"query/types.go#Engine.evalType"}},
}

// questions about the MCP Go SDK, code this project did not write
var sdkQuestions = []question{
	{"streamable http handler", false, []string{"mcp/streamable.go#StreamableHTTPHandler", "mcp/streamable.go#NewStreamableHTTPHandler"}},
	{"memory event store append", false, []string{"mcp/event.go#MemoryEventStore.Append"}},
	{"validate tool name", false, []string{"mcp/tool.go#validateToolName"}},
	{"calculate reconnect delay", false, []string{"mcp/streamable.go#calculateReconnectDelay"}},
	{"verify bearer token middleware", false, []string{"auth/auth.go#RequireBearerToken", "auth/auth.go#verify"}},
	{"negotiate protocol version", false, []string{"mcp/shared.go#negotiateMutuallySupportedVersion", "mcp/shared.go#negotiatedVersion"}},
	{"encode pagination cursor", false, []string{"mcp/server.go#encodeCursor"}},
	{"validate elicitation schema", false, []string{"mcp/client.go#validateElicitSchema"}},
	{"add resource template to server", false, []string{"mcp/server.go#Server.AddResourceTemplate"}},
	{"send progress notification", false, []string{"mcp/client.go#ClientSession.NotifyProgress", "mcp/server.go#ServerSession.NotifyProgress"}},
	{"in-memory transport", false, []string{"mcp/transport.go#InMemoryTransport", "mcp/transport.go#NewInMemoryTransports"}},
	{"slog level to mcp logging level", false, []string{"mcp/logging.go#slogLevelToMCP"}},
	{"dynamic client registration", false, []string{"auth/authorization_code.go#AuthorizationCodeHandler.dynamicRegistration", "auth/authorization_code.go#DynamicClientRegistrationConfig", "auth/authorization_code.go#AuthorizationCodeHandler.handleRegistration"}},
	{"schema cache", false, []string{"mcp/schema_cache.go#SchemaCache"}},
	{"list roots", false, []string{"mcp/server.go#ServerSession.ListRoots", "mcp/protocol.go#ListRootsParams", "mcp/protocol.go#ListRootsResult"}},

	{"how long to wait before trying the network again", true, []string{"mcp/streamable.go#calculateReconnectDelay"}},
	{"launch a subprocess and talk to it over pipes", true, []string{"mcp/cmd.go#CommandTransport", "mcp/cmd.go#CommandTransport.Connect"}},
	{"reject unauthenticated web visitors", true, []string{"auth/auth.go#RequireBearerToken", "auth/auth.go#verify"}},
	{"throw away old data when too much is kept", true, []string{"mcp/event.go#MemoryEventStore.purge", "mcp/cache.go#methodCache[R].deleteOldest"}},
	{"detect dead peers with a periodic heartbeat", true, []string{"mcp/shared.go#startKeepalive", "mcp/client.go#ClientSession.startKeepalive", "mcp/server.go#ServerSession.startKeepalive"}},
	{"ask the human a question through the app", true, []string{"mcp/server.go#ServerSession.Elicit", "mcp/protocol.go#ElicitParams"}},
	{"hand out long results in chunks", true, []string{"mcp/server.go#paginateList", "mcp/client.go#paginate"}},
	{"tell everyone connected about an update", true, []string{"mcp/shared.go#notifySessions", "mcp/server.go#Server.notifySessions", "mcp/server.go#Server.changeAndNotify", "mcp/client.go#changeAndNotify"}},
	{"have the language model on the other side generate text", true, []string{"mcp/server.go#ServerSession.CreateMessage", "mcp/server.go#ServerSession.CreateMessageWithTools", "mcp/protocol.go#CreateMessageParams"}},
	{"prevent escaping the allowed folder", true, []string{"mcp/resource.go#computeURIFilepath", "mcp/resource.go#readFileResource"}},
	{"is this server failure temporary", true, []string{"mcp/streamable.go#isTransientHTTPStatus"}},
	{"hang up politely after the last request finishes", true, []string{"mcp/client.go#ClientSession.Close", "mcp/server.go#ServerSession.Close", "internal/jsonrpc2/conn.go#Connection.Close"}},
	{"dump all traffic for debugging", true, []string{"mcp/transport.go#LoggingTransport", "mcp/transport.go#LoggingTransport.Connect"}},
	{"swap the one-time login secret for credentials", true, []string{"auth/authorization_code.go#AuthorizationCodeHandler.exchangeAuthorizationCode"}},
	{"run extra functions around every incoming message", true, []string{"mcp/server.go#Server.AddReceivingMiddleware", "mcp/client.go#Client.AddReceivingMiddleware", "mcp/shared.go#addMiddleware"}},
}

// quality is MRR@10, plus the share of questions answered in the top 1 / 5.
type quality struct{ MRR, Top1, Top5 float64 }

type variantResult struct {
	Name, Corpus         string
	Dim, Nodes           int
	LoadMs               float64   // creating the embedder, including a test embedding
	IndexMs              []float64 // full index, one value per run
	UpdateMs             float64   // median re-index of one edited file
	EmbedP50Ms           float64   // embedding one query
	SearchP50Ms          float64   // whole search, including the embedding
	SearchP95Ms          float64
	DBMB                 float64
	KwHybrid, ParaHybrid quality // what the search tool returns
	KwVector, ParaVector quality // vector channel alone
	KwText, ParaText     quality // BM25 channel alone
}

func ms(d time.Duration) float64 { return float64(d.Microseconds()) / 1000 }

func percentile(v []float64, p float64) float64 {
	s := append([]float64(nil), v...)
	sort.Float64s(s)
	return s[min(len(s)-1, int(p*float64(len(s))))]
}

func measure(qs []question, para bool, rank func(q string) []string) quality {
	var r quality
	n := 0.0
	for _, q := range qs {
		if q.para != para {
			continue
		}
		n++
		for i, id := range rank(q.q) {
			if i >= 10 {
				break
			}
			hit := false
			for _, a := range q.answers {
				hit = hit || a == id
			}
			if hit {
				r.MRR += 1 / float64(i+1)
				if i == 0 {
					r.Top1++
				}
				if i < 5 {
					r.Top5++
				}
				break
			}
		}
	}
	return quality{r.MRR / n, r.Top1 / n, r.Top5 / n}
}

func hitIDs(hits []store.Hit) []string {
	out := make([]string, len(hits))
	for i, h := range hits {
		out[i] = h.ID
	}
	return out
}

func copyTree(t *testing.T, src, dst string) {
	t.Helper()
	err := filepath.WalkDir(src, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(src, p)
		if d.IsDir() {
			return os.MkdirAll(filepath.Join(dst, rel), 0o755)
		}
		if !d.Type().IsRegular() || d.Name() == "variants_test.go" { // holds the answers
			return nil
		}
		data, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		return os.WriteFile(filepath.Join(dst, rel), data, 0o644)
	})
	if err != nil {
		t.Fatal(err)
	}
}

// TestEmbedderVariants compares embedders on speed and search quality. It is
// slow and needs local models, so it only runs when ASTARTES_BENCH names a
// list of variants (see testdata/bench/embedders.json; $VARS are expanded).
// ASTARTES_BENCH_ONLY filters names by regexp, ASTARTES_BENCH_OUT appends the
// results as JSON lines. Variants whose model is missing are skipped.
func TestEmbedderVariants(t *testing.T) {
	list := os.Getenv("ASTARTES_BENCH")
	if list == "" {
		t.Skip("set ASTARTES_BENCH=testdata/bench/embedders.json (absolute path)")
	}
	data, err := os.ReadFile(list)
	if err != nil {
		t.Fatal(err)
	}
	var variants []struct {
		Name     string
		Embedder config.Embedder
	}
	if err := json.Unmarshal([]byte(os.ExpandEnv(string(data))), &variants); err != nil {
		t.Fatal(err)
	}
	only := regexp.MustCompile(os.Getenv("ASTARTES_BENCH_ONLY"))

	sdk, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/modelcontextprotocol/go-sdk").Output()
	if err != nil {
		t.Fatal(err)
	}
	corpora := []struct {
		name, src, edit string
		runs            int
		qs              []question
	}{
		{"self", filepath.Join(".."), "embed/embed.go", 3, selfQuestions},
		{"go-sdk", strings.TrimSpace(string(sdk)), "mcp/event.go", 1, sdkQuestions},
	}
	for i := range corpora {
		dst := t.TempDir()
		copyTree(t, corpora[i].src, dst)
		corpora[i].src = dst
		for _, q := range corpora[i].qs {
			terms := map[string]bool{}
			for _, w := range embed.Tokenize(q.q) {
				terms[w] = true
			}
			for _, a := range q.answers {
				_, name, _ := strings.Cut(a, "#")
				for _, w := range embed.Tokenize(name[strings.LastIndex(name, ".")+1:]) {
					if q.para && terms[w] {
						t.Errorf("paraphrase %q shares %q with %s", q.q, w, a)
					}
				}
			}
		}
	}

	for _, v := range variants {
		if !only.MatchString(v.Name) {
			continue
		}
		t.Run(v.Name, func(t *testing.T) {
			if v.Embedder.Runtime == "" {
				v.Embedder.Runtime = os.Getenv("ONNXRUNTIME_LIB")
			}
			start := time.Now()
			emb, err := embed.New(v.Embedder)
			if err != nil {
				t.Skip(err)
			}
			load := ms(time.Since(start))
			for _, c := range corpora {
				r := variantResult{Name: v.Name, Corpus: c.name, Dim: emb.Dim(), LoadMs: load}
				var ix *indexer.Indexer
				var db string
				for i := 0; i < c.runs; i++ {
					if ix != nil {
						ix.Close()
					}
					db = filepath.Join(t.TempDir(), "i.db")
					ix, err = indexer.New(indexer.Options{Root: c.src, DBPath: db, Embedder: emb, Logger: log.New(io.Discard, "", 0)})
					if err != nil {
						t.Fatal(err)
					}
					rep, err := ix.Sync(context.Background())
					if err != nil || rep.Failed+rep.Unembedded > 0 {
						t.Fatalf("sync: %v %s", err, rep)
					}
					r.IndexMs = append(r.IndexMs, ms(rep.Duration))
				}
				e := New(ix)
				st, _ := e.st.Stats()
				r.Nodes = st.Vectors
				for _, q := range c.qs {
					for _, a := range q.answers {
						if n, _ := e.st.Get(a); n == nil {
							t.Fatalf("ground truth %s does not exist", a)
						}
					}
				}

				hybrid := func(q string) []string {
					var out []string
					for _, n := range e.search(q, store.Filter{}, 10) {
						out = append(out, n.ID)
					}
					return out
				}
				vector := func(q string) []string {
					return hitIDs(e.st.VectorSearch(embed.EmbedQuery(emb, q), store.Filter{}, 10))
				}
				text := func(q string) []string {
					h, _ := e.st.TextSearch(embed.Tokenize(q), store.Filter{}, 10)
					return hitIDs(h)
				}
				r.KwHybrid, r.ParaHybrid = measure(c.qs, false, hybrid), measure(c.qs, true, hybrid)
				r.KwVector, r.ParaVector = measure(c.qs, false, vector), measure(c.qs, true, vector)
				r.KwText, r.ParaText = measure(c.qs, false, text), measure(c.qs, true, text)

				var embT, searchT []float64
				for round := 0; round < 3; round++ {
					for _, q := range c.qs {
						s := time.Now()
						embed.EmbedQuery(emb, q.q)
						embT = append(embT, ms(time.Since(s)))
						s = time.Now()
						e.search(q.q, store.Filter{}, 10)
						searchT = append(searchT, ms(time.Since(s)))
					}
				}
				r.EmbedP50Ms = percentile(embT, .5)
				r.SearchP50Ms, r.SearchP95Ms = percentile(searchT, .5), percentile(searchT, .95)

				file := filepath.Join(c.src, c.edit)
				orig, err := os.ReadFile(file)
				if err != nil {
					t.Fatal(err)
				}
				var upd []float64
				for i := 0; i < 5; i++ {
					edited := append(append([]byte(nil), orig...), []byte("\n// edit "+itoa(i+1)+"\n")...)
					if err := os.WriteFile(file, edited, 0o644); err != nil {
						t.Fatal(err)
					}
					rep, err := ix.SyncPaths(context.Background(), []string{c.edit})
					if err != nil || rep.Parsed != 1 {
						t.Fatalf("update: %v %s", err, rep)
					}
					upd = append(upd, ms(rep.Duration))
				}
				r.UpdateMs = percentile(upd, .5)
				os.WriteFile(file, orig, 0o644)
				ix.Close()
				if fi, err := os.Stat(db); err == nil {
					r.DBMB = float64(fi.Size()) / 1e6
				}

				line, _ := json.Marshal(r)
				t.Logf("%s", line)
				if out := os.Getenv("ASTARTES_BENCH_OUT"); out != "" {
					f, err := os.OpenFile(out, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
					if err != nil {
						t.Fatal(err)
					}
					f.Write(append(line, '\n'))
					f.Close()
				}
			}
		})
	}
}
