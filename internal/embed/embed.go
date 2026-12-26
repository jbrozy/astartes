// Package embed provides local, dependency-free text embeddings for code.
//
// The default embedder is a feature-hashing model tuned for source code:
// identifiers are split on camelCase/snake_case, lightly stemmed and mapped
// through a table of common programming synonyms (alloc -> allocate,
// cfg -> config, ...). Words, word bigrams and character trigrams are hashed
// into a fixed-size signed vector and L2 normalised. It needs no model files
// and no network, runs in microseconds, and is deterministic.
//
// The Embedder interface allows plugging in a neural model later; the store
// re-embeds everything when the embedder name changes.
package embed

import (
	"hash/fnv"
	"math"
	"strings"
	"unicode"
)

// Embedder turns text into a dense vector.
type Embedder interface {
	// Name identifies the model and its parameters; changing it forces a
	// full re-embed.
	Name() string
	Dim() int
	Embed(text string) []float32
}

// Hashing is the default local embedder.
type Hashing struct{ dim int }

// NewHashing returns a feature-hashing embedder with the given dimension.
func NewHashing(dim int) *Hashing { return &Hashing{dim: dim} }

func (h *Hashing) Name() string { return "hashing-v1-" + itoa(h.dim) }
func (h *Hashing) Dim() int     { return h.dim }

// Embed implements Embedder.
func (h *Hashing) Embed(text string) []float32 {
	v := make([]float32, h.dim)
	words := Tokenize(text)
	tf := map[string]float64{}
	for i, w := range words {
		tf["w:"+w] += 1
		if i > 0 {
			tf["b:"+words[i-1]+"_"+w] += 0.5
		}
		if len(w) >= 4 {
			p := "^" + w + "$"
			for j := 0; j+3 <= len(p); j++ {
				tf["c:"+p[j:j+3]] += 0.25
			}
		}
	}
	for f, c := range tf {
		weight := 1 + math.Log(c)
		hs := fnv.New64a()
		hs.Write([]byte(f))
		x := hs.Sum64()
		idx := int(x % uint64(h.dim))
		sign := float32(1)
		if (x>>63)&1 == 1 {
			sign = -1
		}
		v[idx] += sign * float32(weight)
	}
	normalize(v)
	return v
}

func normalize(v []float32) {
	var s float64
	for _, x := range v {
		s += float64(x) * float64(x)
	}
	if s == 0 {
		return
	}
	n := float32(1 / math.Sqrt(s))
	for i := range v {
		v[i] *= n
	}
}

// Cosine returns the dot product of two normalised vectors.
func Cosine(a, b []float32) float32 {
	if len(a) != len(b) {
		return 0
	}
	var s float32
	for i := range a {
		s += a[i] * b[i]
	}
	return s
}

// Tokenize splits text into normalised search terms: identifiers are split
// into their parts (the joined identifier is kept too), stop words are
// dropped, words are stemmed and synonyms canonicalised.
func Tokenize(text string) []string {
	var out []string
	for _, raw := range strings.FieldsFunc(text, func(r rune) bool {
		return !(unicode.IsLetter(r) || unicode.IsDigit(r) || r == '_')
	}) {
		parts := splitIdent(raw)
		if len(parts) > 1 {
			joined := strings.ToLower(strings.ReplaceAll(raw, "_", ""))
			if len(joined) > 2 && !isNumber(joined) {
				out = append(out, joined)
			}
		}
		for _, p := range parts {
			p = strings.ToLower(p)
			if len(p) < 2 || stop[p] || isNumber(p) {
				continue
			}
			p = stem(p)
			if s, ok := synonyms[p]; ok {
				out = append(out, s)
				if s != p {
					out = append(out, p)
				}
				continue
			}
			out = append(out, p)
		}
	}
	return out
}

// splitIdent splits snake_case and camelCase / PascalCase / HTTPServer.
func splitIdent(s string) []string {
	var parts []string
	for _, seg := range strings.Split(s, "_") {
		if seg == "" {
			continue
		}
		rs := []rune(seg)
		start := 0
		for i := 1; i < len(rs); i++ {
			prev, cur := rs[i-1], rs[i]
			split := false
			switch {
			case unicode.IsLower(prev) && unicode.IsUpper(cur):
				split = true
			case unicode.IsUpper(prev) && unicode.IsUpper(cur) && i+1 < len(rs) && unicode.IsLower(rs[i+1]):
				split = true
			case unicode.IsLetter(prev) && unicode.IsDigit(cur), unicode.IsDigit(prev) && unicode.IsLetter(cur):
				split = true
			}
			if split {
				parts = append(parts, string(rs[start:i]))
				start = i
			}
		}
		parts = append(parts, string(rs[start:]))
	}
	return parts
}

func isNumber(s string) bool {
	for _, r := range s {
		if !unicode.IsDigit(r) {
			return false
		}
	}
	return true
}

