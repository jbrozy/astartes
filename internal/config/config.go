// Package config loads the optional per-repository configuration file
// astartes.json (in the repository root). Every field is optional.
//
//	{
//	  "embedder": {
//	    "type": "hashing",            // "hashing" (default, no files), "onnx" or "ollama"
//	    "dim": 384,                   // hashing: vector size
//	    "model": "models/minilm/model.onnx",       // onnx: model file; ollama: model name
//	    "tokenizer": "models/minilm/tokenizer.json", // onnx: tokenizer.json or vocab.txt (WordPiece)
//	    "runtime": "/opt/homebrew/lib/libonnxruntime.dylib", // onnx: shared library (or $ONNXRUNTIME_LIB)
//	    "url": "http://127.0.0.1:11434",            // ollama: server (default $OLLAMA_HOST, then this)
//	    "max_seq_len": 256,                         // onnx
//	    "pooling": "cls",                           // onnx: "cls" for BGE, "mean" for MiniLM/E5/GTE
//	    "query_prefix": "", "doc_prefix": ""        // e.g. "query: " / "passage: " for E5 models
//	  },
//	  "ignore": ["generated/", "*.pb.cc"],  // extra .gitignore-style patterns
//	  "max_file_size": 1048576,
//	  "languages": ["c", "cpp", "rust", "python", "go"],
//	  "lsp": {                             // language servers, used if installed
//	    "enabled": true,
//	    "disable": ["rust"],               // go, rust, c, python
//	    "timeout_ms": 30000                // longest wait for one answer
//	  },
//	  "watch_debounce_ms": 400,
//	  "default_max_tokens": 6000
//	}
//
// Relative paths are resolved against the repository root.
package config

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
)

// FileName is the configuration file name in the repository root.
const FileName = "astartes.json"

// Embedder configures the embedding model.
type Embedder struct {
	Type        string `json:"type"`
	Dim         int    `json:"dim"`
	Model       string `json:"model"`
	Tokenizer   string `json:"tokenizer"`
	Runtime     string `json:"runtime"`
	URL         string `json:"url"` // ollama: server address
	MaxSeqLen   int    `json:"max_seq_len"`
	Pooling     string `json:"pooling"` // onnx: "cls" (BGE) or "mean" (MiniLM, E5, GTE)
	QueryPrefix string `json:"query_prefix"`
	DocPrefix   string `json:"doc_prefix"`
}

// LSP configures the language servers. Their commands cannot be set here but
// only with $ASTARTES_LSP_<LANG>: this file comes with the repository.
type LSP struct {
	Enabled   *bool    `json:"enabled"`
	Disable   []string `json:"disable"`
	TimeoutMs int      `json:"timeout_ms"`
}

// Config is the repository configuration.
type Config struct {
	Embedder         Embedder `json:"embedder"`
	LSP              LSP      `json:"lsp"`
	Ignore           []string `json:"ignore"`
	MaxFileSize      int64    `json:"max_file_size"`
	Languages        []string `json:"languages"`
	WatchDebounceMs  int      `json:"watch_debounce_ms"`
	DefaultMaxTokens int      `json:"default_max_tokens"`
}

// Default returns the configuration used when no file exists.
func Default() Config {
	return Config{
		Embedder:         Embedder{Type: "hashing", Dim: 384, MaxSeqLen: 256},
		LSP:              LSP{TimeoutMs: 30000},
		MaxFileSize:      1 << 20,
		WatchDebounceMs:  400,
		DefaultMaxTokens: 6000,
	}
}

// Load reads <root>/astartes.json if present and fills in defaults.
func Load(root string) (Config, error) {
	c := Default()
	data, err := os.ReadFile(filepath.Join(root, FileName))
	if os.IsNotExist(err) {
		return c, nil
	}
	if err != nil {
		return c, err
	}
	if err := json.Unmarshal(stripComments(data), &c); err != nil {
		return c, fmt.Errorf("%s: %w", FileName, err)
	}
	d := Default()
	if c.Embedder.Type == "" {
		c.Embedder.Type = d.Embedder.Type
	}
	if c.Embedder.Dim <= 0 {
		c.Embedder.Dim = d.Embedder.Dim
	}
	if c.Embedder.MaxSeqLen <= 0 {
		c.Embedder.MaxSeqLen = d.Embedder.MaxSeqLen
	}
	if c.LSP.TimeoutMs <= 0 {
		c.LSP.TimeoutMs = d.LSP.TimeoutMs
	}
	if c.MaxFileSize <= 0 {
		c.MaxFileSize = d.MaxFileSize
	}
	if c.WatchDebounceMs <= 0 {
		c.WatchDebounceMs = d.WatchDebounceMs
	}
	if c.DefaultMaxTokens <= 0 {
		c.DefaultMaxTokens = d.DefaultMaxTokens
	}
	paths := []*string{&c.Embedder.Tokenizer, &c.Embedder.Runtime}
	if c.Embedder.Type != "ollama" { // there, model is a name
		paths = append(paths, &c.Embedder.Model)
	}
	for _, p := range paths {
		if *p != "" && !filepath.IsAbs(*p) {
			*p = filepath.Join(root, *p)
		}
	}
	if c.Embedder.Runtime == "" {
		c.Embedder.Runtime = os.Getenv("ONNXRUNTIME_LIB")
	}
	switch c.Embedder.Type {
	case "hashing", "onnx", "ollama":
	default:
		return c, fmt.Errorf("%s: unknown embedder type %q (want hashing, onnx or ollama)", FileName, c.Embedder.Type)
	}
	return c, nil
}

// stripComments removes // line comments outside strings so the file can
// be documented in place.
func stripComments(b []byte) []byte {
	var out []byte
	inStr, esc := false, false
	for i := 0; i < len(b); i++ {
		c := b[i]
		if inStr {
			out = append(out, c)
			switch {
			case esc:
				esc = false
			case c == '\\':
				esc = true
			case c == '"':
				inStr = false
			}
			continue
		}
		if c == '"' {
			inStr = true
			out = append(out, c)
			continue
		}
		if c == '/' && i+1 < len(b) && b[i+1] == '/' {
			for i < len(b) && b[i] != '\n' {
				i++
			}
			out = append(out, '\n')
			continue
		}
		out = append(out, c)
	}
	return out
}
