package embed

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

// Ollama embeds text through an Ollama server, which runs the model on the
// GPU (Metal, CUDA, ROCm, Vulkan) when one is available.
type Ollama struct {
	name        string
	base        string
	model       string
	queryPrefix string
	docPrefix   string
	dim         int
	client      *http.Client
}

// OllamaOptions configure the Ollama embedder.
type OllamaOptions struct {
	Model                  string
	URL                    string // default: $OLLAMA_HOST, then http://127.0.0.1:11434
	QueryPrefix, DocPrefix string
}

// NewOllama connects to the server, checks that the model is installed and
// runs a test embedding.
func NewOllama(o OllamaOptions) (*Ollama, error) {
	if o.Model == "" {
		return nil, fmt.Errorf("ollama embedder needs \"model\", e.g. \"nomic-embed-text\"")
	}
	addr := o.URL
	if addr == "" {
		addr = os.Getenv("OLLAMA_HOST")
	}
	base, err := ollamaURL(addr)
	if err != nil {
		return nil, err
	}
	// the timeout covers loading the model into GPU memory
	e := &Ollama{base: base, model: o.Model, queryPrefix: o.QueryPrefix, docPrefix: o.DocPrefix,
		client: &http.Client{Timeout: 2 * time.Minute}}
	m, err := e.find("/api/tags")
	if err != nil {
		return nil, fmt.Errorf("%w (is Ollama running?)", err)
	}
	if m == nil {
		return nil, fmt.Errorf("ollama model %q is not installed: run `ollama pull %s`", o.Model, o.Model)
	}
	v, err := e.embed([]string{"probe"})
	if err != nil {
		return nil, fmt.Errorf("test embedding failed: %w", err)
	}
	e.dim = len(v[0])
	// the digest changes when the model is updated, which forces a re-embed
	e.name = fmt.Sprintf("ollama-%s-%.12s|%q|%q", o.Model, m.Digest, o.DocPrefix, o.QueryPrefix)
	return e, nil
}

// ollamaURL accepts the forms OLLAMA_HOST allows: host, host:port, :port or
// a full URL.
func ollamaURL(s string) (string, error) {
	s = strings.TrimRight(strings.TrimSpace(s), "/")
	if s == "" {
		return "http://127.0.0.1:11434", nil
	}
	defaultPort := ""
	if !strings.Contains(s, "://") {
		s, defaultPort = "http://"+s, "11434"
	}
	u, err := url.Parse(s)
	if err != nil {
		return "", fmt.Errorf("ollama url: %w", err)
	}
	host, port := u.Hostname(), u.Port()
	if host == "" || host == "0.0.0.0" || host == "::" {
		host = "127.0.0.1" // listen addresses are not connectable everywhere
	}
	if port == "" {
		port = defaultPort
	}
	if strings.Contains(host, ":") {
		host = "[" + host + "]"
	}
	if port != "" {
		host += ":" + port
	}
	u.Host = host
	return u.String(), nil
}

func (e *Ollama) Name() string { return e.name }
func (e *Ollama) Dim() int     { return e.dim }

// Embed embeds a document text; it returns a zero vector on failure.
func (e *Ollama) Embed(text string) []float32 { return e.one(e.docPrefix + text) }

// EmbedQuery embeds a search query. On failure it returns a zero vector, so
// search falls back to its lexical channel.
func (e *Ollama) EmbedQuery(text string) []float32 { return e.one(e.queryPrefix + text) }

func (e *Ollama) one(text string) []float32 {
	v, err := e.embed([]string{text})
	if err != nil {
		return make([]float32, e.dim)
	}
	return v[0]
}

// TryEmbedBatch embeds many document texts and reports server failures.
func (e *Ollama) TryEmbedBatch(texts []string) ([][]float32, error) {
	const batch = 64
	out := make([][]float32, 0, len(texts))
	for i := 0; i < len(texts); i += batch {
		chunk := texts[i:min(i+batch, len(texts))]
		in := make([]string, len(chunk))
		for j, t := range chunk {
			in[j] = e.docPrefix + t
		}
		v, err := e.embed(in)
		if err != nil {
			return nil, err
		}
		out = append(out, v...)
	}
	return out, nil
}

func (e *Ollama) embed(texts []string) ([][]float32, error) {
	var res struct {
		Embeddings [][]float32 `json:"embeddings"`
	}
	if err := e.call("/api/embed", map[string]any{"model": e.model, "input": texts, "truncate": true}, &res); err != nil {
		return nil, err
	}
	if len(res.Embeddings) != len(texts) {
		return nil, fmt.Errorf("ollama returned %d embeddings for %d texts", len(res.Embeddings), len(texts))
	}
	for _, v := range res.Embeddings {
		if len(v) == 0 || (e.dim != 0 && len(v) != e.dim) {
			return nil, fmt.Errorf("ollama returned a vector of size %d, want %d", len(v), e.dim)
		}
		normalize(v)
	}
	return res.Embeddings, nil
}

// Device describes where the loaded model runs, e.g. "100% GPU".
func (e *Ollama) Device() string {
	m, err := e.find("/api/ps")
	switch {
	case err != nil || m == nil || m.Size <= 0:
		return "unknown device"
	case m.SizeVRAM <= 0:
		return "CPU"
	default:
		return fmt.Sprintf("%d%% GPU", min(100, m.SizeVRAM*100/m.Size))
	}
}

type ollamaModel struct {
	Name     string `json:"name"`
	Digest   string `json:"digest"`
	Size     int64  `json:"size"`
	SizeVRAM int64  `json:"size_vram"`
}

// find looks the model up in a model list endpoint; nil means not listed.
func (e *Ollama) find(path string) (*ollamaModel, error) {
	var res struct {
		Models []ollamaModel `json:"models"`
	}
	if err := e.call(path, nil, &res); err != nil {
		return nil, err
	}
	want := e.model
	if !strings.Contains(want[strings.LastIndex(want, "/")+1:], ":") {
		want += ":latest"
	}
	for i := range res.Models {
		if strings.EqualFold(res.Models[i].Name, want) {
			return &res.Models[i], nil
		}
	}
	return nil, nil
}

// call sends a GET request, or a POST request when body is set.
func (e *Ollama) call(path string, body, out any) error {
	method, rd := http.MethodGet, io.Reader(nil)
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			return err
		}
		method, rd = http.MethodPost, bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, e.base+path, rd)
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := e.client.Do(req)
	if err != nil {
		return fmt.Errorf("ollama: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<10))
		return fmt.Errorf("ollama %s: %s: %s", path, resp.Status, bytes.TrimSpace(msg))
	}
	if err := json.NewDecoder(resp.Body).Decode(out); err != nil {
		return fmt.Errorf("ollama %s: %w", path, err)
	}
	return nil
}