// stem strips a few common English suffixes. It is deliberately
// conservative: over-stemming hurts identifier matching.
func stem(w string) string {
	if len(w) <= 4 {
		return w
	}
	for _, suf := range []string{"ations", "ation", "ings", "ing", "ers", "ies", "ed", "er", "es", "s"} {
		if strings.HasSuffix(w, suf) && len(w)-len(suf) >= 3 {
			base := w[:len(w)-len(suf)]
			switch suf {
			case "ies":
				return base + "y"
			case "es":
				// boxes -> box, but "types" -> "typ" is bad: only strip "es" after s/x/z/ch/sh
				if strings.HasSuffix(base, "s") || strings.HasSuffix(base, "x") || strings.HasSuffix(base, "z") ||
					strings.HasSuffix(base, "ch") || strings.HasSuffix(base, "sh") {
					return base
				}
				return w[:len(w)-1]
			case "s":
				if strings.HasSuffix(base, "s") || strings.HasSuffix(base, "u") || strings.HasSuffix(base, "i") {
					return w
				}
			}
			return base
		}
	}
	return w
}

func itoa(i int) string {
	if i == 0 {
		return "0"
	}
	var b [20]byte
	p := len(b)
	for i > 0 {
		p--
		b[p] = byte('0' + i%10)
		i /= 10
	}
	return string(b[p:])
}

// stop words: English fillers and ubiquitous language keywords that carry
// no meaning for retrieval.
var stop = map[string]bool{}

func init() {
	for _, w := range strings.Fields(`the a an of to in on for and or is are be by with as at it this that from
		self this cls const return void int char bool true false none null nullptr nil std mut fn def pub
		let var static unsigned signed long short auto struct class impl use mod import include define
		if else then elif while do we us our you your its can will should would may there here when which what who how`) {
		stop[w] = true
	}
}

// synonyms maps abbreviations and variants to a canonical term so that
// "alloc", "allocate" and "allocation" meet in the same feature.
var synonyms = map[string]string{}

func init() {
	groups := []string{
		"allocate alloc malloc calloc realloc allocat",
		"free dealloc deallocate release dispose destroy",
		"initialize init initializ initialise setup bootstrap",
		"config cfg conf configuration settings setting option opts",
		"context ctx",
		"message msg",
		"error err errno failure fail exception",
		"buffer buf",
		"string str",
		"length len size",
		"request req",
		"response resp res",
		"connection conn",
		"database db",
		"directory dir folder",
		"file fd",
		"function func fn funct",
		"argument arg args param parameter",
		"number num",
		"index idx",
		"count cnt",
		"temporary tmp temp",
		"pointer ptr",
		"reference ref",
		"value val",
		"source src",
		"destination dst dest",
		"previous prev",
		"current cur curr",
		"delete del remove rm erase",
		"create make new construct build",
		"execute exec run invoke",
		"parse parser pars",
		"serialize serializ marshal encode",
		"deserialize deserializ unmarshal decode",
		"authenticate auth login authent",
		"utility util utils helper",
		"iterate iter iterator",
		"callback cb handler hook listener",
		"lock mutex mtx",
		"thread worker",
		"queue fifo",
		"hash digest",
		"compare cmp",
		"statistic stat stats metric",
		"logger log logging",
		"manager mgr",
		"window wnd",
		"address addr",
		"character ch",
		"socket sock",
		"button btn",
		"image img",
		"vector vec",
		"matrix mat",
		"memory mem",
		"package pkg",
		"environment env",
		"document doc",
		"previous prv",
		"maximum max",
		"minimum min",
		"average avg",
		"version ver",
		"command cmd",
		"system sys",
		"service svc",
		"library lib",
		"object obj",
	}
	for _, g := range groups {
		ws := strings.Fields(g)
		for _, w := range ws {
			synonyms[w] = ws[0]
			synonyms[stem(w)] = ws[0]
		}
	}
}

// QueryEmbedder is implemented by embedders that embed search queries
// differently from documents (instruction / prefix models).
type QueryEmbedder interface {
	EmbedQuery(text string) []float32
}

// BatchEmbedder is implemented by embedders that are faster in batches.
type BatchEmbedder interface {
	EmbedBatch(texts []string) [][]float32
}

// FallibleEmbedder is implemented by embedders that depend on a service and
// can fail at any time.
type FallibleEmbedder interface {
	TryEmbedBatch(texts []string) ([][]float32, error)
}

// EmbedQuery embeds a search query with e.
func EmbedQuery(e Embedder, q string) []float32 {
	if qe, ok := e.(QueryEmbedder); ok {
		return qe.EmbedQuery(q)
	}
	return e.Embed(q)
}

// EmbedAll embeds documents with e, batching when supported.
func EmbedAll(e Embedder, texts []string) ([][]float32, error) {
	if fe, ok := e.(FallibleEmbedder); ok {
		return fe.TryEmbedBatch(texts)
	}
	if be, ok := e.(BatchEmbedder); ok {
		return be.EmbedBatch(texts), nil
	}
	out := make([][]float32, len(texts))
	for i, t := range texts {
		out[i] = e.Embed(t)
	}
	return out, nil
}
